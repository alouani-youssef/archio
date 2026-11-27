package search

import (
	"context"
	"encoding/json"
	"math"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"archio/internal/auth"
	"archio/internal/ent"
	"archio/internal/ent/object"
	"archio/internal/ent/objectversion"
	entsearch "archio/internal/ent/search"
	"archio/internal/ent/searchfeedback"
	"github.com/google/uuid"
)

// feedback posts a raw body to /v1/search/{id}/feedback with the given key.
func (e *searchEnv) feedback(key, id, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/v1/search/"+id+"/feedback", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// seedSearch stores a search of bucket b with results at ranks 1..n.
func (e *searchEnv) seedSearch(b *ent.Bucket, keyID uuid.UUID, n int, latency int, at time.Time) *ent.Search {
	ctx := context.Background()
	s := e.client.Search.Create().SetQuery("q").SetParams(map[string]any{}).SetResultCount(n).
		SetLatencyMs(latency).SetCreatedAt(at).SetBucketID(b.ID).SetAPIKeyID(keyID).SaveX(ctx)
	for r := 1; r <= n; r++ {
		e.client.SearchResult.Create().SetSearch(s).SetRank(r).SetScore(1).SetVersionID(uuid.New()).SetChunkPosition(0).ExecX(ctx)
	}
	return s
}

func (e *searchEnv) rows(s *ent.Search) []*ent.SearchFeedback {
	return e.client.SearchFeedback.Query().Where(searchfeedback.HasSearchWith(entsearch.ID(s.ID))).
		Order(ent.Asc(searchfeedback.FieldRank)).AllX(context.Background())
}

func TestFeedback_Stored(t *testing.T) {
	e := setupSearch(t)
	e.doc(e.bkt, "doc", "application/pdf", "exact", unit(0))
	r := e.search("q=e0")
	rec := e.feedback(e.key, *r.SearchID, `{"rank":1,"rating":"relevant","comment":"  spot on  "}`)
	if rec.Code != 204 {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	s := e.client.Search.GetX(context.Background(), uuid.MustParse(*r.SearchID))
	got := e.rows(s)
	if len(got) != 1 || got[0].Rank != 1 || got[0].Rating != searchfeedback.RatingRelevant || got[0].Comment == nil || *got[0].Comment != "spot on" {
		t.Fatalf("rows = %+v", got)
	}
	// Empty comment is stored as null.
	e.doc(e.bkt, "doc2", "application/pdf", "x", unit(1))
	rec = e.feedback(e.key, *r.SearchID, `{"rank":1,"rating":"not_relevant","comment":"   "}`)
	if rec.Code != 204 {
		t.Fatalf("got %d", rec.Code)
	}
	if got := e.rows(s); got[0].Comment != nil {
		t.Fatalf("comment = %v", *got[0].Comment)
	}
}

func TestFeedback_Upsert(t *testing.T) {
	e := setupSearch(t)
	s := e.seedSearch(e.bkt, e.keyID, 3, 10, time.Now())
	id := s.ID.String()
	if rec := e.feedback(e.key, id, `{"rank":2,"rating":"relevant","comment":"first"}`); rec.Code != 204 {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	first := e.rows(s)[0]
	time.Sleep(10 * time.Millisecond)
	if rec := e.feedback(e.key, id, `{"rank":2,"rating":"not_relevant"}`); rec.Code != 204 {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	got := e.rows(s)
	if len(got) != 1 || got[0].Rating != searchfeedback.RatingNotRelevant || got[0].Comment != nil {
		t.Fatalf("rows = %+v", got)
	}
	if !got[0].CreatedAt.Equal(first.CreatedAt) || !got[0].UpdatedAt.After(first.UpdatedAt) {
		t.Fatalf("created %v/%v updated %v/%v", first.CreatedAt, got[0].CreatedAt, first.UpdatedAt, got[0].UpdatedAt)
	}
}

func TestFeedback_Invalid400(t *testing.T) {
	e := setupSearch(t)
	s := e.seedSearch(e.bkt, e.keyID, 2, 10, time.Now())
	long := strings.Repeat("é", 1001)
	for name, body := range map[string]string{
		"unknown rank":   `{"rank":3,"rating":"relevant"}`,
		"zero rank":      `{"rank":0,"rating":"relevant"}`,
		"missing rank":   `{"rating":"relevant"}`,
		"bad rating":     `{"rank":1,"rating":"meh"}`,
		"missing rating": `{"rank":1}`,
		"long comment":   `{"rank":1,"rating":"relevant","comment":"` + long + `"}`,
		"unknown field":  `{"rank":1,"rating":"relevant","extra":1}`,
		"not json":       `nope`,
	} {
		rec := e.feedback(e.key, s.ID.String(), body)
		if rec.Code != 400 || errCode(t, rec) != "invalid_feedback" {
			t.Errorf("%s: got %d %s", name, rec.Code, rec.Body)
		}
	}
	// 1000 runes is fine.
	if rec := e.feedback(e.key, s.ID.String(), `{"rank":1,"rating":"relevant","comment":"`+strings.Repeat("é", 1000)+`"}`); rec.Code != 204 {
		t.Errorf("1000 runes: got %d %s", rec.Code, rec.Body)
	}
	if n := len(e.rows(s)); n != 1 {
		t.Errorf("rows = %d", n)
	}
}

func TestFeedback_UnknownRank400(t *testing.T) {
	e := setupSearch(t)
	e.doc(e.bkt, "doc", "application/pdf", "exact", unit(0))
	r := e.search("q=e0")
	rec := e.feedback(e.key, *r.SearchID, `{"rank":2,"rating":"relevant"}`)
	if rec.Code != 400 || errCode(t, rec) != "invalid_feedback" {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}

func TestFeedback_OtherBucketsSearch404(t *testing.T) {
	e := setupSearch(t)
	other, _, otherKey := e.newBucket()
	s := e.seedSearch(e.bkt, e.keyID, 1, 10, time.Now())
	_ = other
	for _, id := range []string{s.ID.String(), uuid.NewString(), "not-a-uuid"} {
		key := otherKey
		if id != s.ID.String() {
			key = e.key
		}
		rec := e.feedback(key, id, `{"rank":1,"rating":"relevant"}`)
		if rec.Code != 404 || errCode(t, rec) != "search_not_found" {
			t.Errorf("%s: got %d %s", id, rec.Code, rec.Body)
		}
	}
	if n := len(e.rows(s)); n != 0 {
		t.Fatalf("rows = %d", n)
	}
	// A second key of the same bucket may rate the search.
	k2, prefix, hash, err := auth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	e.client.ApiKey.Create().SetName("k2").SetPrefix(prefix).SetKeyHash(hash).SetBucket(e.bkt).SaveX(context.Background())
	if rec := e.feedback(k2, s.ID.String(), `{"rank":1,"rating":"relevant"}`); rec.Code != 204 {
		t.Fatalf("same bucket other key: %d %s", rec.Code, rec.Body)
	}
}

func TestFeedback_AfterVersionDeleted(t *testing.T) {
	e := setupSearch(t)
	v := e.doc(e.bkt, "doc", "application/pdf", "exact", unit(0))
	r := e.search("q=e0")
	ctx := context.Background()
	oid := v.QueryObject().OnlyIDX(ctx)
	e.client.ObjectVersion.Delete().Where(objectversion.ID(v.ID)).ExecX(ctx)
	e.client.Object.Delete().Where(object.ID(oid)).ExecX(ctx)
	rec := e.feedback(e.key, *r.SearchID, `{"rank":1,"rating":"relevant"}`)
	if rec.Code != 204 {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}

// ---- metrics ----

type metricsJSON struct {
	From                 string              `json:"from"`
	To                   string              `json:"to"`
	Searches             int                 `json:"searches"`
	SearchesWithFeedback int                 `json:"searchesWithFeedback"`
	FeedbackRate         *float64            `json:"feedbackRate"`
	PrecisionAtK         map[string]*float64 `json:"precisionAtK"`
	MeanReciprocalRank   *float64            `json:"meanReciprocalRank"`
	ZeroResultSearches   int                 `json:"zeroResultSearches"`
	LatencyMs            struct {
		P50 *float64 `json:"p50"`
		P95 *float64 `json:"p95"`
	} `json:"latencyMs"`
}

// metrics reads bucketName's search metrics with the given API key.
func (e *searchEnv) metrics(key, bucketName, query string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/v1/buckets/"+bucketName+"/search-metrics"+query, nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *searchEnv) rate(s *ent.Search, rank int, rating searchfeedback.Rating) {
	e.client.SearchFeedback.Create().SetSearch(s).SetRank(rank).SetRating(rating).ExecX(context.Background())
}

func near(p *float64, want float64) bool { return p != nil && math.Abs(*p-want) < 1e-9 }

func TestMetrics_Definitions(t *testing.T) {
	e := setupSearch(t)
	now := time.Now()
	const rel, not = searchfeedback.RatingRelevant, searchfeedback.RatingNotRelevant

	// S1: 8 results, latency 100. Ratings: r1 rel, r2 not, r3 rel, r5 not, r8 rel.
	s1 := e.seedSearch(e.bkt, e.keyID, 8, 100, now.Add(-3*time.Hour))
	e.rate(s1, 1, rel)
	e.rate(s1, 2, not)
	e.rate(s1, 3, rel)
	e.rate(s1, 5, not)
	e.rate(s1, 8, rel)
	// S2: 3 results, latency 200. Ratings: r2 rel, r3 not.
	s2 := e.seedSearch(e.bkt, e.keyID, 3, 200, now.Add(-2*time.Hour))
	e.rate(s2, 2, rel)
	e.rate(s2, 3, not)
	// S3: zero results, latency 300, no feedback.
	e.seedSearch(e.bkt, e.keyID, 0, 300, now.Add(-time.Hour))
	// Another bucket's search must not count.
	ob, okid, _ := e.newBucket()
	e.seedSearch(ob, okid, 1, 5000, now.Add(-time.Hour))

	rec := e.metrics(e.key, e.bkt.Name, "")
	if rec.Code != 200 {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	var m metricsJSON
	decode(t, rec, &m)

	// searches = 3; searchesWithFeedback = 2 (S1, S2); feedbackRate = 2/3 = 0.666667.
	// precision@1: S1 rated at rank<=1: {r1 rel} -> 1/1 = 1; S2 none. mean over {S1} = 1.
	// precision@3: S1 {r1 rel, r2 not, r3 rel} -> 2/3; S2 {r2 rel, r3 not} -> 1/2.
	//              mean = (2/3 + 1/2)/2 = 7/12 = 0.583333.
	// precision@5: S1 {r1,r2,r3,r5} -> 2/4 = 0.5; S2 -> 0.5; mean = 0.5.
	// precision@10 / overall: S1 {r1,r2,r3,r5,r8} -> 3/5 = 0.6; S2 -> 0.5; mean = 0.55.
	// MRR: S1 lowest relevant rank 1 -> 1; S2 lowest relevant rank 2 -> 0.5; mean = 0.75.
	// zeroResultSearches = 1 (S3).
	// latency sorted 100,200,300: p50 = 200; p95 at position 0.95*2 = 1.9 -> 200 + 0.9*(300-200) = 290.
	if m.Searches != 3 || m.SearchesWithFeedback != 2 || !near(m.FeedbackRate, 0.666667) {
		t.Fatalf("counts = %+v", m)
	}
	for k, want := range map[string]float64{"1": 1, "3": 0.583333, "5": 0.5, "10": 0.55, "overall": 0.55} {
		if p, ok := m.PrecisionAtK[k]; !ok || !near(p, want) {
			t.Errorf("precisionAtK[%s] = %v want %v", k, p, want)
		}
	}
	if !near(m.MeanReciprocalRank, 0.75) {
		t.Errorf("mrr = %v", m.MeanReciprocalRank)
	}
	if m.ZeroResultSearches != 1 {
		t.Errorf("zero = %d", m.ZeroResultSearches)
	}
	if !near(m.LatencyMs.P50, 200) || !near(m.LatencyMs.P95, 290) {
		t.Errorf("latency = %v %v", m.LatencyMs.P50, m.LatencyMs.P95)
	}
	to, err1 := time.Parse(time.RFC3339, m.To)
	from, err2 := time.Parse(time.RFC3339, m.From)
	if err1 != nil || err2 != nil || to.Sub(from) != 7*24*time.Hour {
		t.Errorf("from/to = %q %q", m.From, m.To)
	}
}

func TestMetrics_RangeFiltersOnSearchTime(t *testing.T) {
	e := setupSearch(t)
	base := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	old := e.seedSearch(e.bkt, e.keyID, 1, 10, base.Add(-time.Second)) // before from
	in1 := e.seedSearch(e.bkt, e.keyID, 1, 20, base)                   // == from, included
	in2 := e.seedSearch(e.bkt, e.keyID, 1, 30, base.Add(time.Hour-time.Second))
	e.seedSearch(e.bkt, e.keyID, 1, 40, base.Add(time.Hour)) // == to, excluded
	e.rate(old, 1, searchfeedback.RatingNotRelevant)
	e.rate(in1, 1, searchfeedback.RatingRelevant)
	_ = in2
	q := "?from=" + url.QueryEscape(base.Format(time.RFC3339)) + "&to=" + url.QueryEscape(base.Add(time.Hour).Format(time.RFC3339))
	rec := e.metrics(e.key, e.bkt.Name, q)
	if rec.Code != 200 {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	var m metricsJSON
	decode(t, rec, &m)
	if m.Searches != 2 || m.SearchesWithFeedback != 1 || !near(m.PrecisionAtK["1"], 1) || !near(m.LatencyMs.P50, 25) {
		t.Fatalf("m = %+v", m)
	}
	for _, bad := range []string{"?from=yesterday", "?to=x", "?from=2026-01-02T00:00:00Z&to=2026-01-01T00:00:00Z"} {
		rec := e.metrics(e.key, e.bkt.Name, bad)
		if rec.Code != 400 || errCode(t, rec) != "invalid_search" {
			t.Errorf("%s: got %d %s", bad, rec.Code, rec.Body)
		}
	}
}

func TestMetrics_NoData(t *testing.T) {
	e := setupSearch(t)
	rec := e.metrics(e.key, e.bkt.Name, "")
	if rec.Code != 200 {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	var raw map[string]json.RawMessage
	decode(t, rec, &raw)
	for _, k := range []string{"feedbackRate", "meanReciprocalRank"} {
		if string(raw[k]) != "null" {
			t.Errorf("%s = %s", k, raw[k])
		}
	}
	var p map[string]json.RawMessage
	_ = json.Unmarshal(raw["precisionAtK"], &p)
	if len(p) != 5 {
		t.Errorf("precisionAtK = %s", raw["precisionAtK"])
	}
	for k, v := range p {
		if string(v) != "null" {
			t.Errorf("precisionAtK[%s] = %s", k, v)
		}
	}
	var l map[string]json.RawMessage
	_ = json.Unmarshal(raw["latencyMs"], &l)
	if string(l["p50"]) != "null" || string(l["p95"]) != "null" {
		t.Errorf("latency = %s", raw["latencyMs"])
	}
	var m metricsJSON
	decode(t, rec, &m)
	if m.Searches != 0 || m.ZeroResultSearches != 0 {
		t.Errorf("m = %+v", m)
	}
}

func TestMetrics_OtherBucketsKey404(t *testing.T) {
	e := setupSearch(t)
	_, _, otherKey := e.newBucket()
	rec := e.metrics(otherKey, e.bkt.Name, "")
	if rec.Code != 404 || errCode(t, rec) != "bucket_not_found" {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}
