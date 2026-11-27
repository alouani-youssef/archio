package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"archio/internal/app"
	"archio/internal/config"
	"archio/internal/testutil"
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func portOr(key string, fallback int) int {
	if n, err := strconv.Atoi(os.Getenv(key)); err == nil && n > 0 {
		return n
	}
	return fallback
}

func requireReachable(t *testing.T, name, host string, port int) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 2*time.Second)
	if err != nil {
		t.Skipf("%s unavailable: %v", name, err)
	}
	_ = conn.Close()
}

func testConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Config{
		App: config.AppConfig{Host: "127.0.0.1", Port: 3000},
		DB: config.DBConfig{
			Host:     envOr("DB_HOST", "127.0.0.1"),
			Port:     portOr("DB_PORT", 5432),
			Username: envOr("DB_USERNAME", "archio_user"),
			Password: envOr("DB_PASSWORD", "archio_local_password"),
			Database: envOr("DB_DATABASE", "archio"),
		},
		Redis: config.RedisConfig{
			Host:     envOr("REDIS_HOST", "127.0.0.1"),
			Port:     portOr("REDIS_PORT", 6379),
			Password: envOr("REDIS_PASSWORD", "redis_local_password"),
		},
		Broker: config.BrokerConfig{
			Host:     envOr("BROKER_HOST", "127.0.0.1"),
			Port:     portOr("BROKER_PORT", 5672),
			Username: envOr("BROKER_USERNAME", "archio"),
			Password: envOr("BROKER_PASSWORD", "rabbitmq_local_password"),
		},
		Auth: config.AuthConfig{RootUsername: "root-e2e", RootPassword: "root-e2e-pass"},
		Storage: config.StorageConfig{
			Path:           t.TempDir(),
			PublicBaseURL:  "http://archio.test",
			MaxUploadBytes: 1 << 20,
		},
	}
	requireReachable(t, "postgres", cfg.DB.Host, cfg.DB.Port)
	requireReachable(t, "redis", cfg.Redis.Host, cfg.Redis.Port)
	requireReachable(t, "rabbitmq", cfg.Broker.Host, cfg.Broker.Port)
	return cfg
}

type client struct {
	t    *testing.T
	base string
}

func (c client) do(method, path, user, pass, bearer, contentType string, body []byte) (int, []byte) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func (c client) admin(method, path string, payload any) (int, map[string]any) {
	c.t.Helper()
	var body []byte
	if payload != nil {
		body, _ = json.Marshal(payload)
	}
	status, out := c.do(method, path, "root-e2e", "root-e2e-pass", "", "application/json", body)
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	return status, m
}

// newKey creates a group with one bucket and one API key for that bucket,
// and returns the key, the group id and the bucket name.
func (c client) newKey(group string) (key, groupID, bucket string) {
	c.t.Helper()
	status, g := c.admin("POST", "/v1/admin/groups", map[string]string{"name": testutil.Unique(group)})
	if status != http.StatusCreated {
		c.t.Fatalf("create group: %d %v", status, g)
	}
	groupID, ok := g["id"].(string)
	if !ok {
		c.t.Fatalf("create group: no id in %v", g)
	}
	bucket = testutil.Unique("e2e")
	if status, b := c.admin("POST", "/v1/admin/groups/"+groupID+"/buckets", map[string]string{"name": bucket}); status != http.StatusCreated {
		c.t.Fatalf("create bucket: %d %v", status, b)
	}
	status, k := c.admin("POST", "/v1/admin/groups/"+groupID+"/buckets/"+bucket+"/keys", map[string]string{"name": "e2e"})
	if status != http.StatusCreated {
		c.t.Fatalf("create key: %d %v", status, k)
	}
	key, ok = k["key"].(string)
	if !ok {
		c.t.Fatalf("create key: no key in %v", k)
	}
	return key, groupID, bucket
}

