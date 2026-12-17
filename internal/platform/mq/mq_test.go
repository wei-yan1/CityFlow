package mq

import (
	"reflect"
	"testing"
)

// broker 选择是纯地址判断，一旦写错，服务会在启动时静默连错后端，
// 所以这里把三种地址形式都钉死。
func TestPublisherAndConsumerSelectBackendByAddress(t *testing.T) {
	cases := []struct {
		addr      string
		wantKafka bool
	}{
		{addr: "amqp://cityflow:pw@127.0.0.1:5673/cityflow", wantKafka: false},
		{addr: "amqps://broker.internal:5671/", wantKafka: false},
		{addr: "127.0.0.1:9093", wantKafka: true},
		{addr: "broker-a:9092,broker-b:9092", wantKafka: true},
	}
	for _, testCase := range cases {
		publisher := NewPublisher(testCase.addr)
		if _, isKafka := publisher.inner.(*kafkaPublisher); isKafka != testCase.wantKafka {
			t.Fatalf("publisher for %q: kafka=%v, want %v", testCase.addr, isKafka, testCase.wantKafka)
		}
		consumer := NewConsumer(testCase.addr, "payment.task-events", "task.completed.v1")
		if _, isKafka := consumer.inner.(*kafkaConsumer); isKafka != testCase.wantKafka {
			t.Fatalf("consumer for %q: kafka=%v, want %v", testCase.addr, isKafka, testCase.wantKafka)
		}
	}
}

// 队列名在 Kafka 下就是消费组名，绑定就是 topic 列表；两者错位会让不同
// 服务的消费组互相抢分区（同组负载均衡），表现为“部分事件永久不处理”。
func TestKafkaConsumerMapsQueueAndBindings(t *testing.T) {
	consumer := NewConsumer("127.0.0.1:9093", "payment.task-events", "task.completed.v1", "task.cancelled.v1")
	kafkaConsumer, ok := consumer.inner.(*kafkaConsumer)
	if !ok {
		t.Fatalf("expected a kafka consumer, got %T", consumer.inner)
	}
	if kafkaConsumer.group != "payment.task-events" {
		t.Fatalf("group=%q, want the queue name", kafkaConsumer.group)
	}
	want := []string{"task.completed.v1", "task.cancelled.v1"}
	if !reflect.DeepEqual(kafkaConsumer.topics, want) {
		t.Fatalf("topics=%v, want %v", kafkaConsumer.topics, want)
	}
}

func TestResolveAddrPrefersEnvironmentOverride(t *testing.T) {
	t.Setenv(mqURLEnv, " 127.0.0.1:9093 ")
	if got := resolveAddr("amqp://ignored"); got != "127.0.0.1:9093" {
		t.Fatalf("resolveAddr=%q, want the env override", got)
	}
	t.Setenv(mqURLEnv, "   ")
	if got := resolveAddr("amqp://kept"); got != "amqp://kept" {
		t.Fatalf("resolveAddr=%q, want the configured value", got)
	}
}

// 环境变量覆盖必须真的改变后端：只读配置项不改实现等于没生效。
func TestEnvironmentOverrideSwitchesBackend(t *testing.T) {
	t.Setenv(mqURLEnv, "127.0.0.1:9093")
	publisher := NewPublisher("amqp://cityflow:pw@127.0.0.1:5673/cityflow")
	if _, isKafka := publisher.inner.(*kafkaPublisher); !isKafka {
		t.Fatalf("expected the override to select kafka, got %T", publisher.inner)
	}
}

func TestSplitBrokersTrimsAndDropsEmpty(t *testing.T) {
	got := splitBrokers(" a:9092 , ,b:9092, ")
	want := []string{"a:9092", "b:9092"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("splitBrokers=%v, want %v", got, want)
	}
}
