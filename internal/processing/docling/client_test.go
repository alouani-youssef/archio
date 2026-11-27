package docling

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"archio/internal/processing"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fake replays the recorded docling-serve fixtures.
type fake struct {
	t *testing.T

	mu          sync.Mutex
	headers     []string // X-Api-Key per request (non-health)
	uploadSizes []int
	convFields  map[string][]string
	chunkFields map[string][]string
	filenames   []string

	submitStatus int    // if non-zero, submit endpoints answer with it
	convResult   string // fixture served for the convert result
	statusFixt   string // fixture served by polls once pending is done
	pendingPolls int    // pending answers before the final status
	alwaysPend   bool
	polls        map[string]int
}

func newFake(t *testing.T) *fake {
	return &fake{t: t, convResult: "result.json", statusFixt: "status_success.json", pendingPolls: 1, polls: map[string]int{}}
}

func (f *fake) handler() http.Handler {
	mux := http.NewServeMux()
	submit := func(kind string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.headers = append(f.headers, r.Header.Get("X-Api-Key"))
			if f.submitStatus != 0 {
				w.WriteHeader(f.submitStatus)
				_, _ = w.Write([]byte(`{"detail":"nope"}`))
				return
			}
			mr, err := r.MultipartReader()
			if err != nil {
				f.t.Errorf("multipart: %v", err)
				w.WriteHeader(400)
				return
			}
			fields := map[string][]string{}
			for {
				p, err := mr.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					f.t.Errorf("part: %v", err)
					break
				}
				if p.FormName() == "files" {
					n, _ := io.Copy(io.Discard, p)
					f.uploadSizes = append(f.uploadSizes, int(n))
					f.filenames = append(f.filenames, p.FileName())
					continue
				}
				b, _ := io.ReadAll(p)
				fields[p.FormName()] = append(fields[p.FormName()], string(b))
			}
			w.Header().Set("Content-Type", "application/json")
			if kind == "convert" {
				f.convFields = fields
				_, _ = w.Write(fixture(f.t, "submit.json"))
			} else {
				f.chunkFields = fields
				_, _ = w.Write(fixture(f.t, "chunk_submit.json"))
			}
		}
	}
	mux.HandleFunc("POST /v1/convert/file/async", submit("convert"))
	mux.HandleFunc("POST /v1/chunk/hybrid/file/async", submit("chunk"))
	mux.HandleFunc("GET /v1/status/poll/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.headers = append(f.headers, r.Header.Get("X-Api-Key"))
		id := r.PathValue("id")
		f.polls[id]++
		w.Header().Set("Content-Type", "application/json")
		if f.alwaysPend || f.polls[id] <= f.pendingPolls {
			_, _ = w.Write(fixture(f.t, "status_pending.json"))
			return
		}
		if id == chunkTaskID(f.t) {
			_, _ = w.Write(fixture(f.t, "chunk_status_success.json"))
			return
		}
		_, _ = w.Write(fixture(f.t, f.statusFixt))
	})
	mux.HandleFunc("GET /v1/result/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.headers = append(f.headers, r.Header.Get("X-Api-Key"))
		w.Header().Set("Content-Type", "application/json")
		if r.PathValue("id") == chunkTaskID(f.t) {
			_, _ = w.Write(fixture(f.t, "chunk_result.json"))
			return
		}
		_, _ = w.Write(fixture(f.t, f.convResult))
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	return mux
}

func chunkTaskID(t *testing.T) string {
	t.Helper()
	b := fixture(t, "chunk_submit.json")
	s := string(b)
	i := strings.Index(s, `"task_id":"`) + len(`"task_id":"`)
	return s[i : i+strings.Index(s[i:], `"`)]
}

func testClient(url, key string) *Client {
	return NewClient(Config{BaseURL: url, APIKey: key, PollInterval: 5 * time.Millisecond})
}

