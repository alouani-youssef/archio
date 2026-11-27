package health_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"archio/internal/modules/health"
)

type checker struct{ err error }

func (c checker) Ping(context.Context) error { return c.err }

func serve(t *testing.T, d health.Dependencies) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	health.NewHandler(d).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	var body struct {
		Status       string         `json:"status"`
		Dependencies map[string]any `json:"dependencies"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return rec.Code, body.Dependencies
}

func core() health.Dependencies {
	return health.Dependencies{Postgres: checker{}, Redis: checker{}, RabbitMQ: checker{}}
}

func TestHealth_EmbeddingsDownStillReady(t *testing.T) {
	d := core()
	d.Embeddings = checker{err: errors.New("down")}
	code, deps := serve(t, d)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if deps["embeddings"] != "unavailable" {
		t.Fatalf("embeddings = %v, want unavailable", deps["embeddings"])
	}
}

func TestHealth_EmbeddingsReported(t *testing.T) {
	d := core()
	d.Embeddings = checker{}
	code, deps := serve(t, d)
	if code != http.StatusOK || deps["embeddings"] != "ok" {
		t.Fatalf("status = %d, embeddings = %v", code, deps["embeddings"])
	}
}

func TestHealth_EmbeddingsOmittedWhenNotConfigured(t *testing.T) {
	_, deps := serve(t, core())
	if _, ok := deps["embeddings"]; ok {
		t.Fatalf("embeddings reported without a checker: %v", deps)
	}
}

func TestHealth_CoreDependencyDownIsNotReady(t *testing.T) {
	d := core()
	d.Redis = checker{err: errors.New("down")}
	d.Embeddings = checker{}
	if code, _ := serve(t, d); code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", code)
	}
}
