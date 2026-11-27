/**
* Config Module
* Load the app env from os or .env file
* Validate the app env stracture
* Return the app env
*
 */
package config

import (
	"archio/internal/chunkquality"
	"archio/pkg/constants"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

type EnvProvider interface {
	LookupEnv(key string) (string, bool)
}

type OSEnv struct{}

func (OSEnv) LookupEnv(key string) (string, bool) { return os.LookupEnv(key) }

type LoadOptions struct {
	DotEnvPath         string
	RequireDotEnv      bool
	AllowEmptyOptional bool
}

type Config struct {
	App     AppConfig
	DB      DBConfig
	Redis   RedisConfig
	Broker  BrokerConfig
	TLS     TLSConfig
	Auth    AuthConfig
	Storage StorageConfig
	Worker  WorkerConfig
	Search  SearchConfig
}

// defaultSearchMinScore is the default SEARCH_MIN_SCORE. It was tuned on the
// granite-embedding-278m-multilingual model; re-tune it with another model.
const defaultSearchMinScore = 0.6

// SearchConfig tunes GET /v1/search.
type SearchConfig struct {
	// MinScore is the default cosine similarity below which hits are dropped
	// (SEARCH_MIN_SCORE, 0 to 1; 0 turns the cutoff off).
	MinScore float64
	// minScoreErr is set when SEARCH_MIN_SCORE does not parse.
	minScoreErr error
}
type RunMode string

const (
	Development RunMode = "development"
	Production  RunMode = "production"
	Testing     RunMode = "testing"
)

type TLSConfig struct {
	Enabled  bool
	CertFile string
	KeyFile  string
}
type AppConfig struct {
	Host    string
	Port    int
	RunMode RunMode
	IsDev   bool
}

type DBConfig struct {
	Host     string
	Port     int
	Username string
	Password string
	Database string
}

type RedisConfig struct {
	Host     string
	Port     int
	Username string
	Password string
	Database int
}

type AuthConfig struct {
	RootUsername string
	RootPassword string
}

type StorageConfig struct {
	Path           string
	PublicBaseURL  string
	MaxUploadBytes int64
}

const defaultMaxUploadBytes int64 = 5368709120

// WorkerConfig tunes the background event consumer.
type WorkerConfig struct {
	// Concurrency is the number of messages handled at once (and the prefetch count).
	Concurrency int
	// HandlerTimeout bounds a single handler call.
	HandlerTimeout time.Duration
	// RetryDelays are the waits before each retry of a failed phase; the
	// number of attempts is len(RetryDelays)+1. The API reads them too,
	// because both processes declare the retry queues.
	RetryDelays []time.Duration
	// ShutdownGrace is how long in-flight handlers may run after shutdown
	// starts before they are interrupted and their rows released.
	ShutdownGrace time.Duration

	// DoclingURL is the base URL of docling-serve. Required by the worker only.
	DoclingURL string
	// DoclingAPIKey is sent as X-Api-Key when set.
	DoclingAPIKey string
	// DoclingTimeout bounds one conversion; it is also the conversion phase's lease.
	DoclingTimeout time.Duration
	// DoclingPollInterval is how often a pending conversion is polled.
	DoclingPollInterval time.Duration
	// DoclingConcurrency is the number of conversions handled at once.
	DoclingConcurrency int

	// EmbeddingsURL is the base URL of the text embeddings server. Required
	// by the worker (chunk embeddings) and the API (search queries).
	EmbeddingsURL string
	// EmbeddingsBatch is the number of chunks embedded and written together.
	EmbeddingsBatch int
	// EmbeddingsConcurrency is the number of embedding phases handled at once.
	EmbeddingsConcurrency int

	// ChunkQuality holds the chunk quality filter's thresholds (CHUNK_QUALITY_*).
	ChunkQuality chunkquality.Config
	// chunkQualityErrs are the CHUNK_QUALITY_* values that did not parse.
	chunkQualityErrs []error

	// BrokerConsumerTimeout is the broker's delivery-ack timeout (RabbitMQ
	// consumer_timeout). A delivery must be settled before it, so the handler
	// and docling timeouts have to stay below it.
	BrokerConsumerTimeout time.Duration
}

const (
	defaultWorkerConcurrency    = 4
	defaultWorkerHandlerTimeout = 5 * time.Minute
	defaultWorkerShutdownGrace  = 20 * time.Second

	defaultDoclingTimeout      = 25 * time.Minute
	defaultDoclingPollInterval = 2 * time.Second
	defaultDoclingConcurrency  = 2

	defaultEmbeddingsBatch       = 32
	defaultEmbeddingsConcurrency = 2

	defaultBrokerConsumerTimeout = 30 * time.Minute

	// brokerAckMargin is the time a delivery still needs after its handler
	// timeout: recording the result (up to 10s), publishing the follow-up
	// (up to 30s) and slack.
	brokerAckMargin = 2 * time.Minute
)

var defaultWorkerRetryDelays = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute}

