package worker

import (
	"context"
	"testing"
	"time"

	"archio/internal/config"
	"archio/internal/ent"
	"archio/internal/ent/versionprocessing"
	"archio/internal/events"
	"github.com/google/uuid"
)

func TestWorker_EndToEnd(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	broker, err := events.Open(ctx, config.BrokerConfig{Host: "127.0.0.1", Port: 5672, Username: "archio", Password: "rabbitmq_local_password"})
	if err != nil {
		t.Skipf("rabbitmq unavailable: %v", err)
	}
	t.Cleanup(func() { _ = broker.Close() })

	prefix := "test." + uuid.NewString()[:8] + "."
	topo := events.NewTopology([]time.Duration{100 * time.Millisecond})
	topo.Prefix, topo.EntryKey = prefix, prefix+events.ObjectVersionCreated
	t.Cleanup(func() { deleteTopology(t, broker, topo) })

	pipeline := NewPipeline(f.client, PipelineOptions{Phases: defaultPhases(f.client), MaxAttempts: topo.MaxAttempts(), LeaseTTL: time.Minute, Logger: quietLogger()})
	consumer, err := events.NewConsumer(broker, pipeline, events.ConsumerOptions{Concurrency: 2, HandlerTimeout: 5 * time.Second, Logger: quietLogger(), Topology: topo})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- consumer.Run(runCtx) }()
	t.Cleanup(func() { stop(); <-done; _ = consumer.Close() })

	publisher, err := events.NewPublisher(broker, topo)
	if err != nil {
		t.Fatal(err)
	}
	defer publisher.Close()

	upload := func() *ent.ObjectVersion {
		v := f.version(t, f.bucket, "same-content", 7)
		f.withRow(t, v, versionprocessing.StatusPending, 0, nil)
		if err := publisher.Publish(ctx, topo.EntryKey, f.event(v)); err != nil {
			t.Fatal(err)
		}
		return v
	}
	waitStatus := func(v *ent.ObjectVersion, want versionprocessing.Status) *ent.VersionProcessing {
		for {
			row := f.row(t, v)
			if row.Status == want {
				return row
			}
			select {
			case <-ctx.Done():
				t.Fatalf("row status = %s, want %s", row.Status, want)
			case <-time.After(50 * time.Millisecond):
			}
		}
	}

	first := upload()
	waitStatus(first, versionprocessing.StatusCompleted)

	second := upload()
	row := waitStatus(second, versionprocessing.StatusSkipped)
	if row.SkipReason == nil || *row.SkipReason != versionprocessing.SkipReasonDuplicate || row.Edges.DuplicateOf == nil || row.Edges.DuplicateOf.ID != first.ID {
		t.Fatalf("second row = %+v", row)
	}
}

func deleteTopology(t *testing.T, b *events.Broker, topo events.Topology) {
	ch, err := b.Connection().Channel()
	if err != nil {
		return
	}
	defer ch.Close()
	for _, p := range topo.Phases {
		_, _ = ch.QueueDelete(topo.Queue(p), false, false, false)
		_, _ = ch.QueueDelete(topo.DeadLetterQueue(p), false, false, false)
		for n := 1; n <= len(topo.RetryDelays); n++ {
			_, _ = ch.QueueDelete(topo.RetryQueue(p, n), false, false, false)
		}
	}
	_ = ch.ExchangeDelete(topo.RetryExchange(), false, false)
	_ = ch.ExchangeDelete(topo.DeadLetterExchange(), false, false)
}
