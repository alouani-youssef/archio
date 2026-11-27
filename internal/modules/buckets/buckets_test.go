package buckets

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"archio/internal/auth"
	"archio/internal/ent"
	"archio/internal/ent/apikey"
	"archio/internal/ent/bucket"
	"archio/internal/ent/object"
	"archio/internal/testutil"
)

func TestValidateName(t *testing.T) {
	valid := []string{"abc", "my.bucket-1", strings.Repeat("a", 63)}
	invalid := []string{"ab", strings.Repeat("a", 64), "Abc", "-abc", "abc-", "a_b"}
	for _, n := range valid {
		if err := ValidateName(n); err != nil {
			t.Errorf("%q should be valid: %v", n, err)
		}
	}
	for _, n := range invalid {
		if err := ValidateName(n); err == nil {
			t.Errorf("%q should be invalid", n)
		}
	}
}

// keyAuthFor injects the API key principal of the bucket named by the
// X-Bucket header, as if the request carried that bucket's key.
func keyAuthFor(client *ent.Client) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if n := r.Header.Get("X-Bucket"); n != "" {
				b := client.Bucket.Query().Where(bucket.Name(n)).WithGroup().OnlyX(r.Context())
				r = r.WithContext(auth.WithPrincipal(r.Context(), auth.Principal{
					GroupID: b.Edges.Group.ID, BucketID: b.ID, BucketName: b.Name}))
			}
			next.ServeHTTP(w, r)
		})
	}
}

func passthrough(next http.Handler) http.Handler { return next }

type env struct {
	client *ent.Client
	h      http.Handler
	a, b   *ent.Group
}

func setup(t *testing.T) *env {
	t.Helper()
	client := testutil.OpenDB(t)
	mux := http.NewServeMux()
	RegisterRoutes(mux, client, keyAuthFor(client), passthrough)
	ctx := context.Background()
	e := &env{client: client, h: mux}
	var err error
	if e.a, err = client.Group.Create().SetName(testutil.Unique("grp")).Save(ctx); err != nil {
		t.Fatal(err)
	}
	if e.b, err = client.Group.Create().SetName(testutil.Unique("grp")).Save(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, g := range []*ent.Group{e.a, e.b} {
			bs, _ := g.QueryBuckets().All(ctx)
			for _, b := range bs {
				_, _ = client.Object.Delete().Where(object.HasBucketWith(bucket.ID(b.ID))).Exec(ctx)
				_ = client.Bucket.DeleteOne(b).Exec(ctx)
			}
			_ = client.Group.DeleteOne(g).Exec(ctx)
		}
	})
	return e
}