type BrokerConfig struct {
	Host     string
	Port     int
	Username string
	Password string
}

func Load(opts LoadOptions) (Config, error) {
	return LoadFrom(OSEnv{}, opts)
}
func LoadFrom(env EnvProvider, opts LoadOptions) (Config, error) {
	if err := loadDotEnv(opts); err != nil {
		return Config{}, err
	}

	cfg := Config{
		App:    loadApp(env, opts),
		DB:     loadDB(env, opts),
		Redis:  loadRedis(env, opts),
		Broker: loadBroker(env, opts),
		TLS:    loadTLS(env, opts),
		Auth:   loadAuth(env),
		Worker: loadWorker(env),
		Search: loadSearch(env),
	}
	cfg.Storage = loadStorage(env, cfg.App, cfg.TLS)

	if err := Validate(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func Validate(cfg Config) error {
	var errs []error

	if cfg.App.Port <= 0 || cfg.App.Port > 65535 {
		errs = append(errs, fmt.Errorf("APP_PORT out of range: %d", cfg.App.Port))
	}
	if strings.TrimSpace(cfg.App.Host) == "" {
		errs = append(errs, errors.New("APP_HOST is required"))
	}
	errs = append(errs, validateDB(cfg.DB)...)

	if strings.TrimSpace(cfg.Redis.Host) == "" {
		errs = append(errs, errors.New("REDIS_HOST is required"))
	}
	if cfg.Redis.Port <= 0 || cfg.Redis.Port > 65535 {
		errs = append(errs, fmt.Errorf("REDIS_PORT out of range: %d", cfg.Redis.Port))
	}
	if cfg.Redis.Database < 0 {
		errs = append(errs, fmt.Errorf("REDIS_DATABASE must be >= 0, got: %d", cfg.Redis.Database))
	}

	errs = append(errs, validateBroker(cfg.Broker)...)

	if strings.TrimSpace(cfg.Auth.RootUsername) == "" {
		errs = append(errs, errors.New("ROOT_USERNAME is required"))
	}
	if strings.TrimSpace(cfg.Auth.RootPassword) == "" {
		errs = append(errs, errors.New("ROOT_PASSWORD is required"))
	}
	if strings.TrimSpace(cfg.Storage.Path) == "" {
		errs = append(errs, errors.New("STORAGE_PATH is required"))
	}
	if cfg.Storage.MaxUploadBytes <= 0 {
		errs = append(errs, fmt.Errorf("MAX_UPLOAD_BYTES must be > 0, got: %d", cfg.Storage.MaxUploadBytes))
	}
	errs = append(errs, validateRetryDelays(cfg.Worker.RetryDelays)...)
	// The API embeds search queries; it starts even while the service is down.
	errs = append(errs, validateServiceURL("EMBEDDINGS_URL", cfg.Worker.EmbeddingsURL)...)
	if cfg.Search.minScoreErr != nil {
		errs = append(errs, cfg.Search.minScoreErr)
	} else if cfg.Search.MinScore < 0 || cfg.Search.MinScore > 1 {
		errs = append(errs, fmt.Errorf("SEARCH_MIN_SCORE must be between 0 and 1, got: %g", cfg.Search.MinScore))
	}

	return joinErrors(errs)
}

func loadSearch(env EnvProvider) SearchConfig {
	cfg := SearchConfig{MinScore: defaultSearchMinScore}
	if v, ok := env.LookupEnv("SEARCH_MIN_SCORE"); ok && strings.TrimSpace(v) != "" {
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil || math.IsNaN(f) {
			cfg.minScoreErr = fmt.Errorf("SEARCH_MIN_SCORE must be a number, got: %q", v)
		} else {
			cfg.MinScore = f
		}
	}
	return cfg
}

// LoadWorker loads the configuration subset the background worker needs.
func LoadWorker(opts LoadOptions) (Config, error) {
	return LoadWorkerFrom(OSEnv{}, opts)
}

// LoadWorkerFrom loads only database, broker, storage and worker settings.
// API-only settings (APP_PORT, TLS, root credentials, Redis) are not read.
func LoadWorkerFrom(env EnvProvider, opts LoadOptions) (Config, error) {
	if err := loadDotEnv(opts); err != nil {
		return Config{}, err
	}
	runMode := RunMode(mustString(env, "RUN_MODE"))
	if runMode != Development && runMode != Production && runMode != Testing {
		runMode = Development
	}
	cfg := Config{
		App:     AppConfig{RunMode: runMode, IsDev: runMode == Development},
		DB:      loadDB(env, opts),
		Broker:  loadBroker(env, opts),
		Storage: StorageConfig{Path: mustString(env, "STORAGE_PATH")},
		Worker:  loadWorker(env),
	}
	if err := ValidateWorker(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ValidateWorker checks the settings LoadWorkerFrom reads.
func ValidateWorker(cfg Config) error {
	errs := validateDB(cfg.DB)
	errs = append(errs, validateBroker(cfg.Broker)...)
	if strings.TrimSpace(cfg.Storage.Path) == "" {
		errs = append(errs, errors.New("STORAGE_PATH is required"))
	}
	if cfg.Worker.Concurrency <= 0 {
		errs = append(errs, fmt.Errorf("WORKER_CONCURRENCY must be > 0, got: %d", cfg.Worker.Concurrency))
	}
	if cfg.Worker.HandlerTimeout <= 0 {
		errs = append(errs, fmt.Errorf("WORKER_HANDLER_TIMEOUT must be a positive duration, got: %s", cfg.Worker.HandlerTimeout))
	}
	if cfg.Worker.ShutdownGrace <= 0 {
		errs = append(errs, fmt.Errorf("WORKER_SHUTDOWN_GRACE must be a positive duration, got: %s", cfg.Worker.ShutdownGrace))
	}
	errs = append(errs, validateRetryDelays(cfg.Worker.RetryDelays)...)
	errs = append(errs, validateDoclingURL(cfg.Worker.DoclingURL)...)
	if cfg.Worker.DoclingTimeout <= 0 {
		errs = append(errs, fmt.Errorf("DOCLING_TIMEOUT must be a positive duration, got: %s", cfg.Worker.DoclingTimeout))
	}
	if cfg.Worker.DoclingPollInterval <= 0 {
		errs = append(errs, fmt.Errorf("DOCLING_POLL_INTERVAL must be a positive duration, got: %s", cfg.Worker.DoclingPollInterval))
	}
	if cfg.Worker.DoclingConcurrency <= 0 {
		errs = append(errs, fmt.Errorf("DOCLING_CONCURRENCY must be > 0, got: %d", cfg.Worker.DoclingConcurrency))
	}
	errs = append(errs, validateServiceURL("EMBEDDINGS_URL", cfg.Worker.EmbeddingsURL)...)
	if cfg.Worker.EmbeddingsBatch <= 0 {
		errs = append(errs, fmt.Errorf("EMBEDDINGS_BATCH must be > 0, got: %d", cfg.Worker.EmbeddingsBatch))
	}
	if cfg.Worker.EmbeddingsConcurrency <= 0 {
		errs = append(errs, fmt.Errorf("EMBEDDINGS_CONCURRENCY must be > 0, got: %d", cfg.Worker.EmbeddingsConcurrency))
	}
	errs = append(errs, validateAckTimeout(cfg.Worker)...)
	errs = append(errs, cfg.Worker.chunkQualityErrs...)
	errs = append(errs, validateChunkQuality(cfg.Worker.ChunkQuality)...)
	return joinErrors(errs)
}

// loadChunkQuality reads the CHUNK_QUALITY_* settings over the defaults.
// Values that do not parse are returned as errors.
func loadChunkQuality(env EnvProvider) (chunkquality.Config, []error) {
	c := chunkquality.DefaultConfig()
	var errs []error
	lookup := func(key string) (string, bool) {
		v, ok := env.LookupEnv(key)
		v = strings.TrimSpace(v)
		return v, ok && v != ""
	}
	intVar := func(key string, dst *int) {
		if v, ok := lookup(key); ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s must be an integer, got: %q", key, v))
				return
			}
			*dst = n
		}
	}
	floatVar := func(key string, dst *float64) {
		if v, ok := lookup(key); ok {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(f) {
				errs = append(errs, fmt.Errorf("%s must be a number, got: %q", key, v))
				return
			}
			*dst = f
		}
	}
	boolVar := func(key string, dst *bool) {
		if v, ok := lookup(key); ok {
			b, err := strconv.ParseBool(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s must be true or false, got: %q", key, v))
				return
			}
			*dst = b
		}
	}
	boolVar("CHUNK_QUALITY_ENABLED", &c.Enabled)
	intVar("CHUNK_QUALITY_MIN_CHARS", &c.MinChars)
	intVar("CHUNK_QUALITY_MIN_TOKENS", &c.MinTokens)
	floatVar("CHUNK_QUALITY_MIN_ALPHA_RATIO", &c.MinAlphaRatio)
	boolVar("CHUNK_QUALITY_REJECT_NUMERIC_ONLY", &c.RejectNumericOnly)
	intVar("CHUNK_QUALITY_NUMERIC_ONLY_MAX_CHARS", &c.NumericOnlyMaxChars)
	intVar("CHUNK_QUALITY_REPEAT_MIN", &c.RepeatMin)
	intVar("CHUNK_QUALITY_REPEAT_MAX_CHARS", &c.RepeatMaxChars)
	floatVar("CHUNK_QUALITY_MAX_STOPWORD_RATIO", &c.MaxStopwordRatio)
	floatVar("CHUNK_QUALITY_MAX_SHORT_TOKEN_RATIO", &c.MaxShortTokenRatio)
	floatVar("CHUNK_QUALITY_MAX_MIXED_TOKEN_RATIO", &c.MaxMixedTokenRatio)
	intVar("CHUNK_QUALITY_SOLE_CHUNK_MIN_WORDS", &c.SoleChunkMinWords)
	return c, errs
}

func validateChunkQuality(c chunkquality.Config) []error {
	var errs []error
	nonNegative := func(key string, v int) {
		if v < 0 {
			errs = append(errs, fmt.Errorf("%s must be >= 0, got: %d", key, v))
		}
	}
	positive := func(key string, v int) {
		if v <= 0 {
			errs = append(errs, fmt.Errorf("%s must be > 0, got: %d", key, v))
		}
	}
	ratio := func(key string, v float64) {
		if v < 0 || v > 1 {
			errs = append(errs, fmt.Errorf("%s must be between 0 and 1, got: %g", key, v))
		}
	}
	nonNegative("CHUNK_QUALITY_MIN_CHARS", c.MinChars)
	nonNegative("CHUNK_QUALITY_MIN_TOKENS", c.MinTokens)
	ratio("CHUNK_QUALITY_MIN_ALPHA_RATIO", c.MinAlphaRatio)
	positive("CHUNK_QUALITY_NUMERIC_ONLY_MAX_CHARS", c.NumericOnlyMaxChars)
	if c.RepeatMin != 0 && c.RepeatMin < 2 {
		errs = append(errs, fmt.Errorf("CHUNK_QUALITY_REPEAT_MIN must be 0 (off) or >= 2, got: %d", c.RepeatMin))
	}
	positive("CHUNK_QUALITY_REPEAT_MAX_CHARS", c.RepeatMaxChars)
	ratio("CHUNK_QUALITY_MAX_STOPWORD_RATIO", c.MaxStopwordRatio)
	ratio("CHUNK_QUALITY_MAX_SHORT_TOKEN_RATIO", c.MaxShortTokenRatio)
	ratio("CHUNK_QUALITY_MAX_MIXED_TOKEN_RATIO", c.MaxMixedTokenRatio)
	nonNegative("CHUNK_QUALITY_SOLE_CHUNK_MIN_WORDS", c.SoleChunkMinWords)
	return errs
}

// validateAckTimeout keeps every handler timeout, plus the time needed to
// settle the delivery, under the broker's delivery-ack timeout; otherwise the
// broker closes the channel before a long run is acked.
func validateAckTimeout(w WorkerConfig) []error {
	if w.BrokerConsumerTimeout <= 0 {
		return []error{fmt.Errorf("BROKER_CONSUMER_TIMEOUT must be a positive duration, got: %s", w.BrokerConsumerTimeout)}
	}
	var errs []error
	for _, t := range []struct {
		name string
		d    time.Duration
	}{{"WORKER_HANDLER_TIMEOUT", w.HandlerTimeout}, {"DOCLING_TIMEOUT", w.DoclingTimeout}} {
		if t.d > 0 && t.d+brokerAckMargin >= w.BrokerConsumerTimeout {
			errs = append(errs, fmt.Errorf("%s (%s) plus %s must stay below BROKER_CONSUMER_TIMEOUT (%s); lower %s or raise the broker's consumer_timeout together with BROKER_CONSUMER_TIMEOUT",
				t.name, t.d, brokerAckMargin, w.BrokerConsumerTimeout, t.name))
		}
	}
	return errs
}

// validateDoclingURL requires an absolute http(s) URL with a host.
func validateDoclingURL(raw string) []error {
	return validateServiceURL("DOCLING_URL", raw)
}

// validateServiceURL requires the named variable to be an absolute http(s) URL with a host.
func validateServiceURL(name, raw string) []error {
	if strings.TrimSpace(raw) == "" {
		return []error{fmt.Errorf("%s is required", name)}
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return []error{fmt.Errorf("%s must be an http or https URL with a host, got: %q", name, raw)}
	}
	return nil
}

// validateRetryDelays requires at least one delay, all positive.
func validateRetryDelays(delays []time.Duration) []error {
	if len(delays) == 0 {
		return []error{errors.New("WORKER_RETRY_DELAYS must be a comma-separated list of positive durations")}
	}
	for _, d := range delays {
		if d <= 0 {
			return []error{fmt.Errorf("WORKER_RETRY_DELAYS must contain only positive durations, got: %s", d)}
		}
	}
	return nil
}

// parseRetryDelays parses a comma-separated duration list; any invalid or
// empty entry makes the whole list nil so validation rejects it.
func parseRetryDelays(v string) []time.Duration {
	var delays []time.Duration
	for _, part := range strings.Split(v, ",") {
		d, err := time.ParseDuration(strings.TrimSpace(part))
		if err != nil {
			return nil
		}
		delays = append(delays, d)
	}
	return delays
}

func validateDB(db DBConfig) []error {
	var errs []error
	if strings.TrimSpace(db.Host) == "" {
		errs = append(errs, errors.New("DB_HOST is required"))
	}
	if db.Port <= 0 || db.Port > 65535 {
		errs = append(errs, fmt.Errorf("DB_PORT out of range: %d", db.Port))
	}
	if strings.TrimSpace(db.Username) == "" {
		errs = append(errs, errors.New("DB_USERNAME is required"))
	}
	if strings.TrimSpace(db.Database) == "" {
		errs = append(errs, errors.New("DB_DATABASE is required"))
	}
	if strings.TrimSpace(db.Password) == "" {
		errs = append(errs, errors.New("DB_PASSWORD is required"))
	}
	return errs
}

func validateBroker(b BrokerConfig) []error {
	var errs []error
	if strings.TrimSpace(b.Host) == "" {
		errs = append(errs, errors.New("BROKER_HOST is required"))
	}
	if b.Port <= 0 || b.Port > 65535 {
		errs = append(errs, fmt.Errorf("BROKER_PORT out of range: %d", b.Port))
	}
	if strings.TrimSpace(b.Username) == "" {
		errs = append(errs, errors.New("BROKER_USERNAME is required"))
	}
	if strings.TrimSpace(b.Password) == "" {
		errs = append(errs, errors.New("BROKER_PASSWORD is required"))
	}
	return errs
}

// loadWorker applies defaults for unset values. Invalid values become zero so
// ValidateWorker rejects them instead of silently falling back.
func loadWorker(env EnvProvider) WorkerConfig {
	cfg := WorkerConfig{
		Concurrency:    defaultWorkerConcurrency,
		HandlerTimeout: defaultWorkerHandlerTimeout,
		ShutdownGrace:  defaultWorkerShutdownGrace,

		DoclingURL:          strings.TrimRight(mustString(env, "DOCLING_URL"), "/"),
		DoclingAPIKey:       mustString(env, "DOCLING_API_KEY"),
		DoclingTimeout:      defaultDoclingTimeout,
		DoclingPollInterval: defaultDoclingPollInterval,
		DoclingConcurrency:  defaultDoclingConcurrency,

		EmbeddingsURL:         strings.TrimRight(mustString(env, "EMBEDDINGS_URL"), "/"),
		EmbeddingsBatch:       defaultEmbeddingsBatch,
		EmbeddingsConcurrency: defaultEmbeddingsConcurrency,

		BrokerConsumerTimeout: defaultBrokerConsumerTimeout,
	}
	if v := mustString(env, "EMBEDDINGS_BATCH"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			n = 0
		}
		cfg.EmbeddingsBatch = n
	}
	if v := mustString(env, "EMBEDDINGS_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			n = 0
		}
		cfg.EmbeddingsConcurrency = n
	}
	cfg.ChunkQuality, cfg.chunkQualityErrs = loadChunkQuality(env)
	cfg.DoclingTimeout = envDuration(env, "DOCLING_TIMEOUT", cfg.DoclingTimeout)
	cfg.BrokerConsumerTimeout = envDuration(env, "BROKER_CONSUMER_TIMEOUT", cfg.BrokerConsumerTimeout)
	cfg.DoclingPollInterval = envDuration(env, "DOCLING_POLL_INTERVAL", cfg.DoclingPollInterval)
	if v := mustString(env, "DOCLING_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			n = 0
		}
		cfg.DoclingConcurrency = n
	}
	if v := mustString(env, "WORKER_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			n = 0
		}
		cfg.Concurrency = n
	}
	if v := mustString(env, "WORKER_HANDLER_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			d = 0
		}
		cfg.HandlerTimeout = d
	}
	if v := mustString(env, "WORKER_SHUTDOWN_GRACE"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			d = 0
		}
		cfg.ShutdownGrace = d
	}
	cfg.RetryDelays = append([]time.Duration(nil), defaultWorkerRetryDelays...)
	if v := mustString(env, "WORKER_RETRY_DELAYS"); v != "" {
		cfg.RetryDelays = parseRetryDelays(v)
	}
	return cfg
}

