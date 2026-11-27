package search

// Use cases showing what the chunk quality filter changes in search results.
// Each case stores the same content twice: once as it would be stored without
// the filter (every chunk accepted and embedded) and once with the verdicts
// of the real rules (quality.Assess with the default settings), then runs the
// same query against both.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"archio/internal/chunkquality"
	"archio/internal/embeddings"
	"archio/internal/ent"
	entchunk "archio/internal/ent/chunk"
	"archio/internal/ent/versionprocessing"
	"archio/internal/processing/quality"
	"archio/internal/testutil"
)

type fixtureChunk struct {
	text string
	vec  []float32
}

// weighted is the unit vector w*unit(i) + sqrt(1-w²)*unit(j): its score
// against query e<i> is w.
func weighted(i, j int, w float64) []float32 {
	v := make([]float32, embeddings.Dimensions)
	v[i] = float32(w)
	v[j] = float32(math.Sqrt(1 - w*w))
	return v
}

// seedVersion stores chunks as one completed version of a new object in b.
// Without the filter every chunk is accepted and embedded; with it, chunks
// get the real verdicts and only searchable ones are embedded.
func (e *searchEnv) seedVersion(b *ent.Bucket, chunks []fixtureChunk, withFilter bool) *ent.ObjectVersion {
	v := e.version(e.object(b, testutil.Unique("doc")), "application/pdf")
	e.proc(v, versionprocessing.StatusCompleted)
	inputs := make([]quality.Input, len(chunks))
	for i, c := range chunks {
		inputs[i] = quality.Input{Text: c.text}
	}
	verdicts := quality.Assess(chunkquality.DefaultConfig(), inputs)
	for i, c := range chunks {
		if !withFilter {
			e.chunk(v, i, c.text, c.vec)
			continue
		}
		q := entchunk.Quality(verdicts[i].Verdict)
		if verdicts[i].Verdict == chunkquality.Rejected {
			e.client.Chunk.Create().SetVersion(v).SetPosition(i).SetContent(c.text).
				SetQuality(q).SetQualityReasons(verdicts[i].Reasons).ExecX(context.Background())
			continue
		}
		e.chunkQ(v, i, c.text, c.vec, &q, verdicts[i].Reasons)
	}
	return v
}

// pair seeds the same versions into two buckets, without and with the
// filter, and returns the search keys of both.
func (e *searchEnv) pair(versions ...[]fixtureChunk) (without, with string) {
	b1, _, k1 := e.newBucket()
	b2, _, k2 := e.newBucket()
	for _, chunks := range versions {
		e.seedVersion(b1, chunks, false)
		e.seedVersion(b2, chunks, true)
	}
	return k1, k2
}

func (e *searchEnv) searchKey(key, query string) searchJSON {
	e.t.Helper()
	rec := e.raw(key, query)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("search %q = %d %s", query, rec.Code, rec.Body)
	}
	var out searchJSON
	decode(e.t, rec, &out)
	return out
}

var passages = []string{
	"The finance team reviews every supplier contract before the quarterly planning session begins.",
	"Archived invoices are kept in cold storage and restored on request within two working days.",
	"Each department owns its retention schedule and confirms it with the records office yearly.",
}

func TestQualityCase_FooterOutranksContent(t *testing.T) {
	e := setupSearch(t)
	doc := []fixtureChunk{
		{passages[0], weighted(1, 2, 0.8)},
		{"Page 1 of 12", unit(1)},
		{passages[1], weighted(1, 3, 0.7)},
		{"Page 2 of 12", unit(1)},
		{"Page 3 of 12", unit(1)},
		{passages[2], unit(4)},
		{"Page 4 of 12", unit(1)},
		{"Page 5 of 12", unit(1)},
	}
	without, with := e.pair(doc)

	before := contents(e.searchKey(without, "q=e1&limit=5"))
	if !strings.HasPrefix(before[0], "Page ") || slices.ContainsFunc(before, func(s string) bool { return !strings.HasPrefix(s, "Page ") }) {
		t.Fatalf("without the filter the top 5 should be footers: %v", before)
	}
	after := contents(e.searchKey(with, "q=e1&limit=5"))
	if slices.ContainsFunc(after, func(s string) bool { return strings.HasPrefix(s, "Page ") }) || after[0] != passages[0] {
		t.Fatalf("with the filter: %v", after)
	}
	t.Logf("top 5 without filter: %q", before)
	t.Logf("top 5 with filter:    %q", after)
}

