package events

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

type ackCall struct {
	kind    string // "ack", "nack" or "reject"
	requeue bool
}

type fakeAcknowledger struct {
	mu    sync.Mutex
	calls []ackCall
}

func (f *fakeAcknowledger) Ack(uint64, bool) error {
	f.record(ackCall{kind: "ack"})
	return nil
}

func (f *fakeAcknowledger) Nack(_ uint64, _ bool, requeue bool) error {
	f.record(ackCall{kind: "nack", requeue: requeue})
	return nil
}

func (f *fakeAcknowledger) Reject(_ uint64, requeue bool) error {
	f.record(ackCall{kind: "reject", requeue: requeue})
	return nil
}

func (f *fakeAcknowledger) record(c ackCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c)
}

func (f *fakeAcknowledger) only(t *testing.T) ackCall {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 1 {
		t.Fatalf("got %d ack calls %v, want exactly 1", len(f.calls), f.calls)
	}
	return f.calls[0]
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func testConsumer(h Handler) *Consumer {
	return &Consumer{handler: h, opts: ConsumerOptions{Concurrency: 2, Logger: quietLogger()}}
}

func eventBody(t *testing.T, e ObjectVersionCreatedEvent) []byte {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestConsumerProcess_AckRules(t *testing.T) {
	event := ObjectVersionCreatedEvent{VersionID: uuid.New(), ObjectKey: "k"}
	failing := HandlerFunc(func(context.Context, ObjectVersionCreatedEvent) error { return errors.New("boom") })
	panicking := HandlerFunc(func(context.Context, ObjectVersionCreatedEvent) error { panic("kaboom") })
	ok := HandlerFunc(func(context.Context, ObjectVersionCreatedEvent) error { return nil })

	tests := []struct {
		name        string
		handler     Handler
		body        []byte
		redelivered bool
		want        ackCall
	}{
		{"success acks", ok, eventBody(t, event), false, ackCall{kind: "ack"}},
		{"success on redelivery acks", ok, eventBody(t, event), true, ackCall{kind: "ack"}},
		{"invalid json dead-letters", ok, []byte("{not json"), false, ackCall{kind: "nack", requeue: false}},
		{"json without versionId dead-letters", ok, []byte(`{"i":3}`), false, ackCall{kind: "nack", requeue: false}},
		{"error on first delivery requeues", failing, eventBody(t, event), false, ackCall{kind: "nack", requeue: true}},
		{"error on redelivery dead-letters", failing, eventBody(t, event), true, ackCall{kind: "nack", requeue: false}},
		{"panic on first delivery requeues", panicking, eventBody(t, event), false, ackCall{kind: "nack", requeue: true}},
		{"panic on redelivery dead-letters", panicking, eventBody(t, event), true, ackCall{kind: "nack", requeue: false}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ack := &fakeAcknowledger{}
			c := testConsumer(tt.handler)
			c.process(context.Background(), amqp.Delivery{Acknowledger: ack, DeliveryTag: 1, Body: tt.body, Redelivered: tt.redelivered})
			if got := ack.only(t); got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestConsumerProcess_PassesDecodedEvent(t *testing.T) {
	want := ObjectVersionCreatedEvent{VersionID: uuid.New(), ObjectKey: "a/b", BucketID: 3, Size: 9, CreatedAt: time.Now().UTC().Truncate(time.Second)}
	var got ObjectVersionCreatedEvent
	c := testConsumer(HandlerFunc(func(_ context.Context, e ObjectVersionCreatedEvent) error {
		got = e
		return nil
	}))
	c.process(context.Background(), amqp.Delivery{Acknowledger: &fakeAcknowledger{}, Body: eventBody(t, want)})
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestConsumerProcess_HandlerTimeoutAndShutdown(t *testing.T) {
	var deadline time.Time
	var hasDeadline bool
	var ctxErr error
	c := testConsumer(HandlerFunc(func(ctx context.Context, _ ObjectVersionCreatedEvent) error {
		deadline, hasDeadline = ctx.Deadline()
		ctxErr = ctx.Err()
		return nil
	}))
	c.opts.HandlerTimeout = time.Minute

	// A cancelled run context must not cancel the handler (in-flight work finishes).
	runCtx, cancel := context.WithCancel(context.Background())
	cancel()
	c.process(runCtx, amqp.Delivery{Acknowledger: &fakeAcknowledger{}, Body: eventBody(t, ObjectVersionCreatedEvent{VersionID: uuid.New()})})

	if ctxErr != nil {
		t.Fatalf("handler context already done: %v", ctxErr)
	}
	if !hasDeadline || time.Until(deadline) > time.Minute || time.Until(deadline) < 50*time.Second {
		t.Fatalf("handler deadline = %v (set=%v), want about 1m from now", deadline, hasDeadline)
	}
}

func TestConsumerServe(t *testing.T) {
	var handled atomic.Int32
	c := testConsumer(HandlerFunc(func(context.Context, ObjectVersionCreatedEvent) error {
		handled.Add(1)
		return nil
	}))

	ack := &fakeAcknowledger{}
	deliveries := make(chan amqp.Delivery, 5)
	for i := 0; i < 5; i++ {
		deliveries <- amqp.Delivery{Acknowledger: ack, DeliveryTag: uint64(i + 1), Body: eventBody(t, ObjectVersionCreatedEvent{VersionID: uuid.New()})}
	}
	close(deliveries)

	// Deliveries closing on their own (connection lost) is an error.
	if err := c.serve(context.Background(), deliveries); !errors.Is(err, ErrDeliveriesClosed) {
		t.Fatalf("serve = %v, want ErrDeliveriesClosed", err)
	}
	if handled.Load() != 5 || len(ack.calls) != 5 {
		t.Fatalf("handled %d, acked %d, want 5 each", handled.Load(), len(ack.calls))
	}

	// Closing after cancellation is a clean shutdown.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	empty := make(chan amqp.Delivery)
	close(empty)
	if err := c.serve(ctx, empty); err != nil {
		t.Fatalf("serve after cancel = %v, want nil", err)
	}
}

func TestConsumerServe_RunsConcurrently(t *testing.T) {
	const n = 3
	started := make(chan struct{}, n)
	release := make(chan struct{})
	c := testConsumer(HandlerFunc(func(context.Context, ObjectVersionCreatedEvent) error {
		started <- struct{}{}
		<-release
		return nil
	}))
	c.opts.Concurrency = n

	deliveries := make(chan amqp.Delivery, n)
	for i := 0; i < n; i++ {
		deliveries <- amqp.Delivery{Acknowledger: &fakeAcknowledger{}, Body: eventBody(t, ObjectVersionCreatedEvent{VersionID: uuid.New()})}
	}
	close(deliveries)

	done := make(chan error, 1)
	go func() { done <- c.serve(context.Background(), deliveries) }()
	for i := 0; i < n; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d of %d handlers started concurrently", i, n)
		}
	}
	close(release)
	<-done
}

// --- integration tests (skip when RabbitMQ is unavailable) ---

// testTopology declares a throwaway topology so integration tests neither
// touch the real processing queues nor race a running worker for messages.
func testTopology(t *testing.T, b *Broker) (Topology, *amqp.Channel) {
	t.Helper()
	suffix := uuid.NewString()[:8]
	topo := Topology{
		Queue:              "test.objects.processing." + suffix,
		DeadLetterExchange: "test.archio.events.dlx." + suffix,
		DeadLetterQueue:    "test.objects.processing.dlq." + suffix,
	}
	ch, err := b.Connection().Channel()
	if err != nil {
		t.Fatal(err)
	}
	if err := topo.Declare(ch); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = ch.QueueDelete(topo.Queue, false, false, false)
		_, _ = ch.QueueDelete(topo.DeadLetterQueue, false, false, false)
		_ = ch.ExchangeDelete(topo.DeadLetterExchange, false, false)
		_ = ch.Close()
	})
	return topo, ch
}

func startConsumer(t *testing.T, b *Broker, topo Topology, h Handler) (cancel func() error) {
	t.Helper()
	consumer, err := NewConsumer(b, h, ConsumerOptions{Concurrency: 2, HandlerTimeout: 5 * time.Second, Logger: quietLogger(), Topology: topo})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- consumer.Run(ctx) }()
	var once sync.Once
	var runErr error
	cancel = func() error {
		once.Do(func() {
			stop()
			select {
			case runErr = <-done:
			case <-time.After(5 * time.Second):
				runErr = errors.New("consumer did not stop")
			}
			_ = consumer.Close()
		})
		return runErr
	}
	t.Cleanup(func() { _ = cancel() })
	return cancel
}

func TestDeclareTopology_Idempotent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b := openTestBroker(t, ctx)
	for i := 0; i < 2; i++ {
		ch, err := b.Connection().Channel()
		if err != nil {
			t.Fatal(err)
		}
		if err := DeclareTopology(ch); err != nil {
			t.Fatalf("declare #%d: %v", i+1, err)
		}
		_ = ch.Close()
	}
	// The publisher declares the same topology.
	p, err := NewPublisher(b)
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Close()
}

