package search

import (
	"encoding/json"
	"math"
	"os"
	"sort"
	"testing"

	"archio/internal/textindex"
	"github.com/google/uuid"
)

type meetingFixture struct {
	Query       string    `json:"query"`
	QueryVector []float32 `json:"queryVector"`
	Chunks      []struct {
		Text     string    `json:"text"`
		Relevant bool      `json:"relevant"`
		Vector   []float32 `json:"vector"`
	} `json:"chunks"`
}

func loadMeetingFixture(t testing.TB) meetingFixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/meeting_case.json")
	if err != nil {
		t.Fatal(err)
	}
	var f meetingFixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	return dot / math.Sqrt(na*nb)
}

func TestRerank_MeetingCase(t *testing.T) {
	f := loadMeetingFixture(t)
	stats := textindex.Stats{DF: map[string]int{}}
	cands := make([]candidate, len(f.Chunks))
	relevant := -1
	for i, c := range f.Chunks {
		terms := textindex.Terms(c.Text)
		tf := textindex.Count(terms)
		for term := range tf {
			stats.DF[term]++
		}
		stats.Chunks++
		stats.Terms += int64(len(terms))
		cands[i] = candidate{
			hit: Hit{ChunkID: i + 1, ChunkPosition: i, VersionID: uuid.UUID{byte(i)}, Score: cosine(f.QueryVector, c.Vector)},
			doc: textindex.Doc{Len: len(terms), TF: tf},
		}
		if c.Relevant {
			relevant = i + 1
		}
	}
	byCos := append([]candidate(nil), cands...)
	sort.Slice(byCos, func(i, j int) bool { return byCos[i].hit.Score > byCos[j].hit.Score })
	order := []int{}
	for _, c := range byCos {
		order = append(order, c.hit.ChunkID)
	}
	t.Logf("cosine-only order (chunk ids): %v, relevant = %d", order, relevant)

	got := rerank(cands, stats, textindex.Terms(f.Query), 0.3)
	if got[0].ChunkID != relevant {
		t.Fatalf("first hit = chunk %d, want relevant chunk %d", got[0].ChunkID, relevant)
	}
	// Cosine alone already ranks it first here; re-ranking must widen the
	// margin over the runner-up (the junk chunk "Ö i").
	cosMargin := byCos[0].hit.Score - byCos[1].hit.Score
	if m := got[0].RerankScore - got[1].RerankScore; m <= cosMargin {
		t.Fatalf("rerank margin %v, want > cosine margin %v", m, cosMargin)
	}
	for i, h := range got {
		if h.Rank != i+1 {
			t.Fatalf("hit %d rank %d", i, h.Rank)
		}
	}
}

func TestRerank_NoQueryTermInPool(t *testing.T) {
	cands := []candidate{
		{hit: Hit{ChunkID: 1, Score: 0.5}, doc: textindex.Doc{Len: 3}},
		{hit: Hit{ChunkID: 2, Score: 0.9}, doc: textindex.Doc{Len: 3}},
	}
	got := rerank(cands, textindex.Stats{Chunks: 2, Terms: 6, DF: map[string]int{}}, []string{"absent"}, 0.3)
	if got[0].ChunkID != 2 || got[1].ChunkID != 1 {
		t.Fatalf("order %d,%d, want cosine order 2,1", got[0].ChunkID, got[1].ChunkID)
	}
	for _, h := range got {
		if h.LexicalScore != 0 || math.Abs(h.RerankScore-0.7*h.Score) > 1e-12 {
			t.Fatalf("hit %+v: want lexical 0, rerank 0.7*cosine", h)
		}
	}
}

func TestRerank_TieBreak(t *testing.T) {
	a, b := uuid.UUID{1}, uuid.UUID{2}
	cands := []candidate{
		{hit: Hit{ChunkID: 1, VersionID: b, ChunkPosition: 0, Score: 0.8}},
		{hit: Hit{ChunkID: 2, VersionID: a, ChunkPosition: 1, Score: 0.8}},
		{hit: Hit{ChunkID: 3, VersionID: a, ChunkPosition: 0, Score: 0.8}},
	}
	got := rerank(cands, textindex.Stats{}, []string{"x"}, 0.3)
	if got[0].ChunkID != 3 || got[1].ChunkID != 2 || got[2].ChunkID != 1 {
		t.Fatalf("order %d,%d,%d, want 3,2,1", got[0].ChunkID, got[1].ChunkID, got[2].ChunkID)
	}
}
