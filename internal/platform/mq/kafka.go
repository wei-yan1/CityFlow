package mq

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/segmentio/kafka-go"

	"cityflow/internal/platform/messaging"
)

// Kafka 与 RabbitMQ 的语义对齐点，逐条说明为什么这样映射：
//
//	路由键 → topic：本项目的每个事件类型本来就是一个独立的路由键，正好等于
//	  Kafka 的 topic；消费者之间没有通配绑定，所以不需要 topic 前缀推导。
//	队列名 → consumer group：每个队列在当前实现里就是一个独立消费者，
//	  group 名沿用队列名即可，多个服务订阅同一 topic 天然各读一份。
//	prefetch / unacked → FetchMessage + CommitMessages：手动提交 offset，
//	  处理成功才推进，等价于“ack 后才丢弃”。
//	重试 + 死信 → 原地重试后写入 <topic>.dlq：Kafka 没有死信交换器，
//	  死信必须由消费者自己搬到独立 topic。
const (
	kafkaWriteTimeout  = 10 * time.Second
	kafkaReadMaxWait   = time.Second
	kafkaRetryBackoff  = 200 * time.Millisecond
	kafkaMessageHeader = "x-cityflow-message-id"
	kafkaErrorHeader   = "x-cityflow-error"
)

// kafkaPublisher 是 kafka-go Writer 的薄封装。
type kafkaPublisher struct {
	brokers []string

	mu     sync.Mutex
	writer *kafka.Writer
}

func newKafkaPublisher(brokers []string) *kafkaPublisher {
	return &kafkaPublisher{brokers: brokers}
}

func (p *kafkaPublisher) writerLocked() *kafka.Writer {
	if p.writer != nil {
		return p.writer
	}
	p.writer = &kafka.Writer{
		Addr:     kafka.TCP(p.brokers...),
		Topic:    "", // 每条消息自带 Topic，Writer 不绑定单一主题。
		Balancer: &kafka.Hash{},
		// RequireAll 等价于 acks=all：leader 与 ISR 都写入才算成功，
		// 这是 outbox 能把行标记为 PUBLISHED 的前提。
		RequiredAcks: kafka.RequireAll,
		// 依赖 broker 的 auto.create.topics.enable；项目里每个事件类型都固定，
		// 由消费者先启动也能把 topic 建出来。
		AllowAutoTopicCreation: true,
		BatchTimeout:           10 * time.Millisecond,
		WriteTimeout:           kafkaWriteTimeout,
	}
	return p.writer
}

func (p *kafkaPublisher) Publish(ctx context.Context, msg messaging.Message) error {
	if len(p.brokers) == 0 {
		return ErrNoBroker
	}
	if strings.TrimSpace(msg.Type) == "" {
		return errors.New("message type is required")
	}
	body := msg.Payload
	if len(body) == 0 {
		body = []byte("{}")
	}
	occurredAt := msg.OccurredAt
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}
	p.mu.Lock()
	writer := p.writerLocked()
	p.mu.Unlock()

	writeCtx, cancel := context.WithTimeout(ctx, kafkaWriteTimeout)
	defer cancel()
	err := writer.WriteMessages(writeCtx, kafka.Message{
		Topic: msg.Type,
		// 用事件 ID 作分区键：同一聚合的事件仍可能分散，但重投时保持同一分区，
		// 消费端按 ID 去重（inbox）不会因为换分区而看到两个不同顺序的副本。
		Key:   []byte(msg.ID),
		Value: body,
		Time:  occurredAt,
		Headers: []kafka.Header{
			{Key: kafkaMessageHeader, Value: []byte(msg.ID)},
			{Key: headerAggregateID, Value: []byte(msg.AggregateID)},
		},
	})
	if err != nil {
		return fmt.Errorf("publish %s: %w", msg.Type, err)
	}
	return nil
}

func (p *kafkaPublisher) Probe(ctx context.Context) error {
	if len(p.brokers) == 0 {
		return ErrNoBroker
	}
	conn, err := kafka.DialContext(ctx, "tcp", p.brokers[0])
	if err != nil {
		return fmt.Errorf("connect kafka %s: %w", p.brokers[0], err)
	}
	defer conn.Close()
	// 能读到分区信息就说明 broker 已经可用，且不只是 TCP 端口开着。
	if _, err := conn.ReadPartitions(); err != nil {
		return fmt.Errorf("probe kafka %s: %w", p.brokers[0], err)
	}
	return nil
}

func (p *kafkaPublisher) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.writer == nil {
		return nil
	}
	err := p.writer.Close()
	p.writer = nil
	return err
}

// kafkaConsumer 用 consumer group 读多个 topic，处理成功才提交 offset。
type kafkaConsumer struct {
	brokers []string
	group   string
	topics  []string
	retries int

	ready     chan struct{}
	readyOnce sync.Once

	dlqMu sync.Mutex
	dlq   *kafka.Writer
}

func newKafkaConsumer(brokers []string, group string, topics []string) *kafkaConsumer {
	return &kafkaConsumer{
		brokers: brokers, group: strings.TrimSpace(group), topics: append([]string(nil), topics...),
		retries: defaultRetryLimit, ready: make(chan struct{}),
	}
}

