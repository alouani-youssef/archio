// Package search serves per-bucket search keys and the search endpoints.
package search

import (
	"database/sql"
	"net/http"

	"archio/internal/ent"
	"archio/internal/middlewares"
)

// Deps are the search module's dependencies.
type Deps struct {
	Client *ent.Client
	// DB is the raw pool the vector search runs on.
	DB       *sql.DB
	Embedder Embedder
	// PublicBaseURL prefixes each hit's readUrl, as in the objects module.
	PublicBaseURL string
}

// RegisterRoutes mounts search-key management behind the group keyAuth and
// the search endpoints behind SearchKeyAuth.
func RegisterRoutes(mux *http.ServeMux, d Deps, keyAuth func(http.Handler) http.Handler) {
	k := &keysController{client: d.Client}
	mux.Handle("POST /v1/buckets/{bucket}/search-keys", keyAuth(http.HandlerFunc(k.create)))
	mux.Handle("GET /v1/buckets/{bucket}/search-keys", keyAuth(http.HandlerFunc(k.list)))
	mux.Handle("DELETE /v1/buckets/{bucket}/search-keys/{id}", keyAuth(http.HandlerFunc(k.revoke)))

	s := &searchController{
		svc:           &service{client: d.Client, repo: &repository{db: d.DB}, emb: d.Embedder},
		publicBaseURL: d.PublicBaseURL,
	}
	mux.Handle("GET /v1/search", middlewares.SearchKeyAuth(d.Client)(http.HandlerFunc(s.search)))
}