func loadApp(env EnvProvider, opts LoadOptions) AppConfig {
	port, _err := mustValidPort(env, "APP_PORT")
	if _err != nil {
		panic(_err)
	}
	runMode := mustString(env, "RUN_MODE")
	if runMode != "development" && runMode != "production" && runMode != "testing" {
		runMode = "development"
	}
	isDev := runMode == "development"
	return AppConfig{
		Host:    mustString(env, "APP_HOST"),
		Port:    port,
		RunMode: RunMode(runMode),
		IsDev:   isDev,
	}
}

func loadDB(env EnvProvider, opts LoadOptions) DBConfig {
	return DBConfig{
		Host:     mustString(env, "DB_HOST"),
		Port:     mustInt(env, "DB_PORT"),
		Username: mustString(env, "DB_USERNAME"),
		Password: mustString(env, "DB_PASSWORD"),
		Database: mustString(env, "DB_DATABASE"),
	}
}

func loadRedis(env EnvProvider, opts LoadOptions) RedisConfig {
	return RedisConfig{
		Host:     mustString(env, "REDIS_HOST"),
		Port:     mustInt(env, "REDIS_PORT"),
		Database: intOrDefault(env, "REDIS_DATABASE", 0),
		Username: stringOrDefault(env, "REDIS_USERNAME", "", opts.AllowEmptyOptional),
		Password: stringOrDefault(env, "REDIS_PASSWORD", "", opts.AllowEmptyOptional),
	}
}