func TestQualityCase_TimestampNoise(t *testing.T) {
	e := setupSearch(t)
	doc := []fixtureChunk{{"2024-01-05 10:45", unit(3)}, {passages[0], weighted(3, 4, 0.8)}, {passages[1], unit(5)}}
	without, with := e.pair(doc)
	if got := contents(e.searchKey(without, "q=e3")); got[0] != "2024-01-05 10:45" {
		t.Fatalf("without the filter: %v", got)
	}
	got := contents(e.searchKey(with, "q=e3"))
	if got[0] != passages[0] || slices.Contains(got, "2024-01-05 10:45") {
		t.Fatalf("with the filter: %v", got)
	}
}

func TestQualityCase_GroupByVersion(t *testing.T) {
	e := setupSearch(t)
	junky := []fixtureChunk{{"Ö i", unit(5)}, {passages[0], weighted(5, 6, 0.7)}}
	clean := []fixtureChunk{{passages[1], weighted(5, 7, 0.9)}, {passages[2], unit(8)}}
	without, with := e.pair(junky, clean)
	if got := contents(e.searchKey(without, "q=e5&groupBy=version")); !slices.Equal(got, []string{"Ö i", passages[1]}) {
		t.Fatalf("without the filter: %v", got)
	}
	// With the filter the junky version is represented by its best real
	// chunk, so it ranks by its content.
	if got := contents(e.searchKey(with, "q=e5&groupBy=version")); !slices.Equal(got, []string{passages[1], passages[0]}) {
		t.Fatalf("with the filter: %v", got)
	}
}

func TestQualityCase_FlaggedStaysSearchable(t *testing.T) {
	e := setupSearch(t)
	stopwordy := "there were those which would have been with them before this report"
	_, with := e.pair([]fixtureChunk{{stopwordy, unit(9)}, {passages[0], unit(10)}})
	r := e.searchKey(with, "q=e9")
	if len(r.Results) == 0 || r.Results[0].Chunk.Content != stopwordy {
		t.Fatalf("hits = %v", contents(r))
	}
	if q := r.Results[0].Chunk.Quality; q == nil || q.Verdict != "flagged" || q.Reasons[0].Rule != quality.RuleStopwordRatio {
		t.Fatalf("quality = %+v", q)
	}
}

func TestQualityCase_PrecisionAt5(t *testing.T) {
	e := setupSearch(t)
	teams := []string{"finance", "legal", "support", "design", "security"}
	items := []string{"supplier contract", "release note", "incident report", "budget draft", "access review"}
	queries := []int{10, 11, 12, 13, 14}
	relevant := map[string]int{} // text -> query it is relevant to
	var docs [3][]fixtureChunk
	noise := 100
	for qi, q := range queries {
		for r := range 5 {
			text := fmt.Sprintf("The %s team checks every %s before the planning session begins.", teams[qi], items[r])
			relevant[text] = q
			docs[r%3] = append(docs[r%3], fixtureChunk{text, weighted(q, noise, 0.9)})
			noise++
		}
		// Three junk chunks per query score higher than every relevant one.
		docs[0] = append(docs[0], fixtureChunk{fmt.Sprintf("Page %d of 40", qi), weighted(q, noise, 0.95)})
		docs[1] = append(docs[1], fixtureChunk{fmt.Sprintf("2024-01-%02d 10:4%d", qi+1, qi), weighted(q, noise+1, 0.95)})
		docs[2] = append(docs[2], fixtureChunk{[]string{"Ö i", "x y", "ii", "ñ o", "é"}[qi], weighted(q, noise+2, 0.95)})
		noise += 3
	}
	// Footers need three occurrences per version to count as repeated.
	docs[0] = append(docs[0], fixtureChunk{"Page 6 of 40", unit(300)}, fixtureChunk{"Page 7 of 40", unit(301)})
	without, with := e.pair(docs[0], docs[1], docs[2])

	precision := func(key string) float64 {
		sum := 0.0
		for _, q := range queries {
			hits := 0
			for _, c := range contents(e.searchKey(key, fmt.Sprintf("q=e%d&limit=5", q))) {
				if relevant[c] == q {
					hits++
				}
			}
			sum += float64(hits) / 5
		}
		return sum / float64(len(queries))
	}
	pWithout, pWith := precision(without), precision(with)
	t.Logf("precision@5 without filter = %.2f, with filter = %.2f", pWithout, pWith)
	if !(pWith > pWithout) || pWith != 1 {
		t.Fatalf("precision@5 without %.2f, with %.2f", pWithout, pWith)
	}
}

