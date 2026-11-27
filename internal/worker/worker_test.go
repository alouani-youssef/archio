package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"archio/internal/config"
	"archio/internal/ent"
	"archio/internal/ent/versionprocessing"
	"archio/internal/events"
	"archio/internal/processing"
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

	pipeline := NewPipeline(f.Client, PipelineOptions{Phases: testPhases(f.Client), MaxAttempts: topo.MaxAttempts(), LeaseTTL: time.Minute, Logger: quietLogger()})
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
		v := f.Version(t, f.Bucket, "same-content", 7)
		f.WithRow(t, v, versionprocessing.StatusPending, 0, nil)
		if err := publisher.Publish(ctx, topo.EntryKey, f.Event(v)); err != nil {
			t.Fatal(err)
		}
		return v
	}
	waitStatus := func(v *ent.ObjectVersion, want versionprocessing.Status) *ent.VersionProcessing {
		for {
			row := f.Row(t, v)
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

type alwaysFails struct{}

func (alwaysFails) Run(context.Context, *ent.ObjectVersion, events.ObjectVersionCreatedEvent) (processing.PhaseOutcome, error) {
	return processing.PhaseOutcome{}, errors.New("always fails")
}

func TestWorker_FailingPhaseEndsFailedWithOneDLQMessage(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	broker, err := events.Open(ctx, config.BrokerConfig{Host: "127.0.0.1", Port: 5672, Username: "archio", Password: "rabbitmq_local_password"})
	if err != nil {
		t.Skipf("rabbitmq unavailable: %v", err)
	}
	t.Cleanup(func() { _ = broker.Close() })

	prefix := "test." + uuid.NewString()[:8] + "."
	topo := events.NewTopology([]time.Duration{100 * time.Millisecond, 100 * time.Millisecond})
	topo.Prefix, topo.EntryKey = prefix, prefix+events.ObjectVersionCreated
	t.Cleanup(func() { deleteTopology(t, broker, topo) })

	pipeline := NewPipeline(f.Client, PipelineOptions{Phases: map[events.Phase]processing.Phase{events.PhaseDeduplication: alwaysFails{}}, MaxAttempts: topo.MaxAttempts(), LeaseTTL: time.Minute, Logger: quietLogger()})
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
	v := f.Version(t, f.Bucket, "c", 1)
	f.WithRow(t, v, versionprocessing.StatusPending, 0, nil)
	if err := publisher.Publish(ctx, topo.EntryKey, f.Event(v)); err != nil {
		t.Fatal(err)
	}
	for f.Row(t, v).Status != versionprocessing.StatusFailed {
		select {
		case <-ctx.Done():
			t.Fatalf("row = %+v, want failed", f.Row(t, v))
		case <-time.After(50 * time.Millisecond):
		}
	}
	row := f.Row(t, v)
	if row.Attempts != topo.MaxAttempts() || row.LastError == nil || row.FinishedAt == nil {
		t.Fatalf("row = %+v", row)
	}
	ch, err := broker.Connection().Channel()
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	time.Sleep(300 * time.Millisecond)
	q, err := ch.QueueDeclarePassive(topo.DeadLetterQueue(events.PhaseDeduplication), true, false, false, false, nil)
	if err != nil || q.Messages != 1 {
		t.Fatalf("dlq messages = %d, err %v; want 1", q.Messages, err)
	}
}

func TestDoclingDocumentTimeout(t *testing.T) {
	cases := map[time.Duration]time.Duration{
		25 * time.Minute:             720 * time.Second, // 750s - 30s
		30*time.Minute + time.Second: 870 * time.Second, // floor(1801/2)=900 - 30
		2 * time.Hour:                3570 * time.Second,
		3 * time.Minute:              60 * time.Second, // 90 - 30 = 60
		time.Minute:                  60 * time.Second, // minimum
		10 * time.Second:             60 * time.Second,
	}
	for in, want := range cases {
		if got := doclingDocumentTimeout(in); got != want {
			t.Errorf("doclingDocumentTimeout(%s) = %s, want %s", in, got, want)
		}
	}
}
