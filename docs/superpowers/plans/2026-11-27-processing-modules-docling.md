# Processing Modules and Docling Conversion Implementation Plan (Part A)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Move phases into `internal/processing/*` packages and add a Docling-based `conversion` phase that stores Markdown, chunks and metadata per version, with duplicates re-queued when their original is deleted.

**Architecture:** `internal/processing` holds the `Phase` contract. `dedup` and `docling` are phase packages; `internal/worker` keeps the pipeline and the wiring. Docling-serve runs in Compose and is called through its async API by a Go client. Results tables hang off `ObjectVersion` with cascade delete. The consumer gains per-phase timeouts, concurrency and a shutdown grace that releases leases.

**Tech Stack:** Go 1.25, Ent/PostgreSQL, amqp091-go, `net/http` + `mime/multipart`, docling-serve (CPU image), Docker Compose.

**Spec:** `docs/superpowers/specs/2026-11-27-docling-processing-design.md` (Part A sections; Part B is a separate plan).

## Global Constraints

- Branch first: `git checkout -b feat/docling-processing`. Commit messages are conventional and carry **no** Co-authored-by or Claude mention.
- Fresh database: run `docker compose down -v` before the schema task (user approved clearing the DB). No migration or backfill code.
- Test env: `DB_PORT=55432 REDIS_PORT=56379`; RabbitMQ on 5672. Integration tests skip when a dependency is unreachable. Broker tests use **prefixed** topologies only (never the production names).
- Phase names: `deduplication`, `conversion`. Part A ships `events.Phases = [deduplication, conversion]`; the Ent `phase` enum must list exactly the same values.
- New tables/fields:
  - `version_content` (`version` unique edge, `markdown` text, `created_at`);
  - `Chunk.version` edge (replaces `object`), unique `(version, position)`, `headings` JSON `[]string`, `pages` JSON `[]int`;
  - `MetaData.version` edge (replaces `object`);
  - all three cascade on version delete.
- Metadata IRIs written: `https://schema.org/name`, `https://schema.org/numberOfPages`, `https://schema.org/encodingFormat`, `https://schema.org/wordCount`. Values are stored as `{"value": <v>}`.
- Worker config (worker-only): `DOCLING_URL` (required), `DOCLING_API_KEY` (optional, sent as `X-Api-Key`), `DOCLING_TIMEOUT=30m`, `DOCLING_POLL_INTERVAL=2s`, `DOCLING_CONCURRENCY=2`, `WORKER_SHUTDOWN_GRACE=20s`.
- Docling request: `to_formats=md` and `to_formats=json`, plus `chunking_preset=granite_embedding_278m`; the exact field names are confirmed in Task 5.
- Supported formats allow-list: PDF, DOCX, PPTX, XLSX, HTML, Markdown, CSV, AsciiDoc, PNG, JPEG, TIFF, BMP, WEBP. MIME parameters are stripped. `application/octet-stream` falls back to the object key's extension.

## Review Focus

1. **Version deleted mid-conversion** (the object is deleted while Docling works): writing results must not error forever. The FK failure must end as Done (Task 7, `TestConversion_VersionDeletedDuringConvert`).
2. **Docling returns zero chunks** (an empty or image-only document with OCR finding nothing): the content and metadata are written with no chunks, and the row is `completed` (Task 7, `TestConversion_ZeroChunks`).
3. **Content type with parameters or mixed case** (`Application/PDF; charset=binary`): still recognized as supported (Task 7, `TestFormats_Normalize`).
4. **SIGTERM during a long conversion:** the row is released (`retrying`, lease cleared, attempts unchanged) and the message is requeued, not dead-lettered (Task 4, `TestPipeline_ShutdownReleasesRow`, `TestSettle_ShutdownRequeues`).
5. **Deleting an object whose versions are originals of duplicates in other objects:** the duplicates are re-queued once each, and none of them is lost when an unrelated object is deleted (Task 3, `TestDelete_RequeuesDuplicates`, `TestDelete_UnrelatedRowsUntouched`).

---

## File Structure

