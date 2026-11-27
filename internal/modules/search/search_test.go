package search

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"archio/internal/auth"
	"archio/internal/ent"
	"archio/internal/ent/searchkey"
	"archio/internal/middlewares"
	"archio/internal/testutil"
	"github.com/google/uuid"
)

func fakeAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g := r.Header.Get("X-Group"); g != "" {
			r = r.WithContext(auth.WithGroup(r.Context(), uuid.MustParse(g)))
		}
		next.ServeHTTP(w, r)
	})
}

type env struct {
	client *ent.Client
	h      http.Handler
	a, b   *ent.Group
	bkt    *ent.Bucket // belongs to a
	other  *ent.Bucket // belongs to a
}

func setup(t *testing.T) *env {
	t.Helper()
	conn := testutil.OpenConn(t)
	client := conn.Client()
	mux := http.NewServeMux()
	RegisterRoutes(mux, Deps{Client: client, DB: conn.DB(), Embedder: &fakeEmbedder{}, PublicBaseURL: testBaseURL}, fakeAuth)
	ctx := context.Background()
	e := &env{client: client, h: mux}
	var err error
	if e.a, err = client.Group.Create().SetName(testutil.Unique("grp")).Save(ctx); err != nil {
		t.Fatal(err)
	}
	if e.b, err = client.Group.Create().SetName(testutil.Unique("grp")).Save(ctx); err != nil {
		t.Fatal(err)
	}
	if e.bkt, err = client.Bucket.Create().SetName(testutil.Unique("bkt")).SetGroup(e.a).Save(ctx); err != nil {
		t.Fatal(err)
	}
	if e.other, err = client.Bucket.Create().SetName(testutil.Unique("bkt")).SetGroup(e.a).Save(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = client.Bucket.DeleteOne(e.bkt).Exec(ctx)
		_ = client.Bucket.DeleteOne(e.other).Exec(ctx)
		_ = client.Group.DeleteOne(e.a).Exec(ctx)
		_ = client.Group.DeleteOne(e.b).Exec(ctx)
	})
	return e
}

