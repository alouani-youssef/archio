package textindex_test

import (
	"context"
	"testing"

	"archio/internal/embeddings"
	"archio/internal/ent"
	"archio/internal/ent/bucketterm"
	"archio/internal/ent/chunk"
	"archio/internal/ent/chunkterm"
	"archio/internal/ent/objectversion"
	"archio/internal/testutil"
	"archio/internal/textindex"
	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
)

// seedVersion creates a version in f's bucket with one searchable chunk per text.
func seedVersion(t testing.TB, f *testutil.Fixture, texts ...string) (*ent.ObjectVersion, []textindex.Chunk) {
	t.Helper()
	ctx := context.Background()
	v := f.Version(t.(*testing.T), f.Bucket, testutil.Unique("sum"), 1)
	vec := pgvector.NewVector(make([]float32, embeddings.Dimensions))
	var out []textindex.Chunk
	for i, s := range texts {
		c := f.Client.Chunk.Create().SetVersionID(v.ID).SetPosition(i).SetContent(s).
			SetQuality(chunk.QualityAccepted).SetEmbedding(&vec).SaveX(ctx)
		out = append(out, textindex.Chunk{ID: c.ID, Content: s})
	}
	return v, out
}

// inTx runs fn in a transaction and commits it.
func inTx(t testing.TB, client *ent.Client, fn func(tx *ent.Tx) error) {
	t.Helper()
	ctx := context.Background()
	tx, err := client.Tx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func dfs(t testing.TB, f *testutil.Fixture) map[string]int {
	t.Helper()
	rows := f.Client.BucketTerm.Query().Where(bucketterm.BucketID(f.Bucket.ID)).AllX(context.Background())
	m := map[string]int{}
	for _, r := range rows {
		m[r.Term] = r.Df
	}
	return m
}

func stats(t testing.TB, f *testutil.Fixture) (int, int64) {
	t.Helper()
	s, err := textindex.LoadStats(context.Background(), f.Client, f.Bucket.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s.Chunks, s.Terms
}

func verify(t testing.TB, f *testutil.Fixture) {
	t.Helper()
	if err := textindex.Verify(context.Background(), f.Client, f.Bucket.ID); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func index(t testing.TB, f *testutil.Fixture, chunks []textindex.Chunk) {
	t.Helper()
	inTx(t, f.Client, func(tx *ent.Tx) error { return textindex.Index(context.Background(), tx, f.Bucket.ID, chunks) })
}

func unindex(t testing.TB, f *testutil.Fixture, ids ...uuid.UUID) {
	t.Helper()
	inTx(t, f.Client, func(tx *ent.Tx) error { return textindex.Unindex(context.Background(), tx, f.Bucket.ID, ids) })
}

func TestIndex_Counts(t *testing.T) {
	f := testutil.NewFixture(t)
	v, chunks := seedVersion(t, f, "meeting agenda meeting", "agenda review")
	index(t, f, chunks)

	want := map[string]int{"meeting": 1, "agenda": 2, "review": 1}
	if got := dfs(t, f); len(got) != 3 || got["meeting"] != 1 || got["agenda"] != 2 || got["review"] != 1 {
		t.Fatalf("df = %v, want %v", got, want)
	}
	if n, terms := stats(t, f); n != 2 || terms != 5 {
		t.Fatalf("stats = %d/%d, want 2/5", n, terms)
	}
	rows := f.Client.Chunk.Query().Where(chunk.HasVersionWith(objectversion.ID(v.ID))).Order(ent.Asc(chunk.FieldPosition)).AllX(context.Background())
	if rows[0].TermCount == nil || *rows[0].TermCount != 3 || rows[1].TermCount == nil || *rows[1].TermCount != 2 {
		t.Fatalf("term_count = %v, %v, want 3, 2", rows[0].TermCount, rows[1].TermCount)
	}
	ct := f.Client.ChunkTerm.Query().Where(chunkterm.ChunkID(chunks[0].ID), chunkterm.Term("meeting")).OnlyX(context.Background())
	if ct.Tf != 2 {
		t.Fatalf("tf(meeting) = %d, want 2", ct.Tf)
	}
	verify(t, f)
}

func TestUnindex_RestoresZero(t *testing.T) {
	f := testutil.NewFixture(t)
	v, chunks := seedVersion(t, f, "meeting agenda meeting", "agenda review")
	index(t, f, chunks)
	unindex(t, f, v.ID)

	if got := dfs(t, f); len(got) != 0 {
		t.Fatalf("df = %v, want none", got)
	}
	if n, terms := stats(t, f); n != 0 || terms != 0 {
		t.Fatalf("stats = %d/%d, want 0/0", n, terms)
	}
	if n := f.Client.ChunkTerm.Query().Where(chunkterm.ChunkIDIn(chunks[0].ID, chunks[1].ID)).CountX(context.Background()); n != 0 {
		t.Fatalf("%d chunk_terms left", n)
	}
	if n := f.Client.Chunk.Query().Where(chunk.HasVersionWith(objectversion.ID(v.ID)), chunk.TermCountNotNil()).CountX(context.Background()); n != 0 {
		t.Fatalf("%d chunks keep term_count", n)
	}
	verify(t, f)
}

func TestUnindex_NothingIndexedIsNoop(t *testing.T) {
	f := testutil.NewFixture(t)
	v, _ := seedVersion(t, f, "meeting")
	unindex(t, f, v.ID)
	if n, terms := stats(t, f); n != 0 || terms != 0 {
		t.Fatalf("stats = %d/%d, want 0/0", n, terms)
	}
	verify(t, f)
}

func TestIndex_ZeroTermChunk(t *testing.T) {
	f := testutil.NewFixture(t)
	v, chunks := seedVersion(t, f, "the and")
	index(t, f, chunks)
	if n, terms := stats(t, f); n != 1 || terms != 0 {
		t.Fatalf("stats = %d/%d, want 1/0", n, terms)
	}
	c := f.Client.Chunk.Query().Where(chunk.HasVersionWith(objectversion.ID(v.ID))).OnlyX(context.Background())
	if c.TermCount == nil || *c.TermCount != 0 {
		t.Fatalf("term_count = %v, want 0", c.TermCount)
	}
	verify(t, f)
}

func TestIndex_TwoVersionsShareTerms(t *testing.T) {
	f := testutil.NewFixture(t)
	v1, c1 := seedVersion(t, f, "meeting agenda")
	_, c2 := seedVersion(t, f, "meeting notes")
	index(t, f, c1)
	index(t, f, c2)
	if got := dfs(t, f); got["meeting"] != 2 {
		t.Fatalf("df(meeting) = %d, want 2", got["meeting"])
	}
	unindex(t, f, v1.ID)
	got := dfs(t, f)
	if len(got) != 2 || got["meeting"] != 1 || got["notes"] != 1 {
		t.Fatalf("df = %v, want meeting:1 notes:1", got)
	}
	if n, terms := stats(t, f); n != 1 || terms != 2 {
		t.Fatalf("stats = %d/%d, want 1/2", n, terms)
	}
	verify(t, f)
}

func TestVerify_DetectsDrift(t *testing.T) {
	f := testutil.NewFixture(t)
	_, chunks := seedVersion(t, f, "meeting agenda")
	index(t, f, chunks)
	f.Client.BucketTerm.Update().Where(bucketterm.BucketID(f.Bucket.ID), bucketterm.Term("meeting")).AddDf(1).ExecX(context.Background())
	if err := textindex.Verify(context.Background(), f.Client, f.Bucket.ID); err == nil {
		t.Fatal("Verify = nil, want a drift error")
	}
}

func TestLoadStatsAndDocs(t *testing.T) {
	f := testutil.NewFixture(t)
	_, chunks := seedVersion(t, f, "meeting agenda meeting", "agenda review")
	index(t, f, chunks)
	ctx := context.Background()

	s, err := textindex.LoadStats(ctx, f.Client, f.Bucket.ID, []string{"meeting", "absent"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Chunks != 2 || s.Terms != 5 || len(s.DF) != 1 || s.DF["meeting"] != 1 {
		t.Fatalf("stats = %+v", s)
	}
	docs, err := textindex.LoadDocs(ctx, f.Client, []int{chunks[0].ID, chunks[1].ID}, []string{"meeting", "absent"})
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 || docs[chunks[0].ID]["meeting"] != 2 {
		t.Fatalf("docs = %v", docs)
	}
}

func TestIndex_OtherBucketUntouched(t *testing.T) {
	f := testutil.NewFixture(t)
	other := &testutil.Fixture{Client: f.Client, Bucket: f.OtherBucket(t)}
	_, c1 := seedVersion(t, f, "meeting")
	_, c2 := seedVersion(t, other, "meeting")
	index(t, f, c1)
	index(t, other, c2)
	if got := dfs(t, f); got["meeting"] != 1 {
		t.Fatalf("df(meeting) = %d, want 1 (per bucket)", got["meeting"])
	}
	verify(t, f)
	verify(t, other)
}

func TestVerify_DetectsUnsearchableIndexedChunk(t *testing.T) {
	f := testutil.NewFixture(t)
	_, chunks := seedVersion(t, f, "meeting agenda")
	index(t, f, chunks)
	f.Client.Chunk.UpdateOneID(chunks[0].ID).SetQuality(chunk.QualityRejected).ClearEmbedding().ExecX(context.Background())
	if err := textindex.Verify(context.Background(), f.Client, f.Bucket.ID); err == nil {
		t.Fatal("Verify = nil, want an error for an indexed chunk that is no longer searchable")
	}
}
