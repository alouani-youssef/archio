package events

import (
	"fmt"
	"strconv"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// topologyChannel is the subset of *amqp.Channel used to declare the topology.
type topologyChannel interface {
	ExchangeDeclare(name, kind string, durable, autoDelete, internal, noWait bool, args amqp.Table) error
	QueueDeclare(name string, durable, autoDelete, exclusive, noWait bool, args amqp.Table) (amqp.Queue, error)
	QueueBind(name, key, exchange string, noWait bool, args amqp.Table) error
}

// Topology describes the per-phase processing queues. For each phase p it
// declares a work queue, one delayed-retry queue per retry delay (expiring
// back into the work queue) and a dead-letter queue.
type Topology struct {
	// Prefix is prepended to every queue, processing exchange and routing
	// key; empty in production, unique per test to isolate integration tests.
	Prefix      string
	Phases      []Phase
	RetryDelays []time.Duration
	// EntryKey is the archio.events routing key that feeds the first phase.
	EntryKey string
}

// NewTopology returns the production topology for retryDelays.
func NewTopology(retryDelays []time.Duration) Topology {
	return Topology{
		Phases:      append([]Phase(nil), Phases...),
		RetryDelays: append([]time.Duration(nil), retryDelays...),
		EntryKey:    ObjectVersionCreated,
	}
}

// Queue is the work queue of p.
func (t Topology) Queue(p Phase) string { return t.Prefix + "objects.processing." + string(p) }

// RoutingKey routes a message on archio.events to the work queue of p.
func (t Topology) RoutingKey(p Phase) string { return t.Prefix + "object.processing." + string(p) }

// RetryExchange receives messages waiting for a retry.
func (t Topology) RetryExchange() string { return t.Prefix + "archio.processing.retry" }

// RetryKey routes to the retry queue of p for delay level (1-based).
func (t Topology) RetryKey(p Phase, level int) string {
	return t.Prefix + string(p) + "." + strconv.Itoa(level)
}

// RetryQueue holds messages of p waiting RetryDelays[level-1].
func (t Topology) RetryQueue(p Phase, level int) string {
	return t.Queue(p) + ".retry." + strconv.Itoa(level)
}

// DeadLetterExchange receives messages rejected by the phase queues.
func (t Topology) DeadLetterExchange() string { return t.Prefix + "archio.processing.dlx" }

// DeadLetterQueue parks messages of p that exhausted their attempts.
func (t Topology) DeadLetterQueue(p Phase) string { return t.Queue(p) + ".dlq" }

func (t Topology) deadLetterKey(p Phase) string { return t.Prefix + string(p) }

// MaxAttempts is the number of times a phase runs before dead-lettering.
func (t Topology) MaxAttempts() int { return len(t.RetryDelays) + 1 }

// Declare idempotently declares the whole topology. Both the API and the
// worker call it, so events published while the worker is down are kept.
func (t Topology) Declare(ch topologyChannel) error {
	exchanges := []struct{ name, kind string }{
		{Exchange, amqp.ExchangeTopic},
		{t.RetryExchange(), amqp.ExchangeDirect},
		{t.DeadLetterExchange(), amqp.ExchangeDirect},
	}
	for _, e := range exchanges {
		if err := ch.ExchangeDeclare(e.name, e.kind, true, false, false, false, nil); err != nil {
			return fmt.Errorf("declare exchange %q: %w", e.name, err)
		}
	}
	for i, p := range t.Phases {
		if err := declareBound(ch, t.Queue(p), amqp.Table{
			"x-dead-letter-exchange":    t.DeadLetterExchange(),
			"x-dead-letter-routing-key": t.deadLetterKey(p),
		}, Exchange, t.RoutingKey(p)); err != nil {
			return err
		}
		if i == 0 && t.EntryKey != "" {
			if err := ch.QueueBind(t.Queue(p), t.EntryKey, Exchange, false, nil); err != nil {
				return fmt.Errorf("bind queue %q: %w", t.Queue(p), err)
			}
		}
		for n, delay := range t.RetryDelays {
			level := n + 1
			if err := declareBound(ch, t.RetryQueue(p, level), amqp.Table{
				"x-message-ttl":             delay.Milliseconds(),
				"x-dead-letter-exchange":    Exchange,
				"x-dead-letter-routing-key": t.RoutingKey(p),
			}, t.RetryExchange(), t.RetryKey(p, level)); err != nil {
				return err
			}
		}
		if err := declareBound(ch, t.DeadLetterQueue(p), nil, t.DeadLetterExchange(), t.deadLetterKey(p)); err != nil {
			return err
		}
	}
	return nil
}

func declareBound(ch topologyChannel, queue string, args amqp.Table, exchange, key string) error {
	if _, err := ch.QueueDeclare(queue, true, false, false, false, args); err != nil {
		return fmt.Errorf("declare queue %q: %w", queue, err)
	}
	if err := ch.QueueBind(queue, key, exchange, false, nil); err != nil {
		return fmt.Errorf("bind queue %q: %w", queue, err)
	}
	return nil
}
