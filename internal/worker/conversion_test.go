package worker

import (
	"context"
	"os"
	"testing"
	"time"

	"archio/internal/chunkquality"
	"archio/internal/config"
	"archio/internal/ent"
	"archio/internal/ent/chunk"
	"archio/internal/ent/versionprocessing"
	"archio/internal/events"
	"archio/internal/processing"
	"archio/internal/processing/dedup"
	"archio/internal/processing/docling"
	"archio/internal/storage"
	"archio/internal/testutil"
	"github.com/google/uuid"
)

// testPhases is the real deduplication phase with a no-op conversion.
func testPhases(client *ent.Client) map[events.Phase]processing.Phase {
	return map[events.Phase]processing.Phase{
		events.PhaseDeduplication: dedup.New(client),
		events.PhaseConversion:    &fakePhase{},
		events.PhaseQuality:       &fakePhase{},
		events.PhaseEmbedding:     &fakePhase{},
		events.PhaseIndexing:      &fakePhase{},
	}
}

func TestPipeline_ConversionHandsOffToQuality(t *testing.T) {
	testHandoff(t, events.PhaseConversion, versionprocessing.PhaseConversion, events.PhaseQuality, versionprocessing.PhaseQuality)
}

func TestPipeline_QualityHandsOffToEmbedding(t *testing.T) {
	testHandoff(t, events.PhaseQuality, versionprocessing.PhaseQuality, events.PhaseEmbedding, versionprocessing.PhaseEmbedding)
}

func TestPipeline_EmbeddingHandsOffToIndexing(t *testing.T) {
	testHandoff(t, events.PhaseEmbedding, versionprocessing.PhaseEmbedding, events.PhaseIndexing, versionprocessing.PhaseIndexing)
}

func testHandoff(t *testing.T, from events.Phase, fromRow versionprocessing.Phase, to events.Phase, toRow versionprocessing.Phase) {
	t.Helper()
	f := newFixture(t)
	v := f.Version(t, f.Bucket, testutil.Unique("handoff"), 1)
	f.WithRowPhase(t, v, fromRow, versionprocessing.StatusPending, 0, nil)
	p := NewPipeline(f.Client, PipelineOptions{Phases: testPhases(f.Client), MaxAttempts: 3, LeaseTTL: time.Minute, Logger: quietLogger()})
	m := f.msg(v, 1, false)
	m.Phase = from
	res, err := p.Handle(context.Background(), m)
	if err != nil || res.Next != to {
		t.Fatalf("res %+v err %v", res, err)
	}
	row := f.Row(t, v)
	if row.Phase != toRow || row.Status != versionprocessing.StatusPending {
		t.Fatalf("row = %+v", row)
	}
}

func TestPipeline_DedupHandsOffToConversion(t *testing.T) {
	f := newFixture(t)
	v := f.Version(t, f.Bucket, "handoff", 1)
	f.WithRow(t, v, versionprocessing.StatusPending, 0, nil)
	p := NewPipeline(f.Client, PipelineOptions{Phases: testPhases(f.Client), MaxAttempts: 3, LeaseTTL: time.Minute, Logger: quietLogger()})
	res, err := p.Handle(context.Background(), f.msg(v, 1, false))
	if err != nil || res.Next != events.PhaseConversion {
		t.Fatalf("res %+v err %v", res, err)
	}
	row := f.Row(t, v)
	if row.Phase != versionprocessing.PhaseConversion || row.Status != versionprocessing.StatusPending {
		t.Fatalf("row = %+v", row)
	}
}

func TestWorker_ConvertsWithDocling(t *testing.T) {
	url := os.Getenv("DOCLING_URL")
	if url == "" {
		t.Skip("DOCLING_URL not set")
	}
	client := docling.NewClient(docling.Config{BaseURL: url, PollInterval: 500 * time.Millisecond})
	pingCtx, pingCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer pingCancel()
	if err := client.Ping(pingCtx); err != nil {
		t.Skipf("docling unavailable: %v", err)
	}
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	broker, err := events.Open(ctx, config.BrokerConfig{Host: "127.0.0.1", Port: 5672, Username: "archio", Password: "rabbitmq_local_password"})
	if err != nil {
		t.Skipf("rabbitmq unavailable: %v", err)
	}
	t.Cleanup(func() { _ = broker.Close() })

	blobs, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sample, err := os.Open("../processing/docling/testdata/sample.pdf")
	if err != nil {
		t.Fatal(err)
	}
	defer sample.Close()
	key := testutil.Unique("blob")
	size, sum, err := blobs.Put(ctx, key, sample)
	if err != nil {
		t.Fatal(err)
	}
	o := f.Client.Object.Create().SetIdentifier("docs/sample.pdf").SetBucket(f.Bucket).SaveX(ctx)
	v := f.Client.ObjectVersion.Create().SetObject(o).SetSize(size).SetChecksumSha256(sum).
		SetContentType("application/pdf").SetStorageKey(key).SaveX(ctx)
	f.WithRow(t, v, versionprocessing.StatusPending, 0, nil)

	prefix := "test." + uuid.NewString()[:8] + "."
	topo := events.NewTopology([]time.Duration{100 * time.Millisecond})
	topo.Prefix, topo.EntryKey = prefix, prefix+events.ObjectVersionCreated
	t.Cleanup(func() { deleteTopology(t, broker, topo) })

	pipeline := NewPipeline(f.Client, PipelineOptions{Phases: withFakeEmbedding(defaultPhases(f.Client, blobs, client, nil, 1, chunkquality.DefaultConfig())), MaxAttempts: topo.MaxAttempts(), LeaseTTL: 3 * time.Minute, Logger: quietLogger()})
	consumer, err := events.NewConsumer(broker, pipeline, events.ConsumerOptions{Concurrency: 2, HandlerTimeout: 3 * time.Minute, Logger: quietLogger(), Topology: topo})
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
	if err := publisher.Publish(ctx, topo.EntryKey, f.Event(v)); err != nil {
		t.Fatal(err)
	}
	for f.Row(t, v).Status != versionprocessing.StatusCompleted {
		select {
		case <-ctx.Done():
			t.Fatalf("row = %+v, want completed", f.Row(t, v))
		case <-time.After(250 * time.Millisecond):
		}
	}
	if row := f.Row(t, v); row.Phase != versionprocessing.PhaseIndexing {
		t.Fatalf("phase = %s", row.Phase)
	}
	if md := v.QueryContent().OnlyX(ctx).Markdown; md == "" {
		t.Fatal("empty markdown")
	}
	if n := v.QueryChunks().CountX(ctx); n < 1 {
		t.Fatalf("chunks = %d", n)
	}
	if n := v.QueryChunks().Where(chunk.QualityIsNil()).CountX(ctx); n != 0 {
		t.Fatalf("%d chunks not assessed by the quality phase", n)
	}
}

// withFakeEmbedding swaps the embedding phase for a no-op so the docling test
// does not need an embeddings server.
func withFakeEmbedding(m map[events.Phase]processing.Phase) map[events.Phase]processing.Phase {
	m[events.PhaseEmbedding] = &fakePhase{}
	return m
}
