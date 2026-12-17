// Package mq 是一个 broker 无关的门面：调用方只看到“发一条消息 / 消费一个队列”，
// 具体用 RabbitMQ 还是 Kafka 由地址形式决定。
//
//	amqp://... 或 amqps://...   → RabbitMQ（topic exchange + 路由键）
//	其余按逗号分隔的 broker 列表 → Kafka（事件类型就是 topic 名）
//
// 这样换 broker 不需要改任何 serviceContext：它们本来就把「队列名当消费组名、
// 路由键当主题」用，两套模型在这里正好对齐。
package mq

import (
	"context"
	"errors"
	"os"
	"strings"

	"cityflow/internal/platform/messaging"
)

// mqURLEnv 是运行时覆盖 broker 地址的环境变量。
//
// 为什么需要这一层：服务配置里读的是历史的 RABBITMQ_URL，值一旦写死成
// amqp:// 就锁死了 broker 类型。把它改成 127.0.0.1:9093 又会让变量名撒谎。
// 用一个语义中立的变量覆盖，切 broker 只改一行，配置文件名不用动。
const mqURLEnv = "CITYFLOW_MQ_URL"

// resolveAddr 让 CITYFLOW_MQ_URL 优先于配置文件里的地址。
func resolveAddr(configured string) string {
	if override := strings.TrimSpace(os.Getenv(mqURLEnv)); override != "" {
		return override
	}
	return strings.TrimSpace(configured)
}

// ErrNoBroker 表示没有配置任何 broker，调用方应退回本地同步实现。
var ErrNoBroker = errors.New("mq: no broker configured")

// publisher / consumer 是内部实现契约，不对外暴露。
type publisher interface {
	Publish(context.Context, messaging.Message) error
	Probe(context.Context) error
	Close() error
}

type consumer interface {
	Consume(context.Context, string, []string, messaging.Handler) error
	Ready() <-chan struct{}
	WithRetryLimit(int) consumer
	Close() error
}

// IsKafka 让调用方在启动日志里说清楚当前用的是哪个 broker。
func IsKafka(addr string) bool { return !isAMQP(addr) }

func isAMQP(addr string) bool {
	lower := strings.ToLower(strings.TrimSpace(addr))
	return strings.HasPrefix(lower, "amqp://") || strings.HasPrefix(lower, "amqps://")
}

func splitBrokers(addr string) []string {
	parts := strings.Split(addr, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// Publisher 发布一条集成事件。返回 nil 表示 broker 已确认接收。
type Publisher struct{ inner publisher }

func NewPublisher(addr string) *Publisher {
	return NewPublisherWithExchange(addr, defaultExchange)
}

// NewPublisherWithExchange 的 exchange 参数只在 RabbitMQ 下有意义；Kafka 没有
// exchange，事件类型直接就是 topic，因此这里忽略它而不是编造一个前缀。
func NewPublisherWithExchange(addr, exchange string) *Publisher {
	addr = resolveAddr(addr)
	if isAMQP(addr) {
		return &Publisher{inner: newAMQPPublisherWithExchange(addr, exchange)}
	}
	return &Publisher{inner: newKafkaPublisher(splitBrokers(addr))}
}

func (p *Publisher) Publish(ctx context.Context, msg messaging.Message) error {
	if p == nil || p.inner == nil {
		return ErrNoBroker
	}
	return p.inner.Publish(ctx, msg)
}

func (p *Publisher) Probe(ctx context.Context) error {
	if p == nil || p.inner == nil {
		return ErrNoBroker
	}
	return p.inner.Probe(ctx)
}

func (p *Publisher) Close() error {
	if p == nil || p.inner == nil {
		return nil
	}
	return p.inner.Close()
}

// Consumer 消费一个逻辑队列。在 Kafka 语义下，队列名就是 consumer group。
type Consumer struct{ inner consumer }

func NewConsumer(addr, queue string, bindings ...string) *Consumer {
	return NewConsumerWithExchange(addr, defaultExchange, queue, bindings...)
}

func NewConsumerWithExchange(addr, exchange, queue string, bindings ...string) *Consumer {
	addr = resolveAddr(addr)
	if isAMQP(addr) {
		return &Consumer{inner: newAMQPConsumerWithExchange(addr, exchange, queue, bindings...)}
	}
	return &Consumer{inner: newKafkaConsumer(splitBrokers(addr), queue, bindings)}
}

func (c *Consumer) Ready() <-chan struct{} {
	if c == nil || c.inner == nil {
		return nil
	}
	return c.inner.Ready()
}

// WithRetryLimit 设置处理失败后的原地重试次数，超过后进入死信。
func (c *Consumer) WithRetryLimit(limit int) *Consumer {
	if c != nil && c.inner != nil {
		c.inner = c.inner.WithRetryLimit(limit)
	}
	return c
}

func (c *Consumer) Consume(ctx context.Context, queue string, bindings []string, handler messaging.Handler) error {
	if c == nil || c.inner == nil {
		return ErrNoBroker
	}
	return c.inner.Consume(ctx, queue, bindings, handler)
}

func (c *Consumer) Close() error {
	if c == nil || c.inner == nil {
		return nil
	}
	return c.inner.Close()
}