func (e *env) do(g *ent.Group, method, path string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("X-Group", g.ID.String())
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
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

func TestSearchKeys_CreateListRevoke(t *testing.T) {
	e := setup(t)
	base := "/v1/buckets/" + e.bkt.Name + "/search-keys"

	rec := e.do(e.a, "POST", base, map[string]string{"name": "  site  "})
	if rec.Code != 201 {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	var created struct {
		ID, Name, Prefix, Key, CreatedAt string
	}
	decode(t, rec, &created)
	if !strings.HasPrefix(created.Key, "sk_") || created.Prefix != created.Key[:11] || created.Name != "site" || created.ID == "" || created.CreatedAt == "" {
		t.Fatalf("bad create response %+v", created)
	}
	row, err := e.client.SearchKey.Query().Where(searchkey.PrefixEQ(created.Prefix)).Only(context.Background())
	if err != nil || row.KeyHash != auth.HashKey(created.Key) {
		t.Fatalf("stored hash mismatch: %v", err)
	}

	rec = e.do(e.a, "GET", base, nil)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), created.Key) || strings.Contains(rec.Body.String(), `"key"`) {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
	var list struct {
		SearchKeys []struct {
			ID        string  `json:"id"`
			RevokedAt *string `json:"revokedAt"`
		} `json:"searchKeys"`
	}
	decode(t, rec, &list)
	if len(list.SearchKeys) != 1 || list.SearchKeys[0].ID != created.ID || list.SearchKeys[0].RevokedAt != nil {
		t.Fatalf("list %+v", list)
	}

	for i := 0; i < 2; i++ { // idempotent
		if rec = e.do(e.a, "DELETE", base+"/"+created.ID, nil); rec.Code != 204 {
			t.Fatalf("revoke #%d = %d %s", i, rec.Code, rec.Body)
		}
	}
	rec = e.do(e.a, "GET", base, nil)
	decode(t, rec, &list)
	if list.SearchKeys[0].RevokedAt == nil {
		t.Fatal("revokedAt not set")
	}

	// key id from a different bucket -> 404 search_key_not_found
	rec = e.do(e.a, "DELETE", "/v1/buckets/"+e.other.Name+"/search-keys/"+created.ID, nil)
	if rec.Code != 404 || errCode(t, rec) != "search_key_not_found" {
		t.Fatalf("cross-bucket revoke = %d %s", rec.Code, rec.Body)
	}
	rec = e.do(e.a, "DELETE", base+"/not-a-uuid", nil)
	if rec.Code != 404 || errCode(t, rec) != "search_key_not_found" {
		t.Fatalf("bad id = %d %s", rec.Code, rec.Body)
	}
}

func TestSearchKeys_Validation(t *testing.T) {
	e := setup(t)
	base := "/v1/buckets/" + e.bkt.Name + "/search-keys"
	for _, name := range []string{"", "   ", strings.Repeat("x", 101)} {
		rec := e.do(e.a, "POST", base, map[string]string{"name": name})
		if rec.Code != 400 || errCode(t, rec) != "invalid_request" {
			t.Fatalf("name %q = %d %s", name, rec.Code, rec.Body)
		}
	}
	if rec := e.do(e.a, "POST", base, map[string]string{"name": strings.Repeat("x", 100)}); rec.Code != 201 {
		t.Fatalf("100 chars = %d", rec.Code)
	}
}

func TestSearchKeys_OtherGroupsBucket404(t *testing.T) {
	e := setup(t)
	base := "/v1/buckets/" + e.bkt.Name + "/search-keys"
	for _, c := range []struct{ method, path string }{
		{"POST", base}, {"GET", base}, {"DELETE", base + "/" + uuid.NewString()},
	} {
		rec := e.do(e.b, c.method, c.path, map[string]string{"name": "x"})
		if rec.Code != 404 || errCode(t, rec) != "bucket_not_found" {
			t.Fatalf("%s = %d %s", c.method, rec.Code, rec.Body)
		}
	}
}

func TestSearchKeys_DeletedWithBucket(t *testing.T) {
	e := setup(t)
	rec := e.do(e.a, "POST", "/v1/buckets/"+e.bkt.Name+"/search-keys", map[string]string{"name": "k"})
	if rec.Code != 201 {
		t.Fatal(rec.Body)
	}
	var created struct{ Prefix string }
	decode(t, rec, &created)
	ctx := context.Background()
	if err := e.client.Bucket.DeleteOne(e.bkt).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	left, err := e.client.SearchKey.Query().Where(searchkey.PrefixEQ(created.Prefix)).Count(ctx)
	if err != nil || left != 0 {
		t.Fatalf("search keys remain: %d (%v)", left, err)
	}
}

func TestSearchKeyAuth_Rejections(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	mux := e.h.(*http.ServeMux)
	// A group-key protected route for the sk_ -> ak_ check.
	mux.Handle("GET /v1/buckets", middlewares.APIKeyAuth(denyAll{})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("handler must not run")
	})))

	ak, akPrefix, akHash, _ := auth.GenerateKey()
	_, _ = akPrefix, akHash
	sk, prefix, hash, err := auth.GenerateSearchKey()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sk, "sk_") {
		t.Fatal(sk)
	}
	if _, err := e.client.SearchKey.Create().SetName("live").SetPrefix(prefix).SetKeyHash(hash).SetBucket(e.bkt).Save(ctx); err != nil {
		t.Fatal(err)
	}
	rsk, rprefix, rhash, _ := auth.GenerateSearchKey()
	if _, err := e.client.SearchKey.Create().SetName("dead").SetPrefix(rprefix).SetKeyHash(rhash).SetBucket(e.bkt).SetRevokedAt(time.Now()).Save(ctx); err != nil {
		t.Fatal(err)
	}
	unknown, _, _, _ := auth.GenerateSearchKey()

	call := func(path, authz string) int {
		req := httptest.NewRequest("GET", path, nil)
		if authz != "" {
			req.Header.Set("Authorization", authz)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}
	cases := []struct {
		name, path, authz string
		want              int
	}{
		{"ak on search", "/v1/search", "Bearer " + ak, 401},
		{"sk on buckets", "/v1/buckets", "Bearer " + sk, 401},
		{"revoked sk", "/v1/search", "Bearer " + rsk, 401},
		{"unknown sk", "/v1/search", "Bearer " + unknown, 401},
		{"no header", "/v1/search", "", 401},
		{"empty token", "/v1/search", "Bearer ", 401},
		{"uppercase prefix", "/v1/search", "Bearer SK_" + sk[3:], 401},
		{"valid sk reaches search", "/v1/search", "Bearer " + sk, 400}, // no q
	}
	for _, c := range cases {
		if got := call(c.path, c.authz); got != c.want {
			t.Errorf("%s: got %d want %d", c.name, got, c.want)
		}
	}
	row, _ := e.client.SearchKey.Query().Where(searchkey.KeyHash(hash)).Only(ctx)
	if row == nil || row.LastUsedAt == nil {
		t.Error("last_used_at not updated")
	}
}

func TestSearchKeyAuth_SetsPrincipal(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	sk, prefix, hash, _ := auth.GenerateSearchKey()
	row, err := e.client.SearchKey.Create().SetName("k").SetPrefix(prefix).SetKeyHash(hash).SetBucket(e.bkt).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got auth.SearchPrincipal
	var ok bool
	h := middlewares.SearchKeyAuth(e.client)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok = auth.SearchKeyFrom(r.Context())
	}))
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer "+sk)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if !ok || got.KeyID != row.ID || got.GroupID != e.a.ID || got.BucketID != e.bkt.ID {
		t.Fatalf("principal = %+v ok=%v", got, ok)
	}
}

type denyAll struct{}

func (denyAll) Authenticate(context.Context, string) (uuid.UUID, error) {
	return uuid.New(), nil
}
