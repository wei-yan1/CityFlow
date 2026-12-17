package mq

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/segmentio/kafka-go"

	"cityflow/internal/platform/messaging"
)

// broadcastInner 是“每个实例各收一份”的实现契约。
type broadcastInner interface {
	Consume(context.Context, messaging.Handler) error
}

// BroadcastConsumer 让每个运行中的实例都收到同一条事件。
// 它用于缓存失效：所有存活实例都要失效本地缓存，重启的实例从冷缓存开始。
//
// 两个 broker 的实现方式完全不同：
//   - RabbitMQ：每个实例声明一个自动删除的临时队列，绑定到 topic exchange
//   - Kafka：每个实例用唯一的 consumer group，同组是负载均衡、异组才是广播
type BroadcastConsumer struct{ inner broadcastInner }

func NewBroadcastConsumer(url, binding string) *BroadcastConsumer {
	addr := resolveAddr(url)
	binding = strings.TrimSpace(binding)
	if isAMQP(addr) {
		return &BroadcastConsumer{inner: &amqpBroadcast{url: addr, exchange: defaultExchange, binding: binding}}
	}
	return &BroadcastConsumer{inner: newKafkaBroadcast(splitBrokers(addr), binding)}
}

func (c *BroadcastConsumer) Consume(ctx context.Context, handler messaging.Handler) error {
	if c == nil || c.inner == nil {
		return ErrNoBroker
	}
	if handler == nil {
		return errors.New("broadcast handler is required")
	}
	return c.inner.Consume(ctx, handler)
}

// amqpBroadcast 用自动删除的临时队列实现广播。
type amqpBroadcast struct {
	url      string
	exchange string
	binding  string
}

func (c *amqpBroadcast) Consume(ctx context.Context, handler messaging.Handler) error {
	if c == nil || c.url == "" {
		return errors.New("rabbitmq url is empty")
	}
	if c.binding == "" {
		return errors.New("broadcast binding is required")
	}
	for ctx.Err() == nil {
		if err := c.consumeOnce(ctx, handler); err != nil && ctx.Err() == nil {
			log.Printf("mq broadcast consumer %s: %v; reconnecting in %s", c.binding, err, reconnectDelay)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(reconnectDelay):
		}
	}
	return nil
}

func (c *amqpBroadcast) consumeOnce(ctx context.Context, handler messaging.Handler) error {
	conn, err := amqp.DialConfig(c.url, amqp.Config{Heartbeat: 30 * time.Second, Locale: "en_US"})
	if err != nil {
		return fmt.Errorf("connect rabbitmq: %w", err)
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("open channel: %w", err)
	}
	defer ch.Close()
	if err := ch.Qos(16, 0, false); err != nil {
		return fmt.Errorf("set qos: %w", err)
	}
	if err := ch.ExchangeDeclare(c.exchange, "topic", true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare exchange: %w", err)
	}
	queue, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		return fmt.Errorf("declare instance queue: %w", err)
	}
	if err := ch.QueueBind(queue.Name, c.binding, c.exchange, false, nil); err != nil {
		return fmt.Errorf("bind instance queue: %w", err)
	}
	deliveries, err := ch.Consume(queue.Name, "", false, true, false, false, nil)
	if err != nil {
		return fmt.Errorf("consume instance queue: %w", err)
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case delivery, ok := <-deliveries:
			if !ok {
				return errors.New("delivery channel closed")
			}
			msg := messaging.Message{
				ID: delivery.MessageId, Type: delivery.Type, AggregateID: headerString(delivery.Headers, headerAggregateID),
				Payload: append([]byte(nil), delivery.Body...), OccurredAt: delivery.Timestamp,
			}
			if msg.Type == "" {
				msg.Type = delivery.RoutingKey
			}
			if err := handler(ctx, msg); err != nil {
				// Broadcast consumers are used for cache invalidation. Requeueing
				// a poison event would block this instance's queue forever; TTL
				// remains the recovery path for an event that cannot be applied.
				log.Printf("mq broadcast handler %s event %s: %v", c.binding, msg.Type, err)
			}
			if err := delivery.Ack(false); err != nil {
				return fmt.Errorf("ack event: %w", err)
			}
		}
	}
}

// kafkaBroadcast 用唯一消费组实现广播。
//
// 组名带进程与启动时间，因此每次重启都是一个新组——这正是“临时队列”的效果。
// StartOffset 用 LastOffset：新实例只读启动之后的事件，与 RabbitMQ 中
// 临时队列创建之前的历史消息收不到保持一致；缓存本来就是冷的，不需要重放。
type kafkaBroadcast struct {
	brokers []string
	binding string
	group   string
}

func newKafkaBroadcast(brokers []string, binding string) *kafkaBroadcast {
	return &kafkaBroadcast{
		brokers: brokers,
		binding: binding,
		group:   fmt.Sprintf("broadcast.%s.%d.%d", binding, os.Getpid(), time.Now().UnixNano()),
	}
}

func (c *kafkaBroadcast) Consume(ctx context.Context, handler messaging.Handler) error {
	if len(c.brokers) == 0 {
		return ErrNoBroker
	}
	if c.binding == "" {
		return errors.New("broadcast binding is required")
	}
	reader := kafka.NewReader(kafka.ReaderConfig{
		Brokers:     c.brokers,
		GroupID:     c.group,
		GroupTopics: []string{c.binding},
		MinBytes:    1,
		MaxBytes:    10 << 20,
		MaxWait:     kafkaReadMaxWait,
		StartOffset: kafka.LastOffset,
	})
	defer reader.Close()
	log.Printf("kafka broadcast %s started group=%s", c.binding, c.group)

	for {
		record, err := reader.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			log.Printf("kafka broadcast %s: fetch: %v", c.binding, err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(reconnectDelay):
			}
			continue
		}
		msg := decodeKafka(record)
		if err := handler(ctx, msg); err != nil {
			// 缓存失效的毒消息不阻塞后续事件，缓存 TTL 是兜底。
			log.Printf("kafka broadcast %s handler event %s: %v", c.binding, msg.Type, err)
		}
		if err := reader.CommitMessages(ctx, record); err != nil && ctx.Err() == nil {
			log.Printf("kafka broadcast %s: commit %s: %v", c.binding, msg.ID, err)
		}
	}
}
