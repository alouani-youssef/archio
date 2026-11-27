package docling

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"archio/internal/embeddings"
	"archio/internal/ent"
	"archio/internal/ent/chunk"
	"archio/internal/ent/metadata"
	"archio/internal/ent/objectversion"
	"archio/internal/ent/versionprocessing"
	"archio/internal/processing"
	"archio/internal/processing/indexing"
	"archio/internal/storage"
	"archio/internal/testutil"
	"archio/internal/textindex"
	"github.com/pgvector/pgvector-go"
)

type fakeConverter struct {
	calls    atomic.Int32
	filename string
	result   *Result
	err      error
	during   func()
}

func (f *fakeConverter) Convert(_ context.Context, filename string, body io.ReadSeeker) (*Result, error) {
	f.calls.Add(1)
	f.filename = filename
	if _, err := io.ReadAll(body); err != nil {
		return nil, err
	}
	if f.during != nil {
		f.during()
	}
	return f.result, f.err
}

// fixtureResult parses the recorded docling result and adds two chunks.
func fixtureResult(t *testing.T) *Result {
	t.Helper()
	raw, err := os.ReadFile("testdata/result.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Document struct {
			MD   string          `json:"md_content"`
			JSON json.RawMessage `json:"json_content"`
		} `json:"document"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return &Result{
		Markdown: doc.Document.MD,
		Document: doc.Document.JSON,
		Chunks: []Chunk{
			{Text: "first", Headings: []string{"A"}, Pages: []int{1}},
			{Text: "second", Headings: []string{"A", "B"}, Pages: []int{1, 2}},
		},
	}
}

type env struct {
	*testutil.Fixture
	blobs storage.Storage
}

func newEnv(t *testing.T) *env {
	t.Helper()
	f := testutil.NewFixture(t)
	blobs, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &env{Fixture: f, blobs: blobs}
}

// version creates a version with real bytes in storage.
func (e *env) version(t *testing.T, contentType, identifier string) *ent.ObjectVersion {
	t.Helper()
	ctx := context.Background()
	o := e.Client.Object.Create().SetIdentifier(identifier).SetBucket(e.Bucket).SaveX(ctx)
	key := testutil.Unique("blob")
	if _, _, err := e.blobs.Put(ctx, key, bytes.NewReader([]byte("%PDF-fake"))); err != nil {
		t.Fatal(err)
	}
	return e.Client.ObjectVersion.Create().SetObject(o).SetSize(9).SetChecksumSha256(testutil.Unique("sum")).
		SetContentType(contentType).SetStorageKey(key).SaveX(ctx)
}

func meta(t *testing.T, e *env, v *ent.ObjectVersion) map[string]any {
	t.Helper()
	rows := e.Client.MetaData.Query().Where(metadata.HasVersionWith(objectversion.ID(v.ID))).AllX(context.Background())
	out := map[string]any{}
	for _, r := range rows {
		out[r.PropertyIri] = r.Value["value"]
	}
	return out
}

func TestConversion_UnsupportedSkipsWithoutCalling(t *testing.T) {
	e := newEnv(t)
	conv := &fakeConverter{}
	v := e.version(t, "application/zip", "a.zip")
	out, err := NewConversion(e.Client, e.blobs, conv).Run(context.Background(), v, e.Event(v))
	if err != nil || out.Skip == nil || *out.Skip != versionprocessing.SkipReasonUnsupportedContentType || conv.calls.Load() != 0 {
		t.Fatalf("out %+v err %v calls %d", out, err, conv.calls.Load())
	}
}

func TestConversion_WritesResults(t *testing.T) {
	e := newEnv(t)
	res := fixtureResult(t)
	conv := &fakeConverter{result: res}
	v := e.version(t, "Application/PDF", "docs/guide.pdf")
	out, err := NewConversion(e.Client, e.blobs, conv).Run(context.Background(), v, e.Event(v))
	if err != nil || out != (processing.PhaseOutcome{}) {
		t.Fatalf("out %+v err %v", out, err)
	}
	if conv.filename != "guide.pdf" {
		t.Fatalf("filename = %q", conv.filename)
	}
	ctx := context.Background()
	content := v.QueryContent().OnlyX(ctx)
	if content.Markdown != res.Markdown {
		t.Fatal("markdown mismatch")
	}
	chunks := v.QueryChunks().Order(ent.Asc(chunk.FieldPosition)).AllX(ctx)
	if len(chunks) != 2 || chunks[0].Position != 0 || chunks[1].Position != 1 || chunks[1].Content != "second" ||
		len(chunks[1].Headings) != 2 || len(chunks[1].Pages) != 2 || chunks[0].Embedding != nil {
		t.Fatalf("chunks = %+v", chunks)
	}
	m := meta(t, e, v)
	if len(m) != 4 || m["https://schema.org/name"] != "Archio Document Processing Guide" ||
		m["https://schema.org/numberOfPages"] != float64(2) || m["https://schema.org/encodingFormat"] != "application/pdf" {
		t.Fatalf("meta = %#v", m)
	}
	if wc, _ := m["https://schema.org/wordCount"].(float64); wc <= 0 || int(wc) != len(strings.Fields(res.Markdown)) {
		t.Fatalf("wordCount = %v", m["https://schema.org/wordCount"])
	}
}

func TestConversion_RerunReplaces(t *testing.T) {
	e := newEnv(t)
	conv := &fakeConverter{result: fixtureResult(t)}
	v := e.version(t, "application/pdf", "g.pdf")
	c := NewConversion(e.Client, e.blobs, conv)
	ctx := context.Background()
	other := e.Client.MetaData.Create().SetVersion(v).SetPropertyIri("https://schema.org/author").SetValue(map[string]any{"value": "me"}).SaveX(ctx)
	for i := 0; i < 2; i++ {
		if _, err := c.Run(ctx, v, e.Event(v)); err != nil {
			t.Fatal(err)
		}
	}
	if n := v.QueryChunks().CountX(ctx); n != 2 {
		t.Fatalf("chunks = %d", n)
	}
	if n := v.QueryContent().CountX(ctx); n != 1 {
		t.Fatalf("content = %d", n)
	}
	if n := v.QueryMetadata().CountX(ctx); n != 5 {
		t.Fatalf("metadata = %d (foreign row must survive)", n)
	}
	if !e.Client.MetaData.Query().Where(metadata.ID(other.ID)).ExistX(ctx) {
		t.Fatal("foreign metadata deleted")
	}
}

func TestConversion_PermanentErrorSkips(t *testing.T) {
	e := newEnv(t)
	v := e.version(t, "application/pdf", "g.pdf")
	conv := &fakeConverter{err: ErrPermanent}
	out, err := NewConversion(e.Client, e.blobs, conv).Run(context.Background(), v, e.Event(v))
	if err != nil || out.Skip == nil || *out.Skip != versionprocessing.SkipReasonUnsupportedContentType {
		t.Fatalf("out %+v err %v", out, err)
	}
	if v.QueryChunks().CountX(context.Background())+v.QueryContent().CountX(context.Background())+v.QueryMetadata().CountX(context.Background()) != 0 {
		t.Fatal("rows written")
	}
}

func TestConversion_RetryableErrorWritesNothing(t *testing.T) {
	e := newEnv(t)
	v := e.version(t, "application/pdf", "g.pdf")
	conv := &fakeConverter{err: errors.New("503")}
	_, err := NewConversion(e.Client, e.blobs, conv).Run(context.Background(), v, e.Event(v))
	if err == nil {
		t.Fatal("want error")
	}
	if v.QueryChunks().CountX(context.Background())+v.QueryContent().CountX(context.Background()) != 0 {
		t.Fatal("rows written")
	}
}

func TestConversion_ZeroChunks(t *testing.T) {
	e := newEnv(t)
	res := fixtureResult(t)
	res.Chunks = nil
	v := e.version(t, "application/pdf", "g.pdf")
	if _, err := NewConversion(e.Client, e.blobs, &fakeConverter{result: res}).Run(context.Background(), v, e.Event(v)); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if v.QueryChunks().CountX(ctx) != 0 || v.QueryContent().CountX(ctx) != 1 || v.QueryMetadata().CountX(ctx) != 4 {
		t.Fatal("unexpected rows")
	}
}

func TestConversion_VersionDeletedDuringConvert(t *testing.T) {
	e := newEnv(t)
	v := e.version(t, "application/pdf", "g.pdf")
	conv := &fakeConverter{result: fixtureResult(t), during: func() {
		e.Client.ObjectVersion.DeleteOneID(v.ID).ExecX(context.Background())
	}}
	out, err := NewConversion(e.Client, e.blobs, conv).Run(context.Background(), v, e.Event(v))
	if err != nil || out != (processing.PhaseOutcome{}) {
		t.Fatalf("out %+v err %v", out, err)
	}
}

func TestConversion_OctetStreamPDFConverted(t *testing.T) {
	e := newEnv(t)
	v := e.version(t, "application/octet-stream", "folder/scan.pdf")
	conv := &fakeConverter{result: fixtureResult(t)}
	if _, err := NewConversion(e.Client, e.blobs, conv).Run(context.Background(), v, e.Event(v)); err != nil || conv.calls.Load() != 1 {
		t.Fatalf("err %v calls %d", err, conv.calls.Load())
	}
	if got := meta(t, e, v)["https://schema.org/encodingFormat"]; got != "application/pdf" {
		t.Fatalf("encodingFormat = %v, want application/pdf", got)
	}
}

func TestConversion_StripsNULCharacters(t *testing.T) {
	e := newEnv(t)
	res := &Result{
		Markdown: "# Ti\x00tle\n\nbody\x00 text",
		Document: json.RawMessage(`{"texts":[{"label":"title","text":"Re\u0000port"}],"pages":{"1":{},"2":{}}}`),
		Chunks: []Chunk{
			{Text: "fi\x00rst", Headings: []string{"A\x00", "B"}, Pages: []int{1}},
			{Text: "\x00\x00", Headings: []string{"gone"}},
			{Text: "second", Headings: []string{"C"}, Pages: []int{2}},
		},
	}
	v := e.version(t, "application/pdf", "g.pdf")
	if _, err := NewConversion(e.Client, e.blobs, &fakeConverter{result: res}).Run(context.Background(), v, e.Event(v)); err != nil {
		t.Fatalf("run: %v", err)
	}
	ctx := context.Background()
	if md := v.QueryContent().OnlyX(ctx).Markdown; md != "# Title\n\nbody text" {
		t.Fatalf("markdown = %q", md)
	}
	chunks := v.QueryChunks().Order(ent.Asc(chunk.FieldPosition)).AllX(ctx)
	if len(chunks) != 2 || chunks[0].Position != 0 || chunks[0].Content != "first" ||
		len(chunks[0].Headings) != 2 || chunks[0].Headings[0] != "A" || chunks[0].Headings[1] != "B" ||
		chunks[1].Position != 1 || chunks[1].Content != "second" {
		t.Fatalf("chunks = %+v", chunks)
	}
	if got := meta(t, e, v)["https://schema.org/name"]; got != "Report" {
		t.Fatalf("name = %q, want Report", got)
	}
}

func TestConversion_DropsBlankChunkKeepingPositionsContiguous(t *testing.T) {
	e := newEnv(t)
	res := fixtureResult(t)
	res.Chunks = []Chunk{{Text: "one"}, {Text: " \n\t "}, {Text: ""}, {Text: "two"}, {Text: "three"}}
	v := e.version(t, "application/pdf", "g.pdf")
	if _, err := NewConversion(e.Client, e.blobs, &fakeConverter{result: res}).Run(context.Background(), v, e.Event(v)); err != nil {
		t.Fatal(err)
	}
	chunks := v.QueryChunks().Order(ent.Asc(chunk.FieldPosition)).AllX(context.Background())
	want := []string{"one", "two", "three"}
	if len(chunks) != len(want) {
		t.Fatalf("chunks = %+v", chunks)
	}
	for i, c := range chunks {
		if c.Position != i || c.Content != want[i] {
			t.Fatalf("chunk %d = position %d content %q, want %d %q", i, c.Position, c.Content, i, want[i])
		}
	}
}

func TestConversion_MislabelledTypeUsesExtension(t *testing.T) {
	e := newEnv(t)
	v := e.version(t, "text/plain", "notes/todo.md")
	conv := &fakeConverter{result: fixtureResult(t)}
	if _, err := NewConversion(e.Client, e.blobs, conv).Run(context.Background(), v, e.Event(v)); err != nil || conv.calls.Load() != 1 {
		t.Fatalf("err %v calls %d", err, conv.calls.Load())
	}
	if got := meta(t, e, v)["https://schema.org/encodingFormat"]; got != "text/markdown" {
		t.Fatalf("encodingFormat = %v, want text/markdown", got)
	}
}

// A reconversion recreates the chunks unassessed and unembedded, so nothing
// stale stays searchable until the quality phase runs again.
func TestConversion_RerunResetsQuality(t *testing.T) {
	e := newEnv(t)
	c := NewConversion(e.Client, e.blobs, &fakeConverter{result: fixtureResult(t)})
	v := e.version(t, "application/pdf", "q.pdf")
	ctx := context.Background()
	if _, err := c.Run(ctx, v, e.Event(v)); err != nil {
		t.Fatal(err)
	}
	vec := pgvector.NewVector(make([]float32, embeddings.Dimensions))
	e.Client.Chunk.Update().Where(chunk.HasVersionWith(objectversion.ID(v.ID))).
		SetQuality(chunk.QualityAccepted).SetEmbedding(&vec).ExecX(ctx)
	if _, err := c.Run(ctx, v, e.Event(v)); err != nil {
		t.Fatal(err)
	}
	for _, ch := range v.QueryChunks().AllX(ctx) {
		if ch.Quality != nil || ch.Embedding != nil {
			t.Fatalf("chunk %d: quality %v, embedding set %v", ch.Position, ch.Quality, ch.Embedding != nil)
		}
	}
}

func TestConversion_RerunUnindexes(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	v := e.version(t, "application/pdf", "u.pdf")
	c := NewConversion(e.Client, e.blobs, &fakeConverter{result: fixtureResult(t)})
	if _, err := c.Run(ctx, v, e.Event(v)); err != nil {
		t.Fatal(err)
	}
	vec := pgvector.NewVector(make([]float32, embeddings.Dimensions))
	e.Client.Chunk.Update().Where(chunk.HasVersionWith(objectversion.ID(v.ID))).
		SetQuality(chunk.QualityAccepted).SetEmbedding(&vec).ExecX(ctx)
	if _, err := indexing.New(e.Client).Run(ctx, v, e.Event(v)); err != nil {
		t.Fatal(err)
	}
	if s, _ := textindex.LoadStats(ctx, e.Client, e.Bucket.ID, nil); s.Chunks == 0 {
		t.Fatal("nothing indexed before the rerun")
	}
	if _, err := c.Run(ctx, v, e.Event(v)); err != nil {
		t.Fatal(err)
	}
	s, err := textindex.LoadStats(ctx, e.Client, e.Bucket.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.Chunks != 0 || s.Terms != 0 {
		t.Fatalf("stats after rerun = %d/%d, want 0/0", s.Chunks, s.Terms)
	}
	if err := textindex.Verify(ctx, e.Client, e.Bucket.ID); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}
