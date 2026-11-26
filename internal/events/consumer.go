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

// Message is one delivery of a processing message for a phase.
type Message struct {
	Phase Phase
	// Attempt is the 1-based attempt from HeaderAttempt; 1 when missing or invalid.
	Attempt     int
	Redelivered bool
	// Replayed is true when the message was dead-lettered from this phase's
	// queue and moved back by an operator (x-death reason "rejected").
	Replayed bool
	Event    ObjectVersionCreatedEvent
}

// Result tells the consumer how to settle a handled message.
type Result struct {
	// Next, when set, publishes the event to that phase before acking.
	Next Phase
	// Delay sends the message to the first retry level with the same attempt
	// before acking, so it comes back later without counting an attempt.
	Delay bool
	// Attempt, on error, is the attempt the handler recorded; 0 means
	// Message.Attempt. It decides the retry level and dead-lettering.
	Attempt int
}

// Handler processes one phase message.
type Handler interface {
	Handle(ctx context.Context, m Message) (Result, error)
}

// HandlerFunc adapts a function to Handler.
type HandlerFunc func(ctx context.Context, m Message) (Result, error)

// Handle implements Handler.
func (f HandlerFunc) Handle(ctx context.Context, m Message) (Result, error) { return f(ctx, m) }

// ConsumerOptions tunes a Consumer.
type ConsumerOptions struct {
	// Concurrency is the prefetch count and number of handler goroutines per phase. Defaults to 1.
	Concurrency int
	// HandlerTimeout bounds each handler call. Zero means no timeout.
	HandlerTimeout time.Duration
	// Logger defaults to slog.Default().
	Logger *slog.Logger
	// Topology is required; it names the phase queues and retry routing.
	Topology Topology
}

// publisher publishes a raw message and returns once the broker has it.
type publisher interface {
	Publish(ctx context.Context, exchange, key string, headers amqp.Table, body []byte) error
}

// Consumer reads every phase queue of a Topology and settles each delivery
// from the handler's Result:
//
//   - a body that isn't a valid event is dead-lettered at once;
//   - success publishes to Result.Next (or the first retry level when
//     Result.Delay) with confirms, then acks;
//   - an error before the last attempt republishes to the retry level for
//     that attempt with the attempt incremented, then acks;
//   - an error on the last attempt dead-letters;
//   - if any publish fails the delivery is requeued, so nothing is lost.
type Consumer struct {
	channels  map[Phase]*amqp.Channel
	confirm   *confirmPublisher
	publisher publisher
	handler   Handler
	opts      ConsumerOptions
}

// NewConsumer opens one channel per phase plus a confirm channel, declares
// the topology and sets the prefetch count.
func NewConsumer(b *Broker, h Handler, opts ConsumerOptions) (*Consumer, error) {
	if b == nil || b.Connection() == nil {
		return nil, errors.New("broker is not open")
	}
	if h == nil {
		return nil, errors.New("handler is required")
	}
	if len(opts.Topology.Phases) == 0 {
		return nil, errors.New("topology has no phases")
	}
	opts = opts.withDefaults()
	c := &Consumer{channels: map[Phase]*amqp.Channel{}, handler: h, opts: opts}
	confirm, err := newConfirmPublisher(b.Connection())
	if err != nil {
		return nil, err
	}
	c.confirm, c.publisher = confirm, confirm
	if err := opts.Topology.Declare(confirm.channel); err != nil {
		_ = c.Close()
		return nil, err
	}
	for _, p := range opts.Topology.Phases {
		ch, err := b.Connection().Channel()
		if err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("open consumer channel for %s: %w", p, err)
		}
		c.channels[p] = ch
		if err := ch.Qos(opts.Concurrency, 0, false); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("set prefetch for %s: %w", p, err)
		}
	}
	return c, nil
}

func (o ConsumerOptions) withDefaults() ConsumerOptions {
	if o.Concurrency <= 0 {
		o.Concurrency = 1
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o
}

func consumerTag(p Phase) string { return "archio-worker." + string(p) }

// Run consumes every phase queue until ctx is cancelled or the broker stops
// delivering. On cancellation it stops receiving, lets in-flight and
// prefetched handlers finish, and returns nil. If any phase's deliveries stop
// on their own, or the confirm channel closes, it stops the other phases and
// returns ErrDeliveriesClosed so the process can exit and be restarted.
func (c *Consumer) Run(ctx context.Context) error {
	deliveries := map[Phase]<-chan amqp.Delivery{}
	for p, ch := range c.channels {
		d, err := ch.Consume(c.opts.Topology.Queue(p), consumerTag(p), false, false, false, false, nil)
		if err != nil {
			c.cancelAll()
			return fmt.Errorf("consume %q: %w", c.opts.Topology.Queue(p), err)
		}
		deliveries[p] = d
	}

	var once sync.Once
	stopAll := func() { once.Do(c.cancelAll) }
	confirmClosed := c.confirm.channel.NotifyClose(make(chan *amqp.Error, 1))
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
		case <-confirmClosed:
			c.opts.Logger.Error("confirm channel closed, stopping consumers")
		case <-stop:
			return
		}
		stopAll()
	}()

	var wg sync.WaitGroup
	errs := make(chan error, len(deliveries))
	for p, d := range deliveries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.serve(ctx, p, d); err != nil {
				errs <- err
				stopAll()
			}
		}()
	}
	wg.Wait()
	close(errs)
	if err, ok := <-errs; ok {
		return err
	}
	if ctx.Err() == nil {
		// Stopped because the confirm channel closed.
		return ErrDeliveriesClosed
	}
	return nil
}