func (c *kafkaConsumer) Ready() <-chan struct{} { return c.ready }

func (c *kafkaConsumer) WithRetryLimit(limit int) consumer {
	if limit > 0 {
		c.retries = limit
	}
	return c
}

func (c *kafkaConsumer) Consume(ctx context.Context, _ string, _ []string, handler messaging.Handler) error {
	if len(c.brokers) == 0 {
		return ErrNoBroker
	}
	if len(c.topics) == 0 {
		return errors.New("kafka topics are empty")
	}
	if handler == nil {
		return errors.New("message handler is required")
	}

	reader := kafka.NewReader(kafka.ReaderConfig{
		Brokers:     c.brokers,
		GroupID:     c.group,
		GroupTopics: c.topics,
		MinBytes:    1,
		MaxBytes:    10 << 20,
		MaxWait:     kafkaReadMaxWait,
		// 新消费组从头读：等价于 RabbitMQ 里已积压的消息不会因为“从最新开始”而丢。
		StartOffset: kafka.FirstOffset,
	})
	defer reader.Close()
	c.readyOnce.Do(func() { close(c.ready) })
	log.Printf("kafka consumer %s started topics=%s", c.group, strings.Join(c.topics, ","))

	for {
		record, err := reader.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			log.Printf("kafka consumer %s: fetch: %v", c.group, err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(reconnectDelay):
			}
			continue
		}
		c.handle(ctx, reader, record, handler)
	}
}

func (c *kafkaConsumer) handle(ctx context.Context, reader *kafka.Reader, record kafka.Message, handler messaging.Handler) {
	msg := decodeKafka(record)
	var handleErr error
	for attempt := 0; attempt <= c.retries; attempt++ {
		handleCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		handleErr = handler(handleCtx, msg)
		cancel()
		if handleErr == nil {
			break
		}
		if attempt < c.retries {
			log.Printf("kafka consumer %s: retry %d/%d %s (%s): %v",
				c.group, attempt+1, c.retries, msg.Type, msg.ID, handleErr)
			select {
			case <-ctx.Done():
			case <-time.After(kafkaRetryBackoff * time.Duration(attempt+1)):
			}
		}
	}
	if handleErr != nil {
		log.Printf("kafka consumer %s: handle %s (%s): %v", c.group, msg.Type, msg.ID, handleErr)
		if dlqErr := c.toDeadLetter(ctx, record, handleErr); dlqErr != nil {
			// 连死信都写不进去：不提交 offset，下一轮会重新读到这一条。
			log.Printf("kafka consumer %s: dead-letter %s: %v", c.group, msg.ID, dlqErr)
			return
		}
	}
	if err := reader.CommitMessages(ctx, record); err != nil && ctx.Err() == nil {
		// 提交失败只会导致重复消费，inbox 的唯一键能兜住。
		log.Printf("kafka consumer %s: commit %s: %v", c.group, msg.ID, err)
	}
}

func (c *kafkaConsumer) toDeadLetter(ctx context.Context, record kafka.Message, cause error) error {
	headers := make([]kafka.Header, 0, len(record.Headers)+2)
	headers = append(headers, record.Headers...)
	headers = append(headers,
		kafka.Header{Key: headerRetryCount, Value: []byte(fmt.Sprint(c.retries))},
		kafka.Header{Key: kafkaErrorHeader, Value: []byte(truncateRunes(cause.Error(), 200))},
	)
	writeCtx, cancel := context.WithTimeout(ctx, kafkaWriteTimeout)
	defer cancel()
	return c.dlqWriter().WriteMessages(writeCtx, kafka.Message{
		Topic:   record.Topic + ".dlq",
		Key:     record.Key,
		Value:   record.Value,
		Headers: headers,
		Time:    time.Now().UTC(),
	})
}

func (c *kafkaConsumer) dlqWriter() *kafka.Writer {
	c.dlqMu.Lock()
	defer c.dlqMu.Unlock()
	if c.dlq != nil {
		return c.dlq
	}
	c.dlq = &kafka.Writer{
		Addr:                   kafka.TCP(c.brokers...),
		Balancer:               &kafka.Hash{},
		RequiredAcks:           kafka.RequireAll,
		AllowAutoTopicCreation: true,
		BatchTimeout:           10 * time.Millisecond,
		WriteTimeout:           kafkaWriteTimeout,
	}
	return c.dlq
}

func (c *kafkaConsumer) Close() error {
	c.dlqMu.Lock()
	defer c.dlqMu.Unlock()
	if c.dlq == nil {
		return nil
	}
	err := c.dlq.Close()
	c.dlq = nil
	return err
}

func decodeKafka(record kafka.Message) messaging.Message {
	msg := messaging.Message{
		ID:         string(record.Key),
		Type:       record.Topic,
		Payload:    append([]byte(nil), record.Value...),
		OccurredAt: record.Time,
	}
	for _, header := range record.Headers {
		switch header.Key {
		case kafkaMessageHeader:
			if len(header.Value) > 0 {
				msg.ID = string(header.Value)
			}
		case headerAggregateID:
			msg.AggregateID = string(header.Value)
		}
	}
	return msg
}

func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}