func TestQualityCase_TablesStaySearchable(t *testing.T) {
	e := setupSearch(t)
	table := strings.Repeat("Jan 2024 | 1,234 | 5,678 | 12.5%\n", 6)
	_, with := e.pair([]fixtureChunk{{table, unit(20)}, {"2024-01-05", weighted(20, 21, 0.95)}, {passages[0], unit(22)}})
	r := e.searchKey(with, "q=e20")
	if len(r.Results) == 0 || r.Results[0].Chunk.Content != table || slices.Contains(contents(r), "2024-01-05") {
		t.Fatalf("hits = %q", contents(r))
	}
	if q := r.Results[0].Chunk.Quality; q == nil || q.Verdict != "flagged" || q.Reasons[0].Rule != quality.RuleAlphaRatio {
		t.Fatalf("quality = %+v", q)
	}
}

// recordedEmbedder returns the recorded vector for the recorded query.
type recordedEmbedder struct{ vectors map[string][]float32 }

func (r recordedEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v, ok := r.vectors[t]
		if !ok {
			return nil, fmt.Errorf("no recorded vector for %q", t)
		}
		out[i] = v
	}
	return out, nil
}

// TestQualityCase_OwnerMeeting replays the owner's q=meeting search with
// vectors recorded from the embeddings server (testdata/meeting_case.json).
// Each chunk was the only text of its own upload, as in the owner's bucket.
func TestQualityCase_OwnerMeeting(t *testing.T) {
	raw, err := os.ReadFile("testdata/meeting_case.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Query       string    `json:"query"`
		QueryVector []float32 `json:"queryVector"`
		Chunks      []struct {
			Text     string    `json:"text"`
			Relevant bool      `json:"relevant"`
			Vector   []float32 `json:"vector"`
		} `json:"chunks"`
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	e := setupSearch(t)
	conn := testutil.OpenConn(t)
	mux := http.NewServeMux()
	RegisterRoutes(mux, Deps{Client: e.client, DB: conn.DB(), Embedder: recordedEmbedder{map[string][]float32{fx.Query: fx.QueryVector}},
		PublicBaseURL: testBaseURL}, keyAuth(e.client))
	e.h = mux

	var versions [][]fixtureChunk
	relevant := ""
	for _, c := range fx.Chunks {
		versions = append(versions, []fixtureChunk{{c.Text, c.Vector}})
		if c.Relevant {
			relevant = c.Text
		}
	}
	without, with := e.pair(versions...)
	q := "q=" + fx.Query

	if got := contents(e.searchKey(without, q+"&minScore=0")); len(got) < 2 || got[0] != relevant || got[1] != "Ö i" {
		t.Fatalf("without the filter: %q", got)
	}
	got := e.searchKey(with, q+"&minScore=0")
	if slices.Contains(contents(got), "Ö i") || !slices.Contains(contents(got), "A Software Factory Circa 2022") {
		t.Fatalf("with the filter: %q", contents(got))
	}
	for _, h := range got.Results {
		if h.Chunk.Content == "A Software Factory Circa 2022" && (h.Chunk.Quality == nil || h.Chunk.Quality.Verdict != "flagged") {
			t.Fatalf("caption quality = %+v", h.Chunk.Quality)
		}
	}
	cut := e.searchKey(with, q+"&minScore=0.6")
	if c := contents(cut); !slices.Equal(c, []string{relevant}) || cut.Stats.BelowMinScore != len(got.Results)-1 {
		t.Fatalf("minScore=0.6: %q, belowMinScore %d", c, cut.Stats.BelowMinScore)
	}
	t.Logf("without filter: %q", contents(e.searchKey(without, q+"&minScore=0")))
	t.Logf("with filter + minScore 0.6: %q", contents(cut))
}
