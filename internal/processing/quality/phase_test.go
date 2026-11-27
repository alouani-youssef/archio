package quality_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"archio/internal/chunkquality"
	"archio/internal/embeddings"
	"archio/internal/ent"
	"archio/internal/ent/chunk"
	"archio/internal/ent/objectversion"
	"archio/internal/processing"
	"archio/internal/processing/indexing"
	"archio/internal/processing/quality"
	"archio/internal/testutil"
	"archio/internal/textindex"
	"github.com/pgvector/pgvector-go"
)

var paragraph = strings.Repeat("Archio stores every upload as an immutable version and converts documents into searchable passages. ", 2)

func seed(t *testing.T, f *testutil.Fixture, contents ...string) *ent.ObjectVersion {
	t.Helper()
	v := f.Version(t, f.Bucket, testutil.Unique("sum"), 1)
	creates := make([]*ent.ChunkCreate, len(contents))
	for i, c := range contents {
		creates[i] = f.Client.Chunk.Create().SetVersionID(v.ID).SetPosition(i).SetContent(c)
	}
	for start := 0; start < len(creates); start += 500 {
		f.Client.Chunk.CreateBulk(creates[start:min(start+500, len(creates))]...).ExecX(context.Background())
	}
	return v
}

func chunks(t *testing.T, f *testutil.Fixture, v *ent.ObjectVersion) []*ent.Chunk {
	t.Helper()
	return f.Client.Chunk.Query().Where(chunk.HasVersionWith(objectversion.ID(v.ID))).
		Order(ent.Asc(chunk.FieldPosition)).AllX(context.Background())
}

func run(t *testing.T, f *testutil.Fixture, cfg chunkquality.Config, v *ent.ObjectVersion) {
	t.Helper()
	out, err := quality.NewPhase(f.Client, cfg).Run(context.Background(), v, f.Event(v))
	if err != nil || out != (processing.PhaseOutcome{}) {
		t.Fatalf("run: outcome %+v, err %v", out, err)
	}
}

func TestQualityPhase_WritesVerdicts(t *testing.T) {
	f := testutil.NewFixture(t)
	v := seed(t, f, "Ö i", paragraph, "Page 3 of 12", "Page 4 of 12", "Page 5 of 12")
	run(t, f, chunkquality.DefaultConfig(), v)

	got := chunks(t, f, v)
	want := []chunk.Quality{chunk.QualityRejected, chunk.QualityAccepted, chunk.QualityRejected, chunk.QualityRejected, chunk.QualityRejected}
	for i, c := range got {
		if c.Position != i || c.Quality == nil || *c.Quality != want[i] {
			t.Fatalf("chunk %d: position %d quality %v, want %s", i, c.Position, c.Quality, want[i])
		}
	}
	wantReasons := []chunkquality.Reason{
		{Rule: quality.RuleMinChars, Verdict: chunkquality.Rejected, Value: 2, Threshold: 30},
		{Rule: quality.RuleMinTokens, Verdict: chunkquality.Rejected, Value: 2, Threshold: 5},
	}
	if !reflect.DeepEqual(got[0].QualityReasons, wantReasons) {
		t.Fatalf("reasons: %+v", got[0].QualityReasons)
	}
	if len(got[1].QualityReasons) != 0 {
		t.Fatalf("accepted chunk has reasons: %+v", got[1].QualityReasons)
	}
	if r := got[2].QualityReasons; len(r) != 3 || r[2].Rule != quality.RuleRepeated || r[2].Value != 3 {
		t.Fatalf("footer reasons: %+v", r)
	}
}

func TestQualityPhase_RerunIdentical(t *testing.T) {
	f := testutil.NewFixture(t)
	v := seed(t, f, "Ö i", paragraph, "2024-01-05")
	run(t, f, chunkquality.DefaultConfig(), v)
	first := chunks(t, f, v)
	run(t, f, chunkquality.DefaultConfig(), v)
	second := chunks(t, f, v)
	for i := range first {
		if !reflect.DeepEqual(first[i].Quality, second[i].Quality) || !reflect.DeepEqual(first[i].QualityReasons, second[i].QualityReasons) {
			t.Fatalf("chunk %d differs: %+v vs %+v", i, first[i], second[i])
		}
	}
}

func TestQualityPhase_StricterRerunClearsEmbedding(t *testing.T) {
	f := testutil.NewFixture(t)
	v := seed(t, f, paragraph, paragraph+" Again.")
	run(t, f, chunkquality.DefaultConfig(), v)
	vec := pgvector.NewVector(make([]float32, embeddings.Dimensions))
	f.Client.Chunk.Update().Where(chunk.HasVersionWith(objectversion.ID(v.ID))).SetEmbedding(&vec).ExecX(context.Background())

	strict := chunkquality.DefaultConfig()
	strict.MinChars = 500
	run(t, f, strict, v)
	for i, c := range chunks(t, f, v) {
		if *c.Quality != chunk.QualityRejected || c.Embedding != nil {
			t.Fatalf("chunk %d: quality %s, embedding set %v", i, *c.Quality, c.Embedding != nil)
		}
	}
}

func TestQualityPhase_NoChunks(t *testing.T) {
	f := testutil.NewFixture(t)
	run(t, f, chunkquality.DefaultConfig(), seed(t, f))
}

func TestQualityPhase_AllRejected(t *testing.T) {
	f := testutil.NewFixture(t)
	v := seed(t, f, "Ö i", "2024-01-05", "12:00")
	run(t, f, chunkquality.DefaultConfig(), v)
	for i, c := range chunks(t, f, v) {
		if *c.Quality != chunk.QualityRejected {
			t.Fatalf("chunk %d: %s", i, *c.Quality)
		}
	}
}

func TestQualityPhase_ManyChunks(t *testing.T) {
	f := testutil.NewFixture(t)
	contents := make([]string, 1200)
	for i := range contents {
		if i%2 == 0 {
			contents[i] = fmt.Sprintf("%s%s Section %d.", paragraph, paragraph, i) // over 200 chars: not "repeated"
		} else {
			contents[i] = fmt.Sprintf("Page %d of 1200", i)
		}
	}
	v := seed(t, f, contents...)
	run(t, f, chunkquality.DefaultConfig(), v)
	for i, c := range chunks(t, f, v) {
		want := chunk.QualityAccepted
		if i%2 == 1 {
			want = chunk.QualityRejected
		}
		if c.Quality == nil || *c.Quality != want {
			t.Fatalf("chunk %d: %v, want %s", i, c.Quality, want)
		}
	}
}

func TestQualityPhase_RerunUnindexes(t *testing.T) {
	f := testutil.NewFixture(t)
	ctx := context.Background()
	v := seed(t, f, paragraph)
	run(t, f, chunkquality.DefaultConfig(), v)
	vec := pgvector.NewVector(make([]float32, embeddings.Dimensions))
	f.Client.Chunk.Update().Where(chunk.HasVersionWith(objectversion.ID(v.ID))).SetEmbedding(&vec).ExecX(ctx)
	if _, err := indexing.New(f.Client).Run(ctx, v, f.Event(v)); err != nil {
		t.Fatal(err)
	}
	strict := chunkquality.DefaultConfig()
	strict.MinChars = 5000
	run(t, f, strict, v)
	s, err := textindex.LoadStats(ctx, f.Client, f.Bucket.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.Chunks != 0 || s.Terms != 0 {
		t.Fatalf("stats after stricter rerun = %d/%d, want 0/0", s.Chunks, s.Terms)
	}
	if err := textindex.Verify(ctx, f.Client, f.Bucket.ID); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}
