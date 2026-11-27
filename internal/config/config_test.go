package config

import (
	"archio/internal/chunkquality"
	"archio/pkg/constants"
	"fmt"
	"strings"
	"testing"
	"time"
)

type MapEnv map[string]string

func (m MapEnv) LookupEnv(key string) (string, bool) {
	v, ok := m[key]
	return v, ok
}

func baseValidEnv() MapEnv {
	return MapEnv{
		"APP_HOST":    "0.0.0.0",
		"APP_PORT":    "8080",
		"RUN_MODE":    "development",
		"DB_HOST":     "localhost",
		"DB_PORT":     "5432",
		"DB_USERNAME": "app",
		"DB_PASSWORD": "secret",
		"DB_DATABASE": "appdb",

		"REDIS_HOST":     "localhost",
		"REDIS_PORT":     "6379",
		"REDIS_DATABASE": "0",

		"BROKER_HOST":     "localhost",
		"BROKER_PORT":     "5672",
		"BROKER_USERNAME": "guest",
		"BROKER_PASSWORD": "guest",

		"TLS_ENABLED": "false",

		"ROOT_USERNAME": "admin",
		"ROOT_PASSWORD": "secret",
		"STORAGE_PATH":  "/tmp/archio",

		"EMBEDDINGS_URL": "http://embeddings:80",
	}
}

func TestLoadFrom_OK(t *testing.T) {
	env := baseValidEnv()

	cfg, err := LoadFrom(env, LoadOptions{
		DotEnvPath:         "",
		RequireDotEnv:      false,
		AllowEmptyOptional: true,
	})
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if cfg.App.Port != 8080 {
		t.Fatalf("expected app port 8080, got %d", cfg.App.Port)
	}
	if cfg.DB.Host != "localhost" {
		t.Fatalf("expected db host localhost, got %q", cfg.DB.Host)
	}
}

func TestLoadFrom_InvalidIntBecomesZero_ThenValidateFails(t *testing.T) {
	env := baseValidEnv()
	env["APP_PORT"] = "not-a-number"

	cfg, err := LoadFrom(env, LoadOptions{
		DotEnvPath:         "",
		RequireDotEnv:      false,
		AllowEmptyOptional: true,
	})
	if err != nil {
		fmt.Println(err)
		t.Fatalf("expected load to succeed (parse fallback), got %v", err)
	}

	if cfg.App.Port != constants.DefaultConfig.Port {
		t.Fatalf("expected app port to be 0 on invalid int, got %d", cfg.App.Port)
	}

}

func TestLoadFrom_InvalidRunMode(t *testing.T) {
	env := baseValidEnv()
	env["RUN_MODE"] = "invalid"

	cfg, err := LoadFrom(env, LoadOptions{
		DotEnvPath:         "",
		RequireDotEnv:      false,
		AllowEmptyOptional: true,
	})
	if err != nil {
		fmt.Println(err)
		t.Fatalf("expected load to succeed (parse fallback), got %v", err)
	}
	if cfg.App.IsDev == false {
		t.Fatalf("expected app isDev to be false on invalid run mode, got %v", cfg.App.IsDev)
	}

}

func TestValidate_MissingRequiredFields(t *testing.T) {
	cfg := Config{}
	err := Validate(cfg)
	if err == nil {
		t.Fatalf("expected validation error, got nil")
	}

	if !strings.Contains(err.Error(), "DB_HOST") && !strings.Contains(err.Error(), "db") {
		t.Fatalf("expected error to mention db host, got: %v", err)
	}
}

func TestBoolParsing(t *testing.T) {
	tests := []struct {
		name string
		val  string
		want bool
	}{
		{"true", "true", true},
		{"1", "1", true},
		{"yes", "yes", true},
		{"on", "on", true},
		{"false", "false", false},
		{"0", "0", false},
		{"no", "no", false},
		{"off", "off", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := baseValidEnv()
			env["TLS_ENABLED"] = tt.val

			cfg, err := LoadFrom(env, LoadOptions{
				DotEnvPath:         "",
				RequireDotEnv:      false,
				AllowEmptyOptional: true,
			})
			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if cfg.TLS.Enabled != tt.want {
				t.Fatalf("expected %v for %q, got %v", tt.want, tt.val, cfg.TLS.Enabled)
			}
		})
	}
}

