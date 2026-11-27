# Semantic Search Implementation Plan (Part B)

> **Note (2026-11-27):** the key model this plan implements was later replaced by a single bucket-scoped API key; see [the single bucket API key design](../specs/2026-11-27-single-bucket-api-key-design.md).

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Embed every chunk with a local embedding server and serve `GET /v1/search` over finished content in one bucket, authenticated by per-bucket search keys. Store each search and its results, accept feedback on results, and report quality metrics.

**Architecture:**
- `internal/embeddings` is a shared client for a Text Embeddings Inference server running in Compose.
- `internal/processing/embedding` is the last pipeline phase; it fills `chunks.embedding vector(768)`, which has an HNSW cosine index.
- `internal/modules/search` owns the search keys middleware usage, query parsing, the pgvector SQL, persistence of searches/results/feedback, and metrics.

**Tech Stack:** Go 1.25, Ent + raw SQL via `database/sql` for the vector query, `github.com/pgvector/pgvector-go`, Text Embeddings Inference, PostgreSQL 16 with pgvector 0.8.7.

**Spec:** `docs/superpowers/specs/2026-11-27-docling-processing-design.md` (Part B). **Requires Part A merged** (`docs/superpowers/plans/2026-11-27-processing-modules-docling.md`).

## Global Constraints

- Branch: `git checkout -b feat/semantic-search` from `main` after Part A. Commit messages carry **no** Co-authored-by or Claude mention. Fresh DB is allowed (`docker compose down -v`).
- Test env: `DB_PORT=55432 REDIS_PORT=56379`. Integration tests skip when a dependency is unreachable.
- Model: `ibm-granite/granite-embedding-278m-multilingual`, `embeddings.Dimensions = 768`.
- Phases: `events.Phases = [deduplication, conversion, embedding]`, and the Ent enum must match.
- Config:
  - worker: `EMBEDDINGS_URL` (required), `EMBEDDINGS_BATCH=32`, `EMBEDDINGS_CONCURRENCY=2`;
  - API: `EMBEDDINGS_URL` (required).
  - Compose: `http://embeddings:80`.
- Search keys:
  - format `sk_` + random, hashed like `ak_` keys (`internal/auth/keys.go`), sent as `Authorization: Bearer sk_…`;
  - only search routes accept them (`ak_` there → 401), and they are rejected elsewhere (→ 401).
- Search:
  - `GET /v1/search`, all parameters in the query string:
    - `q` (1–1000 chars, required);
    - `contentType` (repeatable);
    - `meta.<prop>.<op>`, with props `name|numberOfPages|wordCount|encodingFormat` and ops `eq|in` for all, `gte|lte` only for `numberOfPages|wordCount`;
    - `limit` (1–50, default 10);
    - `allVersions` (bool, default false);
    - `groupBy` (`chunk` default | `version`).
  - Anything else → `400 invalid_search`.
