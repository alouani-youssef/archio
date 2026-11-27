package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

type published struct {
	exchange, key string
	headers       amqp.Table
	body          []byte
}

type fakePublisher struct {
	mu   sync.Mutex
	err  error
	sent []published
}

func (f *fakePublisher) Publish(_ context.Context, exchange, key string, headers amqp.Table, body []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, published{exchange, key, headers, body})
	return nil
}

func (f *fakePublisher) all() []published {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]published(nil), f.sent...)
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// unitTopology has MaxAttempts 3.
var unitTopology = NewTopology([]time.Duration{time.Second, 2 * time.Second})

func testConsumer(h Handler, pub *fakePublisher) *Consumer {
	return &Consumer{handler: h, publisher: pub, opts: ConsumerOptions{Concurrency: 2, Logger: quietLogger(), Topology: unitTopology}}
}

func eventBody(t *testing.T, e ObjectVersionCreatedEvent) []byte {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func delivery(t *testing.T, ack amqp.Acknowledger, attempt any) amqp.Delivery {
	d := amqp.Delivery{Acknowledger: ack, DeliveryTag: 1, Body: eventBody(t, ObjectVersionCreatedEvent{VersionID: uuid.New(), ObjectKey: "k"})}
	if attempt != nil {
		d.Headers = amqp.Table{HeaderAttempt: attempt}
	}
	return d
}

func result(r Result, err error) HandlerFunc {
	return func(context.Context, Message) (Result, error) { return r, err }
}

func TestSettle_InvalidBodyDeadLetters(t *testing.T) {
	for _, body := range []string{"{not json", `{"i":3}`} {
		ack := &fakeAcknowledger{}
		pub := &fakePublisher{}
		called := false
		c := testConsumer(HandlerFunc(func(context.Context, Message) (Result, error) { called = true; return Result{}, nil }), pub)
		c.process(context.Background(), PhaseDeduplication, amqp.Delivery{Acknowledger: ack, Body: []byte(body)})
		if got := ack.only(t); got != (ackCall{kind: "nack", requeue: false}) || called || len(pub.all()) != 0 {
			t.Fatalf("%q: ack %+v, handler called %v, published %d", body, got, called, len(pub.all()))
		}
	}
}

func TestSettle_SuccessAcks(t *testing.T) {
	ack, pub := &fakeAcknowledger{}, &fakePublisher{}
	testConsumer(result(Result{}, nil), pub).process(context.Background(), PhaseDeduplication, delivery(t, ack, nil))
	if got := ack.only(t); got.kind != "ack" || len(pub.all()) != 0 {
		t.Fatalf("ack %+v, published %v", got, pub.all())
	}
}

func TestSettle_NextPhasePublishesThenAcks(t *testing.T) {
	ack, pub := &fakeAcknowledger{}, &fakePublisher{}
	d := delivery(t, ack, int32(2))
	testConsumer(result(Result{Next: "x"}, nil), pub).process(context.Background(), PhaseDeduplication, d)
	sent := pub.all()
	if len(sent) != 1 || sent[0].exchange != Exchange || sent[0].key != "object.processing.x" {
		t.Fatalf("published %+v", sent)
	}
	if _, has := sent[0].headers[HeaderAttempt]; has || sent[0].headers[HeaderPhase] != "x" {
		t.Fatalf("headers %v: want phase x and no attempt", sent[0].headers)
	}
	if string(sent[0].body) != string(d.Body) {
		t.Fatal("next phase must receive the same event body")
	}
	if got := ack.only(t); got.kind != "ack" {
		t.Fatalf("ack %+v", got)
	}
}

func TestSettle_DelaySendsToFirstRetryLevel(t *testing.T) {
	ack, pub := &fakeAcknowledger{}, &fakePublisher{}
	testConsumer(result(Result{Delay: true}, nil), pub).process(context.Background(), PhaseDeduplication, delivery(t, ack, int32(2)))
	sent := pub.all()
	if len(sent) != 1 || sent[0].exchange != unitTopology.RetryExchange() || sent[0].key != "deduplication.1" || sent[0].headers[HeaderAttempt] != int32(2) {
		t.Fatalf("published %+v", sent)
	}
	if got := ack.only(t); got.kind != "ack" {
		t.Fatalf("ack %+v", got)
	}
}

func TestSettle_DelayUsesResultAttempt(t *testing.T) {
	ack, pub := &fakeAcknowledger{}, &fakePublisher{}
	testConsumer(result(Result{Delay: true, Attempt: 1}, nil), pub).process(context.Background(), PhaseDeduplication, delivery(t, ack, int32(4)))
	sent := pub.all()
	if len(sent) != 1 || sent[0].key != "deduplication.1" || sent[0].headers[HeaderAttempt] != int32(1) {
		t.Fatalf("published %+v, want attempt header 1", sent)
	}
	if got := ack.only(t); got.kind != "ack" {
		t.Fatalf("ack %+v", got)
	}
}

func TestSettle_ErrorRetriesWithIncrementedAttempt(t *testing.T) {
	for attempt, wantKey := range map[int32]string{1: "deduplication.1", 2: "deduplication.2"} {
		ack, pub := &fakeAcknowledger{}, &fakePublisher{}
		testConsumer(result(Result{}, errors.New("boom")), pub).process(context.Background(), PhaseDeduplication, delivery(t, ack, attempt))
		sent := pub.all()
		if len(sent) != 1 || sent[0].exchange != unitTopology.RetryExchange() || sent[0].key != wantKey ||
			sent[0].headers[HeaderAttempt] != attempt+1 || sent[0].headers[HeaderPhase] != string(PhaseDeduplication) {
			t.Fatalf("attempt %d: published %+v", attempt, sent)
		}
		if got := ack.only(t); got.kind != "ack" {
			t.Fatalf("attempt %d: ack %+v", attempt, got)
		}
	}
}

func TestSettle_ErrorOnLastAttemptDeadLetters(t *testing.T) {
	ack, pub := &fakeAcknowledger{}, &fakePublisher{}
	testConsumer(result(Result{}, errors.New("boom")), pub).process(context.Background(), PhaseDeduplication, delivery(t, ack, int32(3)))
	if got := ack.only(t); got != (ackCall{kind: "nack", requeue: false}) || len(pub.all()) != 0 {
		t.Fatalf("ack %+v, published %v", got, pub.all())
	}
}

func TestSettle_ErrorUsesResultAttempt(t *testing.T) {
	ack, pub := &fakeAcknowledger{}, &fakePublisher{}
	testConsumer(result(Result{Attempt: 1}, errors.New("boom")), pub).process(context.Background(), PhaseDeduplication, delivery(t, ack, int32(3)))
	sent := pub.all()
	if len(sent) != 1 || sent[0].key != "deduplication.1" || sent[0].headers[HeaderAttempt] != int32(2) {
		t.Fatalf("published %+v", sent)
	}
	if got := ack.only(t); got.kind != "ack" {
		t.Fatalf("ack %+v", got)
	}
}

func TestSettle_PublishFailureRequeues(t *testing.T) {
	cases := map[string]HandlerFunc{
		"next":  result(Result{Next: "x"}, nil),
		"delay": result(Result{Delay: true}, nil),
		"retry": result(Result{}, errors.New("boom")),
	}
	for name, h := range cases {
		ack := &fakeAcknowledger{}
		testConsumer(h, &fakePublisher{err: errors.New("broker down")}).process(context.Background(), PhaseDeduplication, delivery(t, ack, nil))
		if got := ack.only(t); got != (ackCall{kind: "nack", requeue: true}) {
			t.Fatalf("%s: ack %+v, want requeue", name, got)
		}
	}
}

func TestSettle_PanicIsError(t *testing.T) {
	ack, pub := &fakeAcknowledger{}, &fakePublisher{}
	h := HandlerFunc(func(context.Context, Message) (Result, error) { panic("kaboom") })
	testConsumer(h, pub).process(context.Background(), PhaseDeduplication, delivery(t, ack, nil))
	if sent := pub.all(); len(sent) != 1 || sent[0].key != "deduplication.1" {
		t.Fatalf("published %+v", sent)
	}
}

func TestConsumerProcess_PassesMessage(t *testing.T) {
	var got Message
	c := testConsumer(HandlerFunc(func(_ context.Context, m Message) (Result, error) { got = m; return Result{}, nil }), &fakePublisher{})
	d := delivery(t, &fakeAcknowledger{}, int64(2))
	d.Redelivered = true
	c.process(context.Background(), PhaseDeduplication, d)
	if got.Phase != PhaseDeduplication || got.Attempt != 2 || !got.Redelivered || got.Event.ObjectKey != "k" {
		t.Fatalf("message = %+v", got)
	}
}

func TestMessageAttemptHeader(t *testing.T) {
	cases := []struct {
		headers amqp.Table
		want    int
	}{
		{nil, 1},
		{amqp.Table{HeaderAttempt: int32(2)}, 2},
		{amqp.Table{HeaderAttempt: int64(3)}, 3},
		{amqp.Table{HeaderAttempt: 4}, 4},
		{amqp.Table{HeaderAttempt: int16(5)}, 5},
		{amqp.Table{HeaderAttempt: "x"}, 1},
		{amqp.Table{HeaderAttempt: int32(0)}, 1},
		{amqp.Table{HeaderAttempt: int32(-2)}, 1},
	}
	for _, c := range cases {
		if got := attemptOf(c.headers); got != c.want {
			t.Errorf("attemptOf(%v) = %d, want %d", c.headers, got, c.want)
		}
	}
}

func TestConsumerProcess_HandlerTimeoutAndShutdown(t *testing.T) {
	var deadline time.Time
	var hasDeadline bool
	var ctxErr error
	c := testConsumer(HandlerFunc(func(ctx context.Context, _ Message) (Result, error) {
		deadline, hasDeadline = ctx.Deadline()
		ctxErr = ctx.Err()
		return Result{}, nil
	}), &fakePublisher{})
	c.opts.HandlerTimeout = time.Minute

	// A cancelled run context must not cancel the handler (in-flight work finishes).
	runCtx, cancel := context.WithCancel(context.Background())
	cancel()
	c.process(runCtx, PhaseDeduplication, delivery(t, &fakeAcknowledger{}, nil))

	if ctxErr != nil {
		t.Fatalf("handler context already done: %v", ctxErr)
	}
	if !hasDeadline || time.Until(deadline) > time.Minute || time.Until(deadline) < 50*time.Second {
		t.Fatalf("handler deadline = %v (set=%v), want about 1m from now", deadline, hasDeadline)
	}
}

func TestConsumerServe(t *testing.T) {
	var handled atomic.Int32
	c := testConsumer(HandlerFunc(func(context.Context, Message) (Result, error) {
		handled.Add(1)
		return Result{}, nil
	}), &fakePublisher{})

	ack := &fakeAcknowledger{}
	deliveries := make(chan amqp.Delivery, 5)
	for i := 0; i < 5; i++ {
		deliveries <- delivery(t, ack, nil)
	}
	close(deliveries)

	// Deliveries closing on their own (connection lost) is an error.
	if err := c.serve(context.Background(), PhaseDeduplication, deliveries); !errors.Is(err, ErrDeliveriesClosed) {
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
	if err := c.serve(ctx, PhaseDeduplication, empty); err != nil {
		t.Fatalf("serve after cancel = %v, want nil", err)
	}
}

func TestConsumerServe_RunsConcurrently(t *testing.T) {
	const n = 3
	started := make(chan struct{}, n)
	release := make(chan struct{})
	c := testConsumer(HandlerFunc(func(context.Context, Message) (Result, error) {
		started <- struct{}{}
		<-release
		return Result{}, nil
	}), &fakePublisher{})
	c.opts.Concurrency = n

	deliveries := make(chan amqp.Delivery, n)
	for i := 0; i < n; i++ {
		deliveries <- delivery(t, &fakeAcknowledger{}, nil)
	}
	close(deliveries)

	done := make(chan error, 1)
	go func() { done <- c.serve(context.Background(), PhaseDeduplication, deliveries) }()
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

func TestConsumer_PhaseTimeoutOverride(t *testing.T) {
	var deadline time.Time
	var hasDeadline bool
	c := testConsumer(HandlerFunc(func(ctx context.Context, _ Message) (Result, error) {
		deadline, hasDeadline = ctx.Deadline()
		return Result{}, nil
	}), &fakePublisher{})
	c.opts.HandlerTimeout = time.Second
	c.opts.PhaseTimeouts = map[Phase]time.Duration{PhaseDeduplication: time.Minute}
	c.process(context.Background(), PhaseDeduplication, delivery(t, &fakeAcknowledger{}, nil))
	if !hasDeadline || time.Until(deadline) > time.Minute || time.Until(deadline) < 50*time.Second {
		t.Fatalf("handler deadline = %v (set=%v), want about 1m from now", deadline, hasDeadline)
	}
}

func TestConsumer_PhaseConcurrencyOverride(t *testing.T) {
	const n = 3
	started := make(chan struct{}, n)
	release := make(chan struct{})
	c := testConsumer(HandlerFunc(func(context.Context, Message) (Result, error) {
		started <- struct{}{}
		<-release
		return Result{}, nil
	}), &fakePublisher{})
	c.opts.Concurrency = 1
	c.opts.PhaseConcurrency = map[Phase]int{PhaseDeduplication: n}

	deliveries := make(chan amqp.Delivery, n)
	for i := 0; i < n; i++ {
		deliveries <- delivery(t, &fakeAcknowledger{}, nil)
	}
	close(deliveries)

	done := make(chan error, 1)
	go func() { done <- c.serve(context.Background(), PhaseDeduplication, deliveries) }()
	for i := 0; i < n; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatalf("only %d of %d handlers started concurrently", i, n)
		}
	}
	close(release)
	<-done
}

func TestSettle_ShutdownRequeues(t *testing.T) {
	// Even on the last attempt: an interrupted handler did not fail.
	for _, attempt := range []int32{1, 3} {
		ack, pub := &fakeAcknowledger{}, &fakePublisher{}
		herr := fmt.Errorf("phase interrupted: %w", ErrShutdown)
		testConsumer(result(Result{Attempt: int(attempt)}, herr), pub).process(context.Background(), PhaseDeduplication, delivery(t, ack, attempt))
		if got := ack.only(t); got != (ackCall{kind: "nack", requeue: true}) || len(pub.all()) != 0 {
			t.Fatalf("attempt %d: ack %+v, published %v", attempt, got, pub.all())
		}
	}
}

func TestConsumer_ShutdownGraceCancelsHandlers(t *testing.T) {
	causes := make(chan error, 1)
	started := make(chan struct{})
	c := testConsumer(HandlerFunc(func(ctx context.Context, _ Message) (Result, error) {
		close(started)
		<-ctx.Done()
		causes <- context.Cause(ctx)
		return Result{}, fmt.Errorf("interrupted: %w", context.Cause(ctx))
	}), &fakePublisher{})
	c.opts.HandlerTimeout = time.Minute
	c.opts.ShutdownGrace = 50 * time.Millisecond

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ack := &fakeAcknowledger{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.process(runCtx, PhaseDeduplication, delivery(t, ack, nil))
	}()
	<-started
	cancel()
	select {
	case cause := <-causes:
		if cause != ErrShutdown {
			t.Fatalf("handler cause = %v, want ErrShutdown", cause)
		}
	case <-time.After(time.Second):
		t.Fatal("handler not cancelled within 1s of shutdown")
	}
	<-done
	if got := ack.only(t); got != (ackCall{kind: "nack", requeue: true}) {
		t.Fatalf("ack %+v, want requeue", got)
	}
}

func TestConsumer_NoShutdownGraceKeepsHandlersRunning(t *testing.T) {
	c := testConsumer(HandlerFunc(func(ctx context.Context, _ Message) (Result, error) {
		select {
		case <-ctx.Done():
			return Result{}, context.Cause(ctx)
		case <-time.After(150 * time.Millisecond):
			return Result{}, nil
		}
	}), &fakePublisher{})
	runCtx, cancel := context.WithCancel(context.Background())
	cancel()
	ack := &fakeAcknowledger{}
	c.process(runCtx, PhaseDeduplication, delivery(t, ack, nil))
	if got := ack.only(t); got.kind != "ack" {
		t.Fatalf("ack %+v, want ack (handler must finish)", got)
	}
}

// --- integration tests (skip when RabbitMQ is unavailable) ---

func startConsumer(t *testing.T, b *Broker, topo Topology, h Handler) (stop func() error) {
	t.Helper()
	consumer, err := NewConsumer(b, h, ConsumerOptions{Concurrency: 2, HandlerTimeout: 5 * time.Second, Logger: quietLogger(), Topology: topo})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- consumer.Run(ctx) }()
	var once sync.Once
	var runErr error
	stop = func() error {
		once.Do(func() {
			cancel()
			runErr = <-done
			_ = consumer.Close()
		})
		return runErr
	}
	t.Cleanup(func() { _ = stop() })
	return stop
}

