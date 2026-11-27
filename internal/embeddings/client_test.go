package embeddings

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type embedRequest struct {
	Inputs   []string `json:"inputs"`
	Truncate bool     `json:"truncate"`
}

func vec(dim int, first float32) []float32 {
	v := make([]float32, dim)
	v[0] = first
	return v
}

func TestEmbed_BatchesInOrder(t *testing.T) {
	var mu sync.Mutex
	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embed" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var req embedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if !req.Truncate {
			t.Error("truncate must be true")
		}
		mu.Lock()
		sizes = append(sizes, len(req.Inputs))
		mu.Unlock()
		out := make([][]float32, len(req.Inputs))
		for i, in := range req.Inputs {
			n, _ := strconv.Atoi(in)
			out[i] = vec(Dimensions, float32(n))
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	texts := make([]string, 70)
	for i := range texts {
		texts[i] = strconv.Itoa(i)
	}
	got, err := New(Config{BaseURL: srv.URL, BatchSize: 32}).Embed(context.Background(), texts)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 70 {
		t.Fatalf("got %d vectors", len(got))
	}
	for i, v := range got {
		if int(v[0]) != i {
			t.Fatalf("vector %d out of order: %v", i, v[0])
		}
	}
	if len(sizes) != 3 || sizes[0] != 32 || sizes[1] != 32 || sizes[2] != 6 {
		t.Fatalf("batch sizes = %v", sizes)
	}
}

// TEI rejects requests with more than max-client-batch-size inputs (32 in
// Compose), so the client never sends more than MaxBatch however it is configured.
func TestEmbed_BatchSizeClampedToMax(t *testing.T) {
	var mu sync.Mutex
	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req embedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		mu.Lock()
		sizes = append(sizes, len(req.Inputs))
		mu.Unlock()
		if len(req.Inputs) > MaxBatch {
			http.Error(w, "batch size too large", http.StatusUnprocessableEntity)
			return
		}
		out := make([][]float32, len(req.Inputs))
		for i := range out {
			out[i] = vec(Dimensions, 1)
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	if MaxBatch != 32 {
		t.Fatalf("MaxBatch = %d, want 32", MaxBatch)
	}
	for _, size := range []int{0, -1, 100} {
		sizes = nil
		got, err := New(Config{BaseURL: srv.URL, BatchSize: size}).Embed(context.Background(), make([]string, 70))
		if err != nil {
			t.Fatalf("BatchSize %d: %v", size, err)
		}
		if len(got) != 70 {
			t.Fatalf("BatchSize %d: got %d vectors", size, len(got))
		}
		if len(sizes) != 3 || sizes[0] != 32 || sizes[1] != 32 || sizes[2] != 6 {
			t.Fatalf("BatchSize %d: batch sizes = %v", size, sizes)
		}
	}
	sizes = nil
	if _, err := New(Config{BaseURL: srv.URL, BatchSize: 10}).Embed(context.Background(), make([]string, 25)); err != nil {
		t.Fatal(err)
	}
	if len(sizes) != 3 || sizes[0] != 10 || sizes[2] != 5 {
		t.Fatalf("BatchSize 10: batch sizes = %v", sizes)
	}
}

func TestEmbed_DimensionMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([][]float32{vec(767, 1)})
	}))
	defer srv.Close()
	_, err := New(Config{BaseURL: srv.URL}).Embed(context.Background(), []string{"a"})
	if err == nil || errors.Is(err, ErrUnavailable) {
		t.Fatalf("want non-unavailable error, got %v", err)
	}
}

func TestEmbed_CountMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([][]float32{vec(Dimensions, 1)})
	}))
	defer srv.Close()
	_, err := New(Config{BaseURL: srv.URL}).Embed(context.Background(), []string{"a", "b"})
	if err == nil || errors.Is(err, ErrUnavailable) {
		t.Fatalf("want non-unavailable error, got %v", err)
	}
}

func TestEmbed_Unavailable(t *testing.T) {
	for _, code := range []int{http.StatusServiceUnavailable, http.StatusTooManyRequests} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		_, err := New(Config{BaseURL: srv.URL}).Embed(context.Background(), []string{"a"})
		srv.Close()
		if !errors.Is(err, ErrUnavailable) {
			t.Errorf("status %d: want ErrUnavailable, got %v", code, err)
		}
	}

	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	_, err := New(Config{BaseURL: url}).Embed(context.Background(), []string{"a"})
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("closed server: want ErrUnavailable, got %v", err)
	}
	if err := New(Config{BaseURL: url}).Ping(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Errorf("ping closed server: want ErrUnavailable, got %v", err)
	}
}

func TestEmbed_ClientErrorIsNotUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	_, err := New(Config{BaseURL: srv.URL}).Embed(context.Background(), []string{"a"})
	if err == nil || errors.Is(err, ErrUnavailable) {
		t.Fatalf("want plain error, got %v", err)
	}
}

func TestEmbed_RecordedResponse(t *testing.T) {
	body, err := os.ReadFile("testdata/embed.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	got, err := New(Config{BaseURL: srv.URL}).Embed(context.Background(), []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || len(got[0]) != Dimensions || len(got[1]) != Dimensions {
		t.Fatalf("unexpected shape: %d vectors", len(got))
	}
}

func TestEmbed_Empty(t *testing.T) {
	got, err := New(Config{BaseURL: "http://127.0.0.1:1"}).Embed(context.Background(), nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestEmbed_Live(t *testing.T) {
	url := os.Getenv("EMBEDDINGS_URL")
	if url == "" {
		t.Skip("EMBEDDINGS_URL not set")
	}
	c := New(Config{BaseURL: strings.TrimRight(url, "/")})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.Ping(ctx); err != nil {
		t.Skipf("embeddings service not reachable: %v", err)
	}
	got, err := c.Embed(ctx, []string{"hello"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[0]) != Dimensions {
		t.Fatalf("unexpected shape")
	}
}

func stallServer(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	return srv
}

func TestEmbed_CallerContextCancelled(t *testing.T) {
	srv := stallServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err := New(Config{BaseURL: srv.URL}).Embed(ctx, []string{"a"})
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("want Canceled and not ErrUnavailable, got %v", err)
	}
}

func TestEmbed_CallerDeadlineExceeded(t *testing.T) {
	srv := stallServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := New(Config{BaseURL: srv.URL}).Embed(ctx, []string{"a"})
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("want DeadlineExceeded and not ErrUnavailable, got %v", err)
	}
}

func TestPing_CallerContextCancelled(t *testing.T) {
	srv := stallServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	err := New(Config{BaseURL: srv.URL}).Ping(ctx)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("want Canceled and not ErrUnavailable, got %v", err)
	}
}

func TestPing_CallerDeadlineExceeded(t *testing.T) {
	srv := stallServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := New(Config{BaseURL: srv.URL}).Ping(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("want DeadlineExceeded and not ErrUnavailable, got %v", err)
	}
}