- Searchable version of an object: its newest version whose processing is `completed`, or that is `skipped/duplicate` of a `completed` original (resolved to the original's chunks). Only chunks of `completed` versions are ever returned.
- Errors: `503 embeddings_unavailable`, `404 search_not_found`, `404 bucket_not_found`, `400 invalid_search`, `400 invalid_feedback`.
- Metrics: precision@k for k ∈ {1,3,5,10} plus overall, macro-averaged over searches with ≥1 rating at rank ≤ k; MRR over searches with ≥1 `relevant`; `from`/`to` filter on the search's `created_at`, default last 7 days.
- An embeddings outage never makes `/health` return 503 and never blocks API startup.

## Review Focus

1. **Searching a bucket whose documents are all still processing**: the request returns 200 with `results: []` and is stored with `result_count 0`, not an error (Task 4, `TestSearch_NothingFinishedYet`).
2. **Metadata filter value type mismatch** (`meta.numberOfPages.gte=abc`) → 400, not a SQL cast error / 500 (Task 4, `TestSearchParams_Invalid`).
3. **Unicode / very long queries** (1000 multibyte chars, and 1001 rejected) are counted in characters, not bytes (Task 4, `TestSearchParams_QueryLength`).
4. **Feedback on a search whose result version was later deleted**: still accepted, because results store the version id without a foreign key (Task 5, `TestFeedback_AfterVersionDeleted`).
5. **The embeddings server returns the wrong number of vectors, or the wrong dimension**: the phase errors (retried), and search returns 503 rather than writing or comparing bad vectors (Task 1, `TestEmbed_DimensionMismatch`, `TestEmbed_CountMismatch`).

---

## File Structure

| File | Responsibility |
|---|---|
| `internal/embeddings/client.go` (new) | `Embed`, `Ping`, `Dimensions` |
| `internal/processing/embedding/embedding.go` (new) | embedding phase |
| `internal/ent/schema/{chunk,version_processing,search_key,search,search_result,search_feedback,bucket}.go` | schema |
| `internal/database/connection.go` | HNSW index after migrate; `DB() *sql.DB` accessor |
| `internal/auth/keys.go`, `internal/auth/context.go` | `GenerateSearchKey`, search-key context |
| `internal/middlewares/search_key.go` (new) | `SearchKeyAuth` |
| `internal/modules/search/` (new) | `params.go`, `repository.go` (SQL), `service.go`, `controller.go`, `route_v1.go`, `feedback.go`, `metrics.go`, `keys.go` (search-key management) |
| `internal/modules/health/handler.go` | informational embeddings check |
| `internal/app/app.go`, `internal/worker/worker.go`, `internal/config/config.go` | wiring and config |
| `internal/modules/docs/openapi.yaml`, `README.md`, `.env.example`, `docker-compose.yaml` | docs and Compose |

---

### Task 1: Embeddings service and client

**Files:**
- Modify: `docker-compose.yaml`
  - `embeddings` service: TEI CPU image, pinned, `--model-id ibm-granite/granite-embedding-278m-multilingual`;
  - a model-cache volume and a healthcheck on `/health`;
  - `ports: ["127.0.0.1:8081:80"]` for local tests.
- Create: `internal/embeddings/client.go`, `client_test.go`, `testdata/embed.json` (recorded from the live server for 2 inputs)

**Interfaces:**
- Produces:
  ```go
  const Dimensions = 768
  type Config struct { BaseURL string; BatchSize int; HTTPClient *http.Client }
  type Client struct{ ... }
  func New(cfg Config) *Client
  var ErrUnavailable = errors.New("embeddings: service unavailable") // wrapped for network errors, 5xx, 429
  func (c *Client) Embed(ctx context.Context, texts []string) ([][]float32, error) // POST /embed {"inputs": batch, "truncate": true}, in batches of BatchSize; result in input order
  func (c *Client) Ping(ctx context.Context) error // GET /health
  ```

- [ ] **Step 1:** Pin the latest TEI CPU release tag and check its manifest for `linux/arm64`. If arm64 is missing, either set `platform: linux/amd64`, or choose an arm64-capable server with the same `/embed` and `/health` contract. Ledger `Ruling: embeddings image <tag>, arm64 via <approach>`. Then `docker compose up -d embeddings`, wait until healthy, and record `testdata/embed.json` with `curl`.
- [ ] **Step 2: Write failing tests** (httptest):
  - `TestEmbed_BatchesInOrder`: 70 texts with `BatchSize 32` → 3 requests of 32/32/6; vectors returned in input order (the server encodes the input index into the vector).
  - `TestEmbed_DimensionMismatch`: the server returns 767-dim vectors → error, not `ErrUnavailable`.
  - `TestEmbed_CountMismatch`: 1 vector for 2 inputs → error.
  - `TestEmbed_Unavailable`: 503, 429 or a closed server → `errors.Is(err, ErrUnavailable)`.
  - `TestEmbed_RecordedResponse`: the server replays `testdata/embed.json` → 2 vectors of 768 dims.
  - `TestEmbed_Live` (skips unless `EMBEDDINGS_URL` answers `Ping`): "hello" → 768 dims.
- [ ] **Step 3: Run** `go test ./internal/embeddings/` → FAIL.
- [ ] **Step 4: Implement.**
- [ ] **Step 5: Run** `EMBEDDINGS_URL=http://127.0.0.1:8081 go test -race ./internal/embeddings/` → PASS, with the live test not skipped.
- [ ] **Step 6: Commit** `feat(embeddings): text embeddings inference service and client`.

---

### Task 2: Vector column, HNSW index and embedding phase

**Files:**
- Modify:
  - `internal/ent/schema/chunk.go` (`embedding` SchemaType `vector(768)`);
  - `version_processing.go` (enum gains `embedding`);
  - `internal/events/phase.go` (`PhaseEmbedding`, appended to `Phases`);
  - `internal/database/connection.go`: `Migrate` runs `CREATE INDEX IF NOT EXISTS chunks_embedding_hnsw ON chunks USING hnsw (embedding vector_cosine_ops)` after the Ent migration. The builder confirms the table name in `internal/ent/migrate/schema.go`. Also add `func (c *Connection) DB() *sql.DB`.
  - `internal/config/config.go` (worker `EMBEDDINGS_URL`, `EMBEDDINGS_BATCH`, `EMBEDDINGS_CONCURRENCY`);
  - `internal/worker/worker.go` (`defaultPhases` gains `embedding`; `PhaseConcurrency{embedding: …}`);
  - `docker-compose.yaml` (worker env + `depends_on: embeddings`).
- Create: `internal/processing/embedding/embedding.go`, `embedding_test.go`

**Interfaces:**
- Consumes: Task 1 `embeddings.Client` through
  ```go
  type Embedder interface { Embed(ctx context.Context, texts []string) ([][]float32, error) }
  func New(client *ent.Client, emb Embedder) *Phase // implements processing.Phase
  ```
- `Run`:
  1. Select this version's chunks with `embedding IS NULL`, ordered by position.
  2. Call `Embed` once; the client batches internally.
  3. Write each batch of `EMBEDDINGS_BATCH` updates in its own transaction (`pgvector.NewVector`). On any error, return it: rows already written stay written, which makes reruns cheap.
  4. Zero null chunks → success.

- [ ] **Step 1:** Run `docker compose down -v && docker compose up -d postgres redis rabbitmq` (vector type change; approved).
- [ ] **Step 2: Write failing tests:**
  - `TestEmbedding_FillsNullOnly`: 3 chunks, one already embedded → the fake is called with exactly the 2 null texts in position order, and all 3 end non-null.
  - `TestEmbedding_PartialFailureThenRerun`: the fake fails on the 2nd call (`EMBEDDINGS_BATCH` 1 in the test) → error, 1 chunk embedded; a rerun embeds the rest.
  - `TestEmbedding_ZeroChunks` → success, fake not called.
  - `TestSchema_HNSWIndexExists` (`internal/database`): after `Migrate`, `pg_indexes` has `chunks_embedding_hnsw`, using `hnsw`.
  - `TestDefaultPhasesCoverAllPhases` now requires `embedding`.
  - `TestPipeline_ConversionHandsOffToEmbedding`: success on `conversion` → `Result{Next: embedding}`.
  - `TestLoadWorker_Embeddings`: URL required; defaults 32/2.
- [ ] **Step 3: Run** `DB_PORT=55432 go test ./internal/processing/... ./internal/database/ ./internal/worker/ ./internal/config/` → FAIL.
- [ ] **Step 4: Implement** and run `go generate ./internal/ent`.
- [ ] **Step 5: Run** `DB_PORT=55432 go test -race ./internal/...` → PASS.
- [ ] **Step 6: Commit** `feat(embedding): embed chunks into an HNSW-indexed vector column`.

---

### Task 3: Search keys

**Files:**
- Create: `internal/ent/schema/search_key.go`, `internal/middlewares/search_key.go`, `internal/modules/search/keys.go`, `internal/modules/search/route_v1.go`, and tests
- Modify:
  - `internal/ent/schema/bucket.go` (`search_keys` edge, cascade);
  - `internal/auth/keys.go`: `GenerateSearchKey()` with prefix `sk_`. `GenerateKey`/`HashKey` are reused, so the hashing stays identical.
  - `internal/auth/context.go`: `WithSearchKey(ctx, SearchPrincipal)` / `SearchKeyFrom(ctx)`;
  - `internal/middlewares/authentication.go`: `APIKeyAuth` rejects tokens starting with `sk_` with 401 before the lookup.
  - `internal/app/app.go` (register routes).

**Interfaces:**
- Produces:
  ```go
  type SearchPrincipal struct { KeyID uuid.UUID; GroupID uuid.UUID; BucketID int }
  func SearchKeyAuth(client *ent.Client) func(http.Handler) http.Handler
  // routes (group ak_ key): POST/GET /v1/buckets/{bucket}/search-keys, DELETE /v1/buckets/{bucket}/search-keys/{id}
  ```
  - `POST` returns `{"id","name","prefix","key","createdAt"}` with the plaintext shown once.
  - `GET` returns the list without `key`.
  - `DELETE` sets `revoked_at` and returns 204.
- `SearchKeyAuth` also updates `last_used_at` (best effort).

- [ ] **Step 1: Write failing tests** (HTTP level, the existing objects/buckets test style):
  - `TestSearchKeys_CreateListRevoke`: create returns a key starting `sk_`; list shows it without `key`; revoke → `revokedAt` set.
  - `TestSearchKeys_OtherGroupsBucket404`: group B's `ak_` on group A's bucket → `404 bucket_not_found`.
  - `TestSearchKeyAuth_Rejections`: an `ak_` key on `GET /v1/search` → 401; an `sk_` key on `GET /v1/buckets` → 401; a revoked `sk_` → 401; an unknown `sk_` → 401.
  - `TestSearchKeyAuth_SetsPrincipal`: a valid key → the handler sees the key's bucket and group IDs.
  - `TestSearchKeys_DeletedWithBucket`: delete the bucket → its search keys are gone.
- [ ] **Step 2: Run** `DB_PORT=55432 go test ./internal/modules/search/ ./internal/middlewares/ ./internal/auth/` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `DB_PORT=55432 go test -race ./internal/...` → PASS.
- [ ] **Step 5: Commit** `feat(search): per-bucket search keys`.

---

### Task 4: Search endpoint and stored searches

**Files:**
- Create:
  - `internal/ent/schema/search.go`, `search_result.go`;
  - `internal/modules/search/{params,repository,service,controller}.go`, and their tests.
- Modify: `internal/modules/search/route_v1.go` (`GET /v1/search` behind `SearchKeyAuth`), `internal/app/app.go` (pass `DB()` and the embeddings client), `internal/config/config.go` (API `EMBEDDINGS_URL` required in `Validate`).

**Interfaces:**
- Produces:
  ```go
  type MetaFilter struct { Prop string; Op string; Values []string }
  type Params struct { Query string; ContentTypes []string; Meta []MetaFilter; Limit int; AllVersions bool; GroupBy string }
  func ParseParams(v url.Values) (Params, error) // apperr 400 invalid_search
  type Hit struct { Rank int; Score float64; VersionID uuid.UUID; ChunkPosition int; Content string; Headings []string; Pages []int; ContentType string; VersionCreatedAt time.Time; ObjectKey string; AlsoAt []string; Metadata map[string]any }
  type Embedder interface { Embed(ctx context.Context, texts []string) ([][]float32, error) }
  ```
- Schemas:
  - `Search`: uuid `id`, `query` text, `params` JSON, `result_count`, `latency_ms`, `created_at`; edges to `bucket` (required, cascade from Bucket) and `search_key` (required).
  - `SearchResult`: edge `search` (cascade), `rank`, `score` float, `version_id` uuid (plain field), `chunk_position`.
- Repository SQL. Run on `DB()` inside a tx with `SET LOCAL hnsw.iterative_scan = relaxed_order`. Column names come from `internal/ent/migrate/schema.go`.
  - CTE `candidates` gives one row per (object, source version):
    - **Default:** for each object in the key's bucket, its newest version whose row is `completed`, or `skipped` + `duplicate` with a `completed` original.
      - `source_version` = the version itself, or its `duplicate_of`;
      - `direct` = (source is the object's own version);
      - `DISTINCT ON (object) ORDER BY object, version.created_at DESC, version.id DESC`.
    - **`allVersions`:** every version in the bucket that matches the same condition, with no `DISTINCT ON`.
  - CTE `sources` groups the candidates by `source_version`:
    - `primary_key` = the first key ordered by `direct DESC, key`;
    - `also_at` = the remaining keys.
  - Main query: `chunks JOIN sources ON chunk.version = source_version JOIN object_versions` plus the filters:
    - `content_type = ANY($ct)` when given;
    - one `EXISTS (SELECT 1 FROM meta_data m WHERE m.version = sv AND m.property_iri = $iri AND <op on m.value->>'value'>)` per filter, with numeric ops using `::numeric` after `ParseParams` has validated the value;
    - `ORDER BY embedding <=> $q LIMIT $limit`.
  - `groupBy=version`: wrap it as `SELECT DISTINCT ON (source_version) … ORDER BY source_version, distance`, then re-order by distance and `LIMIT`.
  - Metadata for each hit comes from one follow-up query over the hit versions.
- Service:
  1. Parse the params.
  2. Embed `q`; `ErrUnavailable` → `503 embeddings_unavailable`.
  3. Query and time it.
  4. Store the `Search` and its `SearchResult` rows in one tx. On a store failure, log it and respond without `searchId`.
  5. Respond in the spec's JSON shape, with `readUrl` built like the objects module's.

- [ ] **Step 1: Write failing tests** (DB with real pgvector; the fake embedder maps known strings to fixed unit vectors; the fixture inserts processing rows, chunks with chosen embeddings, and metadata):
  - `TestSearchParams_Valid`: the spec example parses into the expected `Params`.
  - `TestSearchParams_Invalid` (table): missing `q`, `limit=0`, `limit=51`, `groupBy=x`, `meta.color.eq=red`, `meta.name.gte=a`, `meta.numberOfPages.gte=abc`, unknown param `foo=1` → all `invalid_search`.
  - `TestSearchParams_QueryLength`: 1000 × "é" ok; 1001 rejected.
  - `TestSearch_RanksByCosine`: 3 chunks → order and scores match `1 - cosine distance`.
  - `TestSearch_BucketFromKeyOnly`: an identical chunk in another bucket never appears.
  - `TestSearch_NothingFinishedYet`: only `pending`/`running` versions → 200, `results: []`, search stored with `result_count 0`.
  - `TestSearch_SearchableVersion`:
    - v1 completed and v2 running → v1 is returned;
    - v2 completed → only v2;
    - failed/skipped-unsupported versions never appear;
    - `allVersions=true` returns v1 and v2.
  - `TestSearch_DuplicateResolution`: copy object C is a duplicate of A's version → one hit, `object.key` = A's key, `alsoAt` = [C]. With A's object deleted, C is reprocessed separately (Part A), so this test only covers the existing-original case.
  - `TestSearch_ContentTypeFilter`, `TestSearch_MetadataOps` (`eq`, `in`, `gte`, `lte`; two filters ANDed), `TestSearch_GroupByVersion` (2 chunks of one version → one hit, the best chunk).
  - `TestSearch_StoredWithResults`: a `Search` row with the params JSON and `result_count`; `SearchResult` ranks 1..n with version ids and positions; the response's `searchId` matches.
  - `TestSearch_EmbeddingsUnavailable` → `503 embeddings_unavailable`; nothing stored.
- [ ] **Step 2: Run** `DB_PORT=55432 go test ./internal/modules/search/` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `DB_PORT=55432 go test -race ./internal/modules/search/ ./internal/config/` → PASS.
- [ ] **Step 5: Commit** `feat(search): semantic search over finished document chunks`.

---

### Task 5: Feedback and quality metrics

**Files:**
- Create: `internal/ent/schema/search_feedback.go`, `internal/modules/search/{feedback,metrics}.go`, and tests
- Modify: `route_v1.go`:
  - `POST /v1/search/{searchId}/feedback` behind `SearchKeyAuth`;
  - `GET /v1/buckets/{bucket}/search-metrics` behind the group `ak_` auth.

**Interfaces:**
- Schema `SearchFeedback`: edge `search` (cascade), `rank`, `rating` enum `relevant|not_relevant`, `comment` (optional, ≤1000 chars), `created_at`, `updated_at`; unique `(search, rank)`.
- Feedback:
  - body `{"rank": int, "rating": string, "comment"?: string}`;
  - the search must belong to the key's bucket, otherwise `404 search_not_found`;
  - `rank` must be one of its stored results, otherwise `400 invalid_feedback`;
  - upsert on `(search, rank)`; returns 204.
- Metrics response:
  ```json
  {"from":"…","to":"…","searches":0,"searchesWithFeedback":0,"feedbackRate":0,
   "precisionAtK":{"1":0,"3":0,"5":0,"10":0,"overall":0},"meanReciprocalRank":0,
   "zeroResultSearches":0,"latencyMs":{"p50":0,"p95":0}}
  ```
  Values with no data are `null`, not 0. `from`/`to` are RFC3339; invalid values → `400 invalid_search`.

- [ ] **Step 1: Write failing tests:**
  - `TestFeedback_Stored`: a 204 and a row.
  - `TestFeedback_Upsert`: re-rating the same rank replaces the earlier rating.
  - `TestFeedback_UnknownRank400`.
  - `TestFeedback_OtherBucketsSearch404`: a key for bucket X on a search of bucket Y.
  - `TestFeedback_AfterVersionDeleted`: delete the result's object, then feedback → 204.
  - `TestMetrics_Definitions`: a fixed set of 3 searches with ratings at known ranks gives exact precision@1/3/5/10, overall, MRR, feedbackRate, zeroResultSearches and p50/p95. The expected numbers are computed by hand in the test comments.
  - `TestMetrics_RangeFiltersOnSearchTime`.
  - `TestMetrics_NoData`: precision and MRR are `null`.
  - `TestMetrics_OtherGroup404`.
- [ ] **Step 2: Run** `DB_PORT=55432 go test ./internal/modules/search/ -run 'Feedback|Metrics'` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `DB_PORT=55432 go test -race ./internal/modules/search/` → PASS.
- [ ] **Step 5: Commit** `feat(search): result feedback and quality metrics`.

---

### Task 6: API wiring, health, OpenAPI, docs and smoke test

**Files:**
- Modify:
  - `internal/modules/health/handler.go`: `Dependencies.Embeddings Checker` is optional. It is reported under `services.embeddings` but **excluded** from the 200/503 decision.
  - `internal/app/app.go`: the embeddings client is built without pinging at startup.
  - `docker-compose.yaml` (api env `EMBEDDINGS_URL`, no hard `depends_on` for the api);
  - `internal/modules/docs/openapi.yaml`: search-keys, search, feedback and metrics paths, the `sk_` bearer scheme, and the error codes;
  - `README.md`, `.env.example`.
- Test: `internal/modules/health/handler_test.go`, `internal/modules/docs/handler_test.go` (if it validates the spec), `internal/app/app_test.go`

- [ ] **Step 1: Write failing tests:**
  - `TestHealth_EmbeddingsDownStillReady`: Postgres/Redis/RabbitMQ up and embeddings down → 200, `services.embeddings` = down.
  - `TestHealth_EmbeddingsReported`: up → reported up.
  - `TestApp_StartsWithoutEmbeddings`: `app.New` with an unreachable `EMBEDDINGS_URL` succeeds.
  - The OpenAPI test, if one exists, includes the new paths.
- [ ] **Step 2: Run** `DB_PORT=55432 REDIS_PORT=56379 go test ./internal/modules/health/ ./internal/app/ ./internal/modules/docs/` → FAIL.
- [ ] **Step 3: Implement**, then update the docs:
  - README "Semantic search" section: search keys, query parameters with examples, searchable-version rule, feedback, metrics definitions, the embeddings service and its arm64 note;
  - `.env.example`.
- [ ] **Step 4: Run** `DB_PORT=55432 REDIS_PORT=56379 DOCLING_URL=http://127.0.0.1:5001 EMBEDDINGS_URL=http://127.0.0.1:8081 go test -race ./...` → PASS.
- [ ] **Step 5: Smoke** (`docker compose up -d --build`):
  1. Create a group key, a bucket and a search key.
  2. Upload `internal/processing/docling/testdata/sample.pdf`.
  3. Wait until its row is `completed`.
  4. `GET /v1/search?q=<a phrase from the sample>` with the `sk_` key → ≥1 hit on the sample's key.
  5. POST feedback `relevant` for rank 1.
  6. `GET …/search-metrics` → `searches ≥ 1`, `precisionAtK.1 = 1`.
- [ ] **Step 6: Commit** `feat(search): wire search into the API with docs`.