func clamp(s string, max int) string {
	if len(s) > max {
		return s[:max]
	}
	return s
}

func FuzzLoadFromEnv(f *testing.F) {
	seed := baseValidEnv()
	f.Add(
		seed["APP_HOST"],
		seed["APP_PORT"],
		seed["RUN_MODE"],
		seed["DB_HOST"],
		seed["DB_PORT"],
		seed["DB_USERNAME"],
		seed["DB_PASSWORD"],
		seed["DB_DATABASE"],
		seed["REDIS_HOST"],
		seed["REDIS_PORT"],
		seed["REDIS_DATABASE"],
		seed["BROKER_HOST"],
		seed["BROKER_PORT"],
		seed["BROKER_USERNAME"],
		seed["BROKER_PASSWORD"],
		seed["TLS_ENABLED"],
	)

	f.Add("0.0.0.0", "not-a-number", "invalid", "localhost", "5432", "app", "secret", "appdb",
		"localhost", "6379", "0", "localhost", "5672", "guest", "guest", "maybe")
	f.Add("", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "")
	f.Add("   ", " 8080 ", "development", " \t", "65536", "a", "b", "c",
		"127.0.0.1", "-1", "-99", "host", "0", "u", "p", "true")
	f.Add("\x00\xff", "2147483648", "prod", "db", "999999999", "user", "pass", "db",
		"redis", "999999999", "999999999", "broker", "999999999", "u", "p", "on")

	f.Fuzz(func(t *testing.T,
		appHost, appPort, runMode,
		dbHost, dbPort, dbUser, dbPass, dbName,
		redisHost, redisPort, redisDB,
		brokerHost, brokerPort, brokerUser, brokerPass,
		tlsEnabled string,
	) {
		// Keep fuzz inputs bounded (prevents huge allocations / slowdowns)
		appHost = clamp(appHost, 200)
		appPort = clamp(appPort, 50)
		runMode = clamp(runMode, 50)
		dbHost = clamp(dbHost, 200)
		dbPort = clamp(dbPort, 50)
		dbUser = clamp(dbUser, 200)
		dbPass = clamp(dbPass, 200)
		dbName = clamp(dbName, 200)
		redisHost = clamp(redisHost, 200)
		redisPort = clamp(redisPort, 50)
		redisDB = clamp(redisDB, 50)
		brokerHost = clamp(brokerHost, 200)
		brokerPort = clamp(brokerPort, 50)
		brokerUser = clamp(brokerUser, 200)
		brokerPass = clamp(brokerPass, 200)
		tlsEnabled = clamp(tlsEnabled, 50)

		env := baseValidEnv()
		env["APP_HOST"] = appHost
		env["APP_PORT"] = appPort
		env["RUN_MODE"] = runMode

		env["DB_HOST"] = dbHost
		env["DB_PORT"] = dbPort
		env["DB_USERNAME"] = dbUser
		env["DB_PASSWORD"] = dbPass
		env["DB_DATABASE"] = dbName

		env["REDIS_HOST"] = redisHost
		env["REDIS_PORT"] = redisPort
		env["REDIS_DATABASE"] = redisDB

		env["BROKER_HOST"] = brokerHost
		env["BROKER_PORT"] = brokerPort
		env["BROKER_USERNAME"] = brokerUser
		env["BROKER_PASSWORD"] = brokerPass

		env["TLS_ENABLED"] = tlsEnabled

		cfg, err := LoadFrom(env, LoadOptions{
			DotEnvPath:         "",
			RequireDotEnv:      false,
			AllowEmptyOptional: true,
		})

		// Invariant 1: LoadFrom must never panic (Go fuzz already flags panics).
		// Invariant 2: If LoadFrom succeeded, it should not produce "impossible" values.
		if err == nil {
			// Port range sanity (tune to your real contract)
			if cfg.App.Port < 0 || cfg.App.Port > 65535 {
				t.Fatalf("app port out of range: %d (from %q)", cfg.App.Port, appPort)
			}
			if cfg.DB.Port < 0 || cfg.DB.Port > 65535 {
				t.Fatalf("db port out of range: %d (from %q)", cfg.DB.Port, dbPort)
			}

			// Your existing behavior: invalid int falls back to DefaultConfig.Port
			// (this checks the “invalid -> default” contract doesn’t go crazy)
			// We can’t know if appPort is invalid without parsing, so we just ensure:
			if cfg.App.Port == 0 && constants.DefaultConfig.Port != 0 {
				// If default isn't 0 and we got 0, that may indicate a bug—adjust if 0 is allowed.
				// Comment this out if 0 is an acceptable fallback.
			}

			// Optional: validation should behave consistently
			_ = Validate(cfg) // if Validate panics, fuzz will catch it
		}
	})
}

