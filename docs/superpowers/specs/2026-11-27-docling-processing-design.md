# Processing Modules, Docling Conversion and Semantic Search Design

> **Superseded (2026-11-27):** the separate `sk_` search keys described below were removed. Search, feedback and metrics now use the bucket's single API key (`ak_...`), the same one used for uploads. See [the single bucket API key design](2026-11-27-single-bucket-api-key-design.md).

## Intent

The worker pipeline exists (`version_processing` table, per-phase queues) with one phase, deduplication, whose code lives inside `internal/worker` next to the pipeline. This work:

1. **Externalizes phases into their own modules.** Each phase is a package under `internal/processing/`, behind a shared `Phase` interface. `internal/worker` keeps only the pipeline (row state machine) and the wiring.
2. **Adds a document-processing phase built on Docling.** Docling runs as a `docling-serve` container in Docker Compose. A new `conversion` phase sends each version's bytes to it and stores, **per version**, the extracted Markdown, the chunks and the document metadata.

3. **Adds semantic search over documents.** An `embedding` phase embeds each chunk with a local embedding server. `GET /v1/search`, authenticated by a new per-bucket **search key**, returns ranked chunks filtered by format and metadata. Every search is stored, and callers send feedback on results so search quality can be **measured**.

The work is planned in two parts: **Part A** covers points 1 and 2 plus chunk storage shaped for search; **Part B** covers point 3. Part A is useful on its own. The database is reset (`docker compose down -v`), so the schema changes are not migrated.

## Goals

- `internal/processing` holds the `Phase` / `PhaseOutcome` contract. `internal/processing/dedup` holds deduplication (behaviour unchanged). `internal/processing/docling` holds the Docling client and the conversion phase.
- A `docling` service in `docker-compose.yaml`; the worker depends on it.
- A `conversion` phase after `deduplication`, with its own queues generated from the phase list.
- Per version: the Markdown in a new `version_content` table, the chunks in `Chunk`, the metadata in `MetaData`.
- `Chunk` and `MetaData` move from Object to **ObjectVersion**.
- Deleting an original re-queues its duplicates so they get their own results.
- An `embedding` phase, a local embeddings service in Compose, and an HNSW index on `Chunk.embedding`.
- Per-bucket search keys, `GET /v1/search` with format and metadata filters, stored searches and results, result feedback, and a quality-metrics endpoint.
- Unsupported content types end `skipped / unsupported_content_type`.

## Non-goals

- Exposing Markdown, chunks or metadata over the HTTP API.
- Storing the full DoclingDocument JSON. It is requested only to derive metadata.
- OCR language tuning, GPU images, docling-serve's RQ or Ray engines.
- Moving `ExactSearchValue` (not produced by this work; stays on Object).
- Processing duplicates while their original exists: a duplicate stops at deduplication, and its results are the original's (follow `duplicate_of`).
- Using feedback to change ranking (re-ranking, fine-tuning). Feedback is stored and measured only.
- Hybrid (keyword + vector) search, per-document permissions, and search across several buckets.

## Anti-goals

- One slow document blocking the pipeline for others, or timing out the lease while Docling is still working.
- A rerun (crash, redelivery, replay) leaving duplicated chunks or metadata.
- Losing a version's results when a newer version of the same object is processed.

## Approaches

1. **Go phase calling docling-serve's async API (chosen).** Submit the file to `/v1/convert/file/async`, poll `/v1/status/poll/{task_id}`, fetch `/v1/result/{task_id}`. It reuses the pipeline's state, retries and leases, and a long conversion never holds one HTTP request open.
2. **Go phase calling the sync endpoint** with `DOCLING_SERVE_MAX_SYNC_WAIT` raised. Less client code, but a single request stays open for the whole conversion, a dropped connection loses the work, and two timeouts must be kept in step.
3. **Python worker using the docling library directly.** No HTTP hop, but the row state machine, leases and retry rules would be reimplemented in Python.

The user chose approach 1.

## Design

### Packages

