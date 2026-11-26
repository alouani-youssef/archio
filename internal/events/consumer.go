package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

// ErrDeliveriesClosed is returned by Consumer.Run when the broker stops
// delivering (connection or channel lost) before the context is cancelled.
var ErrDeliveriesClosed = errors.New("events: delivery channel closed")

// Handler processes one object.version.created event.
type Handler interface {
	Handle(ctx context.Context, e ObjectVersionCreatedEvent) error
}

// HandlerFunc adapts a function to Handler.
type HandlerFunc func(ctx context.Context, e ObjectVersionCreatedEvent) error

// Handle implements Handler.
func (f HandlerFunc) Handle(ctx context.Context, e ObjectVersionCreatedEvent) error { return f(ctx, e) }

// ConsumerOptions tunes a Consumer.
type ConsumerOptions struct {
	// Concurrency is the prefetch count and the number of handler goroutines. Defaults to 1.
	Concurrency int
	// HandlerTimeout bounds each handler call. Zero means no timeout.
	HandlerTimeout time.Duration
	// Logger defaults to slog.Default().
	Logger *slog.Logger
	// Topology defaults to DefaultTopology; tests override it.
	Topology Topology
}

// Consumer reads the processing queue and dispatches each event to a Handler.
//
// Ack rules: success acks; a body that isn't a valid event is dead-lettered
// at once; a handler error (or panic) requeues on first delivery and
// dead-letters on redelivery, so a message is retried once before parking.
type Consumer struct {
	channel *amqp.Channel
	handler Handler
	opts    ConsumerOptions
	tag     string
}

// NewConsumer opens a dedicated channel, declares the topology and sets the prefetch count.
func NewConsumer(b *Broker, h Handler, opts ConsumerOptions) (*Consumer, error) {
	if b == nil || b.Connection() == nil {
		return nil, errors.New("broker is not open")
	}
	if h == nil {
		return nil, errors.New("handler is required")
	}
	opts = opts.withDefaults()
	channel, err := b.Connection().Channel()
	if err != nil {
		return nil, fmt.Errorf("open consumer channel: %w", err)
	}
	if err := opts.Topology.Declare(channel); err != nil {
		_ = channel.Close()
		return nil, err
	}
	if err := channel.Qos(opts.Concurrency, 0, false); err != nil {
		_ = channel.Close()
		return nil, fmt.Errorf("set prefetch: %w", err)
	}
	return &Consumer{channel: channel, handler: h, opts: opts, tag: "archio-worker"}, nil
}

func (o ConsumerOptions) withDefaults() ConsumerOptions {
	if o.Concurrency <= 0 {
		o.Concurrency = 1
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Topology == (Topology{}) {
		o.Topology = DefaultTopology
	}
	return o
}

// Run consumes until ctx is cancelled or the broker stops delivering. On
// cancellation it stops receiving, lets in-flight and already-prefetched
// handlers finish, and returns nil. If deliveries stop on their own it returns
// ErrDeliveriesClosed so the process can exit and be restarted.
func (c *Consumer) Run(ctx context.Context) error {
	queue := c.opts.Topology.Queue
	deliveries, err := c.channel.Consume(queue, c.tag, false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("consume %q: %w", queue, err)
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			// Cancelling the consumer closes deliveries once buffered ones drain.
			if err := c.channel.Cancel(c.tag, false); err != nil {
				c.opts.Logger.Warn("cancel consumer", "error", err)
			}
		case <-stop:
		}
	}()
	return c.serve(ctx, deliveries)
}

// serve runs Concurrency goroutines over deliveries until the channel closes.
func (c *Consumer) serve(ctx context.Context, deliveries <-chan amqp.Delivery) error {
	var wg sync.WaitGroup
	for i := 0; i < c.opts.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for d := range deliveries {
				c.process(ctx, d)
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return ErrDeliveriesClosed
}

// Close closes the consumer channel; unacked messages return to the queue.
func (c *Consumer) Close() error {
	if c == nil || c.channel == nil || c.channel.IsClosed() {
		return nil
	}
	return c.channel.Close()
}

// process decodes and handles one delivery, then acks or nacks it.
func (c *Consumer) process(ctx context.Context, d amqp.Delivery) {
	log := c.opts.Logger.With("deliveryTag", d.DeliveryTag, "redelivered", d.Redelivered)

	event, err := decodeEvent(d.Body)
	if err != nil {
		log.Error("invalid event body, dead-lettering", "error", err)
		c.settle(log, d.Nack(false, false))
		return
	}
	log = log.With("versionId", event.VersionID)

	// Handlers finish even when shutdown starts; only the timeout bounds them.
	handlerCtx := context.WithoutCancel(ctx)
	if c.opts.HandlerTimeout > 0 {
		var cancel context.CancelFunc
		handlerCtx, cancel = context.WithTimeout(handlerCtx, c.opts.HandlerTimeout)
		defer cancel()
	}

	if err := c.handle(handlerCtx, event); err != nil {
		if d.Redelivered {
			log.Error("handler failed on redelivery, dead-lettering", "error", err)
			c.settle(log, d.Nack(false, false))
			return
		}
		log.Warn("handler failed, requeueing", "error", err)
		c.settle(log, d.Nack(false, true))
		return
	}
	c.settle(log, d.Ack(false))
}

// decodeEvent parses body, rejecting JSON that doesn't identify a version.
func decodeEvent(body []byte) (ObjectVersionCreatedEvent, error) {
	var event ObjectVersionCreatedEvent
	if err := json.Unmarshal(body, &event); err != nil {
		return event, err
	}
	if event.VersionID == uuid.Nil {
		return event, errors.New("event has no versionId")
	}
	return event, nil
}

// handle calls the handler, turning a panic into an error.
func (c *Consumer) handle(ctx context.Context, event ObjectVersionCreatedEvent) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("handler panic: %v", r)
		}
	}()
	return c.handler.Handle(ctx, event)
}

func (c *Consumer) settle(log *slog.Logger, err error) {
	if err != nil {
		log.Error("acknowledge delivery", "error", err)
	}
}
