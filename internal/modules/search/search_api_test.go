package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"archio/internal/auth"
	"archio/internal/chunkquality"
	"archio/internal/embeddings"
	"archio/internal/ent"
	"archio/internal/ent/bucket"
	entchunk "archio/internal/ent/chunk"
	"archio/internal/ent/object"
	"archio/internal/ent/objectversion"
	entsearch "archio/internal/ent/search"
	"archio/internal/ent/searchresult"
	"archio/internal/ent/versionprocessing"
	"archio/internal/schemaorg"
	"archio/internal/testutil"
	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
)

const testBaseURL = "http://files.test"

// unit is the 768-dim unit vector with a 1 at index i.
func unit(i int) []float32 {
	v := make([]float32, embeddings.Dimensions)
	v[i] = 1
	return v
}

// mix is the unit vector halfway between unit(i) and unit(j).
func mix(i, j int) []float32 {
	v := make([]float32, embeddings.Dimensions)
	v[i] = float32(1 / math.Sqrt2)
	v[j] = float32(1 / math.Sqrt2)
	return v
}

type fakeEmbedder struct {
	mu     sync.Mutex
	err    error
	cancel context.CancelFunc // when set, cancels the caller and fails with its error
	calls  int
	dims   int // when set, every vector has this many dimensions
	extra  int // vectors appended beyond one per text
}

// Embed maps "e<i>" to unit(i).
func (f *fakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.cancel != nil {
		f.cancel()
		return nil, fmt.Errorf("embed: %w", context.Canceled)
	}
	if f.err != nil {
		return nil, f.err
	}
	out := make([][]float32, 0, len(texts))
	for _, s := range texts {
		var i int
		if _, err := fmt.Sscanf(s, "e%d", &i); err != nil {
			return nil, fmt.Errorf("fake embedder: unknown text %q", s)
		}
		out = append(out, unit(i))
	}
	for range f.extra {
		out = append(out, unit(0))
	}
	if f.dims > 0 {
		for i := range out {
			out[i] = make([]float32, f.dims)
			out[i][0] = 1
		}
	}
	return out, nil
}

type searchEnv struct {
	t       *testing.T
	client  *ent.Client
	h       http.Handler
	emb     *fakeEmbedder
	bkt     *ent.Bucket
	keyID   uuid.UUID
	key     string
	buckets []*ent.Bucket
	groups  []*ent.Group
	clock   time.Time
}

func setupSearch(t *testing.T) *searchEnv {
	t.Helper()
	conn := testutil.OpenConn(t)
	client := conn.Client()
	emb := &fakeEmbedder{}
	mux := http.NewServeMux()
	RegisterRoutes(mux, Deps{Client: client, DB: conn.DB(), Embedder: emb, PublicBaseURL: testBaseURL}, keyAuth(client))
	e := &searchEnv{t: t, client: client, h: mux, emb: emb, clock: time.Now().Add(-time.Hour).Truncate(time.Second)}
	e.bkt, e.keyID, e.key = e.newBucket()
	t.Cleanup(e.cleanup)
	return e
}

// newBucket creates a bucket in a new group with one API key.
func (e *searchEnv) newBucket() (*ent.Bucket, uuid.UUID, string) {
	ctx := context.Background()
	g := e.client.Group.Create().SetName(testutil.Unique("grp")).SaveX(ctx)
	b := e.client.Bucket.Create().SetName(testutil.Unique("bkt")).SetGroup(g).SaveX(ctx)
	sk, prefix, hash, err := auth.GenerateKey()
	if err != nil {
		e.t.Fatal(err)
	}
	k := e.client.ApiKey.Create().SetName("k").SetPrefix(prefix).SetKeyHash(hash).SetBucket(b).SaveX(ctx)
	e.buckets = append(e.buckets, b)
	e.groups = append(e.groups, g)
	return b, k.ID, sk
}

func (e *searchEnv) cleanup() {
	ctx := context.Background()
	for _, b := range e.buckets {
		_, _ = e.client.ObjectVersion.Delete().Where(objectversion.HasObjectWith(object.HasBucketWith(bucket.ID(b.ID)))).Exec(ctx)
		_, _ = e.client.Object.Delete().Where(object.HasBucketWith(bucket.ID(b.ID))).Exec(ctx)
		_ = e.client.Bucket.DeleteOne(b).Exec(ctx)
	}
	for _, g := range e.groups {
		_ = e.client.Group.DeleteOne(g).Exec(ctx)
	}
}

func (e *searchEnv) object(b *ent.Bucket, key string) *ent.Object {
	return e.client.Object.Create().SetIdentifier(key).SetBucket(b).SaveX(context.Background())
}

// version adds a version to o; each call is one second newer than the last.
func (e *searchEnv) version(o *ent.Object, contentType string) *ent.ObjectVersion {
	e.clock = e.clock.Add(time.Second)
	return e.client.ObjectVersion.Create().SetObject(o).SetSize(1).SetChecksumSha256(testutil.Unique("sum")).
		SetContentType(contentType).SetStorageKey(testutil.Unique("blob")).SetCreatedAt(e.clock).
		SaveX(context.Background())
}