func TestConsumer_HandsOffToHandler(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b := openTestBroker(t, ctx)
	topo, _ := testTopology(t, b)
	got := make(chan Message, 1)
	stop := startConsumer(t, b, topo, HandlerFunc(func(_ context.Context, m Message) (Result, error) {
		got <- m
		return Result{}, nil
	}))
	publisher, err := NewPublisher(b, topo)
	if err != nil {
		t.Fatal(err)
	}
	defer publisher.Close()
	event := ObjectVersionCreatedEvent{VersionID: uuid.New(), ObjectKey: "k"}
	if err := publisher.Publish(ctx, topo.EntryKey, event); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		if m.Phase != PhaseDeduplication || m.Attempt != 1 || m.Event.VersionID != event.VersionID {
			t.Fatalf("message = %+v", m)
		}
	case <-ctx.Done():
		t.Fatal("handler never called")
	}
	if err := stop(); err != nil {
		t.Fatalf("Run after cancel = %v, want nil", err)
	}
}

func TestConsumer_FailingHandlerGoesThroughRetriesToDLQ(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	b := openTestBroker(t, ctx)
	topo, ch := testTopology(t, b, 100*time.Millisecond, 100*time.Millisecond)
	var mu sync.Mutex
	var attempts []int
	startConsumer(t, b, topo, HandlerFunc(func(_ context.Context, m Message) (Result, error) {
		mu.Lock()
		attempts = append(attempts, m.Attempt)
		mu.Unlock()
		return Result{}, errors.New("boom")
	}))
	publisher, err := NewPublisher(b, topo)
	if err != nil {
		t.Fatal(err)
	}
	defer publisher.Close()
	if err := publisher.Publish(ctx, topo.EntryKey, ObjectVersionCreatedEvent{VersionID: uuid.New()}); err != nil {
		t.Fatal(err)
	}
	d := waitForMessage(t, ch, topo.DeadLetterQueue(PhaseDeduplication), 10*time.Second)
	if attemptOf(d.Headers) != 3 {
		t.Fatalf("dead-lettered attempt = %d, want 3", attemptOf(d.Headers))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(attempts) != 3 || attempts[0] != 1 || attempts[1] != 2 || attempts[2] != 3 {
		t.Fatalf("attempts = %v, want [1 2 3]", attempts)
	}
}

func TestMessageReplayedFromXDeath(t *testing.T) {
	q := unitTopology.Queue(PhaseDeduplication)
	cases := []struct {
		name    string
		headers amqp.Table
		want    bool
	}{
		{"no x-death", nil, false},
		{"expired from retry queue", amqp.Table{"x-death": []interface{}{amqp.Table{"reason": "expired", "queue": unitTopology.RetryQueue(PhaseDeduplication, 1)}}}, false},
		{"rejected from phase queue", amqp.Table{"x-death": []interface{}{amqp.Table{"reason": "rejected", "queue": q}}}, true},
		{"rejected from another queue", amqp.Table{"x-death": []interface{}{amqp.Table{"reason": "rejected", "queue": "other"}}}, false},
	}
	for _, c := range cases {
		if got := replayed(c.headers, q); got != c.want {
			t.Errorf("%s: replayed = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestConsumerProcess_SetsReplayed(t *testing.T) {
	var got Message
	c := testConsumer(HandlerFunc(func(_ context.Context, m Message) (Result, error) { got = m; return Result{}, nil }), &fakePublisher{})
	d := delivery(t, &fakeAcknowledger{}, int32(3))
	d.Headers["x-death"] = []interface{}{amqp.Table{"reason": "rejected", "queue": unitTopology.Queue(PhaseDeduplication)}}
	c.process(context.Background(), PhaseDeduplication, d)
	if !got.Replayed {
		t.Fatal("message dead-lettered from the phase queue should be marked replayed")
	}
}
