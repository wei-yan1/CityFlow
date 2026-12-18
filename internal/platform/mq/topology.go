// Topology pre-declaration for RabbitMQ.
//
// Why this exists: a topic exchange silently drops a message when no queue is
// bound to its routing key (the publisher uses mandatory=false). A service that
// starts its outbox relay before its consumers' queues exist can therefore lose
// events without any error. The deployment declares the whole topology before
// any service starts, and the relay waits for it before publishing.
//
// Kafka is not covered: topics there are broker-managed and a consumer group
// creates its own offsets, so there is nothing to pre-declare.
package mq

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// Topology is the set of exchanges, queues and bindings the deployment owns.
type Topology struct {
	Exchanges []TopologyExchange
}

type TopologyExchange struct {
	Name   string
	Queues []TopologyQueue
}

type TopologyQueue struct {
	Name     string
	Bindings []string
}

// CityFlowTopology is the single source of truth for the broker objects that
// must exist before producers publish.
func CityFlowTopology() Topology {
	return Topology{Exchanges: []TopologyExchange{
		{
			Name: defaultExchange,
			Queues: []TopologyQueue{
				// Payment settles completed and cancelled tasks.
				{Name: "payment.task-events", Bindings: []string{"task.completed.v1", "task.cancelled.v1"}},
				// Task projects rider approvals.
				{Name: "task.rider-events", Bindings: []string{"rider.approved.v1"}},
				// Task's in-app inbox.
				{Name: "task.inbox", Bindings: []string{"task.created.v1", "task.completed.v1", "task.cancelled.v1"}},
				// Tracking archives rider location batches.
				{Name: "tracking.track-archive", Bindings: []string{"rider.track.batch.v1"}},
				// Discovery projects merchant profiles into MongoDB's merchant_geo.
				{Name: "discovery.merchant-geo", Bindings: []string{"merchant.changed.v1"}},
			},
		},
		{
			Name: "like.record.topic",
			Queues: []TopologyQueue{
				{Name: "discovery.like-count", Bindings: []string{"PLACE_REVIEW.times.changed", "PLACE_COMMENT.times.changed"}},
				{Name: "task.like-count", Bindings: []string{"RIDER_REVIEW.times.changed", "RIDER_COMMENT.times.changed"}},
			},
		},
	}}
}

// DeclareTopology creates the exchanges, queues (with their dead-letter
// partners) and bindings. It is idempotent, so it is safe to run on every start.
func DeclareTopology(ctx context.Context, addr string, topology Topology) error {
	addr = resolveAddr(addr)
	if addr == "" {
		return ErrNoBroker
	}
	if !isAMQP(addr) {
		log.Printf("mq topology: %s is not RabbitMQ; nothing to declare", addr)
		return nil
	}
	conn, err := dialAMQP(addr)
	if err != nil {
		return fmt.Errorf("connect rabbitmq: %w", err)
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("open rabbitmq channel: %w", err)
	}
	defer ch.Close()
	for _, exchange := range topology.Exchanges {
		if err := declareExchange(ch, exchange); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

// WaitTopology blocks until every declared queue exists. It is the barrier the
// outbox relay waits on before publishing its first event.
func WaitTopology(ctx context.Context, addr string, topology Topology, retry time.Duration) error {
	addr = resolveAddr(addr)
	if addr == "" {
		return ErrNoBroker
	}
	if !isAMQP(addr) {
		return nil
	}
	if retry <= 0 {
		retry = 2 * time.Second
	}
	logged := false
	for {
		err := checkTopology(addr, topology)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !logged {
			log.Printf("mq topology is not ready (%v); waiting for the deployment to declare it", err)
			logged = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retry):
		}
	}
}

func declareExchange(ch *amqp.Channel, exchange TopologyExchange) error {
	if err := ch.ExchangeDeclare(exchange.Name, "topic", true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare exchange %s: %w", exchange.Name, err)
	}
	for _, queue := range exchange.Queues {
		if err := declareTopologyQueue(ch, exchange.Name, queue); err != nil {
			return err
		}
	}
	return nil
}

// declareTopologyQueue mirrors the consumer's own declaration, including the
// dead-letter arguments. A mismatch here would make the consumer's later
// QueueDeclare fail with PRECONDITION_FAILED.
func declareTopologyQueue(ch *amqp.Channel, exchange string, queue TopologyQueue) error {
	dlx := exchange + ".dlx"
	dlq := queue.Name + ".dlq"
	if err := ch.ExchangeDeclare(dlx, "direct", true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare dead-letter exchange %s: %w", dlx, err)
	}
	if _, err := ch.QueueDeclare(dlq, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare dead-letter queue %s: %w", dlq, err)
	}
	if err := ch.QueueBind(dlq, queue.Name+".dead", dlx, false, nil); err != nil {
		return fmt.Errorf("bind dead-letter queue %s: %w", dlq, err)
	}
	args := amqp.Table{
		"x-dead-letter-exchange":    dlx,
		"x-dead-letter-routing-key": queue.Name + ".dead",
	}
	if _, err := ch.QueueDeclare(queue.Name, true, false, false, false, args); err != nil {
		return fmt.Errorf("declare queue %s: %w", queue.Name, err)
	}
	for _, binding := range queue.Bindings {
		if strings.TrimSpace(binding) == "" {
			continue
		}
		if err := ch.QueueBind(queue.Name, binding, exchange, false, nil); err != nil {
			return fmt.Errorf("bind %s to %s: %w", queue.Name, binding, err)
		}
	}
	return nil
}

func checkTopology(addr string, topology Topology) error {
	conn, err := dialAMQP(addr)
	if err != nil {
		return fmt.Errorf("connect rabbitmq: %w", err)
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("open rabbitmq channel: %w", err)
	}
	defer ch.Close()
	for _, exchange := range topology.Exchanges {
		if err := ch.ExchangeDeclarePassive(exchange.Name, "topic", true, false, false, false, nil); err != nil {
			return fmt.Errorf("exchange %s is missing: %w", exchange.Name, err)
		}
		for _, queue := range exchange.Queues {
			if _, err := ch.QueueDeclarePassive(queue.Name, true, false, false, false, nil); err != nil {
				return fmt.Errorf("queue %s is missing: %w", queue.Name, err)
			}
		}
	}
	return nil
}

func dialAMQP(addr string) (*amqp.Connection, error) {
	if strings.TrimSpace(addr) == "" {
		return nil, errors.New("rabbitmq url is empty")
	}
	return amqp.DialConfig(addr, amqp.Config{
		Heartbeat: 30 * time.Second,
		Locale:    "en_US",
		Dial: func(network, target string) (net.Conn, error) {
			return net.DialTimeout(network, target, 5*time.Second)
		},
	})
}