func (e *searchEnv) proc(v *ent.ObjectVersion, status versionprocessing.Status) {
	e.client.VersionProcessing.Create().SetVersion(v).SetPhase(versionprocessing.PhaseEmbedding).
		SetStatus(status).ExecX(context.Background())
}

func (e *searchEnv) skipped(v *ent.ObjectVersion, reason versionprocessing.SkipReason, of *ent.ObjectVersion) {
	c := e.client.VersionProcessing.Create().SetVersion(v).SetPhase(versionprocessing.PhaseDeduplication).
		SetStatus(versionprocessing.StatusSkipped).SetSkipReason(reason)
	if of != nil {
		c.SetDuplicateOf(of)
	}
	c.ExecX(context.Background())
}

func (e *searchEnv) setStatus(v *ent.ObjectVersion, status versionprocessing.Status) {
	e.client.VersionProcessing.Update().Where(versionprocessing.HasVersionWith(objectversion.ID(v.ID))).
		SetStatus(status).ExecX(context.Background())
}

func (e *searchEnv) chunk(v *ent.ObjectVersion, pos int, content string, vec []float32) {
	pv := pgvector.NewVector(vec)
	e.client.Chunk.Create().SetVersion(v).SetPosition(pos).SetContent(content).
		SetHeadings([]string{"H " + content}).SetPages([]int{pos + 1}).SetEmbedding(&pv).
		SetQuality(entchunk.QualityAccepted).ExecX(context.Background())
}

// chunkQ is chunk with a chosen quality (nil: not assessed) and reasons.
func (e *searchEnv) chunkQ(v *ent.ObjectVersion, pos int, content string, vec []float32, q *entchunk.Quality, reasons []chunkquality.Reason) {
	pv := pgvector.NewVector(vec)
	e.client.Chunk.Create().SetVersion(v).SetPosition(pos).SetContent(content).SetEmbedding(&pv).
		SetNillableQuality(q).SetQualityReasons(reasons).ExecX(context.Background())
}

func (e *searchEnv) meta(v *ent.ObjectVersion, iri string, value any) {
	e.client.MetaData.Create().SetVersion(v).SetPropertyIri(iri).SetValue(map[string]any{"value": value}).
		ExecX(context.Background())
}

// doc creates an object with one completed version holding one chunk.
func (e *searchEnv) doc(b *ent.Bucket, key, contentType, content string, vec []float32) *ent.ObjectVersion {
	v := e.version(e.object(b, key), contentType)
	e.proc(v, versionprocessing.StatusCompleted)
	e.chunk(v, 0, content, vec)
	return v
}

type hitJSON struct {
	Rank  int     `json:"rank"`
	Score float64 `json:"score"`
	Chunk struct {
		Position int      `json:"position"`
		Content  string   `json:"content"`
		Headings []string `json:"headings"`
		Pages    []int    `json:"pages"`
		Quality  *struct {
			Verdict string                `json:"verdict"`
			Reasons []chunkquality.Reason `json:"reasons"`
		} `json:"quality"`
	} `json:"chunk"`
	Version struct {
		ID          string `json:"id"`
		ContentType string `json:"contentType"`
		CreatedAt   string `json:"createdAt"`
		ReadURL     string `json:"readUrl"`
	} `json:"version"`
	Object struct {
		Key string `json:"key"`
	} `json:"object"`
	Metadata map[string]any `json:"metadata"`
	AlsoAt   []string       `json:"alsoAt"`
}