func TestConsumer_ReceivesPublishedEvent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	b := openTestBroker(t, ctx)
	topo, _ := testTopology(t, b)

	got := make(chan ObjectVersionCreatedEvent, 1)
	stop := startConsumer(t, b, topo, HandlerFunc(func(_ context.Context, e ObjectVersionCreatedEvent) error {
		got <- e
		return nil
	}))

	publisher, err := NewPublisher(b)
	if err != nil {
		t.Fatal(err)
	}
	defer publisher.Close()
	event := ObjectVersionCreatedEvent{VersionID: uuid.New(), ObjectKey: "k", BucketID: 1, CreatedAt: time.Now().UTC().Truncate(time.Second)}
	if err := publisher.Publish(ctx, ObjectVersionCreated, event); err != nil {
		t.Fatal(err)
	}

	select {
	case e := <-got:
		if e != event {
			t.Fatalf("got %+v, want %+v", e, event)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for handler")
	}
	if err := stop(); err != nil {
		t.Fatalf("Run returned %v on cancel, want nil", err)
	}
}

func TestConsumer_FailingHandlerDeadLetters(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	b := openTestBroker(t, ctx)
	topo, ch := testTopology(t, b)

	var attempts atomic.Int32
	stop := startConsumer(t, b, topo, HandlerFunc(func(context.Context, ObjectVersionCreatedEvent) error {
		attempts.Add(1)
		return errors.New("always fails")
	}))

	publisher, err := NewPublisher(b)
	if err != nil {
		t.Fatal(err)
	}
	defer publisher.Close()
	event := ObjectVersionCreatedEvent{VersionID: uuid.New()}
	if err := publisher.Publish(ctx, ObjectVersionCreated, event); err != nil {
		t.Fatal(err)
	}

	var dead amqp.Delivery
	for {
		d, ok, err := ch.Get(topo.DeadLetterQueue, true)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			dead = d
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("message never reached %s (attempts=%d)", topo.DeadLetterQueue, attempts.Load())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if n := attempts.Load(); n != 2 {
		t.Fatalf("handler attempts = %d, want 2", n)
	}
	var e ObjectVersionCreatedEvent
	if err := json.Unmarshal(dead.Body, &e); err != nil || e.VersionID != event.VersionID {
		t.Fatalf("dead-lettered body = %s (%v), want version %s", dead.Body, err, event.VersionID)
	}
}

func TestConsumer_InvalidBodyDeadLettersWithoutHandler(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	b := openTestBroker(t, ctx)
	topo, ch := testTopology(t, b)

	var called atomic.Bool
	startConsumer(t, b, topo, HandlerFunc(func(context.Context, ObjectVersionCreatedEvent) error {
		called.Store(true)
		return nil
	}))
	if err := ch.PublishWithContext(ctx, Exchange, ObjectVersionCreated, false, false, amqp.Publishing{Body: []byte("not json")}); err != nil {
		t.Fatal(err)
	}
	for {
		_, ok, err := ch.Get(topo.DeadLetterQueue, true)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("invalid message never dead-lettered")
		case <-time.After(50 * time.Millisecond):
		}
	}
	if called.Load() {
		t.Fatal("handler called for invalid body")
	}
}
