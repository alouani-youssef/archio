package embedding_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"archio/internal/embeddings"
	"archio/internal/ent"
	"archio/internal/ent/chunk"
	"archio/internal/ent/objectversion"
	"archio/internal/processing"
	"archio/internal/processing/embedding"
	"archio/internal/testutil"
	"github.com/pgvector/pgvector-go"
)

// fakeEmbedder records the texts it is asked for and fails on a chosen call.
type fakeEmbedder struct {
	calls  [][]string
	failOn int // 1-based call number that fails; 0 never fails
	err    error
}

func (f *fakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	f.calls = append(f.calls, slices.Clone(texts))
	if f.failOn != 0 && len(f.calls) == f.failOn {
		return nil, f.err
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		v := make([]float32, embeddings.Dimensions)
		v[0] = 1
		out[i] = v
	}
	return out, nil
}

func seed(t *testing.T, f *testutil.Fixture, contents ...string) *ent.ObjectVersion {
	t.Helper()
	v := f.Version(t, f.Bucket, testutil.Unique("sum"), 1)
	for i, c := range contents {
		f.Client.Chunk.Create().SetVersionID(v.ID).SetPosition(i).SetContent(c).SetQuality(chunk.QualityAccepted).SaveX(context.Background())
	}
	return v
}

// seedWithQuality creates one chunk per quality; a nil quality is unassessed.
func seedWithQuality(t *testing.T, f *testutil.Fixture, qualities ...*chunk.Quality) *ent.ObjectVersion {
	t.Helper()
	v := f.Version(t, f.Bucket, testutil.Unique("sum"), 1)
	for i, q := range qualities {
		f.Client.Chunk.Create().SetVersionID(v.ID).SetPosition(i).SetContent(fmt.Sprintf("c%d", i)).
			SetNillableQuality(q).SaveX(context.Background())
	}
	return v
}

func TestEmbedding_SkipsRejectedAndUnassessed(t *testing.T) {
	f := testutil.NewFixture(t)
	q := func(v chunk.Quality) *chunk.Quality { return &v }
	v := seedWithQuality(t, f, q(chunk.QualityAccepted), q(chunk.QualityFlagged), q(chunk.QualityRejected), nil)
	emb := &fakeEmbedder{}
	if _, err := embedding.New(f.Client, emb, 32).Run(context.Background(), v, f.Event(v)); err != nil {
		t.Fatal(err)
	}
	var sent []string
	for _, c := range emb.calls {
		sent = append(sent, c...)
	}
	if !slices.Equal(sent, []string{"c0", "c1"}) {
		t.Fatalf("embedded %v, want [c0 c1]", sent)
	}
	rows := f.Client.Chunk.Query().Where(chunk.HasVersionWith(objectversion.ID(v.ID))).Order(ent.Asc(chunk.FieldPosition)).AllX(context.Background())
	for i, r := range rows {
		if (r.Embedding != nil) != (i < 2) {
			t.Fatalf("chunk %d: embedding set %v", i, r.Embedding != nil)
		}
	}
}

func nullCount(t *testing.T, f *testutil.Fixture, v *ent.ObjectVersion) int {
	t.Helper()
	return f.Client.Chunk.Query().Where(chunk.HasVersionWith(objectversion.ID(v.ID)), chunk.EmbeddingIsNil()).CountX(context.Background())
}

// EMBEDDINGS_BATCH is the write-batch size and may exceed TEI's request
// limit: the client splits each write batch into requests of at most 32.
func TestEmbedding_WriteBatchLargerThanServerLimit(t *testing.T) {
	f := testutil.NewFixture(t)
	ctx := context.Background()
	var mu sync.Mutex
	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Inputs []string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		mu.Lock()
		sizes = append(sizes, len(req.Inputs))
		mu.Unlock()
		if len(req.Inputs) > 32 {
			http.Error(w, "batch size too large", http.StatusUnprocessableEntity)
			return
		}
		out := make([][]float32, len(req.Inputs))
		for i := range out {
			out[i] = make([]float32, embeddings.Dimensions)
			out[i][0] = 1
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	contents := make([]string, 40)
	for i := range contents {
		contents[i] = fmt.Sprintf("chunk %d", i)
	}
	v := seed(t, f, contents...)
	client := embeddings.New(embeddings.Config{BaseURL: srv.URL, BatchSize: 100})
	if _, err := embedding.New(f.Client, client, 100).Run(ctx, v, f.Event(v)); err != nil {
		t.Fatal(err)
	}
	if n := nullCount(t, f, v); n != 0 {
		t.Fatalf("null chunks = %d, want 0", n)
	}
	if !slices.Equal(sizes, []int{32, 8}) {
		t.Fatalf("request sizes = %v, want [32 8]", sizes)
	}
}

func TestEmbedding_FillsNullOnly(t *testing.T) {
	f := testutil.NewFixture(t)
	ctx := context.Background()
	v := seed(t, f, "zero", "one", "two")
	pre := pgvector.NewVector(make([]float32, embeddings.Dimensions))
	f.Client.Chunk.Update().Where(chunk.HasVersionWith(objectversion.ID(v.ID)), chunk.Position(1)).SetEmbedding(&pre).ExecX(ctx)

	fake := &fakeEmbedder{}
	if _, err := embedding.New(f.Client, fake, 10).Run(ctx, v, f.Event(v)); err != nil {
		t.Fatal(err)
	}
	if len(fake.calls) != 1 || !slices.Equal(fake.calls[0], []string{"zero", "two"}) {
		t.Fatalf("calls = %v, want one call with [zero two]", fake.calls)
	}
	if n := nullCount(t, f, v); n != 0 {
		t.Fatalf("null chunks = %d, want 0", n)
	}
}

func TestEmbedding_PartialFailureThenRerun(t *testing.T) {
	f := testutil.NewFixture(t)
	ctx := context.Background()
	v := seed(t, f, "a", "b", "c")

	boom := errors.New("boom")
	failing := &fakeEmbedder{failOn: 2, err: boom}
	// The embedder is called once per write batch so a failure leaves earlier batches written.
	if _, err := embedding.New(f.Client, failing, 1).Run(ctx, v, f.Event(v)); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if n := nullCount(t, f, v); n != 2 {
		t.Fatalf("null chunks after failure = %d, want 2", n)
	}

	fake := &fakeEmbedder{}
	if _, err := embedding.New(f.Client, fake, 1).Run(ctx, v, f.Event(v)); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(fake.calls); got != "[[b] [c]]" {
		t.Fatalf("rerun calls = %s", got)
	}
	if n := nullCount(t, f, v); n != 0 {
		t.Fatalf("null chunks after rerun = %d", n)
	}
}

func TestEmbedding_ZeroChunks(t *testing.T) {
	f := testutil.NewFixture(t)
	v := seed(t, f)
	fake := &fakeEmbedder{}
	if _, err := embedding.New(f.Client, fake, 10).Run(context.Background(), v, f.Event(v)); err != nil {
		t.Fatal(err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("calls = %v, want none", fake.calls)
	}
}

func TestEmbedding_UnavailableIsReleased(t *testing.T) {
	f := testutil.NewFixture(t)
	v := seed(t, f, "a")
	fake := &fakeEmbedder{failOn: 1, err: embeddings.ErrUnavailable}
	_, err := embedding.New(f.Client, fake, 10).Run(context.Background(), v, f.Event(v))
	if !errors.Is(err, processing.ErrUnavailable) {
		t.Fatalf("err = %v, want processing.ErrUnavailable", err)
	}
}