type searchJSON struct {
	SearchID *string        `json:"searchId"`
	Query    string         `json:"query"`
	Params   map[string]any `json:"params"`
	Count    int            `json:"count"`
	Stats    struct {
		VersionsSearched int `json:"versionsSearched"`
		BelowMinScore    int `json:"belowMinScore"`
	} `json:"stats"`
	Notice *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"notice"`
	Results []hitJSON `json:"results"`
}

func (e *searchEnv) raw(key, query string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/v1/search?"+query, nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *searchEnv) search(query string) searchJSON {
	e.t.Helper()
	rec := e.raw(e.key, query)
	if rec.Code != 200 {
		e.t.Fatalf("search %q = %d %s", query, rec.Code, rec.Body)
	}
	var out searchJSON
	decode(e.t, rec, &out)
	return out
}

func contents(r searchJSON) []string {
	out := make([]string, 0, len(r.Results))
	for _, h := range r.Results {
		out = append(out, h.Chunk.Content)
	}
	return out
}

func sorted(s []string) []string { s = slices.Clone(s); slices.Sort(s); return s }

func TestSearch_RanksByCosine(t *testing.T) {
	e := setupSearch(t)
	v := e.version(e.object(e.bkt, "docs/a.pdf"), "application/pdf")
	e.proc(v, versionprocessing.StatusCompleted)
	e.chunk(v, 0, "far", unit(1))
	e.chunk(v, 1, "exact", unit(0))
	e.chunk(v, 2, "between", mix(0, 1))
	e.meta(v, schemaorg.Name, "Lease")
	e.meta(v, schemaorg.NumberOfPages, 12)
	e.meta(v, schemaorg.WordCount, 4100)
	e.meta(v, schemaorg.EncodingFormat, "application/pdf")

	rec := e.raw(e.key, "q=e0")
	if rec.Code != 200 {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "alsoAt") {
		t.Fatalf("alsoAt must be omitted when empty: %s", rec.Body)
	}
	var r searchJSON
	decode(t, rec, &r)
	if got := contents(r); !slices.Equal(got, []string{"exact", "between", "far"}) {
		t.Fatalf("order = %v", got)
	}
	wantScores := []float64{1, 0.707107, 0}
	for i, h := range r.Results {
		if h.Rank != i+1 || math.Abs(h.Score-wantScores[i]) > 1e-6 {
			t.Fatalf("hit %d rank=%d score=%v", i, h.Rank, h.Score)
		}
	}
	h := r.Results[0]
	if h.Chunk.Position != 1 || !slices.Equal(h.Chunk.Headings, []string{"H exact"}) || !slices.Equal(h.Chunk.Pages, []int{2}) {
		t.Fatalf("chunk = %+v", h.Chunk)
	}
	if h.Version.ID != v.ID.String() || h.Version.ContentType != "application/pdf" || h.Version.ReadURL != testBaseURL+"/v1/objects/"+v.ID.String() {
		t.Fatalf("version = %+v", h.Version)
	}
	if ts, err := time.Parse(time.RFC3339, h.Version.CreatedAt); err != nil || !ts.Equal(v.CreatedAt) {
		t.Fatalf("createdAt %q (%v), want %v", h.Version.CreatedAt, err, v.CreatedAt)
	}
	if h.Object.Key != "docs/a.pdf" {
		t.Fatalf("key = %q", h.Object.Key)
	}
	want := map[string]any{"name": "Lease", "numberOfPages": float64(12), "wordCount": float64(4100), "encodingFormat": "application/pdf"}
	if fmt.Sprint(h.Metadata) != fmt.Sprint(want) {
		t.Fatalf("metadata = %v", h.Metadata)
	}
	if r.SearchID == nil {
		t.Fatal("missing searchId")
	}

	// limit caps the hits.
	if got := contents(e.search("q=e0&limit=2")); !slices.Equal(got, []string{"exact", "between"}) {
		t.Fatalf("limit=2: %v", got)
	}
}

func TestSearch_BucketFromKeyOnly(t *testing.T) {
	e := setupSearch(t)
	other, _, otherKey := e.newBucket()
	e.doc(e.bkt, "same.txt", "text/plain", "mine", unit(0))
	e.doc(other, "same.txt", "text/plain", "theirs", unit(0))

	if got := contents(e.search("q=e0")); !slices.Equal(got, []string{"mine"}) {
		t.Fatalf("own key sees %v", got)
	}
	rec := e.raw(otherKey, "q=e0")
	var r searchJSON
	decode(t, rec, &r)
	if got := contents(r); !slices.Equal(got, []string{"theirs"}) {
		t.Fatalf("other key sees %v", got)
	}
	// The bucket cannot be chosen through the query string.
	for _, q := range []string{"q=e0&bucket=" + url.QueryEscape(other.Name), fmt.Sprintf("q=e0&bucketId=%d", other.ID)} {
		if rec := e.raw(e.key, q); rec.Code != 400 || errCode(t, rec) != "invalid_search" {
			t.Fatalf("%s = %d %s", q, rec.Code, rec.Body)
		}
	}
}

func TestSearch_NothingFinishedYet(t *testing.T) {
	e := setupSearch(t)
	v := e.version(e.object(e.bkt, "a"), "text/plain")
	e.proc(v, versionprocessing.StatusPending)
	e.chunk(v, 0, "pending", unit(0))
	w := e.version(e.object(e.bkt, "b"), "text/plain")
	e.proc(w, versionprocessing.StatusRunning)
	e.chunk(w, 0, "running", unit(0))
	e.version(e.object(e.bkt, "c"), "text/plain") // no processing row at all

	rec := e.raw(e.key, "q=e0")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"results":[]`) {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
	var r searchJSON
	decode(t, rec, &r)
	if r.SearchID == nil {
		t.Fatal("missing searchId")
	}
	s := e.client.Search.GetX(context.Background(), uuid.MustParse(*r.SearchID))
	if s.ResultCount != 0 {
		t.Fatalf("result_count = %d", s.ResultCount)
	}
}