func TestConvert_Success(t *testing.T) {
	f := newFake(t)
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	pdf := fixture(t, "sample.pdf")

	res, err := testClient(srv.URL, "").Convert(context.Background(), "sample.pdf", strings.NewReader(string(pdf)))
	if err != nil {
		t.Fatal(err)
	}
	if res.Markdown == "" {
		t.Error("empty markdown")
	}
	if len(res.Document) == 0 || !strings.Contains(string(res.Document), "DoclingDocument") {
		t.Error("document json missing")
	}
	if len(res.Chunks) < 2 {
		t.Fatalf("chunks = %d", len(res.Chunks))
	}
	c0 := res.Chunks[0]
	if len(c0.Headings) == 0 || c0.Text == "" || len(c0.Pages) == 0 {
		t.Errorf("chunk0 = %+v", c0)
	}
	if got := f.convFields["to_formats"]; len(got) != 2 || got[0] != "md" || got[1] != "json" {
		t.Errorf("to_formats = %v", got)
	}
	if got := f.chunkFields["chunking_tokenizer"]; len(got) != 1 || got[0] != "ibm-granite/granite-embedding-278m-multilingual" {
		t.Errorf("tokenizer = %v", got)
	}
	if got := f.chunkFields["chunking_max_tokens"]; len(got) != 1 || got[0] != "512" {
		t.Errorf("max tokens = %v", got)
	}
	if len(f.filenames) != 2 || f.filenames[0] != "sample.pdf" || f.filenames[1] != "sample.pdf" {
		t.Errorf("filenames = %v", f.filenames)
	}
	// Each upload carries the whole file.
	if len(f.uploadSizes) != 2 || f.uploadSizes[0] != len(pdf) || f.uploadSizes[1] != len(pdf) {
		t.Errorf("upload sizes = %v, want 2x%d", f.uploadSizes, len(pdf))
	}
}

