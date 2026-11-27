// Package search serves per-bucket search keys and the search endpoints.
package search

import (
	"net/http"

	"archio/internal/ent"
	"archio/internal/middlewares"
	apperr "archio/pkg/errors"
)

// RegisterRoutes mounts search-key management behind the group keyAuth and
// the search endpoints behind SearchKeyAuth.
func RegisterRoutes(mux *http.ServeMux, client *ent.Client, keyAuth func(http.Handler) http.Handler) {
	k := &keysController{client: client}
	mux.Handle("POST /v1/buckets/{bucket}/search-keys", keyAuth(http.HandlerFunc(k.create)))
	mux.Handle("GET /v1/buckets/{bucket}/search-keys", keyAuth(http.HandlerFunc(k.list)))
	mux.Handle("DELETE /v1/buckets/{bucket}/search-keys/{id}", keyAuth(http.HandlerFunc(k.revoke)))

	// Placeholder until search itself lands.
	mux.Handle("GET /v1/search", middlewares.SearchKeyAuth(client)(http.HandlerFunc(notImplemented)))
}

func notImplemented(w http.ResponseWriter, _ *http.Request) {
	apperr.Write(w, apperr.New(http.StatusNotImplemented, "not_implemented", "search is not implemented yet"))
}