```
internal/processing/            Phase, PhaseOutcome (moved from internal/worker)
internal/processing/dedup/      Deduplication (moved, unchanged behaviour)
internal/processing/docling/    client.go (HTTP client), conversion.go (Phase), formats.go (supported types)
internal/worker/                Pipeline, wiring, defaultPhases
```

`internal/worker` imports the phase packages; the phase packages import only `internal/processing`, `internal/ent`, `internal/events` (for the event type) and `internal/storage`. *(The contract has to leave `internal/worker`, or `dedup` and `worker` would import each other.)*

### Phases

`events.Phases = [deduplication, conversion, embedding]` (embedding arrives in Part B; Part A ships `[deduplication, conversion]`), and the `version_processing.phase` enum gains the same values. The topology, queues (`objects.processing.conversion`, its retry queues and DLQ) and hand-off come from the existing generation. A version that dedup marks `skipped` never reaches conversion. *(Phase name `conversion` is my call, because `objects.processing.processing` would be confusing.)*

### Data model

**`Chunk`** (changed): the edge `object` is replaced by `version` → ObjectVersion (required). Unique index `(version, position)`. New optional fields:
- `headings` (JSON `[]string`): the section path Docling reports for the chunk.
- `pages` (JSON `[]int`): the page numbers the chunk comes from, if Docling reports them.
`content` is unchanged. `embedding` becomes `vector(768)` (Part B), still nullable until the embedding phase fills it.

**`MetaData`** (changed): the edge `object` is replaced by `version` → ObjectVersion (required). The fields are unchanged.

**`VersionContent`** (new, table `version_content`): `version` (unique, required, immutable edge), `markdown` (text), `created_at`.

All three are `ON DELETE CASCADE` from ObjectVersion. The objects `delete` path drops its now-invalid `MetaData`/`Chunk` deletes by object (cascade covers them).