func TestApp_EndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cfg := testConfig(t)
	a, err := app.New(ctx, cfg)
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	defer a.Close()

	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	c := client{t: t, base: srv.URL}

	keyA, groupA, bucket := c.newKey("e2e-a")
	keyB, _, _ := c.newKey("e2e-b")

	var readURLs []string
	for _, content := range []string{"v1", "v2"} {
		status, out := c.do("PUT", "/v1/buckets/"+bucket+"/objects/doc.txt", "", "", keyA, "text/plain", []byte(content))
		if status != http.StatusCreated {
			t.Fatalf("upload %s: %d %s", content, status, out)
		}
		var v struct {
			ReadURL string `json:"readUrl"`
		}
		if err := json.Unmarshal(out, &v); err != nil || v.ReadURL == "" {
			t.Fatalf("decode upload response: %v %s", err, out)
		}
		if !strings.HasPrefix(v.ReadURL, cfg.Storage.PublicBaseURL+"/v1/objects/") {
			t.Fatalf("readUrl %q does not use the public base URL", v.ReadURL)
		}
		readURLs = append(readURLs, v.ReadURL)
	}

	// The same key covers search over its bucket (400: no query given), and
	// another bucket's key cannot reach this bucket.
	if status, out := c.do("GET", "/v1/search", "", "", keyA, "", nil); status != http.StatusBadRequest {
		t.Fatalf("search with the bucket key: %d %s, want 400", status, out)
	}
	if status, out := c.do("PUT", "/v1/buckets/"+bucket+"/objects/x.txt", "", "", keyB, "text/plain", []byte("x")); status != http.StatusNotFound {
		t.Fatalf("upload with another bucket's key: %d %s, want 404", status, out)
	}

	pathOf := func(readURL string) string {
		u, err := url.Parse(readURL)
		if err != nil {
			t.Fatal(err)
		}
		return u.Path
	}
	// Read URLs are public: no key, the owner's key and another group's key all read the bytes.
	for i, want := range []string{"v1", "v2"} {
		for _, key := range []string{"", keyA, keyB} {
			status, body := c.do("GET", pathOf(readURLs[i]), "", "", key, "", nil)
			if status != http.StatusOK || string(body) != want {
				t.Fatalf("read version %d (key %q): status %d body %q, want %q", i+1, key, status, body, want)
			}
		}
	}

	// Admin routes reject missing, wrong and bearer credentials.
	adminPath := "/v1/admin/groups"
	if status, _ := c.do("GET", adminPath, "", "", "", "", nil); status != http.StatusUnauthorized {
		t.Fatalf("admin without credentials: %d, want 401", status)
	}
	if status, _ := c.do("GET", adminPath, "root-e2e", "wrong", "", "", nil); status != http.StatusUnauthorized {
		t.Fatalf("admin with wrong password: %d, want 401", status)
	}
	if status, _ := c.do("GET", adminPath, "", "", keyA, "", nil); status != http.StatusUnauthorized {
		t.Fatalf("admin with bearer key: %d, want 401", status)
	}

	// Revoking keyA cuts off API calls; read URLs stay public.
	keysPath := adminPath + "/" + groupA + "/buckets/" + bucket + "/keys"
	status, keys := c.admin("GET", keysPath, nil)
	if status != http.StatusOK {
		t.Fatalf("list keys of bucket %s: %d %v", bucket, status, keys)
	}
	list, ok := keys["keys"].([]any)
	if !ok {
		t.Fatalf("list keys: no keys array in %v", keys)
	}
	var revoked bool
	for _, k := range list {
		km, ok := k.(map[string]any)
		if !ok {
			t.Fatalf("key entry is not an object: %v", k)
		}
		prefix, ok := km["prefix"].(string)
		if !ok || len(prefix) > len(keyA) {
			t.Fatalf("key entry has no usable prefix: %v", km)
		}
		id, ok := km["id"].(string)
		if !ok {
			t.Fatalf("key entry has no id: %v", km)
		}
		if prefix == keyA[:len(prefix)] {
			if st, _ := c.admin("DELETE", keysPath+"/"+id, nil); st != http.StatusNoContent {
				t.Fatalf("revoke: %d", st)
			}
			revoked = true
		}
	}
	if !revoked {
		t.Fatal("keyA not found among its bucket's keys")
	}
	if status, _ := c.do("GET", pathOf(readURLs[0]), "", "", "", "", nil); status != http.StatusOK {
		t.Fatalf("public read after revocation: %d, want 200", status)
	}
	if status, _ := c.do("GET", "/v1/buckets/"+bucket, "", "", keyA, "", nil); status != http.StatusUnauthorized {
		t.Fatalf("get bucket with revoked key: %d, want 401", status)
	}

	if status, body := c.do("GET", "/health", "", "", "", "", nil); status != http.StatusOK {
		t.Fatalf("health: %d %s", status, body)
	}
}

func TestApp_StartsWithoutEmbeddings(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cfg := testConfig(t)
	cfg.Worker.EmbeddingsURL = "http://127.0.0.1:1" // nothing listens here
	a, err := app.New(ctx, cfg)
	if err != nil {
		t.Fatalf("app.New with unreachable embeddings: %v", err)
	}
	defer a.Close()

	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("health = %d %s, want 200", rec.Code, rec.Body)
	}
	var body struct {
		Dependencies map[string]string `json:"dependencies"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Dependencies["embeddings"] != "unavailable" {
		t.Fatalf("embeddings = %q, want unavailable", body.Dependencies["embeddings"])
	}
}