func TestSearch_SearchableVersion(t *testing.T) {
	e := setupSearch(t)
	o := e.object(e.bkt, "doc")
	v1 := e.version(o, "text/plain")
	e.proc(v1, versionprocessing.StatusCompleted)
	e.chunk(v1, 0, "v1", unit(0))
	v2 := e.version(o, "text/plain")
	e.proc(v2, versionprocessing.StatusRunning)
	e.chunk(v2, 0, "v2", unit(0))

	f := e.version(e.object(e.bkt, "failed"), "text/plain")
	e.proc(f, versionprocessing.StatusFailed)
	e.chunk(f, 0, "failed", unit(0))
	u := e.version(e.object(e.bkt, "unsupported"), "image/png")
	e.skipped(u, versionprocessing.SkipReasonUnsupportedContentType, nil)
	e.chunk(u, 0, "unsupported", unit(0))
	// A newer failed version does not hide the older completed one.
	g := e.object(e.bkt, "older-ok")
	g1 := e.version(g, "text/plain")
	e.proc(g1, versionprocessing.StatusCompleted)
	e.chunk(g1, 0, "g1", unit(1))
	g2 := e.version(g, "text/plain")
	e.proc(g2, versionprocessing.StatusFailed)
	e.chunk(g2, 0, "g2", unit(1))

	if got := sorted(contents(e.search("q=e0"))); !slices.Equal(got, []string{"g1", "v1"}) {
		t.Fatalf("v2 running: %v", got)
	}
	e.setStatus(v2, versionprocessing.StatusCompleted)
	r := e.search("q=e0")
	if got := sorted(contents(r)); !slices.Equal(got, []string{"g1", "v2"}) {
		t.Fatalf("v2 completed: %v", got)
	}
	if got := sorted(contents(e.search("q=e0&allVersions=true"))); !slices.Equal(got, []string{"g1", "v1", "v2"}) {
		t.Fatalf("allVersions: %v", got)
	}
}

func TestSearch_DuplicateResolution(t *testing.T) {
	e := setupSearch(t)
	// The copy's key sorts first, but the object owning the chunks wins.
	a := e.doc(e.bkt, "z-original.pdf", "application/pdf", "lease", unit(0))
	e.meta(a, schemaorg.Name, "Original")
	c := e.version(e.object(e.bkt, "a-copy.pdf"), "application/pdf")
	e.skipped(c, versionprocessing.SkipReasonDuplicate, a)
	c2 := e.version(e.object(e.bkt, "b-copy.pdf"), "application/pdf")
	e.skipped(c2, versionprocessing.SkipReasonDuplicate, a)

	for _, q := range []string{"q=e0", "q=e0&allVersions=true"} {
		r := e.search(q)
		if len(r.Results) != 1 {
			t.Fatalf("%s: hits = %v", q, contents(r))
		}
		h := r.Results[0]
		if h.Object.Key != "z-original.pdf" || !slices.Equal(h.AlsoAt, []string{"a-copy.pdf", "b-copy.pdf"}) ||
			h.Version.ID != a.ID.String() || h.Metadata["name"] != "Original" {
			t.Fatalf("%s: hit = %+v", q, h)
		}
	}

	// A duplicate of a version that is not completed is not searchable.
	p := e.version(e.object(e.bkt, "pending-original"), "text/plain")
	e.proc(p, versionprocessing.StatusRunning)
	e.chunk(p, 0, "pending", unit(2))
	d := e.version(e.object(e.bkt, "copy-of-pending"), "text/plain")
	e.skipped(d, versionprocessing.SkipReasonDuplicate, p)
	if got := contents(e.search("q=e2")); slices.Contains(got, "pending") {
		t.Fatalf("pending original searchable: %v", got)
	}
	// Nor does it hide the object's older finished version.
	o := e.object(e.bkt, "reuploaded")
	r1 := e.version(o, "text/plain")
	e.proc(r1, versionprocessing.StatusCompleted)
	e.chunk(r1, 0, "r1", unit(3))
	r2 := e.version(o, "text/plain")
	e.skipped(r2, versionprocessing.SkipReasonDuplicate, p)
	if got := contents(e.search("q=e3")); !slices.Contains(got, "r1") {
		t.Fatalf("older finished version hidden: %v", got)
	}
}

func TestSearch_DuplicateOfSupersededVersion(t *testing.T) {
	e := setupSearch(t)
	o := e.object(e.bkt, "a.txt")
	a1 := e.version(o, "text/plain")
	e.proc(a1, versionprocessing.StatusCompleted)
	e.chunk(a1, 0, "old", unit(0))
	a2 := e.version(o, "text/plain")
	e.proc(a2, versionprocessing.StatusCompleted)
	e.chunk(a2, 0, "new", unit(1))
	c := e.version(e.object(e.bkt, "c.txt"), "text/plain")
	e.skipped(c, versionprocessing.SkipReasonDuplicate, a1)

	r := e.search("q=e0")
	byContent := map[string]hitJSON{}
	for _, h := range r.Results {
		byContent[h.Chunk.Content] = h
	}
	if len(r.Results) != 2 || byContent["old"].Object.Key != "c.txt" || byContent["old"].AlsoAt != nil ||
		byContent["new"].Object.Key != "a.txt" || byContent["old"].Version.ID != a1.ID.String() {
		t.Fatalf("hits = %+v", r.Results)
	}

	// A re-upload of an older version's bytes is searched through that version, under its own key.
	a3 := e.version(o, "text/plain")
	e.skipped(a3, versionprocessing.SkipReasonDuplicate, a1)
	r = e.search("q=e0")
	if len(r.Results) != 1 || r.Results[0].Chunk.Content != "old" || r.Results[0].Object.Key != "a.txt" ||
		!slices.Equal(r.Results[0].AlsoAt, []string{"c.txt"}) {
		t.Fatalf("after re-upload: %+v", r.Results)
	}
}