| File | Responsibility |
|---|---|
| `internal/processing/phase.go` (new) | `Phase`, `PhaseOutcome` (moved from `internal/worker/pipeline.go`) |
| `internal/processing/dedup/dedup.go` (moved) | `Deduplication` |
| `internal/processing/docling/client.go` (new) | docling-serve HTTP client |
| `internal/processing/docling/formats.go` (new) | allow-list and normalization |
| `internal/processing/docling/conversion.go` (new) | conversion `Phase` |
| `internal/processing/docling/testdata/` (new) | recorded docling-serve responses, `sample.pdf` |
| `internal/ent/schema/{chunk,metadata,version_content,object_version,object,version_processing}.go` | schema |
| `internal/modules/objects/{repository,service}.go` | drop object-level chunk/metadata deletes; re-queue duplicates |
| `internal/events/consumer.go` | per-phase timeout/concurrency, shutdown grace, `ErrShutdown` requeue |
| `internal/worker/{pipeline,worker}.go` | per-phase leases, shutdown release, wiring |
| `internal/config/config.go` | DOCLING_* and WORKER_SHUTDOWN_GRACE |
| `docker-compose.yaml`, `README.md`, `.env.example` | docling service, docs |

---

### Task 1: Extract the phase contract and the dedup module

**Files:**
- Create: `internal/processing/phase.go`
- Move: `internal/worker/dedup.go` → `internal/processing/dedup/dedup.go`; `dedup_test.go` → `internal/processing/dedup/dedup_test.go`
- Modify: `internal/worker/pipeline.go`, `internal/worker/worker.go`, `internal/worker/*_test.go`
- Create: `internal/testutil/fixtures.go`. It exposes the version/row helpers both packages' tests need, which today live in `internal/worker/helpers_test.go`.

**Interfaces:**
- Produces:
  ```go
  package processing
  type Phase interface { Run(ctx context.Context, v *ent.ObjectVersion, e events.ObjectVersionCreatedEvent) (PhaseOutcome, error) }
  type PhaseOutcome struct { Skip *versionprocessing.SkipReason; DuplicateOf *uuid.UUID }

  package dedup
  func New(client *ent.Client) *Deduplication   // implements processing.Phase

  package testutil
  type Fixture struct{ Client *ent.Client; Bucket *ent.Bucket }
  func NewFixture(t *testing.T) *Fixture
  func (f *Fixture) Version(t *testing.T, b *ent.Bucket, checksum string, size int64) *ent.ObjectVersion
  func (f *Fixture) OtherBucket(t *testing.T) *ent.Bucket
  func (f *Fixture) WithRow(t *testing.T, v *ent.ObjectVersion, status versionprocessing.Status, attempts int, lease *time.Time)
  func (f *Fixture) Row(t *testing.T, v *ent.ObjectVersion) *ent.VersionProcessing
  func (f *Fixture) Event(v *ent.ObjectVersion) events.ObjectVersionCreatedEvent
  ```
- `worker.PipelineOptions.Phases` becomes `map[events.Phase]processing.Phase`.

- [ ] **Step 1:** Move the tests first: `dedup_test.go` goes into `internal/processing/dedup`, rewritten to use `testutil.Fixture` and `dedup.New`. Pipeline tests switch to `testutil.Fixture`. `TestDefaultPhasesCoverAllPhases` stays in `internal/worker`.
- [ ] **Step 2: Run** `DB_PORT=55432 go test ./internal/processing/... ./internal/worker/` → FAIL (packages and symbols missing).
- [ ] **Step 3:** Move the code. `pipeline.go` imports `processing`; `defaultPhases` uses `dedup.New`. Delete `internal/worker/dedup.go` and `helpers_test.go` (fake phases stay as test types in `internal/worker`).
- [ ] **Step 4: Run** `DB_PORT=55432 go test -race ./internal/processing/... ./internal/worker/ ./internal/events/` → PASS. The same tests as before pass, with no behaviour change.
- [ ] **Step 5: Commit** `refactor(processing): extract phase contract and dedup module`.

---

### Task 2: Per-version results schema

**Files:**
- Modify: `internal/ent/schema/chunk.go`, `metadata.go`, `object.go` (remove the `metadata` and `chunks` edges), `object_version.go` (add `chunks`, `metadata`, `content` edges with `entsql.OnDelete(entsql.Cascade)`)
- Create: `internal/ent/schema/version_content.go`
- Modify: `internal/modules/objects/repository.go` (remove the `MetaData`/`Chunk` deletes by object; cascade covers them)
- Modify: `internal/modules/objects/objects_test.go` (`TestDelete_RemovesVersionsAndFiles` creates chunk/metadata on the **version**)
- Test: `internal/database/results_schema_test.go`

**Interfaces:**
- Produces (generated):
  - `ObjectVersion.QueryChunks/QueryMetadata/QueryContent`;
  - `chunk.HasVersionWith`, `metadata.HasVersionWith`;
  - `client.VersionContent` with `versioncontent.HasVersionWith`;
  - `Chunk.Headings []string`, `Chunk.Pages []int`.