**Re-queueing duplicates on delete (user's choice).** In the objects `delete` transaction, before the versions are deleted, find the `version_processing` rows whose `duplicate_of` is one of the object's versions. Reset each one to `phase=deduplication, status=pending, attempts=0`, with `skip_reason`, `duplicate_of`, `finished_at` and `last_error` cleared. After commit, publish `object.version.created` for each of them (fire-and-forget, as uploads do). The first one re-queued finds no completed original and is converted; the others then dedup against it.

**A fresh volume is required** (`docker compose down -v`, already the documented reset). Two reasons. Changing the `Chunk`/`MetaData` foreign keys needs empty tables. And versions already `completed` by deduplication alone have no conversion results, yet deduplication would treat them as valid originals. No backfill is built. *(my call, from the builder check: local data only; nothing writes to these tables today)*

### Docling service (Compose)

- `docling` service: image `quay.io/docling-project/docling-serve-cpu`, **pinned to a released tag** (the builder picks the latest release and records it). Port 5001 is internal to the Compose network; publish `127.0.0.1:5001` only for debugging.
- Env: `DOCLING_SERVE_ENG_LOC_NUM_WORKERS=2`, `UVICORN_WORKERS=1` (async tasks break with more than one uvicorn worker on the local engine), `DOCLING_SERVE_ENABLE_UI=false`, `DOCLING_SERVE_API_KEY` from `.env` (optional).
- A healthcheck on its health endpoint (the builder confirms the path against the running image). The `worker` service depends on `docling` being healthy.
- A named volume for the model cache if the image downloads models at start (the builder checks).

### Worker config (new, worker-only)

| Var | Default | Meaning |
|---|---|---|
| `DOCLING_URL` | required for the worker (Compose: `http://docling:5001`) | docling-serve base URL |
| `DOCLING_API_KEY` | empty | sent as `X-Api-Key` when set |
| `DOCLING_TIMEOUT` | `30m` | handler timeout **and lease** for the conversion phase |
| `DOCLING_POLL_INTERVAL` | `2s` | status poll interval |
| `DOCLING_CONCURRENCY` | `2` | conversion messages handled at once (prefetch for that phase queue) |

**Per-phase timeouts and concurrency.** `events.ConsumerOptions` gains `PhaseTimeouts map[Phase]time.Duration` and `PhaseConcurrency map[Phase]int` (missing entries use the defaults). `PipelineOptions` gains `PhaseLeases map[events.Phase]time.Duration` (default `LeaseTTL`). The worker sets conversion to `DOCLING_TIMEOUT` / `DOCLING_CONCURRENCY`. Deduplication keeps `WORKER_HANDLER_TIMEOUT` / `WORKER_CONCURRENCY`.

### Docling client (`internal/processing/docling/client.go`)

- `Convert(ctx, filename, contentType string, body io.Reader) (*Result, error)`:
  1. `POST {DOCLING_URL}/v1/convert/file/async`, multipart with field `files`. Options: `to_formats=md`, `to_formats=json`, plus chunking (`do_chunking`/`chunking_options` per the live API, `chunking_preset=granite_embedding_278m`, so chunks fit the embedding model's 512-token window). The builder confirms exact field names against the pinned version's `/docs` (OpenAPI).
  2. Poll `GET /v1/status/poll/{task_id}` every `DOCLING_POLL_INTERVAL` until `success` or `failure`, or ctx is done.
  3. `GET /v1/result/{task_id}` → parse `document.md_content`, `document.json_content` and the chunks.
- Errors:
  - Network errors, 5xx, `429` and a poll that ends with ctx done are **retryable** (a normal phase error, so retry queues apply).
  - `4xx` other than 429, and a task `failure` whose error says the format is unsupported or the input is invalid, are **permanent**. The phase turns a permanent error into `skipped / unsupported_content_type`; failing it would only burn retries.
- Result results are single-use on the server (`DOCLING_SERVE_SINGLE_USE_RESULTS=true` default). A crash between fetch and DB commit just reconverts on rerun.

### Conversion phase (`internal/processing/docling/conversion.go`)

1. **Supported types.** If the version's content type, or the object key's extension when the content type is `application/octet-stream`, is not in the allow-list, return `skipped / unsupported_content_type` without calling Docling. The allow-list is Docling's input formats: PDF, DOCX, PPTX, XLSX, HTML, Markdown, CSV, AsciiDoc, PNG, JPEG, TIFF, BMP, WEBP. *(my call: an allow-list in `formats.go`, matched on the MIME type with parameters stripped.)*
2. Open the blob read-only via `storage.Storage.Open(v.StorageKey)` and stream it to `Convert`. The filename sent is the object key's last segment (Docling uses the extension).
3. In **one transaction**:
   - Delete this version's existing chunks, its `version_content`, and its `MetaData` rows whose `property_iri` is one the processor writes (below). This makes reruns safe.
   - Insert the `version_content` (Markdown), the chunks (positions `0..n-1`, `content` = Docling's contextualized chunk text, `headings`, `pages`) and the metadata rows.
4. Return success. The pipeline hands off to the next phase (`embedding` in Part B; in Part A, conversion is last and the row ends `completed`).

**Metadata written** (schema.org IRIs, `value` = `{"value": …}`):
| Property | Source |
|---|---|
| `https://schema.org/name` | text of the first `title` item in the DoclingDocument, else the first `section_header`; omitted if none |
| `https://schema.org/numberOfPages` | number of pages in the DoclingDocument (omitted for page-less formats) |
| `https://schema.org/encodingFormat` | the version's content type |
| `https://schema.org/wordCount` | number of words in the Markdown |

Language is not written: Docling does not report it.

### Shutdown during a conversion

The worker's shutdown waits for in-flight handlers, but a conversion can take up to `DOCLING_TIMEOUT`. On SIGTERM the worker gives in-flight handlers `WORKER_SHUTDOWN_GRACE` (default `20s`) to finish, then cancels their contexts. A phase cancelled for shutdown returns `processing.ErrShutdown`. The pipeline then records the row as `retrying`, clears `lease_until`, and does not consume the attempt (`attempts` goes back to its value before the claim). The consumer settles that delivery with `Nack(requeue=true)` instead of a retry publish, so another worker can pick it up immediately rather than wait out the lease. The orphaned docling-serve task is left to finish and expire on the server. Compose sets `stop_grace_period: 30s` on the worker. *(my call, from the builder check)*

### Worker wiring

`defaultPhases` returns `{deduplication: dedup.New(client), conversion: docling.NewConversion(client, blobs, doclingClient)}`. `worker.New` builds the Docling client from config and passes per-phase timeouts, concurrency and leases.

## Part B: Semantic search

### Embeddings service (Compose)

- `embeddings` service: Hugging Face Text Embeddings Inference CPU image, **pinned**, serving `ibm-granite/granite-embedding-278m-multilingual` (768 dimensions). Model weights live in a named cache volume. A healthcheck runs on `/health`.
- **Apple Silicon:** the builder checks whether the pinned image has an `arm64` build. If not, it either runs under emulation with `platform: linux/amd64` (slow but correct), or serves the same model with an arm64-capable server exposing the same `/embed` contract. Either way the Go client must not change. *(builder decides; record which)*
- Both `api` and `worker` get `EMBEDDINGS_URL` (`http://embeddings:80` in Compose) and depend on it being healthy.

### Embeddings client (`internal/embeddings`)

Shared by the worker and the API:
- `Embed(ctx, texts []string) ([][]float32, error)` calls `POST {EMBEDDINGS_URL}/embed` with `{"inputs": texts, "truncate": true}`.
- Batches of at most `EMBEDDINGS_BATCH` texts (default 32).
- Every vector returned must have exactly 768 dimensions, or the call is an error. The dimension is a constant, `embeddings.Dimensions = 768`, used by the schema too.
- Errors: network failures, 5xx and 429 are retryable; anything else is permanent.

### Embedding phase (`internal/processing/embedding`)

- Loads the version's chunks where `embedding IS NULL`, ordered by position, and embeds them in batches. Each batch's updates are written in one transaction.
- Idempotent: a rerun only embeds what is still null.
- A version with zero chunks succeeds immediately. As the last phase, success means `completed`.
- Phase timeout: `WORKER_HANDLER_TIMEOUT`. Concurrency: `EMBEDDINGS_CONCURRENCY` (default 2).

### Vector index

Ent cannot declare an HNSW index, so `database.Migrate` runs this after the Ent migration:

```sql
CREATE INDEX IF NOT EXISTS chunks_embedding_hnsw ON chunks USING hnsw (embedding vector_cosine_ops);
```

pgvector is 0.8.7 in the Compose image, so search turns on iterative index scans to keep filtered queries from coming back short:

```sql
SET LOCAL hnsw.iterative_scan = relaxed_order;
```

### Search keys (access control)

- New schema `SearchKey` (`search_keys`):
  - `id`, `name`, `prefix`, `key_hash` (unique, sensitive), `created_at`, `last_used_at`, `revoked_at`;
  - a required edge to **Bucket**.
- Key format: `sk_` plus random bytes, hashed the same way as the existing `ak_` keys (`internal/auth/keys.go`).
- Sent as `Authorization: Bearer sk_…`.
- `SearchKeyAuth` middleware: resolves the key, rejects revoked ones, and puts **group ID + bucket ID + search key ID** in the context.
  - Only search routes use it.
  - An `ak_` key on a search route → 401. An `sk_` key on any other route → 401 (the existing middleware already rejects unknown keys).
- Management, authenticated by the group's existing `ak_` key:
  - `POST /v1/buckets/{bucket}/search-keys` with `{"name"}` returns the key once.
  - `GET /v1/buckets/{bucket}/search-keys` lists them (no secrets).
  - `DELETE /v1/buckets/{bucket}/search-keys/{id}` revokes one.
  - The bucket must belong to the caller's group; otherwise `404 bucket_not_found`.
- Deleting a bucket deletes its search keys, searches and feedback (cascade).

### Search API

`GET /v1/search`. Every parameter is in the query string; the bucket comes from the search key.

| Param | Meaning |
|---|---|
| `q` | required, 1–1000 characters |
| `contentType` | repeatable; exact MIME type match on the version (format selection) |
| `meta.<prop>.<op>` | metadata filter. `<prop>` is one of `name`, `numberOfPages`, `wordCount`, `encodingFormat` (`https://schema.org/` is implied). `<op>`: `eq` and `in` (comma-separated) for all; `gte` and `lte` for the numeric ones (`numberOfPages`, `wordCount`). Several filters are ANDed. |
| `limit` | 1–50, default 10 |
| `allVersions` | `true` searches every finished version; default `false` searches only each object's searchable version (below) |
| `groupBy` | `chunk` (default) or `version` (one hit per document, its best chunk) |

Unknown parameters, properties or ops → `400 invalid_search`.

**Only finished content is searchable (user's rule).** A version becomes searchable once its processing is `completed`. Until then, search returns whatever is finished at that moment.

**Which version an object is searched through:** an object's *searchable version* is its **newest version whose `version_processing.status` is `completed`**, or that is `skipped / duplicate` of a `completed` original; for a duplicate, the original's chunks are searched. Consequences:
- a new object is invisible until its processing completes;
- a re-uploaded object stays searchable through its previous finished version until the new one completes, then switches;
- failed versions, and versions skipped for other reasons, are never searchable.

The duplicate part is *(my call, from the builder check)*: A copy, or a re-upload of an older version's exact bytes, is therefore searched through the original's chunks. Its hit is reported under the **object being searched** (its key in `object.key`, the resolved chunks' version in `version.id`). Under `allVersions=true` every version that owns chunks is searched as-is.

**Query:**
- Embed `q` with the embeddings client.
- In one transaction (`SET LOCAL hnsw.iterative_scan`), run SQL over `chunks ⋈ object_versions ⋈ objects` that applies:
  - `objects.bucket = <key's bucket>`;
  - the searchable-version condition unless `allVersions`, and in every case only chunks of `completed` versions;
  - `embedding IS NOT NULL`;
  - `contentType IN (…)`;
  - one `EXISTS` subquery per metadata filter on `meta_data` (`value->>'value'`, cast to numeric for `gte`/`lte`).
- Order by `embedding <=> $query`, then `LIMIT`.
- `score = 1 - cosine distance`.
- For `groupBy=version`: `DISTINCT ON (version)` over an inner query ordered by distance, limited to `limit` versions.

**Response:**
```json
{"searchId": "…", "results": [{"rank": 1, "score": 0.83,
  "chunk": {"position": 4, "content": "…", "headings": ["…"], "pages": [2]},
  "version": {"id": "…", "contentType": "application/pdf", "createdAt": "…", "readUrl": "…"},
  "object": {"key": "contracts/lease.pdf"},
  "metadata": {"name": "…", "numberOfPages": 12, "wordCount": 4100, "encodingFormat": "application/pdf"},
  "alsoAt": ["copies/lease-copy.pdf"]}]}
```
`alsoAt` lists the keys of current versions in the same bucket that are skipped as duplicates of this version. It is omitted when empty.

### Stored searches

- `Search` (`searches`):
  - `id` (uuid, the `searchId`), `query` (text), `params` (JSON: contentTypes, metadata filters, limit, allVersions, groupBy), `result_count`, `latency_ms`, `created_at`;
  - edges to Bucket (required) and SearchKey (required).
- `SearchResult` (`search_results`):
  - edge to Search (required, cascade), `rank`, `score`;
  - `version_id` (uuid, **not** a foreign key, so deleting a document doesn't rewrite history), `chunk_position`.
- Written in the same request after the query runs. A failure to store the search is logged and the results are still returned without a `searchId`. *(my call: storing must not break search)*

### Feedback

`POST /v1/search/{searchId}/feedback`, authenticated by a search key. The search must belong to that key's bucket; otherwise `404 search_not_found`. The body is JSON (not a search, so it is not a GET):

```json
{"rank": 2, "rating": "relevant"}
```

- `rank` must be one of the search's stored ranks.
- `rating` is `relevant` or `not_relevant`.
- Optional `comment`, up to 1000 characters.
- New `SearchFeedback` (`search_feedback`): edge to Search (cascade), `rank`, `rating` enum, `comment`, `created_at`. One row per (search, rank); new feedback **replaces** earlier feedback for the same rank (upsert).

### Quality metrics

`GET /v1/buckets/{bucket}/search-metrics?from=<RFC3339>&to=<RFC3339>` takes a group `ak_` key (bucket owners measure quality). The default range is the last 7 days. It returns:
- `searches`, `searchesWithFeedback`, `feedbackRate`;
- `precisionAtK` for k = 1, 3, 5, 10, plus `overall`: per search, relevant ÷ rated among ratings at rank ≤ k, **averaged over searches with at least one rating at rank ≤ k** (macro average);
- `meanReciprocalRank`: the mean of 1 ÷ (lowest rank rated `relevant`) over searches with at least one `relevant` rating. Ranks count every returned result, rated or not.
- `from`/`to` filter on the search's `created_at`. *(my calls: metric definitions, from the builder check)*
- `zeroResultSearches`, and p50/p95 `latencyMs`.

### API config

The API now needs `EMBEDDINGS_URL` (required). `config.Validate` checks it. The embeddings service does **not** gate the API:
- the API starts without it;
- `/health` reports its status for information but stays 200 when only embeddings is down;
- `/v1/search` returns `503 embeddings_unavailable` while it is unreachable.

So uploads and every other route keep working during the first model download or an embeddings outage. *(my call, from the builder check)*

## Testing

- **Moves:** the existing dedup tests move with the package and pass unchanged.
- **Client (httptest fake docling-serve):** submit → poll pending → success → result parsed (Markdown, chunks, title, page count). `X-Api-Key` sent when configured. 503/429 → retryable. 415/422 or a task `failure` → permanent. ctx cancelled during polling → retryable error, returns promptly.
- **Conversion phase (DB + fake client):**
  - unsupported type (e.g. `application/zip`) → skipped, client not called;
  - octet-stream with a `.pdf` key → converted;
  - success writes the content, the chunks in order with headings, and the 4 metadata rows;
  - a rerun replaces rather than duplicates;
  - a permanent client error → skipped `unsupported_content_type`;
  - a retryable error → phase error, nothing written.
- **Schema:** chunks, metadata and content are deleted with their version; `(version, position)` is unique.
- **Pipeline/topology:** the enum matches `events.Phases`; deduplication hands off to conversion (`Result.Next`); a duplicate never reaches conversion; per-phase timeout and concurrency are applied by the consumer.
- **Re-queue on delete:** deleting an original resets its duplicates to `deduplication/pending`, clears `duplicate_of`, and publishes one event per duplicate. Unrelated rows are untouched.
- **Embeddings client (httptest):** batching; the 768-dimension check; retryable vs permanent errors.
- **Embedding phase (DB + fake client):** fills only null embeddings; a rerun after a partial failure embeds the rest; zero chunks → success.
- **Search keys:** create/list/revoke; another group's bucket → 404; `ak_` on search → 401; `sk_` on bucket routes → 401; a revoked key → 401.
- **Search (DB with real pgvector, fake embeddings returning fixed vectors):**
  - ranking by cosine;
  - the bucket is taken from the key, and another bucket's chunks never appear;
  - searchable version: a new version is hidden until `completed`, and the previous finished version is served meanwhile; duplicates resolve to the original; failed and skipped versions are never returned; and `allVersions`;
  - `contentType`;
  - each metadata op;
  - `groupBy=version`;
  - `alsoAt`;
  - the 400s for bad parameters;
  - the search and its results are stored.
- **Feedback:** stored; upsert on the same rank; an unknown rank → 400; another bucket's search → 404.
- **Metrics:** precision@k, MRR and feedback rate computed on a fixed set of searches and ratings.
- **Integration (skips if docling-serve is unreachable at `DOCLING_URL`):** convert a small committed PDF fixture (`internal/processing/docling/testdata/sample.pdf`) end to end: the row ends `completed`, and the Markdown and at least one chunk exist.

## Left to the builder

- The embeddings image tag and the arm64 approach (see the Embeddings service section).

- The exact docling-serve form fields and chunk response shape for the pinned version (confirm with `/docs` on the running container), and the image tag.
- The health endpoint path and whether a model-cache volume is needed.
- Log fields.
- README updates: the docling service, the new env vars, the conversion phase and its queues, the per-version results tables, and the fresh-volume note.