func send(h http.Handler, method, path, keyBucket string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	if keyBucket != "" {
		req.Header.Set("X-Bucket", keyBucket)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// admin calls the group's admin bucket endpoint at suffix ("" or "/name").
func (e *env) admin(g *ent.Group, method, suffix string, body any) *httptest.ResponseRecorder {
	return send(e.h, method, "/v1/admin/groups/"+g.ID.String()+"/buckets"+suffix, "", body)
}

// get reads bucket name with the API key of bucket keyBucket.
func (e *env) get(keyBucket, name string) *httptest.ResponseRecorder {
	return send(e.h, "GET", "/v1/buckets/"+name, keyBucket, nil)
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return m
}

func errCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	e, _ := decode(t, rec)["error"].(map[string]any)
	code, _ := e["code"].(string)
	return code
}

func listNames(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()
	var out struct {
		Buckets []struct{ Name string } `json:"buckets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, b := range out.Buckets {
		names = append(names, b.Name)
	}
	return names
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func TestBuckets_CRUD(t *testing.T) {
	e := setup(t)
	name := testutil.Unique("bkt")

	rec := e.admin(e.a, "POST", "", map[string]string{"name": name, "description": "d"})
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	if m := decode(t, rec); m["name"] != name || m["description"] != "d" || m["createdAt"] == nil {
		t.Fatalf("bad body: %v", m)
	}
	if rec = e.get(name, name); rec.Code != 200 || decode(t, rec)["name"] != name {
		t.Fatalf("get: %d %s", rec.Code, rec.Body)
	}
	if rec = e.admin(e.a, "GET", "", nil); rec.Code != 200 || !contains(listNames(t, rec), name) {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	if rec = e.admin(e.a, "DELETE", "/"+name, nil); rec.Code != 204 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if rec = e.admin(e.a, "DELETE", "/"+name, nil); rec.Code != 404 || errCode(t, rec) != "bucket_not_found" {
		t.Fatalf("delete again: %d %s", rec.Code, rec.Body)
	}
}

func TestBuckets_ListSortedByName(t *testing.T) {
	e := setup(t)
	p := testutil.Unique("srt")
	for _, s := range []string{"-c", "-a", "-b"} {
		if rec := e.admin(e.a, "POST", "", map[string]string{"name": p + s}); rec.Code != 201 {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
	}
	names := listNames(t, e.admin(e.a, "GET", "", nil))
	if len(names) != 3 || names[0] != p+"-a" || names[1] != p+"-b" || names[2] != p+"-c" {
		t.Fatalf("not sorted: %v", names)
	}
}

func TestBuckets_NameUniqueAcrossGroups(t *testing.T) {
	e := setup(t)
	name := testutil.Unique("bkt")
	if rec := e.admin(e.a, "POST", "", map[string]string{"name": name}); rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	rec := e.admin(e.b, "POST", "", map[string]string{"name": name})
	if rec.Code != 409 || errCode(t, rec) != "bucket_exists" {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}

func TestBuckets_CrossGroupIs404(t *testing.T) {
	e := setup(t)
	name := testutil.Unique("bkt")
	if rec := e.admin(e.a, "POST", "", map[string]string{"name": name}); rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	rec := e.admin(e.b, "DELETE", "/"+name, nil)
	if rec.Code != 404 || errCode(t, rec) != "bucket_not_found" {
		t.Fatalf("delete from B: %d %s", rec.Code, rec.Body)
	}
	if contains(listNames(t, e.admin(e.b, "GET", "", nil)), name) {
		t.Fatal("B's list leaks A's bucket")
	}
	if rec := e.get(name, name); rec.Code != 200 {
		t.Fatalf("A lost bucket: %d", rec.Code)
	}
}

func TestBuckets_KeyOnlyReadsItsOwnBucket(t *testing.T) {
	e := setup(t)
	mine, other := testutil.Unique("bkt"), testutil.Unique("bkt")
	for _, n := range []string{mine, other} {
		if rec := e.admin(e.a, "POST", "", map[string]string{"name": n}); rec.Code != 201 {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
	}
	// Same group, other bucket, or no bucket at all: all look missing.
	for _, n := range []string{other, "no-such-bucket"} {
		if rec := e.get(mine, n); rec.Code != 404 || errCode(t, rec) != "bucket_not_found" {
			t.Fatalf("get %s: %d %s", n, rec.Code, rec.Body)
		}
	}
}

func TestBuckets_DeleteNonEmpty(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	name := testutil.Unique("bkt")
	if rec := e.admin(e.a, "POST", "", map[string]string{"name": name}); rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	b, err := Resolve(ctx, e.client, e.a.ID, name)
	if err != nil {
		t.Fatal(err)
	}
	o, err := e.client.Object.Create().SetIdentifier("k").SetBucket(b).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rec := e.admin(e.a, "DELETE", "/"+name, nil)
	if rec.Code != 409 || errCode(t, rec) != "bucket_not_empty" {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	if err := e.client.Object.DeleteOne(o).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	// The bucket's keys go with it.
	k := e.client.ApiKey.Create().SetName("k").SetPrefix("ak_x").SetKeyHash(testutil.Unique("h")).SetBucket(b).SaveX(ctx)
	if rec = e.admin(e.a, "DELETE", "/"+name, nil); rec.Code != 204 {
		t.Fatalf("delete after emptying: %d %s", rec.Code, rec.Body)
	}
	if left, err := e.client.ApiKey.Query().Where(apikey.ID(k.ID)).Exist(ctx); err != nil || left {
		t.Fatalf("key survived its bucket: %v %v", left, err)
	}
}

func TestBuckets_InvalidName(t *testing.T) {
	e := setup(t)
	rec := e.admin(e.a, "POST", "", map[string]string{"name": "Bad_Name"})
	if rec.Code != 400 || errCode(t, rec) != "invalid_bucket_name" {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}

func TestBuckets_UnknownGroupIs404(t *testing.T) {
	e := setup(t)
	for _, id := range []string{"00000000-0000-4000-8000-000000000001", "not-a-uuid"} {
		for _, c := range []struct{ method, path string }{
			{"POST", "/v1/admin/groups/" + id + "/buckets"},
			{"GET", "/v1/admin/groups/" + id + "/buckets"},
			{"DELETE", "/v1/admin/groups/" + id + "/buckets/abc"},
		} {
			rec := send(e.h, c.method, c.path, "", map[string]string{"name": testutil.Unique("bkt")})
			if rec.Code != 404 || errCode(t, rec) != "group_not_found" {
				t.Fatalf("%s %s: %d %s", c.method, c.path, rec.Code, rec.Body)
			}
		}
	}
}

func TestBuckets_NoKeyIs401(t *testing.T) {
	e := setup(t)
	rec := e.get("", "abc")
	if rec.Code != 401 || errCode(t, rec) != "unauthorized" {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}
