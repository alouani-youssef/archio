package indexing_test

import (
	"context"
	"sync"
	"testing"

	"archio/internal/embeddings"
	"archio/internal/ent"
	"archio/internal/ent/bucketterm"
	"archio/internal/ent/chunk"
	"archio/internal/processing"
	"archio/internal/processing/indexing"
	"archio/internal/testutil"
	"archio/internal/textindex"
	"github.com/pgvector/pgvector-go"
)

type seedChunk struct {
	text     string
	quality  chunk.Quality
	embedded bool
}

func seed(t *testing.T, f *testutil.Fixture, chunks ...seedChunk) *ent.ObjectVersion {
	t.Helper()
	ctx := context.Background()
	v := f.Version(t, f.Bucket, testutil.Unique("sum"), 1)
	vec := pgvector.NewVector(make([]float32, embeddings.Dimensions))
	for i, c := range chunks {
		b := f.Client.Chunk.Create().SetVersionID(v.ID).SetPosition(i).SetContent(c.text).SetQuality(c.quality)
		if c.embedded {
			b = b.SetEmbedding(&vec)
		}
		b.ExecX(ctx)
	}
	return v
}

func run(t *testing.T, f *testutil.Fixture, v *ent.ObjectVersion) {
	t.Helper()
	out, err := indexing.New(f.Client).Run(context.Background(), v, f.Event(v))
	if err != nil {
		t.Fatal(err)
	}
	if out != (processing.PhaseOutcome{}) {
		t.Fatalf("outcome = %+v, want zero", out)
	}
}

type counts struct {
	df     map[string]int
	chunks int
	terms  int64
}

func load(t *testing.T, f *testutil.Fixture) counts {
	t.Helper()
	ctx := context.Background()
	c := counts{df: map[string]int{}}
	for _, r := range f.Client.BucketTerm.Query().Where(bucketterm.BucketID(f.Bucket.ID)).AllX(ctx) {
		c.df[r.Term] = r.Df
	}
	s, err := textindex.LoadStats(ctx, f.Client, f.Bucket.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.chunks, c.terms = s.Chunks, s.Terms
	if err := textindex.Verify(ctx, f.Client, f.Bucket.ID); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	return c
}

func TestIndexingPhase_IndexesSearchableOnly(t *testing.T) {
	f := testutil.NewFixture(t)
	v := seed(t, f,
		seedChunk{"meeting agenda", chunk.QualityAccepted, true},
		seedChunk{"meeting notes", chunk.QualityFlagged, true},
		seedChunk{"rejected junk", chunk.QualityRejected, false},
	)
	run(t, f, v)
	c := load(t, f)
	if c.chunks != 2 || c.terms != 4 || c.df["meeting"] != 2 || c.df["rejected"] != 0 || c.df["junk"] != 0 {
		t.Fatalf("counts = %+v, want 2 chunks, 4 terms, df(meeting)=2, no rejected terms", c)
	}
}

func TestIndexingPhase_RerunIdentical(t *testing.T) {
	f := testutil.NewFixture(t)
	v := seed(t, f, seedChunk{"meeting agenda meeting", chunk.QualityAccepted, true})
	run(t, f, v)
	first := load(t, f)
	run(t, f, v)
	second := load(t, f)
	if first.chunks != second.chunks || first.terms != second.terms || len(first.df) != len(second.df) {
		t.Fatalf("rerun changed counts: %+v then %+v", first, second)
	}
	for term, df := range first.df {
		if second.df[term] != df {
			t.Fatalf("df(%s): %d then %d", term, df, second.df[term])
		}
	}
}

func TestIndexingPhase_Concurrent(t *testing.T) {
	f := testutil.NewFixture(t)
	var vs []*ent.ObjectVersion
	for range 6 {
		vs = append(vs, seed(t, f,
			seedChunk{"meeting agenda review budget", chunk.QualityAccepted, true},
			seedChunk{"budget meeting minutes", chunk.QualityAccepted, true}))
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(vs))
	for _, v := range vs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := indexing.New(f.Client).Run(context.Background(), v, f.Event(v)); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	c := load(t, f)
	if c.chunks != 12 || c.terms != 42 || c.df["meeting"] != 12 || c.df["agenda"] != 6 {
		t.Fatalf("counts = %+v, want 12 chunks, 42 terms, df(meeting)=12, df(agenda)=6", c)
	}
}

func TestIndexingPhase_NoChunks(t *testing.T) {
	f := testutil.NewFixture(t)
	v := seed(t, f)
	run(t, f, v)
	if c := load(t, f); c.chunks != 0 || len(c.df) != 0 {
		t.Fatalf("counts = %+v, want none", c)
	}
}