func TestConvert_SendsAPIKey(t *testing.T) {
	for _, key := range []string{"k", ""} {
		f := newFake(t)
		srv := httptest.NewServer(f.handler())
		if _, err := testClient(srv.URL, key).Convert(context.Background(), "a.pdf", strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
		srv.Close()
		if len(f.headers) < 6 {
			t.Fatalf("only %d requests", len(f.headers))
		}
		for _, h := range f.headers {
			if h != key {
				t.Errorf("key %q: header = %q", key, h)
			}
		}
	}
}

func TestConvert_RetryableErrors(t *testing.T) {
	for _, status := range []int{503, 429, 401, 403} {
		f := newFake(t)
		f.submitStatus = status
		srv := httptest.NewServer(f.handler())
		_, err := testClient(srv.URL, "").Convert(context.Background(), "a.pdf", strings.NewReader("x"))
		srv.Close()
		if err == nil || errors.Is(err, ErrPermanent) {
			t.Errorf("status %d: err = %v, want retryable", status, err)
		}
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // connection refused
	_, err := testClient(url, "").Convert(context.Background(), "a.pdf", strings.NewReader("x"))
	if err == nil || errors.Is(err, ErrPermanent) {
		t.Errorf("refused: err = %v", err)
	}

	// Result already consumed (404) is retryable.
	mux := http.NewServeMux()
	f := newFake(t)
	inner := f.handler()
	mux.Handle("/", inner)
	mux.HandleFunc("GET /v1/result/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()
	_, err = testClient(srv.URL, "").Convert(context.Background(), "a.pdf", strings.NewReader("x"))
	if err == nil || errors.Is(err, ErrPermanent) {
		t.Errorf("404 result: err = %v", err)
	}
}

func TestConvert_PermanentErrors(t *testing.T) {
	for _, status := range []int{415, 422, 400} {
		f := newFake(t)
		f.submitStatus = status
		srv := httptest.NewServer(f.handler())
		_, err := testClient(srv.URL, "").Convert(context.Background(), "a.bin", strings.NewReader("x"))
		srv.Close()
		if !errors.Is(err, ErrPermanent) {
			t.Errorf("status %d: err = %v, want ErrPermanent", status, err)
		}
	}
	for _, fx := range []string{"result_unsupported.json", "result_failure.json"} {
		f := newFake(t)
		f.convResult = fx
		srv := httptest.NewServer(f.handler())
		_, err := testClient(srv.URL, "").Convert(context.Background(), "a.bin", strings.NewReader("x"))
		srv.Close()
		if !errors.Is(err, ErrPermanent) {
			t.Errorf("%s: err = %v, want ErrPermanent", fx, err)
		}
		if fx == "result_unsupported.json" && !strings.Contains(err.Error(), "File format not allowed") {
			t.Errorf("error lacks docling message: %v", err)
		}
	}
}

func TestConvert_PollFailureWithoutResultIsRetryable(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle("/", newFake(t).handler())
	mux.HandleFunc("GET /v1/status/poll/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"task_id":"x","task_status":"failure","error_message":"boom"}`))
	})
	mux.HandleFunc("GET /v1/result/{id}", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	_, err := testClient(srv.URL, "").Convert(context.Background(), "a.pdf", strings.NewReader("x"))
	if err == nil || errors.Is(err, ErrPermanent) || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v, want retryable mentioning boom", err)
	}
}

func TestConvert_ContextCancelledWhilePolling(t *testing.T) {
	f := newFake(t)
	f.alwaysPend = true
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := testClient(srv.URL, "").Convert(ctx, "a.pdf", strings.NewReader("x"))
	if time.Since(start) > time.Second {
		t.Error("took too long")
	}
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrPermanent) || errors.Is(err, processing.ErrUnavailable) {
		t.Errorf("err = %v", err)
	}
}

func TestConvert_Unavailable(t *testing.T) {
	// Connection refused.
	srv := httptest.NewServer(http.NotFoundHandler())
	refused := srv.URL
	srv.Close()
	if _, err := testClient(refused, "").Convert(context.Background(), "a.pdf", strings.NewReader("x")); !errors.Is(err, processing.ErrUnavailable) {
		t.Errorf("refused: err = %v, want ErrUnavailable", err)
	}

	// 502/503/504 on submit, poll or result.
	for _, status := range []int{502, 503, 504} {
		f := newFake(t)
		f.submitStatus = status
		srv := httptest.NewServer(f.handler())
		_, err := testClient(srv.URL, "").Convert(context.Background(), "a.pdf", strings.NewReader("x"))
		srv.Close()
		if !errors.Is(err, processing.ErrUnavailable) || errors.Is(err, ErrPermanent) {
			t.Errorf("submit %d: err = %v, want ErrUnavailable", status, err)
		}
	}
	for _, route := range []string{"GET /v1/status/poll/{id}", "GET /v1/result/{id}", "POST /v1/chunk/hybrid/file/async"} {
		mux := http.NewServeMux()
		mux.Handle("/", newFake(t).handler())
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
		srv := httptest.NewServer(mux)
		_, err := testClient(srv.URL, "").Convert(context.Background(), "a.pdf", strings.NewReader("x"))
		srv.Close()
		if !errors.Is(err, processing.ErrUnavailable) {
			t.Errorf("%s 503: err = %v, want ErrUnavailable", route, err)
		}
	}

	// Connection dropped mid-request.
	mux := http.NewServeMux()
	mux.Handle("/", newFake(t).handler())
	mux.HandleFunc("GET /v1/status/poll/{id}", func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	})
	srv = httptest.NewServer(mux)
	_, err := testClient(srv.URL, "").Convert(context.Background(), "a.pdf", strings.NewReader("x"))
	srv.Close()
	if !errors.Is(err, processing.ErrUnavailable) {
		t.Errorf("dropped connection: err = %v, want ErrUnavailable", err)
	}

	// A transport timeout that is not the caller's deadline.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
		}
	}))
	c := NewClient(Config{BaseURL: slow.URL, PollInterval: 5 * time.Millisecond, HTTPClient: &http.Client{Timeout: 50 * time.Millisecond}})
	_, err = c.Convert(context.Background(), "a.pdf", strings.NewReader("x"))
	slow.Close()
	if !errors.Is(err, processing.ErrUnavailable) {
		t.Errorf("transport timeout: err = %v, want ErrUnavailable", err)
	}
}

