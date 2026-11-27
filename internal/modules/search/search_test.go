package search

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"archio/internal/auth"
	"archio/internal/ent"
	"archio/internal/ent/apikey"
	"archio/internal/middlewares"
	"archio/internal/modules/admin"
)

// keyAuth is the API key middleware the app mounts in front of the search
// routes, backed by the real database authenticator.
func keyAuth(client *ent.Client) func(http.Handler) http.Handler {
	return middlewares.APIKeyAuth(admin.NewKeyAuthenticator(client))
}

func decode(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
}

func errCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	decode(t, rec, &out)
	return out.Error.Code
}

// One API key covers its bucket's search, feedback and metrics; anything
// else is rejected before the handler runs.
func TestAPIKeyAuth_OnSearchRoutes(t *testing.T) {
	e := setupSearch(t)
	ctx := context.Background()
	_, _, otherKey := e.newBucket()

	revoked, rprefix, rhash, _ := auth.GenerateKey()
	e.client.ApiKey.Create().SetName("dead").SetPrefix(rprefix).SetKeyHash(rhash).SetBucket(e.bkt).SetRevokedAt(time.Now()).SaveX(ctx)
	unknown, _, _, _ := auth.GenerateKey()

	metrics := "/v1/buckets/" + e.bkt.Name + "/search-metrics"
	call := func(path, authz string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		if authz != "" {
			req.Header.Set("Authorization", authz)
		}
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		return rec
	}
	cases := []struct {
		name, path, authz string
		want              int
		code              string
	}{
		{"revoked key", "/v1/search", "Bearer " + revoked, 401, "unauthorized"},
		{"unknown key", "/v1/search", "Bearer " + unknown, 401, "unauthorized"},
		{"legacy sk_ token", "/v1/search", "Bearer sk_" + e.key[3:], 401, "unauthorized"},
		{"uppercase prefix", "/v1/search", "Bearer AK_" + e.key[3:], 401, "unauthorized"},
		{"no header", "/v1/search", "", 401, "unauthorized"},
		{"empty token", "/v1/search", "Bearer ", 401, "unauthorized"},
		{"valid key reaches search", "/v1/search", "Bearer " + e.key, 400, "invalid_search"}, // no q
		{"valid key reads metrics", metrics, "Bearer " + e.key, 200, ""},
		{"other bucket's key on metrics", metrics, "Bearer " + otherKey, 404, "bucket_not_found"},
	}
	for _, c := range cases {
		rec := call(c.path, c.authz)
		if rec.Code != c.want || (c.code != "" && errCode(t, rec) != c.code) {
			t.Errorf("%s: got %d %s, want %d %s", c.name, rec.Code, rec.Body, c.want, c.code)
		}
	}
	row := e.client.ApiKey.Query().Where(apikey.ID(e.keyID)).OnlyX(ctx)
	if row.LastUsedAt == nil {
		t.Error("last_used_at not updated")
	}
}