func loadBroker(env EnvProvider, opts LoadOptions) BrokerConfig {
	return BrokerConfig{
		Host:     mustString(env, "BROKER_HOST"),
		Port:     mustInt(env, "BROKER_PORT"),
		Username: mustString(env, "BROKER_USERNAME"),
		Password: mustString(env, "BROKER_PASSWORD"),
	}
}

func loadTLS(env EnvProvider, opts LoadOptions) TLSConfig {
	return TLSConfig{
		Enabled:  boolOrDefault(env, "TLS_ENABLED", false),
		CertFile: stringOrDefault(env, "TLS_CERT_FILE", "", opts.AllowEmptyOptional),
		KeyFile:  stringOrDefault(env, "TLS_KEY_FILE", "", opts.AllowEmptyOptional),
	}
}

func loadAuth(env EnvProvider) AuthConfig {
	return AuthConfig{
		RootUsername: mustString(env, "ROOT_USERNAME"),
		RootPassword: mustString(env, "ROOT_PASSWORD"),
	}
}

func loadStorage(env EnvProvider, app AppConfig, tls TLSConfig) StorageConfig {
	baseURL := mustString(env, "PUBLIC_BASE_URL")
	if baseURL == "" {
		scheme := "http"
		if tls.Enabled {
			scheme = "https"
		}
		baseURL = fmt.Sprintf("%s://%s:%d", scheme, app.Host, app.Port)
	}

	maxUpload := defaultMaxUploadBytes
	if v := mustString(env, "MAX_UPLOAD_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			n = 0 // invalid value; Validate rejects it
		}
		maxUpload = n
	}

	return StorageConfig{
		Path:           mustString(env, "STORAGE_PATH"),
		PublicBaseURL:  strings.TrimRight(baseURL, "/"),
		MaxUploadBytes: maxUpload,
	}
}

