// Package search serves the search, feedback and search-metrics endpoints.
package search

import (
	"database/sql"
	"net/http"

	"archio/internal/ent"
)

// Deps are the search module's dependencies.
type Deps struct {
	Client *ent.Client
	// DB is the raw pool the vector search runs on.
	DB       *sql.DB
	Embedder Embedder
	// PublicBaseURL prefixes each hit's readUrl, as in the objects module.
	PublicBaseURL string
	// MinScore is the default minScore (SEARCH_MIN_SCORE); 0 keeps every hit.
	MinScore float64
}

// RegisterRoutes mounts the search endpoints behind keyAuth; the searched
// bucket is always the API key's bucket.
func RegisterRoutes(mux *http.ServeMux, d Deps, keyAuth func(http.Handler) http.Handler) {
	s := &searchController{
		svc:           &service{client: d.Client, repo: &repository{db: d.DB}, emb: d.Embedder},
		publicBaseURL: d.PublicBaseURL,
		minScore:      d.MinScore,
	}
	mux.Handle("GET /v1/search", keyAuth(http.HandlerFunc(s.search)))

	f := &feedbackController{client: d.Client}
	mux.Handle("POST /v1/search/{searchId}/feedback", keyAuth(http.HandlerFunc(f.rate)))

	m := &metricsController{client: d.Client, db: d.DB}
	mux.Handle("GET /v1/buckets/{bucket}/search-metrics", keyAuth(http.HandlerFunc(m.get)))
}