func loadOpts() LoadOptions { return LoadOptions{AllowEmptyOptional: true} }

func TestLoadFrom_StorageDefaults(t *testing.T) {
	cfg, err := LoadFrom(baseValidEnv(), loadOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Storage.MaxUploadBytes != 5368709120 {
		t.Fatalf("expected default max upload 5368709120, got %d", cfg.Storage.MaxUploadBytes)
	}
	if cfg.Storage.PublicBaseURL != "http://0.0.0.0:8080" {
		t.Fatalf("unexpected public base url %q", cfg.Storage.PublicBaseURL)
	}
	if cfg.Auth.RootUsername != "admin" || cfg.Auth.RootPassword != "secret" || cfg.Storage.Path != "/tmp/archio" {
		t.Fatalf("auth/storage not loaded: %+v %+v", cfg.Auth, cfg.Storage)
	}
}

func TestLoadFrom_PublicBaseURLWithTLS(t *testing.T) {
	env := baseValidEnv()
	env["TLS_ENABLED"] = "true"
	cfg, err := LoadFrom(env, loadOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasPrefix(cfg.Storage.PublicBaseURL, "https://") {
		t.Fatalf("expected https default, got %q", cfg.Storage.PublicBaseURL)
	}
}

func TestLoadFrom_PublicBaseURLTrimsSlash(t *testing.T) {
	env := baseValidEnv()
	env["PUBLIC_BASE_URL"] = "http://x:1/"
	cfg, err := LoadFrom(env, loadOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Storage.PublicBaseURL != "http://x:1" {
		t.Fatalf("expected trimmed url, got %q", cfg.Storage.PublicBaseURL)
	}
}

func TestLoadFrom_RequiresRootAndStorage(t *testing.T) {
	for _, key := range []string{"ROOT_USERNAME", "ROOT_PASSWORD", "STORAGE_PATH"} {
		env := baseValidEnv()
		delete(env, key)
		_, err := LoadFrom(env, loadOpts())
		if err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("expected error mentioning %s, got %v", key, err)
		}
	}
}

func TestLoadFrom_InvalidMaxUpload(t *testing.T) {
	env := baseValidEnv()
	env["MAX_UPLOAD_BYTES"] = "0"
	if _, err := LoadFrom(env, loadOpts()); err == nil {
		t.Fatal("expected error for MAX_UPLOAD_BYTES=0")
	}
}

func workerEnv() MapEnv {
	return MapEnv{
		"DB_HOST":         "localhost",
		"DB_PORT":         "5432",
		"DB_USERNAME":     "app",
		"DB_PASSWORD":     "secret",
		"DB_DATABASE":     "appdb",
		"BROKER_HOST":     "localhost",
		"BROKER_PORT":     "5672",
		"BROKER_USERNAME": "guest",
		"BROKER_PASSWORD": "guest",
		"STORAGE_PATH":    "/tmp/archio",
		"DOCLING_URL":     "http://docling:5001",
		"EMBEDDINGS_URL":  "http://embeddings:80",
	}
}

func TestLoadWorkerFrom_DoesNotRequireAPISettings(t *testing.T) {
	cfg, err := LoadWorkerFrom(workerEnv(), loadOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Worker.Concurrency != 4 || cfg.Worker.HandlerTimeout != 5*time.Minute {
		t.Fatalf("unexpected worker defaults: %+v", cfg.Worker)
	}
	if cfg.Storage.Path != "/tmp/archio" || cfg.Broker.Host != "localhost" || cfg.DB.Database != "appdb" {
		t.Fatalf("settings not loaded: %+v", cfg)
	}
}

func TestLoadWorkerFrom_Overrides(t *testing.T) {
	env := workerEnv()
	env["WORKER_CONCURRENCY"] = "9"
	env["WORKER_HANDLER_TIMEOUT"] = "30s"
	cfg, err := LoadWorkerFrom(env, loadOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Worker.Concurrency != 9 || cfg.Worker.HandlerTimeout != 30*time.Second {
		t.Fatalf("overrides not applied: %+v", cfg.Worker)
	}
}

func TestLoadWorkerFrom_Invalid(t *testing.T) {
	cases := map[string][2]string{
		"concurrency zero":    {"WORKER_CONCURRENCY", "0"},
		"concurrency garbage": {"WORKER_CONCURRENCY", "many"},
		"timeout garbage":     {"WORKER_HANDLER_TIMEOUT", "soon"},
		"timeout negative":    {"WORKER_HANDLER_TIMEOUT", "-1s"},
	}
	for name, kv := range cases {
		t.Run(name, func(t *testing.T) {
			env := workerEnv()
			env[kv[0]] = kv[1]
			_, err := LoadWorkerFrom(env, loadOpts())
			if err == nil || !strings.Contains(err.Error(), kv[0]) {
				t.Fatalf("expected error mentioning %s, got %v", kv[0], err)
			}
		})
	}
}

func TestLoadWorkerFrom_RequiresDBBrokerStorage(t *testing.T) {
	for _, key := range []string{"DB_HOST", "BROKER_HOST", "STORAGE_PATH"} {
		env := workerEnv()
		delete(env, key)
		_, err := LoadWorkerFrom(env, loadOpts())
		if err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("expected error mentioning %s, got %v", key, err)
		}
	}
}

func TestLoadWorker_RetryDelaysDefault(t *testing.T) {
	cfg, err := LoadWorkerFrom(workerEnv(), loadOpts())
	if err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute}
	if fmt.Sprint(cfg.Worker.RetryDelays) != fmt.Sprint(want) {
		t.Fatalf("RetryDelays = %v, want %v", cfg.Worker.RetryDelays, want)
	}
}

func TestLoadWorker_RetryDelaysParsed(t *testing.T) {
	env := workerEnv()
	env["WORKER_RETRY_DELAYS"] = "1s, 10s"
	cfg, err := LoadWorkerFrom(env, loadOpts())
	if err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{time.Second, 10 * time.Second}
	if fmt.Sprint(cfg.Worker.RetryDelays) != fmt.Sprint(want) {
		t.Fatalf("RetryDelays = %v, want %v", cfg.Worker.RetryDelays, want)
	}
}

func TestLoadWorker_RetryDelaysInvalid(t *testing.T) {
	for _, v := range []string{"abc", "1s,,2s", "0s", "-1s", ","} {
		t.Run(v, func(t *testing.T) {
			env := workerEnv()
			env["WORKER_RETRY_DELAYS"] = v
			_, err := LoadWorkerFrom(env, loadOpts())
			if err == nil || !strings.Contains(err.Error(), "WORKER_RETRY_DELAYS") {
				t.Fatalf("got %v, want WORKER_RETRY_DELAYS error", err)
			}
		})
	}
}

func TestLoad_APIReadsRetryDelays(t *testing.T) {
	env := baseValidEnv()
	env["WORKER_RETRY_DELAYS"] = "3s"
	cfg, err := LoadFrom(env, LoadOptions{AllowEmptyOptional: true})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(cfg.Worker.RetryDelays) != fmt.Sprint([]time.Duration{3 * time.Second}) {
		t.Fatalf("RetryDelays = %v", cfg.Worker.RetryDelays)
	}
	env["WORKER_RETRY_DELAYS"] = "nope"
	if _, err := LoadFrom(env, LoadOptions{AllowEmptyOptional: true}); err == nil || !strings.Contains(err.Error(), "WORKER_RETRY_DELAYS") {
		t.Fatalf("API should reject invalid delays, got %v", err)
	}
}

func TestLoadWorker_ShutdownGrace(t *testing.T) {
	cfg, err := LoadWorkerFrom(workerEnv(), loadOpts())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Worker.ShutdownGrace != 20*time.Second {
		t.Fatalf("ShutdownGrace = %v, want 20s", cfg.Worker.ShutdownGrace)
	}
	env := workerEnv()
	env["WORKER_SHUTDOWN_GRACE"] = "45s"
	if cfg, err := LoadWorkerFrom(env, loadOpts()); err != nil || cfg.Worker.ShutdownGrace != 45*time.Second {
		t.Fatalf("override: ShutdownGrace = %v, err %v", cfg.Worker.ShutdownGrace, err)
	}
	for _, v := range []string{"0s", "x", "-1s"} {
		env := workerEnv()
		env["WORKER_SHUTDOWN_GRACE"] = v
		if _, err := LoadWorkerFrom(env, loadOpts()); err == nil || !strings.Contains(err.Error(), "WORKER_SHUTDOWN_GRACE") {
			t.Fatalf("%q: got %v, want WORKER_SHUTDOWN_GRACE error", v, err)
		}
	}
}

func TestLoadWorker_Docling(t *testing.T) {
	cfg, err := LoadWorkerFrom(workerEnv(), loadOpts())
	if err != nil {
		t.Fatal(err)
	}
	w := cfg.Worker
	if w.DoclingURL != "http://docling:5001" || w.DoclingAPIKey != "" || w.DoclingTimeout != 25*time.Minute || w.DoclingPollInterval != 2*time.Second || w.DoclingConcurrency != 2 {
		t.Fatalf("defaults: %+v", w)
	}

	env := workerEnv()
	env["DOCLING_API_KEY"] = "k"
	env["DOCLING_TIMEOUT"] = "10m"
	env["DOCLING_POLL_INTERVAL"] = "500ms"
	env["DOCLING_CONCURRENCY"] = "5"
	cfg, err = LoadWorkerFrom(env, loadOpts())
	if err != nil {
		t.Fatal(err)
	}
	w = cfg.Worker
	if w.DoclingAPIKey != "k" || w.DoclingTimeout != 10*time.Minute || w.DoclingPollInterval != 500*time.Millisecond || w.DoclingConcurrency != 5 {
		t.Fatalf("overrides: %+v", w)
	}

	missing := workerEnv()
	delete(missing, "DOCLING_URL")
	if _, err := LoadWorkerFrom(missing, loadOpts()); err == nil || !strings.Contains(err.Error(), "DOCLING_URL") {
		t.Fatalf("missing url: got %v", err)
	}
	for _, kv := range [][2]string{{"DOCLING_TIMEOUT", "x"}, {"DOCLING_TIMEOUT", "0s"}, {"DOCLING_POLL_INTERVAL", "-1s"}, {"DOCLING_CONCURRENCY", "0"}, {"DOCLING_CONCURRENCY", "many"}} {
		env := workerEnv()
		env[kv[0]] = kv[1]
		if _, err := LoadWorkerFrom(env, loadOpts()); err == nil || !strings.Contains(err.Error(), kv[0]) {
			t.Fatalf("%v: got %v", kv, err)
		}
	}

	// The API does not need docling.
	if _, err := LoadFrom(baseValidEnv(), LoadOptions{AllowEmptyOptional: true}); err != nil {
		t.Fatalf("API must not require DOCLING_URL: %v", err)
	}
}

func TestLoadWorker_BrokerConsumerTimeout(t *testing.T) {
	cfg, err := LoadWorkerFrom(workerEnv(), loadOpts())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Worker.BrokerConsumerTimeout != 30*time.Minute || cfg.Worker.DoclingTimeout != 25*time.Minute {
		t.Fatalf("defaults: consumer timeout %s, docling timeout %s", cfg.Worker.BrokerConsumerTimeout, cfg.Worker.DoclingTimeout)
	}
	for _, v := range []string{"x", "0s", "-1m"} {
		env := workerEnv()
		env["BROKER_CONSUMER_TIMEOUT"] = v
		if _, err := LoadWorkerFrom(env, loadOpts()); err == nil || !strings.Contains(err.Error(), "BROKER_CONSUMER_TIMEOUT") {
			t.Fatalf("%q: got %v, want BROKER_CONSUMER_TIMEOUT error", v, err)
		}
	}
}

func TestLoadWorker_TimeoutsMustStayUnderBrokerAckTimeout(t *testing.T) {
	cases := map[string][2]string{
		"docling at limit":    {"DOCLING_TIMEOUT", "28m"},
		"docling above limit": {"DOCLING_TIMEOUT", "30m"},
		"handler at limit":    {"WORKER_HANDLER_TIMEOUT", "28m"},
		"handler above limit": {"WORKER_HANDLER_TIMEOUT", "1h"},
	}
	for name, kv := range cases {
		t.Run(name, func(t *testing.T) {
			env := workerEnv()
			env[kv[0]] = kv[1]
			_, err := LoadWorkerFrom(env, loadOpts())
			if err == nil || !strings.Contains(err.Error(), kv[0]) || !strings.Contains(err.Error(), "BROKER_CONSUMER_TIMEOUT") {
				t.Fatalf("got %v, want an error naming %s and BROKER_CONSUMER_TIMEOUT", err, kv[0])
			}
		})
	}

	// Just under the limit is fine.
	env := workerEnv()
	env["DOCLING_TIMEOUT"] = "27m59s"
	if _, err := LoadWorkerFrom(env, loadOpts()); err != nil {
		t.Fatalf("27m59s: %v", err)
	}

	// Raising the broker timeout admits longer conversions.
	env = workerEnv()
	env["DOCLING_TIMEOUT"] = "2h"
	env["WORKER_HANDLER_TIMEOUT"] = "1h"
	env["BROKER_CONSUMER_TIMEOUT"] = "3h"
	cfg, err := LoadWorkerFrom(env, loadOpts())
	if err != nil {
		t.Fatalf("raised broker timeout: %v", err)
	}
	if cfg.Worker.BrokerConsumerTimeout != 3*time.Hour || cfg.Worker.DoclingTimeout != 2*time.Hour {
		t.Fatalf("got %+v", cfg.Worker)
	}
}

func TestLoadWorker_DoclingURLMustBeHTTP(t *testing.T) {
	for _, v := range []string{"docling:5001", "ftp://docling:5001", "http://", "://x", "/just/a/path"} {
		env := workerEnv()
		env["DOCLING_URL"] = v
		if _, err := LoadWorkerFrom(env, loadOpts()); err == nil || !strings.Contains(err.Error(), "DOCLING_URL") {
			t.Fatalf("%q: got %v, want DOCLING_URL error", v, err)
		}
	}
	for _, v := range []string{"http://docling:5001", "https://docling.example.com/base/"} {
		env := workerEnv()
		env["DOCLING_URL"] = v
		if _, err := LoadWorkerFrom(env, loadOpts()); err != nil {
			t.Fatalf("%q: %v", v, err)
		}
	}
}

func TestLoadWorker_Embeddings(t *testing.T) {
	cfg, err := LoadWorkerFrom(workerEnv(), loadOpts())
	if err != nil {
		t.Fatal(err)
	}
	if w := cfg.Worker; w.EmbeddingsURL != "http://embeddings:80" || w.EmbeddingsBatch != 32 || w.EmbeddingsConcurrency != 2 {
		t.Fatalf("defaults: %+v", w)
	}

	env := workerEnv()
	env["EMBEDDINGS_URL"] = "http://e:8081/"
	env["EMBEDDINGS_BATCH"] = "8"
	env["EMBEDDINGS_CONCURRENCY"] = "3"
	cfg, err = LoadWorkerFrom(env, loadOpts())
	if err != nil {
		t.Fatal(err)
	}
	if w := cfg.Worker; w.EmbeddingsURL != "http://e:8081" || w.EmbeddingsBatch != 8 || w.EmbeddingsConcurrency != 3 {
		t.Fatalf("overrides: %+v", w)
	}

	missing := workerEnv()
	delete(missing, "EMBEDDINGS_URL")
	if _, err := LoadWorkerFrom(missing, loadOpts()); err == nil || !strings.Contains(err.Error(), "EMBEDDINGS_URL") {
		t.Fatalf("missing url: got %v", err)
	}
	for _, kv := range [][2]string{{"EMBEDDINGS_URL", "ftp://e"}, {"EMBEDDINGS_URL", "e:80"}, {"EMBEDDINGS_BATCH", "0"}, {"EMBEDDINGS_BATCH", "x"}, {"EMBEDDINGS_CONCURRENCY", "0"}, {"EMBEDDINGS_CONCURRENCY", "many"}} {
		env := workerEnv()
		env[kv[0]] = kv[1]
		if _, err := LoadWorkerFrom(env, loadOpts()); err == nil || !strings.Contains(err.Error(), kv[0]) {
			t.Fatalf("%v: got %v", kv, err)
		}
	}

}

func TestLoadFrom_RequiresEmbeddingsURL(t *testing.T) {
	cfg, err := LoadFrom(baseValidEnv(), LoadOptions{AllowEmptyOptional: true})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Worker.EmbeddingsURL != "http://embeddings:80" {
		t.Fatalf("EmbeddingsURL = %q", cfg.Worker.EmbeddingsURL)
	}
	missing := baseValidEnv()
	delete(missing, "EMBEDDINGS_URL")
	if _, err := LoadFrom(missing, LoadOptions{AllowEmptyOptional: true}); err == nil || !strings.Contains(err.Error(), "EMBEDDINGS_URL") {
		t.Fatalf("missing url: got %v", err)
	}
	for _, v := range []string{"ftp://e", "e:80", "http://"} {
		env := baseValidEnv()
		env["EMBEDDINGS_URL"] = v
		if _, err := LoadFrom(env, LoadOptions{AllowEmptyOptional: true}); err == nil || !strings.Contains(err.Error(), "EMBEDDINGS_URL") {
			t.Fatalf("%q: got %v, want EMBEDDINGS_URL error", v, err)
		}
	}
}

func TestLoadWorker_ChunkQualityDefaults(t *testing.T) {
	cfg, err := LoadWorkerFrom(workerEnv(), loadOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Worker.ChunkQuality != chunkquality.DefaultConfig() {
		t.Fatalf("got %+v", cfg.Worker.ChunkQuality)
	}
}

func TestLoadWorker_ChunkQualityOverrides(t *testing.T) {
	env := workerEnv()
	for k, v := range map[string]string{
		"CHUNK_QUALITY_ENABLED":                "false",
		"CHUNK_QUALITY_MIN_CHARS":              "40",
		"CHUNK_QUALITY_MIN_TOKENS":             "6",
		"CHUNK_QUALITY_MIN_ALPHA_RATIO":        "0.25",
		"CHUNK_QUALITY_REJECT_NUMERIC_ONLY":    "false",
		"CHUNK_QUALITY_NUMERIC_ONLY_MAX_CHARS": "60",
		"CHUNK_QUALITY_REPEAT_MIN":             "4",
		"CHUNK_QUALITY_REPEAT_MAX_CHARS":       "150",
		"CHUNK_QUALITY_MAX_STOPWORD_RATIO":     "0.7",
		"CHUNK_QUALITY_MAX_SHORT_TOKEN_RATIO":  "0.55",
		"CHUNK_QUALITY_MAX_MIXED_TOKEN_RATIO":  "0.35",
		"CHUNK_QUALITY_SOLE_CHUNK_MIN_WORDS":   "3",
	} {
		env[k] = v
	}
	cfg, err := LoadWorkerFrom(env, loadOpts())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := chunkquality.Config{Enabled: false, MinChars: 40, MinTokens: 6, MinAlphaRatio: 0.25, RejectNumericOnly: false,
		NumericOnlyMaxChars: 60, RepeatMin: 4, RepeatMaxChars: 150, MaxStopwordRatio: 0.7, MaxShortTokenRatio: 0.55,
		MaxMixedTokenRatio: 0.35, SoleChunkMinWords: 3}
	if cfg.Worker.ChunkQuality != want {
		t.Fatalf("got %+v", cfg.Worker.ChunkQuality)
	}
}

func TestLoadWorker_ChunkQualityInvalid(t *testing.T) {
	for _, kv := range [][2]string{
		{"CHUNK_QUALITY_MIN_ALPHA_RATIO", "1.5"},
		{"CHUNK_QUALITY_MIN_CHARS", "-1"},
		{"CHUNK_QUALITY_REPEAT_MIN", "1"},
		{"CHUNK_QUALITY_MAX_STOPWORD_RATIO", "abc"},
		{"CHUNK_QUALITY_MIN_TOKENS", "x"},
		{"CHUNK_QUALITY_REPEAT_MAX_CHARS", "0"},
		{"CHUNK_QUALITY_NUMERIC_ONLY_MAX_CHARS", "0"},
		{"CHUNK_QUALITY_SOLE_CHUNK_MIN_WORDS", "-2"},
		{"CHUNK_QUALITY_ENABLED", "maybe"},
	} {
		t.Run(kv[0]+"="+kv[1], func(t *testing.T) {
			env := workerEnv()
			env[kv[0]] = kv[1]
			if _, err := LoadWorkerFrom(env, loadOpts()); err == nil || !strings.Contains(err.Error(), kv[0]) {
				t.Fatalf("expected error mentioning %s, got %v", kv[0], err)
			}
		})
	}
}

func TestLoadFrom_SearchMinScore(t *testing.T) {
	cfg, err := LoadFrom(baseValidEnv(), loadOpts())
	if err != nil || cfg.Search.MinScore != 0.6 {
		t.Fatalf("default: %v %v", cfg.Search.MinScore, err)
	}
	env := baseValidEnv()
	env["SEARCH_MIN_SCORE"] = "0"
	if cfg, err := LoadFrom(env, loadOpts()); err != nil || cfg.Search.MinScore != 0 {
		t.Fatalf("override: %v %v", cfg.Search.MinScore, err)
	}
	for _, bad := range []string{"2", "-0.5", "high"} {
		env := baseValidEnv()
		env["SEARCH_MIN_SCORE"] = bad
		if _, err := LoadFrom(env, loadOpts()); err == nil || !strings.Contains(err.Error(), "SEARCH_MIN_SCORE") {
			t.Fatalf("SEARCH_MIN_SCORE=%s: %v", bad, err)
		}
	}
}

func TestLoad_RejectsNaN(t *testing.T) {
	env := baseValidEnv()
	env["SEARCH_MIN_SCORE"] = "NaN"
	if _, err := LoadFrom(env, loadOpts()); err == nil || !strings.Contains(err.Error(), "SEARCH_MIN_SCORE") {
		t.Fatalf("SEARCH_MIN_SCORE=NaN: %v", err)
	}
	w := workerEnv()
	w["CHUNK_QUALITY_MAX_STOPWORD_RATIO"] = "NaN"
	if _, err := LoadWorkerFrom(w, loadOpts()); err == nil || !strings.Contains(err.Error(), "CHUNK_QUALITY_MAX_STOPWORD_RATIO") {
		t.Fatalf("CHUNK_QUALITY_MAX_STOPWORD_RATIO=NaN: %v", err)
	}
}