func TestSearch_ContentTypeFilter(t *testing.T) {
	e := setupSearch(t)
	e.doc(e.bkt, "a.pdf", "application/pdf", "pdf", unit(0))
	e.doc(e.bkt, "a.txt", "text/plain", "txt", unit(0))
	e.doc(e.bkt, "a.md", "text/markdown", "md", unit(0))
	if got := contents(e.search("q=e0&contentType=APPLICATION/PDF")); !slices.Equal(got, []string{"pdf"}) {
		t.Fatalf("pdf only: %v", got)
	}
	if got := sorted(contents(e.search("q=e0&contentType=application/pdf&contentType=+text/plain+"))); !slices.Equal(got, []string{"pdf", "txt"}) {
		t.Fatalf("pdf+txt: %v", got)
	}
}

func TestSearch_MetadataOps(t *testing.T) {
	e := setupSearch(t)
	for _, d := range []struct {
		name         string
		pages, words int
	}{{"alpha", 3, 100}, {"beta", 10, 1000}, {"gamma", 20, 5000}} {
		v := e.doc(e.bkt, d.name, "application/pdf", d.name, unit(0))
		e.meta(v, schemaorg.Name, d.name)
		e.meta(v, schemaorg.NumberOfPages, d.pages)
		e.meta(v, schemaorg.WordCount, d.words)
	}
	e.doc(e.bkt, "nometa", "application/pdf", "nometa", unit(0))

	cases := map[string][]string{
		"meta.name.eq=beta":                                 {"beta"},
		"meta.name.in=alpha,gamma,zeta":                     {"alpha", "gamma"},
		"meta.numberOfPages.eq=10.0":                        {"beta"},
		"meta.numberOfPages.in=3,20":                        {"alpha", "gamma"},
		"meta.numberOfPages.gte=10":                         {"beta", "gamma"},
		"meta.wordCount.lte=1000":                           {"alpha", "beta"},
		"meta.numberOfPages.gte=10&meta.wordCount.lte=1000": {"beta"},
		"meta.name.eq=" + url.QueryEscape("x' OR '1'='1"):   {},
	}
	for q, want := range cases {
		if got := sorted(contents(e.search("q=e0&" + q))); !slices.Equal(got, want) {
			t.Errorf("%s: got %v want %v", q, got, want)
		}
	}
}

func TestSearch_GroupByVersion(t *testing.T) {
	e := setupSearch(t)
	v := e.version(e.object(e.bkt, "two-chunks"), "text/plain")
	e.proc(v, versionprocessing.StatusCompleted)
	e.chunk(v, 0, "v-far", unit(1))
	e.chunk(v, 1, "v-mid", mix(0, 1))
	e.doc(e.bkt, "one-chunk", "text/plain", "w-exact", unit(0))

	if got := contents(e.search("q=e0")); !slices.Equal(got, []string{"w-exact", "v-mid", "v-far"}) {
		t.Fatalf("chunk mode: %v", got)
	}
	r := e.search("q=e0&groupBy=version")
	if got := contents(r); !slices.Equal(got, []string{"w-exact", "v-mid"}) {
		t.Fatalf("version mode: %v", got)
	}
	if r.Results[1].Rank != 2 || r.Results[1].Chunk.Position != 1 {
		t.Fatalf("hit = %+v", r.Results[1])
	}
	if got := contents(e.search("q=e1&groupBy=version&limit=1")); !slices.Equal(got, []string{"v-far"}) {
		t.Fatalf("limit=1: %v", got)
	}
}

