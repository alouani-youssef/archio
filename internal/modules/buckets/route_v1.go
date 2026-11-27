package buckets

import (
	"net/http"

	"archio/internal/ent"
)

// RegisterRoutes mounts the bucket endpoints: creating, listing and deleting
// a group's buckets is an admin task (basic), while an API key can read its
// own bucket (keyAuth).
func RegisterRoutes(mux *http.ServeMux, client *ent.Client, keyAuth, basic func(http.Handler) http.Handler) {
	c := &controller{svc: &service{repo: &repository{client: client}}}
	admin := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, basic(h)) }
	admin("POST /v1/admin/groups/{groupId}/buckets", c.create)
	admin("GET /v1/admin/groups/{groupId}/buckets", c.list)
	admin("DELETE /v1/admin/groups/{groupId}/buckets/{bucket}", c.delete)
	mux.Handle("GET /v1/buckets/{bucket}", keyAuth(http.HandlerFunc(c.get)))
}
