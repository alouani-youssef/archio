package events

import (
	"fmt"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	// DeadLetterExchange receives messages rejected by consumers.
	DeadLetterExchange = "archio.events.dlx"
	// ProcessingQueue holds object.version.created events awaiting processing.
	ProcessingQueue = "objects.processing"
	// ProcessingDeadLetterQueue parks processing messages that kept failing.
	ProcessingDeadLetterQueue = "objects.processing.dlq"
)

// topologyChannel is the subset of *amqp.Channel used to declare the topology.
type topologyChannel interface {
	ExchangeDeclare(name, kind string, durable, autoDelete, internal, noWait bool, args amqp.Table) error
	QueueDeclare(name string, durable, autoDelete, exclusive, noWait bool, args amqp.Table) (amqp.Queue, error)
	QueueBind(name, key, exchange string, noWait bool, args amqp.Table) error
}

// Topology names the processing queue and its dead-letter exchange and queue.
type Topology struct {
	Queue              string
	DeadLetterExchange string
	DeadLetterQueue    string
}

// DefaultTopology is the topology the API and worker use.
var DefaultTopology = Topology{
	Queue:              ProcessingQueue,
	DeadLetterExchange: DeadLetterExchange,
	DeadLetterQueue:    ProcessingDeadLetterQueue,
}

// DeclareTopology idempotently declares the event exchange, the processing
// queue and its dead-letter exchange and queue. Both the API and the worker
// call it, so events published while the worker is down are kept.
func DeclareTopology(ch topologyChannel) error {
	return DefaultTopology.Declare(ch)
}

// Declare idempotently declares t, binding its queue to Exchange on ObjectVersionCreated.
func (t Topology) Declare(ch topologyChannel) error {
	if err := ch.ExchangeDeclare(Exchange, amqp.ExchangeTopic, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare exchange %q: %w", Exchange, err)
	}
	if err := ch.ExchangeDeclare(t.DeadLetterExchange, amqp.ExchangeFanout, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare exchange %q: %w", t.DeadLetterExchange, err)
	}
	if _, err := ch.QueueDeclare(t.DeadLetterQueue, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare queue %q: %w", t.DeadLetterQueue, err)
	}
	if err := ch.QueueBind(t.DeadLetterQueue, "", t.DeadLetterExchange, false, nil); err != nil {
		return fmt.Errorf("bind queue %q: %w", t.DeadLetterQueue, err)
	}
	if _, err := ch.QueueDeclare(t.Queue, true, false, false, false, amqp.Table{
		"x-dead-letter-exchange": t.DeadLetterExchange,
	}); err != nil {
		return fmt.Errorf("declare queue %q: %w", t.Queue, err)
	}
	if err := ch.QueueBind(t.Queue, ObjectVersionCreated, Exchange, false, nil); err != nil {
		return fmt.Errorf("bind queue %q: %w", t.Queue, err)
	}
	return nil
}