func TestSearch_StoredWithResults(t *testing.T) {
	e := setupSearch(t)
	v := e.version(e.object(e.bkt, "doc"), "application/pdf")
	e.proc(v, versionprocessing.StatusCompleted)
	e.chunk(v, 0, "exact", unit(0))
	e.chunk(v, 3, "between", mix(0, 1))

	r := e.search("q=+e0+&contentType=application/pdf&meta.numberOfPages.gte=0&limit=7")
	if r.SearchID == nil {
		t.Fatal("missing searchId")
	}
	// The metadata filter excludes everything (no metadata): stored with 0 results.
	ctx := context.Background()
	s := e.client.Search.Query().Where(entsearch.ID(uuid.MustParse(*r.SearchID))).WithBucket().WithAPIKey().OnlyX(ctx)
	if s.Query != "e0" || s.ResultCount != 0 || s.Edges.Bucket.ID != e.bkt.ID || s.Edges.APIKey.ID != e.keyID || s.LatencyMs < 0 {
		t.Fatalf("search = %+v", s)
	}
	params, _ := json.Marshal(s.Params)
	want := `{"allVersions":false,"contentTypes":["application/pdf"],"groupBy":"chunk","limit":7,"metadata":[{"op":"gte","prop":"numberOfPages","values":["0"]}],"minScore":0}`
	if string(params) != want {
		t.Fatalf("params = %s\nwant     %s", params, want)
	}

	r = e.search("q=e0")
	s = e.client.Search.GetX(ctx, uuid.MustParse(*r.SearchID))
	if s.ResultCount != 2 {
		t.Fatalf("result_count = %d", s.ResultCount)
	}
	rows := e.client.SearchResult.Query().Where(searchresult.HasSearchWith(entsearch.ID(s.ID))).
		Order(ent.Asc(searchresult.FieldRank)).AllX(ctx)
	if len(rows) != 2 {
		t.Fatalf("rows = %d", len(rows))
	}
	for i, want := range []struct {
		pos   int
		score float64
	}{{0, 1}, {3, 0.707107}} {
		row := rows[i]
		if row.Rank != i+1 || row.VersionID != v.ID || row.ChunkPosition != want.pos || math.Abs(row.Score-want.score) > 1e-6 {
			t.Fatalf("row %d = %+v", i, row)
		}
	}

	// Searches go with their bucket.
	for _, o := range e.client.Object.Query().Where(object.HasBucketWith(bucket.ID(e.bkt.ID))).AllX(ctx) {
		e.client.ObjectVersion.Delete().Where(objectversion.HasObjectWith(object.ID(o.ID))).ExecX(ctx)
		e.client.Object.DeleteOne(o).ExecX(ctx)
	}
	e.client.Bucket.DeleteOneID(e.bkt.ID).ExecX(ctx)
	if n := e.client.Search.Query().Where(entsearch.ID(s.ID)).CountX(ctx); n != 0 {
		t.Fatalf("search survived bucket delete")
	}
	if n := e.client.SearchResult.Query().Where(searchresult.HasSearchWith(entsearch.ID(s.ID))).CountX(ctx); n != 0 {
		t.Fatalf("results survived bucket delete")
	}
}