// cancelAll cancels every phase consumer; deliveries close once buffered ones drain.
func (c *Consumer) cancelAll() {
	for p, ch := range c.channels {
		if ch.IsClosed() {
			continue
		}
		if err := ch.Cancel(consumerTag(p), false); err != nil {
			c.opts.Logger.Warn("cancel consumer", "phase", p, "error", err)
		}
	}
}

// serve runs Concurrency goroutines over deliveries until the channel closes.
func (c *Consumer) serve(ctx context.Context, p Phase, deliveries <-chan amqp.Delivery) error {
	var wg sync.WaitGroup
	for i := 0; i < c.opts.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for d := range deliveries {
				c.process(ctx, p, d)
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return ErrDeliveriesClosed
}

// Close closes the consumer and confirm channels; unacked messages return to their queues.
func (c *Consumer) Close() error {
	if c == nil {
		return nil
	}
	var errs []error
	for _, ch := range c.channels {
		if !ch.IsClosed() {
			errs = append(errs, ch.Close())
		}
	}
	errs = append(errs, c.confirm.Close())
	return errors.Join(errs...)
}

// process decodes and handles one delivery, then settles it.
func (c *Consumer) process(ctx context.Context, p Phase, d amqp.Delivery) {
	log := c.opts.Logger.With("phase", p, "deliveryTag", d.DeliveryTag, "redelivered", d.Redelivered)

	event, err := decodeEvent(d.Body)
	if err != nil {
		log.Error("invalid event body, dead-lettering", "error", err)
		c.settle(log, d.Nack(false, false))
		return
	}
	m := Message{
		Phase:       p,
		Attempt:     attemptOf(d.Headers),
		Redelivered: d.Redelivered,
		Replayed:    replayed(d.Headers, c.opts.Topology.Queue(p)),
		Event:       event,
	}
	log = log.With("versionId", event.VersionID, "attempt", m.Attempt)

	// Handlers finish even when shutdown starts; only the timeout bounds them.
	handlerCtx := context.WithoutCancel(ctx)
	if c.opts.HandlerTimeout > 0 {
		var cancel context.CancelFunc
		handlerCtx, cancel = context.WithTimeout(handlerCtx, c.opts.HandlerTimeout)
		defer cancel()
	}
	res, herr := c.handle(handlerCtx, m)

	// Publishing gets its own bounded context so a timed-out handler can still be settled.
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	topo := c.opts.Topology

	if herr != nil {
		attempt := m.Attempt
		if res.Attempt > 0 {
			attempt = res.Attempt
		}
		if attempt >= topo.MaxAttempts() {
			log.Error("phase failed on last attempt, dead-lettering", "error", herr)
			c.settle(log, d.Nack(false, false))
			return
		}
		headers := amqp.Table{HeaderPhase: string(p), HeaderAttempt: int32(attempt + 1)}
		if err := c.publisher.Publish(pubCtx, topo.RetryExchange(), topo.RetryKey(p, attempt), headers, d.Body); err != nil {
			log.Error("schedule retry failed, requeueing", "error", err, "handlerError", herr)
			c.settle(log, d.Nack(false, true))
			return
		}
		log.Warn("phase failed, retry scheduled", "error", herr, "nextAttempt", attempt+1)
		c.settle(log, d.Ack(false))
		return
	}

	switch {
	case res.Delay:
		headers := amqp.Table{HeaderPhase: string(p), HeaderAttempt: int32(m.Attempt)}
		if err := c.publisher.Publish(pubCtx, topo.RetryExchange(), topo.RetryKey(p, 1), headers, d.Body); err != nil {
			log.Error("delay failed, requeueing", "error", err)
			c.settle(log, d.Nack(false, true))
			return
		}
	case res.Next != "":
		if err := c.publisher.Publish(pubCtx, Exchange, topo.RoutingKey(res.Next), amqp.Table{HeaderPhase: string(res.Next)}, d.Body); err != nil {
			log.Error("hand-off to next phase failed, requeueing", "next", res.Next, "error", err)
			c.settle(log, d.Nack(false, true))
			return
		}
	}
	c.settle(log, d.Ack(false))
}

// attemptOf reads HeaderAttempt, defaulting to 1 for missing or invalid values.
func attemptOf(headers amqp.Table) int {
	var n int64
	switch v := headers[HeaderAttempt].(type) {
	case int:
		n = int64(v)
	case int8:
		n = int64(v)
	case int16:
		n = int64(v)
	case int32:
		n = int64(v)
	case int64:
		n = v
	case uint8:
		n = int64(v)
	case uint16:
		n = int64(v)
	case uint32:
		n = int64(v)
	}
	if n < 1 {
		return 1
	}
	return int(n)
}

// replayed reports whether headers carry an x-death entry for a rejection
// from queue: the message went to the DLQ from that work queue and was moved
// back. Retry copies never carry it, because the consumer republishes them
// with fresh headers.
func replayed(headers amqp.Table, queue string) bool {
	deaths, _ := headers["x-death"].([]interface{})
	for _, d := range deaths {
		t, ok := d.(amqp.Table)
		if ok && t["reason"] == "rejected" && t["queue"] == queue {
			return true
		}
	}
	return false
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
func (c *Consumer) handle(ctx context.Context, m Message) (res Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			res, err = Result{}, fmt.Errorf("handler panic: %v", r)
		}
	}()
	return c.handler.Handle(ctx, m)
}

func (c *Consumer) settle(log *slog.Logger, err error) {
	if err != nil {
		log.Error("acknowledge delivery", "error", err)
	}
}