func mustString(env EnvProvider, key string) string {
	v, ok := env.LookupEnv(key)
	if !ok {
		return ""
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	return v
}

func mustValidPort(env EnvProvider, key string) (int, error) {
	var ErrPortMustBeDefined = errors.New("port must be defined at least")

	v, ok := env.LookupEnv(key)
	if !ok {
		return constants.DefaultConfig.Port, ErrPortMustBeDefined
	}
	v = strings.TrimSpace(v)
	if !ok {
		return constants.DefaultConfig.Port, ErrPortMustBeDefined
	}
	if v == "" {
		return constants.DefaultConfig.Port, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return constants.DefaultConfig.Port, nil
	}
	return n, nil
}

func mustInt(env EnvProvider, key string) int {
	v, ok := env.LookupEnv(key)
	if !ok {
		return 0
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return n
}

func intOrDefault(env EnvProvider, key string, def int) int {
	v, ok := env.LookupEnv(key)
	if !ok {
		return def
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func stringOrDefault(env EnvProvider, key, def string, allowEmpty bool) string {
	v, ok := env.LookupEnv(key)
	if !ok {
		return def
	}
	v = strings.TrimSpace(v)
	if v == "" && !allowEmpty {
		return def
	}
	return v
}

func boolOrDefault(env EnvProvider, key string, def bool) bool {
	v, ok := env.LookupEnv(key)
	if !ok {
		return def
	}

	v = strings.TrimSpace(strings.ToLower(v))
	if v == "" {
		return def
	}

	switch v {
	case "1", "true", "yes", "y", "on":
		return true
	case "0", "false", "no", "n", "off":
		return false
	default:
		return def
	}
}

func loadDotEnv(opts LoadOptions) error {
	var err error
	if opts.DotEnvPath != "" {
		err = godotenv.Load(opts.DotEnvPath)
	} else {
		err = godotenv.Load()
	}

	if err != nil && opts.RequireDotEnv {
		return fmt.Errorf("failed to load .env: %w", err)
	}
	return nil
}

func joinErrors(errs []error) error {
	if len(errs) == 0 {
		return nil
	}
	return errors.Join(errs...)
}

// envDuration reads a duration; invalid values become zero so validation rejects them.
func envDuration(env EnvProvider, key string, def time.Duration) time.Duration {
	v := mustString(env, key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0
	}
	return d
}