- [ ] **Step 1: Run** `docker compose down -v && docker compose up -d postgres redis rabbitmq` (fresh DB, approved).
- [ ] **Step 2: Write failing tests:**
  - `TestResults_DeletedWithVersion`: a version with 2 chunks, 1 metadata row and a content row → delete the version (and its processing row via cascade) → all three counts are 0.
  - `TestChunk_UniquePositionPerVersion`: same `(version, position)` twice → `ent.IsConstraintError`. The same position on another version is fine.
  - `TestVersionContent_OnePerVersion`: a second content row for a version → constraint error.
  - `TestChunk_HeadingsAndPagesRoundTrip`: `["A","B"]` and `[1,2]` are saved and read back equal.
- [ ] **Step 3: Run** `DB_PORT=55432 go test ./internal/database/ -run 'Results|Chunk_|VersionContent'` → FAIL (compile).
- [ ] **Step 4: Implement** the schema and run `go generate ./internal/ent`. Update `repository.delete` and the existing delete test.
- [ ] **Step 5: Run** `DB_PORT=55432 go test -race ./internal/database/ ./internal/modules/...` → PASS.
- [ ] **Step 6: Commit** `feat(ent): store chunks, metadata and content per version`.

---

### Task 3: Re-queue duplicates when their original is deleted

**Files:**
- Modify: `internal/modules/objects/repository.go` (`delete`), `internal/modules/objects/service.go` (`delete`)
- Test: `internal/modules/objects/processing_test.go`

**Interfaces:**
- Produces: `repository.delete` returns `(storageKeys []string, requeued []requeuedVersion, err error)`, where `type requeuedVersion struct{ key string; v *ent.ObjectVersion }`. `service.delete` publishes `object.version.created` for each via the existing `publishCreated(ctx, gid, b, key, v)`.

In the delete transaction, before the versions are deleted:
- select the rows where `duplicate_of IN (object's version IDs)`, with each row's version and that version's object key;
- update those rows: `phase=deduplication, status=pending, attempts=0`, clearing `skip_reason, duplicate_of, last_error, lease_until, started_at, finished_at`.

- [ ] **Step 1: Write failing tests** (HTTP-level, like the existing tests; the fake publisher records events):
  - `TestDelete_RequeuesDuplicates`:
    - upload `orig` and copies `c1` and `c2` (other keys, same bytes);
    - mark `orig`'s row `completed`, and `c1`/`c2` `skipped/duplicate` of `orig` via the client;
    - DELETE `orig` → `c1` and `c2` rows are `deduplication/pending`, `duplicate_of` empty, `attempts 0`;
    - the publisher received exactly one `object.version.created` each for `c1` and `c2`, with the right `objectKey`.
  - `TestDelete_UnrelatedRowsUntouched`: a duplicate of a *different* original keeps `skipped/duplicate`, and no extra event is published.
- [ ] **Step 2: Run** `DB_PORT=55432 go test ./internal/modules/objects/ -run 'Requeue|Unrelated'` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `DB_PORT=55432 go test -race ./internal/modules/objects/` → PASS.
- [ ] **Step 5: Commit** `feat(objects): re-queue duplicates when their original is deleted`.

---

### Task 4: Per-phase timeouts, concurrency, leases and shutdown release

**Files:**
- Modify: `internal/events/consumer.go`, `internal/worker/pipeline.go`, `internal/config/config.go` (`WORKER_SHUTDOWN_GRACE`, default 20s, positive)
- Test: `internal/events/consumer_test.go`, `internal/worker/pipeline_test.go`, `internal/config/config_test.go`

**Interfaces:**
- Produces:
  ```go
  // events
  var ErrShutdown = errors.New("events: worker shutting down") // cancel cause for handler contexts; a handler error wrapping it is requeued
  type ConsumerOptions struct {
      ...                                   // existing fields
      PhaseTimeouts    map[Phase]time.Duration // overrides HandlerTimeout per phase
      PhaseConcurrency map[Phase]int           // overrides Concurrency per phase
      ShutdownGrace    time.Duration           // after ctx is done, handlers get this long before their ctx is cancelled with ErrShutdown; 0 = wait forever (today's behaviour)
  }
  // worker
  type PipelineOptions struct {
      ...
      PhaseLeases map[events.Phase]time.Duration // overrides LeaseTTL per phase
  }
  config.WorkerConfig.ShutdownGrace time.Duration
  ```
