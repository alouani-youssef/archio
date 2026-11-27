package events

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

func TestTopologyNames(t *testing.T) {
	topo := NewTopology([]time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute})
	p := PhaseDeduplication
	checks := map[string][2]string{
		"queue":      {topo.Queue(p), "objects.processing.deduplication"},
		"routingKey": {topo.RoutingKey(p), "object.processing.deduplication"},
		"retryQueue": {topo.RetryQueue(p, 2), "objects.processing.deduplication.retry.2"},
		"retryKey":   {topo.RetryKey(p, 2), "deduplication.2"},
		"retryExch":  {topo.RetryExchange(), "archio.processing.retry"},
		"dlx":        {topo.DeadLetterExchange(), "archio.processing.dlx"},
		"dlq":        {topo.DeadLetterQueue(p), "objects.processing.deduplication.dlq"},
		"entryKey":   {topo.EntryKey, ObjectVersionCreated},
	}
	for name, c := range checks {
		if c[0] != c[1] {
			t.Errorf("%s = %q, want %q", name, c[0], c[1])
		}
	}
	if topo.MaxAttempts() != 4 {
		t.Errorf("MaxAttempts = %d, want 4", topo.MaxAttempts())
	}
}

func TestPhaseNext(t *testing.T) {
	if next, ok := PhaseDeduplication.Next(); !ok || next != PhaseConversion {
		t.Fatalf("deduplication.Next() = %q, %v; want conversion", next, ok)
	}
	if next, ok := PhaseConversion.Next(); !ok || next != PhaseQuality {
		t.Fatalf("conversion.Next() = %q, %v; want quality", next, ok)
	}
	if next, ok := PhaseQuality.Next(); !ok || next != PhaseEmbedding {
		t.Fatalf("quality.Next() = %q, %v; want embedding", next, ok)
	}
	if next, ok := PhaseEmbedding.Next(); !ok || next != PhaseIndexing {
		t.Fatalf("embedding.Next() = %q, %v; want indexing", next, ok)
	}
	if next, ok := PhaseIndexing.Next(); ok || next != "" {
		t.Fatalf("indexing.Next() = %q, %v; want last phase", next, ok)
	}
	if _, ok := Phase("nope").Next(); ok {
		t.Fatal("unknown phase should have no next")
	}
}

// --- integration tests (skip when RabbitMQ is unavailable) ---

// testTopology declares a prefixed throwaway topology so integration tests
// neither touch the real processing queues nor race a running worker.
func testTopology(t *testing.T, b *Broker, delays ...time.Duration) (Topology, *amqp.Channel) {
	t.Helper()
	if len(delays) == 0 {
		delays = []time.Duration{100 * time.Millisecond, 100 * time.Millisecond}
	}
	prefix := "test." + uuid.NewString()[:8] + "."
	topo := NewTopology(delays)
	topo.Prefix = prefix
	topo.EntryKey = prefix + ObjectVersionCreated
	ch, err := b.Connection().Channel()
	if err != nil {
		t.Fatal(err)
	}
	if err := topo.Declare(ch); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, p := range topo.Phases {
			_, _ = ch.QueueDelete(topo.Queue(p), false, false, false)
			_, _ = ch.QueueDelete(topo.DeadLetterQueue(p), false, false, false)
			for n := 1; n <= len(topo.RetryDelays); n++ {
				_, _ = ch.QueueDelete(topo.RetryQueue(p, n), false, false, false)
			}
		}
		_ = ch.ExchangeDelete(topo.RetryExchange(), false, false)
		_ = ch.ExchangeDelete(topo.DeadLetterExchange(), false, false)
		_ = ch.Close()
	})
	return topo, ch
}

// waitForMessage polls queue until a message arrives or the timeout passes.
func waitForMessage(t *testing.T, ch *amqp.Channel, queue string, timeout time.Duration) amqp.Delivery {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		d, ok, err := ch.Get(queue, true)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			return d
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no message in %s after %s", queue, timeout)
	return amqp.Delivery{}
}

func TestTopologyDeclare_Idempotent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b := openTestBroker(t, ctx)
	topo, ch := testTopology(t, b)
	if err := topo.Declare(ch); err != nil {
		t.Fatalf("second declare: %v", err)
	}
}

func TestTopology_RetryQueueExpiresIntoPhaseQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b := openTestBroker(t, ctx)
	topo, ch := testTopology(t, b, 200*time.Millisecond)
	p := PhaseDeduplication
	if err := ch.PublishWithContext(ctx, topo.RetryExchange(), topo.RetryKey(p, 1), false, false, amqp.Publishing{Body: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	d := waitForMessage(t, ch, topo.Queue(p), 3*time.Second)
	if string(d.Body) != "x" {
		t.Fatalf("body = %q", d.Body)
	}
}

func TestTopology_EntryKeyReachesFirstPhase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b := openTestBroker(t, ctx)
	topo, ch := testTopology(t, b)
	if err := ch.PublishWithContext(ctx, Exchange, topo.EntryKey, false, false, amqp.Publishing{Body: []byte("y")}); err != nil {
		t.Fatal(err)
	}
	waitForMessage(t, ch, topo.Queue(topo.Phases[0]), 3*time.Second)
}

func TestTopology_RejectedGoesToPhaseDLQ(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b := openTestBroker(t, ctx)
	topo, ch := testTopology(t, b)
	p := PhaseDeduplication
	if err := ch.PublishWithContext(ctx, Exchange, topo.RoutingKey(p), false, false, amqp.Publishing{Body: []byte("z")}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		d, ok, err := ch.Get(topo.Queue(p), false)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			if err := d.Nack(false, false); err != nil {
				t.Fatal(err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("message never reached phase queue")
		}
		time.Sleep(20 * time.Millisecond)
	}
	waitForMessage(t, ch, topo.DeadLetterQueue(p), 3*time.Second)
}

func TestConfirmPublisher_Publish(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b := openTestBroker(t, ctx)
	topo, ch := testTopology(t, b)
	cp, err := newConfirmPublisher(b.Connection())
	if err != nil {
		t.Fatal(err)
	}
	defer cp.Close()
	p := PhaseDeduplication
	if err := cp.Publish(ctx, Exchange, topo.RoutingKey(p), amqp.Table{HeaderPhase: string(p)}, []byte("c")); err != nil {
		t.Fatalf("publish: %v", err)
	}
	d := waitForMessage(t, ch, topo.Queue(p), 3*time.Second)
	if d.Headers[HeaderPhase] != string(p) {
		t.Fatalf("headers = %v", d.Headers)
	}
	if err := cp.Publish(ctx, "test.missing."+uuid.NewString(), "k", nil, []byte("c")); err == nil {
		t.Fatal("publishing to a missing exchange should fail")
	}
}