func TestSearch_EmbeddingsUnavailable(t *testing.T) {
	e := setupSearch(t)
	e.doc(e.bkt, "a", "text/plain", "a", unit(0))
	ctx := context.Background()
	count := func() int {
		return e.client.Search.Query().Where(entsearch.HasBucketWith(bucket.ID(e.bkt.ID))).CountX(ctx)
	}

	e.emb.err = fmt.Errorf("embed: %w", embeddings.ErrUnavailable)
	rec := e.raw(e.key, "q=e0")
	if rec.Code != 503 || errCode(t, rec) != "embeddings_unavailable" {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
	// Any other failure of the embeddings service (4xx, bad response) is an outage too.
	e.emb.err = errors.New("embeddings: status 413: too large")
	if rec := e.raw(e.key, "q=e0"); rec.Code != 503 || errCode(t, rec) != "embeddings_unavailable" {
		t.Fatalf("other error = %d %s", rec.Code, rec.Body)
	}
	if n := count(); n != 0 {
		t.Fatalf("stored %d searches", n)
	}
}

func TestSearch_EmbeddingsBadDimension(t *testing.T) {
	e := setupSearch(t)
	e.doc(e.bkt, "a", "text/plain", "a", unit(0))
	e.emb.dims = embeddings.Dimensions - 1
	rec := e.raw(e.key, "q=e0")
	if rec.Code != 503 || errCode(t, rec) != "embeddings_unavailable" {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
	if n := e.client.Search.Query().Where(entsearch.HasBucketWith(bucket.ID(e.bkt.ID))).CountX(context.Background()); n != 0 {
		t.Fatalf("stored %d searches", n)
	}
}

func TestSearch_EmbeddingsBadCount(t *testing.T) {
	e := setupSearch(t)
	e.doc(e.bkt, "a", "text/plain", "a", unit(0))
	e.emb.extra = 1
	rec := e.raw(e.key, "q=e0")
	if rec.Code != 503 || errCode(t, rec) != "embeddings_unavailable" {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
	if n := e.client.Search.Query().Where(entsearch.HasBucketWith(bucket.ID(e.bkt.ID))).CountX(context.Background()); n != 0 {
		t.Fatalf("stored %d searches", n)
	}
}

func TestSearch_InvalidParamsSkipEmbedding(t *testing.T) {
	e := setupSearch(t)
	for _, q := range []string{"", "q=e0&limit=0", "q=e0&meta.color.eq=red", "q=e0&foo=1",
		"q=e0&meta.wordCount.gte=1e-20000", "q=e0&meta.wordCount.gte=1e400",
		"q=e0&meta.wordCount.gte=" + strings.Repeat("1234567890", 4),
		"q=e0%00", "q=e0&contentType=text%2F%FF", "q=e0&meta.name.eq=a%00"} {
		if rec := e.raw(e.key, q); rec.Code != 400 || errCode(t, rec) != "invalid_search" {
			t.Fatalf("%q = %d %s", q, rec.Code, rec.Body)
		}
	}
	if e.emb.calls != 0 {
		t.Fatalf("embedder called %d times", e.emb.calls)
	}
}

func TestSearch_CallerCanceled(t *testing.T) {
	e := setupSearch(t)
	e.doc(e.bkt, "a", "text/plain", "a", unit(0))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.emb.cancel = cancel
	req := httptest.NewRequest("GET", "/v1/search?q=e0", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+e.key)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Body.Len() != 0 {
		t.Fatalf("canceled request wrote %d %s", rec.Code, rec.Body)
	}
}

func TestSearch_StoreFailureStillAnswers(t *testing.T) {
	e := setupSearch(t)
	e.doc(e.bkt, "a", "text/plain", "a", unit(0))
	conn := testutil.OpenConn(t)
	c := &searchController{
		svc:           &service{client: e.client, repo: &repository{db: conn.DB()}, emb: e.emb},
		publicBaseURL: testBaseURL,
	}
	// An unknown key id makes the Search insert fail its foreign key.
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{KeyID: uuid.New(), BucketID: e.bkt.ID, BucketName: e.bkt.Name})
	req := httptest.NewRequest("GET", "/v1/search?q=e0", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	c.search(rec, req)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "searchId") {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
	var r searchJSON
	decode(t, rec, &r)
	if got := contents(r); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("hits = %v", got)
	}
}

func qual(q entchunk.Quality) *entchunk.Quality { return &q }

func TestSearch_RejectedNeverReturned(t *testing.T) {
	e := setupSearch(t)
	v := e.version(e.object(e.bkt, "a"), "text/plain")
	e.proc(v, versionprocessing.StatusCompleted)
	e.chunkQ(v, 0, "rejected", unit(0), qual(entchunk.QualityRejected), nil)
	e.chunkQ(v, 1, "unassessed", unit(0), nil, nil)
	e.chunk(v, 2, "kept", mix(0, 1))
	if got := contents(e.search("q=e0")); !slices.Equal(got, []string{"kept"}) {
		t.Fatalf("hits = %v", got)
	}
}

func TestSearch_ChunkQualityInResponse(t *testing.T) {
	e := setupSearch(t)
	v := e.version(e.object(e.bkt, "a"), "text/plain")
	e.proc(v, versionprocessing.StatusCompleted)
	reasons := []chunkquality.Reason{{Rule: "stopword_ratio", Verdict: chunkquality.Flagged, Value: 0.7, Threshold: 0.6}}
	e.chunkQ(v, 0, "flagged", unit(0), qual(entchunk.QualityFlagged), reasons)
	e.chunk(v, 1, "accepted", mix(0, 1))
	r := e.search("q=e0")
	if len(r.Results) != 2 {
		t.Fatalf("hits = %v", contents(r))
	}
	f, a := r.Results[0].Chunk.Quality, r.Results[1].Chunk.Quality
	if f == nil || f.Verdict != "flagged" || !reflect.DeepEqual(f.Reasons, reasons) {
		t.Fatalf("flagged quality = %+v", f)
	}
	if a == nil || a.Verdict != "accepted" || a.Reasons == nil || len(a.Reasons) != 0 {
		t.Fatalf("accepted quality = %+v", a)
	}
}

// threeHits stores chunks scoring 1, ~0.707 and 0 against q=e0.
func threeHits(e *searchEnv) {
	v := e.version(e.object(e.bkt, "a"), "text/plain")
	e.proc(v, versionprocessing.StatusCompleted)
	e.chunk(v, 0, "exact", unit(0))
	e.chunk(v, 1, "between", mix(0, 1))
	e.chunk(v, 2, "far", unit(1))
}

func TestSearch_MinScoreCuts(t *testing.T) {
	e := setupSearch(t)
	threeHits(e)
	r := e.search("q=e0&minScore=0.6")
	if got := contents(r); !slices.Equal(got, []string{"exact", "between"}) {
		t.Fatalf("hits = %v", got)
	}
	for i, h := range r.Results {
		if h.Rank != i+1 {
			t.Fatalf("hit %d rank %d", i, h.Rank)
		}
	}
	id := uuid.MustParse(*r.SearchID)
	s := e.client.Search.GetX(context.Background(), id)
	if s.ResultCount != 2 || s.Params["minScore"] != 0.6 {
		t.Fatalf("stored search: count %d params %v", s.ResultCount, s.Params)
	}
}

func TestSearch_MinScoreDefaultFromDeps(t *testing.T) {
	e := setupSearch(t)
	threeHits(e)
	conn := testutil.OpenConn(t)
	mux := http.NewServeMux()
	RegisterRoutes(mux, Deps{Client: e.client, DB: conn.DB(), Embedder: e.emb, PublicBaseURL: testBaseURL, MinScore: 0.9}, keyAuth(e.client))
	e.h = mux
	if got := contents(e.search("q=e0")); !slices.Equal(got, []string{"exact"}) {
		t.Fatalf("default 0.9: %v", got)
	}
	if got := contents(e.search("q=e0&minScore=0")); len(got) != 3 {
		t.Fatalf("minScore=0: %v", got)
	}
}

func TestSearch_MinScoreDoesNotForceExactRerun(t *testing.T) {
	e := setupSearch(t)
	threeHits(e)
	conn := testutil.OpenConn(t)
	var calls []bool
	c := &searchController{
		svc: &service{client: e.client, repo: &repository{db: conn.DB(), tune: func(exact bool) []string {
			calls = append(calls, exact)
			return nil
		}}, emb: e.emb},
		publicBaseURL: testBaseURL,
	}
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{KeyID: e.keyID, BucketID: e.bkt.ID, BucketName: e.bkt.Name})
	rec := httptest.NewRecorder()
	c.search(rec, httptest.NewRequest("GET", "/v1/search?q=e0&limit=3&minScore=0.9", nil).WithContext(ctx))
	var r searchJSON
	decode(t, rec, &r)
	if got := contents(r); !slices.Equal(got, []string{"exact"}) {
		t.Fatalf("hits = %v", got)
	}
	if !slices.Equal(calls, []bool{false}) {
		t.Fatalf("tune calls = %v, want one approximate pass only", calls)
	}
}

func TestSearch_MinScoreGroupByVersion(t *testing.T) {
	e := setupSearch(t)
	e.doc(e.bkt, "a", "text/plain", "best", unit(0))
	e.doc(e.bkt, "b", "text/plain", "weak", unit(1))
	if got := contents(e.search("q=e0&groupBy=version&minScore=0.5")); !slices.Equal(got, []string{"best"}) {
		t.Fatalf("hits = %v", got)
	}
}

func TestSearch_ResponseEnvelope(t *testing.T) {
	e := setupSearch(t)
	e.doc(e.bkt, "a", "text/plain", "one", unit(0))
	e.doc(e.bkt, "b", "text/plain", "two", mix(0, 1))
	rec := e.raw(e.key, "q=+e0+")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"notice":null`) {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
	var r searchJSON
	decode(t, rec, &r)
	if r.Query != "e0" || r.Count != 2 || r.Count != len(r.Results) || r.Stats.VersionsSearched != 2 || r.Stats.BelowMinScore != 0 {
		t.Fatalf("envelope = %+v", r)
	}
	want := map[string]any{"limit": float64(10), "minScore": float64(0), "allVersions": false, "groupBy": "chunk",
		"contentTypes": []any{}, "metadata": []any{}}
	if !reflect.DeepEqual(r.Params, want) {
		t.Fatalf("params = %v", r.Params)
	}
}

// meetingCase is the owner's case: one object whose newest completed
// version has no text while an older one does.
func meetingCase(e *searchEnv) {
	o := e.object(e.bkt, "meeting")
	old := e.version(o, "image/png")
	e.proc(old, versionprocessing.StatusCompleted)
	e.chunk(old, 0, "meeting host", unit(0))
	newest := e.version(o, "image/png")
	e.proc(newest, versionprocessing.StatusCompleted)
}

func TestSearch_NoticeCurrentVersionsHaveNoText(t *testing.T) {
	e := setupSearch(t)
	meetingCase(e)
	r := e.search("q=e0")
	if len(r.Results) != 0 || r.Notice == nil || r.Notice.Code != "current_versions_have_no_text" || !strings.Contains(r.Notice.Message, "allVersions=true") {
		t.Fatalf("got %+v", r)
	}
	if r.Stats.VersionsSearched != 1 {
		t.Fatalf("versionsSearched = %d", r.Stats.VersionsSearched)
	}
	r = e.search("q=e0&allVersions=true")
	if got := contents(r); !slices.Equal(got, []string{"meeting host"}) || r.Notice != nil {
		t.Fatalf("allVersions: %v %+v", got, r.Notice)
	}
}

func TestSearch_NoticeAllBelowMinScore(t *testing.T) {
	e := setupSearch(t)
	e.doc(e.bkt, "a", "text/plain", "weak", mix(0, 1))
	r := e.search("q=e0&minScore=0.99")
	if len(r.Results) != 0 || r.Notice == nil || r.Notice.Code != "all_below_min_score" || r.Stats.BelowMinScore != 1 ||
		!strings.Contains(r.Notice.Message, "0.99") {
		t.Fatalf("got %+v", r)
	}
}

func TestSearch_NoticeNoSearchableVersions(t *testing.T) {
	e := setupSearch(t)
	r := e.search("q=e0")
	if r.Notice == nil || r.Notice.Code != "no_searchable_versions" || r.Stats.VersionsSearched != 0 {
		t.Fatalf("got %+v", r)
	}
}

func TestSearch_NoticeRespectsFilters(t *testing.T) {
	e := setupSearch(t)
	meetingCase(e)
	r := e.search("q=e0&contentType=text/csv")
	if r.Notice == nil || r.Notice.Code != "no_searchable_versions" || r.Stats.VersionsSearched != 0 {
		t.Fatalf("got %+v", r)
	}
}

func TestSearch_MinScoreZeroKeepsNegativeScores(t *testing.T) {
	e := setupSearch(t)
	v := e.version(e.object(e.bkt, "a"), "text/plain")
	e.proc(v, versionprocessing.StatusCompleted)
	opposite := unit(0)
	opposite[0] = -1
	e.chunk(v, 0, "opposite", opposite)
	r := e.search("q=e0&minScore=0")
	if got := contents(r); !slices.Equal(got, []string{"opposite"}) || r.Stats.BelowMinScore != 0 {
		t.Fatalf("hits = %v, belowMinScore %d", got, r.Stats.BelowMinScore)
	}
}