- Consumer: handler ctx = `context.WithCancelCause(context.WithoutCancel(runCtx))` plus the phase timeout. When `runCtx` is done, a timer fires after `ShutdownGrace` and cancels every in-flight handler ctx with `ErrShutdown`. Settlement: `errors.Is(err, ErrShutdown)` → `Nack(false, true)` with no publish.
- Pipeline:
  - `claim` stores `prevAttempts` (the row's attempts before the claim).
  - When the phase returns and `context.Cause(ctx) == events.ErrShutdown`, `record` writes `status=retrying, attempts=prevAttempts`, clears the lease, and keeps the ownership guard.
  - `Handle` then returns `fmt.Errorf("phase interrupted: %w", events.ErrShutdown)`.
  - The lease written in `claim` is `PhaseLeases[phase]` (or `LeaseTTL`).

- [ ] **Step 1: Write failing tests:**
  - `TestConsumer_PhaseTimeoutOverride`: `PhaseTimeouts{deduplication: time.Minute}` with `HandlerTimeout: time.Second` → the handler ctx deadline is about 1m.
  - `TestConsumer_PhaseConcurrencyOverride`: with `PhaseConcurrency{deduplication: 3}`, serve runs 3 handlers concurrently (use the same pattern as `TestConsumerServe_RunsConcurrently`).
  - `TestSettle_ShutdownRequeues`: the handler returns an error wrapping `ErrShutdown` → `nack requeue=true`, no publish.
  - `TestConsumer_ShutdownGraceCancelsHandlers`: `ShutdownGrace: 50ms`, the handler blocks on ctx; cancel the run ctx → the handler sees `context.Cause == ErrShutdown` within 1s.
  - `TestPipeline_ShutdownReleasesRow`: a phase blocks until ctx is done; cancel ctx with cause `ErrShutdown` → the row is `retrying`, `attempts` back at the pre-claim value, `lease_until` nil; the error wraps `ErrShutdown`.
  - `TestPipeline_PhaseLeaseOverride`: `PhaseLeases{deduplication: 2h}` → after claim, the lease is `now + 2h`.
  - `TestLoadWorker_ShutdownGrace`: default 20s; `0s` and `x` are rejected.
- [ ] **Step 2: Run** `DB_PORT=55432 go test ./internal/events/ ./internal/worker/ ./internal/config/` → FAIL.
- [ ] **Step 3: Implement**, and wire `ShutdownGrace` from config in `worker.New`.
- [ ] **Step 4: Run** `DB_PORT=55432 go test -race ./internal/events/ ./internal/worker/ ./internal/config/` → PASS.
- [ ] **Step 5: Commit** `feat(worker): per-phase timeouts, concurrency, leases and graceful lease release`.

---

### Task 5: docling-serve in Compose and recorded API fixtures

This task pins down the parts of the docling-serve API the spec leaves to the builder. Its output is fixtures and a ledgered ruling, not production code.

**Files:**
- Modify: `docker-compose.yaml`
  - `docling` service: `quay.io/docling-project/docling-serve-cpu:<pinned release tag>`, `ports: ["127.0.0.1:5001:5001"]`;
  - env: `DOCLING_SERVE_ENG_LOC_NUM_WORKERS=2`, `UVICORN_WORKERS=1`, `DOCLING_SERVE_ENABLE_UI=false`, `DOCLING_SERVE_API_KEY=${DOCLING_API_KEY:-}`;
  - a healthcheck, and a model-cache volume if needed;
  - the `worker` gets `DOCLING_URL: http://docling:5001`, `DOCLING_API_KEY`, `depends_on: docling: service_healthy`, and `stop_grace_period: 30s`.
- Create: `internal/processing/docling/testdata/sample.pdf`. A 2-page PDF with a title and two headed sections, generated by a small script committed as `testdata/gen_sample.md` instructions. It must have a text layer, so no OCR is needed.
- Create: `internal/processing/docling/testdata/{submit.json,status_pending.json,status_success.json,result.json,result_unsupported.json}`, recorded from the live container.
- Create: `internal/processing/docling/testdata/README.md` recording the image tag, health path, exact form fields, and the JSON paths to the Markdown, the DoclingDocument, chunk text, headings and pages.

- [ ] **Step 1:** Pick the latest docling-serve release tag (from the GitHub releases API) and pin it. Run `docker compose up -d docling` and wait until it's healthy. Find the health path (try `/health`, then check `GET /openapi.json`).
- [ ] **Step 2:** Fetch `GET /openapi.json`. Confirm the field names for `/v1/convert/file/async` (files field, `to_formats`, chunking option names) and the poll/result paths. Find where chunks are returned: in the convert result when chunking is requested, or from a separate chunk endpoint.
- [ ] **Step 3:** Record the responses above with `curl` against `sample.pdf`. Also record one for an unsupported upload (a `.zip`). Verify that `result.json` contains Markdown, the DoclingDocument JSON and at least 2 chunks with headings.
- [ ] **Step 4:** Write `testdata/README.md`. Ledger `Ruling: docling API shape — <fields, paths, chunk location>` (and `Ruling: chunks come from <endpoint>` if separate).
- [ ] **Step 5: Run** `docker compose config -q` → OK.
- [ ] **Step 6: Commit** `chore(docling): add docling-serve service and recorded API fixtures`.

---

### Task 6: Docling client

**Files:**
- Create: `internal/processing/docling/client.go`, `client_test.go`

**Interfaces:**
- Consumes: the Task 5 fixtures and README (field names, JSON paths).
- Produces:
  ```go
  type Config struct { BaseURL, APIKey string; PollInterval time.Duration; HTTPClient *http.Client }
  type Client struct{ ... }
  func NewClient(cfg Config) *Client
  type Chunk struct { Text string; Headings []string; Pages []int }
  type Result struct { Markdown string; Document json.RawMessage; Chunks []Chunk }
  var ErrPermanent = errors.New("docling: permanent conversion failure") // wrapped for 4xx≠429 and task failures for bad/unsupported input
  func (c *Client) Convert(ctx context.Context, filename string, body io.Reader) (*Result, error)
  func (c *Client) Ping(ctx context.Context) error // GET <health path> from Task 5
  ```
- The upload streams through `io.Pipe` + `multipart.Writer`, so large files are not buffered in memory.

- [ ] **Step 1: Write failing tests** (an `httptest.Server` that serves the Task 5 fixtures):
  - `TestConvert_Success`: submit → pending → success → result; `Result.Markdown` is non-empty, there are ≥2 chunks, and the first chunk has headings. The server asserts the multipart field names and options from the README.
  - `TestConvert_SendsAPIKey`: with `APIKey: "k"` every request carries `X-Api-Key: k`; without it, there is no header.
  - `TestConvert_RetryableErrors`: a 503 on submit, a 429, and a connection refused → error is not `ErrPermanent`.
  - `TestConvert_PermanentErrors`: a 415/422 on submit, and a task `failure` served from `result_unsupported.json` → `errors.Is(err, ErrPermanent)`.
  - `TestConvert_ContextCancelledWhilePolling`: the status stays pending; cancel the ctx after 100ms → returns within 1s with `ctx.Err()` wrapped, not `ErrPermanent`.
  - `TestPing`: 200 → nil; 503 → error.
- [ ] **Step 2: Run** `go test ./internal/processing/docling/ -run 'Convert|Ping'` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -race ./internal/processing/docling/` → PASS.
- [ ] **Step 5: Commit** `feat(docling): async docling-serve client`.

---

### Task 7: Conversion phase, wiring and docs

**Files:**
- Create: `internal/processing/docling/formats.go`, `conversion.go`, and their tests
- Modify:
  - `internal/events/phase.go` (`PhaseConversion`, added to `Phases`);
  - `internal/ent/schema/version_processing.go` (enum `deduplication, conversion`) + regenerate;
  - `internal/config/config.go` (DOCLING_*; `DOCLING_URL` required in `ValidateWorker` only);
  - `internal/worker/worker.go` (`defaultPhases`, per-phase options, docling `Ping` at startup logged as a warning, not fatal);
  - `cmd/worker/main.go`;
  - `README.md`, `.env.example`, `docker-compose.yaml`.
- Test: `internal/processing/docling/{formats,conversion}_test.go`, `internal/worker/worker_test.go`, `internal/config/config_test.go`

**Interfaces:**
- Consumes: Task 6 `Client`/`Result`/`ErrPermanent`, Task 1 `processing.Phase`, Task 2 schema, Task 4 options.
- Produces:
  ```go
  func Supported(contentType, objectKey string) bool
  type Converter interface { Convert(ctx context.Context, filename string, body io.Reader) (*Result, error) } // *Client satisfies it
  func NewConversion(client *ent.Client, blobs storage.Storage, conv Converter) *Conversion // implements processing.Phase
  config.WorkerConfig: DoclingURL, DoclingAPIKey string; DoclingTimeout, DoclingPollInterval time.Duration; DoclingConcurrency int
  ```
- Conversion `Run`:
  1. If `!Supported` → skip `unsupported_content_type` (converter not called).
  2. Open the blob and `Convert(lastSegment(objectKey), blob)`; `ErrPermanent` → skip `unsupported_content_type`.
  3. In one tx: delete this version's chunks, its content, and its metadata with the 4 processor IRIs; insert the content, chunks (`position` 0..n-1), and metadata. Title = text of the first DoclingDocument `texts[]` item with `label=="title"`, else `"section_header"`. Pages = `len(pages)`, omitted if 0. Word count = `len(strings.Fields(markdown))`.
  4. An FK violation (version gone) → return `PhaseOutcome{}`, nil.
- Worker options:
  - `PhaseTimeouts{conversion: DoclingTimeout}`;
  - `PhaseConcurrency{conversion: DoclingConcurrency}`;
  - `PhaseLeases{conversion: DoclingTimeout}`;
  - `ShutdownGrace: cfg.Worker.ShutdownGrace`.

- [ ] **Step 1: Write failing tests:**
  - `TestFormats_Normalize`: `Application/PDF; charset=binary` → true; `application/zip` → false; `application/octet-stream` with key `a/b.DOCX` → true; octet-stream with `a/b.bin` → false.
  - `TestConversion_UnsupportedSkipsWithoutCalling`: a fake converter records calls → skip reason `unsupported_content_type`, 0 calls.
  - `TestConversion_WritesResults`: the fake returns a `Result` parsed from the Task 5 `result.json` → content Markdown is equal; chunks are in position order with headings/pages; 4 metadata rows with the expected values (`name` from the fixture title, `numberOfPages` 2, `encodingFormat` `application/pdf`, `wordCount` > 0).
  - `TestConversion_RerunReplaces`: run twice → the same counts, no duplicates.
  - `TestConversion_PermanentErrorSkips`: fake returns `ErrPermanent` → skipped `unsupported_content_type`; nothing written.
  - `TestConversion_RetryableErrorWritesNothing`: fake returns `errors.New("503")` → an error; 0 chunks and no content.
  - `TestConversion_ZeroChunks`: a result with no chunks → content and metadata written, 0 chunks, success.
  - `TestConversion_VersionDeletedDuringConvert`: the fake deletes the version inside `Convert` → `PhaseOutcome{}`, nil.
  - `TestConversion_OctetStreamPDFConverted`: octet-stream + `.pdf` key → the converter is called.
  - `TestPipeline_DedupHandsOffToConversion` (worker): dedup success on a `deduplication` message → `Result{Next: conversion}`, row `conversion/pending`.
  - `TestDefaultPhasesCoverAllPhases` (existing) now requires `conversion`.
  - `TestLoadWorker_Docling`: `DOCLING_URL` is required for the worker but not for the API; defaults are 30m/2s/2; invalid values are rejected.
  - `TestWorker_ConvertsWithDocling` (integration; skips unless `DOCLING_URL` answers `Ping`): `sample.pdf` uploaded through the fixture into a temp storage root, event published on a prefixed topology → the row ends `completed`, there is content Markdown, and ≥1 chunk.
- [ ] **Step 2: Run** `DB_PORT=55432 go test ./internal/processing/... ./internal/worker/ ./internal/config/` → FAIL.
- [ ] **Step 3: Implement** and wire everything up.
- [ ] **Step 4: Run** `DB_PORT=55432 REDIS_PORT=56379 DOCLING_URL=http://127.0.0.1:5001 go test -race ./...` → PASS, with `TestWorker_ConvertsWithDocling` not skipped.
- [ ] **Step 5: Docs.**
  - README: the docling service; the conversion phase and its queues; the per-version `version_content`/`chunks`/`meta_data` and the metadata properties; the DOCLING_* and `WORKER_SHUTDOWN_GRACE` vars; supported formats; duplicates re-queued on delete; fresh-volume note.
  - `.env.example`: the new vars.
- [ ] **Step 6: Smoke:**
  - `docker compose up -d --build`; upload `sample.pdf` through the API.
  - Within 2 minutes, `version_processing.status = completed` and chunks exist (check with `psql`).
- [ ] **Step 7: Commit** `feat(docling): conversion phase storing markdown, chunks and metadata per version`.