func TestConvert_OtherFailuresAreNotUnavailable(t *testing.T) {
	for _, status := range []int{500, 429} {
		f := newFake(t)
		f.submitStatus = status
		srv := httptest.NewServer(f.handler())
		_, err := testClient(srv.URL, "").Convert(context.Background(), "a.pdf", strings.NewReader("x"))
		srv.Close()
		if err == nil || errors.Is(err, processing.ErrUnavailable) || errors.Is(err, ErrPermanent) {
			t.Errorf("status %d: err = %v, want plain retryable", status, err)
		}
	}
	// The caller cancelling a request in flight is not an outage.
	mux := http.NewServeMux()
	mux.Handle("/", newFake(t).handler())
	mux.HandleFunc("GET /v1/status/poll/{id}", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	hang := httptest.NewServer(mux)
	defer hang.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := testClient(hang.URL, "").Convert(ctx, "a.pdf", strings.NewReader("x"))
	if err == nil || errors.Is(err, processing.ErrUnavailable) {
		t.Errorf("caller deadline: err = %v, want not ErrUnavailable", err)
	}
}

func TestConvert_SendsDocumentTimeout(t *testing.T) {
	f := newFake(t)
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, PollInterval: 5 * time.Millisecond, DocumentTimeout: 720 * time.Second})
	if _, err := c.Convert(context.Background(), "a.pdf", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if got := f.convFields["document_timeout"]; len(got) != 1 || got[0] != "720" {
		t.Errorf("convert document_timeout = %v, want [720]", got)
	}
	if got := f.chunkFields["convert_document_timeout"]; len(got) != 1 || got[0] != "720" {
		t.Errorf("chunk convert_document_timeout = %v, want [720]", got)
	}

	f = newFake(t)
	srv2 := httptest.NewServer(f.handler())
	defer srv2.Close()
	if _, err := testClient(srv2.URL, "").Convert(context.Background(), "a.pdf", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.convFields["document_timeout"]; ok {
		t.Errorf("document_timeout sent with DocumentTimeout 0: %v", f.convFields)
	}
	if _, ok := f.chunkFields["convert_document_timeout"]; ok {
		t.Errorf("convert_document_timeout sent with DocumentTimeout 0: %v", f.chunkFields)
	}
}

func TestPing(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("path = %s", r.URL.Path)
		}
	}))
	defer ok.Close()
	if err := testClient(ok.URL, "").Ping(context.Background()); err != nil {
		t.Error(err)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer bad.Close()
	if err := testClient(bad.URL, "").Ping(context.Background()); err == nil {
		t.Error("want error")
	}
}

func TestConvert_Live(t *testing.T) {
	url := os.Getenv("DOCLING_URL")
	if url == "" {
		t.Skip("DOCLING_URL not set")
	}
	// Sends the per-document timeout too, so the live server validates the field names.
	c := NewClient(Config{BaseURL: url, APIKey: os.Getenv("DOCLING_API_KEY"), DocumentTimeout: 720 * time.Second})
	if err := c.Ping(context.Background()); err != nil {
		t.Skipf("docling not reachable: %v", err)
	}
	f, err := os.Open("testdata/sample.pdf")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	res, err := c.Convert(ctx, "sample.pdf", f)
	if err != nil {
		t.Fatal(err)
	}
	if res.Markdown == "" || len(res.Chunks) < 2 || len(res.Document) == 0 {
		t.Errorf("result = md %d, chunks %d, doc %d", len(res.Markdown), len(res.Chunks), len(res.Document))
	}
}
