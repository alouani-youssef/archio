<p align="center">
  <img src="docs/photos/logo.jpeg" alt="Archio logo" width="200">
</p>

# Archio

Archio is a Go-based HTTP server that stores objects in buckets through a JSON REST API. It has no visual interface and is not S3-compatible. Every upload creates a new immutable version, and every version has exactly one public read URL.

## Prerequisites

- Go (1.25.6+)
- Docker (optional, for containerization)

## Getting Started

### 1. Setup Environment

First, duplicate the example environment variables file and update it with your desired configuration:

```bash
cp .env.example .env
```

### 2. Install Dependencies

Download the required Go modules:

```bash
go mod download
```

## Running Locally

Start the local dependencies with Docker Compose:

```bash
docker compose up -d
```

The Compose stack provides PostgreSQL with the `vector` extension enabled, Redis, RabbitMQ, a text embeddings server (`http://127.0.0.1:8081`) and docling-serve (document conversion, `http://127.0.0.1:5001`; the first start downloads its models into the `docling_cache` volume, so allow a few minutes). PostgreSQL data, Redis data, and RabbitMQ data persist in named Docker volumes. RabbitMQ's management UI is available at `http://127.0.0.1:15672`.

Compose also defines `api` and `worker` services built from the `Dockerfile`. `docker compose up -d --build` starts the whole stack with the API on `http://127.0.0.1:3000`, and object bytes persist in the `object_data` volume (mounted read-only in the worker). To run only the dependencies and the API on your host, use `docker compose up -d postgres redis rabbitmq docling embeddings` (the worker needs docling and embeddings).

Note: API keys are now scoped to one bucket and cover both uploads and search; they replace the former group keys and `sk_` search keys. A database created before this change needs a fresh volume (its `api_keys` rows have no bucket and its `searches` point at the removed `search_keys` table), as does one from before the group, API key and object version schema change. Reset local data with `docker compose down -v` before starting the stack (this deletes the database, Redis, RabbitMQ and `object_data` volumes). An existing database from before the conversion phase also needs a fresh volume: its versions were marked `completed` after deduplication alone, so they would never be converted, and later uploads with the same bytes would be skipped as their duplicates while the originals have no Markdown, chunks or metadata.

A database from before the `quality` phase keeps working, but its chunks have no quality verdict (`chunks.quality` is NULL) and are no longer searched. Either reset with `docker compose down -v`, or keep the data and run the existing versions through the quality phase as described in [Re-running the quality phase](#re-running-the-quality-phase).

Copy `.env.example` to `.env` to use the matching local connection settings, then start the server during local development:

```bash
go run ./cmd/api
```

To run the background worker on your host as well (in a second terminal):

```bash
go run ./cmd/worker
```

At startup, Archio opens PostgreSQL, Redis, and RabbitMQ, enables pgvector if needed, and applies the Ent schema. `/health` is a readiness check: it returns HTTP 200 when all three services are reachable and HTTP 503 otherwise, with a per-service status and no raw connection errors. It also reports `dependencies.embeddings`, which is informational and never changes the status code (only search needs the embeddings server, and the API starts without it). If `.env` specifies `RUN_MODE=development`, a `statsviz` visualization dashboard is available.

After changing an Ent schema, regenerate the client and migration definitions:

```bash
go generate ./internal/ent
```

Stop the dependencies with `docker compose down`. To remove their persisted data as well, run `docker compose down -v`.

- **Health Check endpoints**: `http://127.0.0.1:3000/health`
- **Metrics Dashboard**: `http://127.0.0.1:3000/debug/statsviz/`

## Configuration

Copy `.env.example` to `.env`. The API requires its HTTP, PostgreSQL, Redis, RabbitMQ, root-authentication and object-storage settings. The worker uses the database, RabbitMQ, object-storage, docling and embeddings settings; it does not require the API-only settings below. Empty values in `.env.example` for root credentials are placeholders and must be filled before starting the API.

### API settings

| Variable | Required | Description |
|---|---|---|
| `APP_HOST`, `APP_PORT` | yes | HTTP bind address and port. The example uses `127.0.0.1:3000`; Docker Compose binds the container to `0.0.0.0:3000` and publishes it on the host port from `APP_PORT`. |
| `RUN_MODE` | no | `development`, `production` or `testing`; an unrecognized or empty value uses `development`. The statsviz dashboard is available only in development. |
| `DB_HOST`, `DB_PORT`, `DB_USERNAME`, `DB_PASSWORD`, `DB_DATABASE` | yes | PostgreSQL connection. Compose supplies the internal `postgres` hostname and port; when running the API on the host, use the local values in `.env.example`. |
| `REDIS_HOST`, `REDIS_PORT` | yes | Redis connection. |
| `REDIS_USERNAME`, `REDIS_PASSWORD` | no | Redis ACL username and password. The Compose Redis service requires the configured password. |
| `REDIS_DATABASE` | no | Redis database number. Defaults to `0` in the application; `.env.example` selects `1`. |
| `BROKER_HOST`, `BROKER_PORT`, `BROKER_USERNAME`, `BROKER_PASSWORD` | yes | RabbitMQ connection. The API and worker must use matching broker credentials. |
| `ROOT_USERNAME`, `ROOT_PASSWORD` | yes | Root credentials for admin endpoints using HTTP Basic auth. |
| `SEARCH_MIN_SCORE` | no | Default `minScore` for `GET /v1/search`: hits whose cosine similarity is below it are dropped. `0` to `1`; defaults to `0.6`, which was tuned on `granite-embedding-278m-multilingual`. Scores depend on the embedding model, so re-tune it when `EMBEDDINGS_URL` serves another model. `0` turns the cutoff off. |
| `TLS_ENABLED` | no | Enables HTTPS on the API server. Defaults to `false`. |
| `TLS_CERT_FILE`, `TLS_KEY_FILE` | required when TLS is enabled | Paths to the TLS certificate and private key. |

### Storage and processing settings

The object storage API uses:

| Variable | Required | Description |
|---|---|---|
| `STORAGE_PATH` | yes | Directory where object bytes are stored, for example `./data/objects` on the host. Created at startup if missing. |
| `PUBLIC_BASE_URL` | no | Base URL used to build `readUrl` values. Defaults to `http://APP_HOST:APP_PORT`, or `https://APP_HOST:APP_PORT` when TLS is enabled. Set it to the externally reachable URL when the API is behind a proxy or uses a different public host. |
| `MAX_UPLOAD_BYTES` | no | Maximum upload size in bytes. Defaults to `5368709120` (5 GiB). |

The worker reads `DB_HOST`, `DB_PORT`, `DB_USERNAME`, `DB_PASSWORD`, `DB_DATABASE`, the `BROKER_*` settings, `STORAGE_PATH`, `DOCLING_*` and `EMBEDDINGS_*` settings, plus:

| Variable | Required | Description |
|---|---|---|
| `WORKER_CONCURRENCY` | no | Messages handled at once (also the RabbitMQ prefetch). Defaults to `4`. |
| `WORKER_HANDLER_TIMEOUT` | no | Time limit for handling one message, as a Go duration. Defaults to `5m`. Also the lease a running phase holds on its version. |
| `WORKER_RETRY_DELAYS` | no | Comma-separated Go durations to wait before each retry of a failed phase. Defaults to `5s,30s,2m` (4 attempts in total). The API reads it too and both must use the same value, because both declare the retry queues. |
| `DOCLING_URL` | yes (worker) | Base URL of docling-serve: an `http` or `https` URL with a host, for example `http://127.0.0.1:5001`. The API does not need it. The worker only logs a warning at startup if docling is unreachable (see below for how conversions behave during an outage). |
| `DOCLING_API_KEY` | no | Sent as `X-Api-Key` when docling-serve is configured with a key. |
| `DOCLING_TIMEOUT` | no | Time limit for one conversion, as a Go duration. Defaults to `25m`. Also the lease the conversion phase holds on its version. Each of the conversion's two docling tasks is sent a per-document limit of half of it minus 30 seconds (at least 60 seconds), so docling stops tasks left behind by a cancelled conversion; docling-serve caps that limit with `DOCLING_SERVE_MAX_DOCUMENT_TIMEOUT` (Compose sets `1800`). |
| `DOCLING_POLL_INTERVAL` | no | How often a pending conversion is polled. Defaults to `2s`. |
| `DOCLING_CONCURRENCY` | no | Conversions handled at once. Defaults to `2`. |
| `EMBEDDINGS_URL` | yes (API and worker) | Base URL of the text embeddings server: an `http` or `https` URL with a host, for example `http://127.0.0.1:8081`. Neither process fails at startup if it is unreachable. While it is down, the worker puts the embedding phase back and retries without spending attempts, and `GET /v1/search` answers `503 embeddings_unavailable`. |
| `EMBEDDINGS_BATCH` | no | Chunks embedded and written together (one transaction per batch); any positive value. Defaults to `32`. Independently, each request to the embeddings server carries at most 32 inputs (the client's `MaxBatch`, matching TEI's default `--max-client-batch-size` of 32), so a larger write batch is sent as several requests. |
| `EMBEDDINGS_CONCURRENCY` | no | Embedding phases handled at once. Defaults to `2`. The phase's time limit is `WORKER_HANDLER_TIMEOUT`. |
| `BROKER_CONSUMER_TIMEOUT` | no | The broker's delivery-acknowledgement timeout (RabbitMQ `consumer_timeout`), as a Go duration. Defaults to `30m`, RabbitMQ's default. Set it only when you change the broker's value. |
| `CHUNK_QUALITY_*` | no | Thresholds of the chunk quality filter (see [Quality](#quality)); defaults in `.env.example`. `CHUNK_QUALITY_ENABLED=false` accepts every chunk. Invalid values stop the worker at startup. |
| `WORKER_SHUTDOWN_GRACE` | no | On shutdown, how long in-flight messages may keep running, as a Go duration. Defaults to `20s`. After it, they are interrupted, their version is handed back without spending an attempt and the message is requeued. The process manager's stop timeout must exceed it by more than 10 seconds (time to record the release); Compose's `stop_grace_period` for the worker is `45s`, so raise both together. |

## Database tables

The API creates or updates the PostgreSQL schema at startup, including the `vector` extension and the HNSW index used for semantic search. The source definitions live in [`internal/ent/schema`](internal/ent/schema); see the [database schema guide](docs/database-schema.md) for each table's role, key fields and relationships.

| Table | Purpose |
|---|---|
| `groups` | Tenant boundary that owns buckets. |
| `buckets` | Named object collections owned by a group. |
| `api_keys` | Hashed credentials scoped to one bucket, covering uploads and search, with usage and revocation timestamps. |
| `objects` | Stable object identifiers within buckets, with a pointer to the current version. |
| `object_versions` | Immutable upload records: content type, size, checksum and storage key. |
| `version_processing` | One row per version tracking deduplication, conversion, quality and embedding state, retries, leases and duplicate links. |
| `version_content` | Extracted Markdown for a version. |
| `chunks` | Document passages, headings, page references, a quality verdict with its reasons, and 768 dimension embeddings (accepted and flagged chunks only). |
| `metadata` | Extracted schema.org properties for a version. |
| `exact_search_values` | Normalized scalar properties used for exact object lookup. |
| `searches` | Search query, filters and performance/outcome record. |
| `search_results` | Ranked search hits retained as history, even if the source version is later removed. |
| `search_feedbacks` | Relevance ratings and comments attached to a ranked hit. |

Schema edits belong in `internal/ent/schema`. Regenerate Ent code with `go generate ./internal/ent`, then restart the API to apply the schema update. Because the API's automatic migration may drop columns or indexes removed from the Ent schema, back up important data before schema changes.

RabbitMQ closes the channel of a consumer that holds a delivery longer than its `consumer_timeout` (30 minutes by default), so a message must be acknowledged before then. The worker refuses to start unless `WORKER_HANDLER_TIMEOUT + 2m` and `DOCLING_TIMEOUT + 2m` are both below `BROKER_CONSUMER_TIMEOUT` (the 2 minutes cover recording the result and publishing the follow-up). To allow longer conversions, raise `consumer_timeout` in the broker's `rabbitmq.conf` (in milliseconds, for example `consumer_timeout = 7200000` for 2 hours) and set `BROKER_CONSUMER_TIMEOUT` to the same value (`2h`) before raising `DOCLING_TIMEOUT`.

It does not need `APP_PORT`, TLS, Redis or the root credentials, and it never migrates the schema (the API does).

The Compose `api` service sets `STORAGE_PATH=/data/objects`, `PUBLIC_BASE_URL` and the service hostnames itself. `.env` is optional for it, but `ROOT_USERNAME` and `ROOT_PASSWORD` must come from `.env` or your shell.

## API Overview

All responses are JSON except object downloads. Errors look like `{"error": {"code": "bucket_not_found", "message": "..."}}`.

Admin endpoints use HTTP Basic auth with the root credentials; they manage groups, buckets and API keys. Every other `/v1` endpoint uses `Authorization: Bearer ak_...`. There is a single kind of API key: it belongs to one bucket and covers everything in that bucket (uploads, listing, versions, deletes, search, feedback and search metrics). Any other bucket, including another bucket of the same group, returns `404`. The only exception is the read URL `GET /v1/objects/{versionId}`, which is public: anyone holding the URL can download that version, so share read URLs only with people who should have the content.

| Method and path | Auth | Description |
|---|---|---|
| `POST /v1/admin/groups` | Basic | Create a group `{name}`. |
| `GET /v1/admin/groups` | Basic | List groups: `{"groups":[...]}`. |
| `DELETE /v1/admin/groups/{groupId}` | Basic | Delete a group (`409` while it has buckets). |
| `POST /v1/admin/groups/{groupId}/buckets` | Basic | Create a bucket `{name, description?}`. Names are unique across the instance. |
| `GET /v1/admin/groups/{groupId}/buckets` | Basic | List the group's buckets, sorted by name: `{"buckets":[...]}`. |
| `DELETE /v1/admin/groups/{groupId}/buckets/{bucket}` | Basic | Delete an empty bucket, with its keys and search history. |
| `POST /v1/admin/groups/{groupId}/buckets/{bucket}/keys` | Basic | Issue an API key `{name}` for the bucket. The plaintext key is returned only once. |
| `GET /v1/admin/groups/{groupId}/buckets/{bucket}/keys` | Basic | List the bucket's keys, oldest first and revoked ones included: `{"keys":[...]}`. Never returns plaintext keys or hashes. |
| `DELETE /v1/admin/groups/{groupId}/buckets/{bucket}/keys/{keyId}` | Basic | Revoke a key (idempotent). |
| `GET /v1/buckets/{bucket}` | Key | The key's bucket details. |
| `PUT /v1/buckets/{bucket}/objects/{key...}` | Key | Upload the raw body as a new version. Returns `201` with the version and its `readUrl`. |
| `GET /v1/buckets/{bucket}/objects?prefix=&limit=&cursor=` | Key | List objects with their current version. |
| `GET /v1/buckets/{bucket}/versions/{key...}` | Key | List all versions of an object, newest first. |
| `DELETE /v1/buckets/{bucket}/objects/{key...}` | Key | Delete the object and all its versions. |
| `GET`/`HEAD /v1/objects/{versionId}` | Public | Download one version. No key needed. Supports `Range` and `If-None-Match`. |
| `GET /v1/search?q=...` | Key | Semantic search over the key's bucket. |
| `POST /v1/search/{searchId}/feedback` | Key | Rate one result of a search. |
| `GET /v1/buckets/{bucket}/search-metrics?from=&to=` | Key | Search quality metrics of the key's bucket. |

On admin routes, an unknown or malformed `groupId` answers `404 group_not_found`, and a bucket that is not one of that group's answers `404 bucket_not_found`.

After each upload, Archio publishes `object.version.created` on the durable topic exchange `archio.events`.

## Background Worker

`cmd/worker` (`archio-worker`) runs every new object version through a pipeline of **phases**. There are four phases, in order: `deduplication`, `conversion`, `quality` and `embedding`.

### State: the `version_processing` table

Every version has one `version_processing` row, created by the API in the same transaction as the version. It is the source of truth for where the version is:

| Column | Meaning |
|---|---|
| `phase` | Current phase (`deduplication`, `conversion`, `quality` or `embedding`). |
| `status` | `pending` (queued), `running`, `retrying` (failed, waiting in a retry queue), `completed` (all phases done), `failed` (out of attempts, parked in the DLQ) or `skipped`. |
| `skip_reason` | Set only when `skipped`: `duplicate` (with `duplicate_of` pointing at the original version) or `unsupported_content_type` (the conversion phase cannot convert it). |
| `attempts`, `last_error` | Attempts of the current phase and the last failure message. |
| `lease_until` | While `running`, how long the worker that claimed the phase owns it. |
| `started_at`, `finished_at` | Pipeline start and end. |

Deduplication marks a version `skipped / duplicate` when another version **in the same bucket** with the same SHA-256 and size has already `completed`. The stored bytes are not touched. If the original is deleted, `duplicate_of` becomes empty and the duplicate stays skipped.

### Conversion

The `conversion` phase sends the stored bytes to docling-serve (asynchronous API, the filename is the last segment of the object identifier) and stores, for the version:

- `version_content`: the document as Markdown.
- `chunks`: retrieval chunks from docling's hybrid chunker, with `position`, `content`, `headings` and `pages`. `quality` is filled by the next phase, `embedding` by the one after it and `term_count` by the last one (indexing); a rerun recreates the chunks with both empty.
- `meta_data` rows (schema.org `PropertyValue`, value stored as `{"value": ...}`): `https://schema.org/name` (the document title, falling back to the first section header), `numberOfPages`, `encodingFormat` and `wordCount`. Title and page count are omitted when docling reports none.

Rerunning the phase replaces these rows (it only touches those four properties). All of them are deleted with their version.

Supported formats: PDF, DOCX, PPTX, XLSX, HTML, Markdown, CSV, AsciiDoc and PNG, JPEG, TIFF, BMP and WebP images. A supported declared content type decides; when it is empty or not a supported type (for example `application/octet-stream`, or `text/plain` for a `.md` file), the object identifier's extension decides, and `encodingFormat` records the type the extension implies. Anything else, and files docling rejects as unsupported or corrupt, end `skipped / unsupported_content_type`. When docling is unreachable (connection refused, reset or timed out) or answers `502`, `503` or `504`, the version is handed back without spending an attempt (`retrying`, `last_error` set) and the message waits the first retry delay before trying again; this repeats for as long as the outage lasts, so an outage never fails documents. Other docling failures are retried like any phase failure. The conversion phase uses its own queue (`objects.processing.conversion` plus retry and DLQ queues), timeout (`DOCLING_TIMEOUT`) and concurrency (`DOCLING_CONCURRENCY`).

### Quality

The `quality` phase runs a deterministic, rule-based filter over all chunks of the version and stores, on each chunk, `quality` (`accepted`, `flagged` or `rejected`) and `quality_reasons` (every rule it failed, with the measured value and the threshold). Rules measure the chunk body without its heading lines:

| Rule | Fails when | Verdict |
|---|---|---|
| `min_chars` | fewer than `CHUNK_QUALITY_MIN_CHARS` letters and digits (each CJK character counts as 3) | reject |
| `min_tokens` | fewer than `CHUNK_QUALITY_MIN_TOKENS` tokens with a letter (each CJK character counts as one) | reject |
| `alpha_ratio` | letters are under `CHUNK_QUALITY_MIN_ALPHA_RATIO` of the non-space characters (number-heavy tables) | flag |
| `numeric_only` | only numbers, dates and times, at most `CHUNK_QUALITY_NUMERIC_ONLY_MAX_CHARS` characters | reject |
| `repeated` | the same short body (digits ignored, at most `CHUNK_QUALITY_REPEAT_MAX_CHARS` characters) appears in `CHUNK_QUALITY_REPEAT_MIN` or more chunks: headers and footers | reject |
| `stopword_ratio` | over `CHUNK_QUALITY_MAX_STOPWORD_RATIO` of the tokens are English or French stopwords | flag |
| `ocr_short_tokens`, `ocr_mixed_tokens` | over `CHUNK_QUALITY_MAX_SHORT_TOKEN_RATIO` of the words are 1–2 letters, or over `CHUNK_QUALITY_MAX_MIXED_TOKEN_RATIO` mix letters and digits | flag |

When a version has a single chunk that is only too short but has at least `CHUNK_QUALITY_SOLE_CHUNK_MIN_WORDS` real words (an image caption), it is flagged instead of rejected. Rejected chunks are never embedded or searched; flagged chunks are embedded and searched like accepted ones. Rerunning the phase overwrites every verdict and clears the embedding of chunks it now rejects. Changed thresholds apply to versions processed afterwards. The phase uses its own queue (`objects.processing.quality` plus retry and DLQ queues), timeout (`WORKER_HANDLER_TIMEOUT`) and concurrency (`WORKER_CONCURRENCY`).

See which chunks a version lost, and why:

```sql
SELECT position, quality, quality_reasons, left(content, 80)
FROM chunks WHERE object_version_chunks = '<version id>' AND quality <> 'accepted'
ORDER BY position;
```

#### Re-running the quality phase

To apply changed `CHUNK_QUALITY_*` thresholds to documents already processed, or to give a database from before the quality phase its verdicts, put the completed versions back on the `quality` phase. docling is not called again. The phase then hands each version to `embedding`, which embeds only the chunks that have no vector yet:

1. Restart the worker with the new settings, then reset the rows:

   ```sql
   UPDATE version_processing
      SET phase = 'quality', status = 'pending', attempts = 0,
          finished_at = NULL, last_error = NULL, lease_until = NULL, updated_at = now()
    WHERE status = 'completed';
   ```

2. Publish one message per version with routing key `object.processing.quality`, exactly like step 3 of [Changing the embedding model](#changing-the-embedding-model) with `embedding` replaced by `quality` in the query and the routing key.

Until a version completes again it is not searchable (only `completed` versions are). Chunks the new settings reject lose their vector. A chunk that was rejected before and is now accepted or flagged gets embedded by the following embedding phase.

### Embedding

The `embedding` phase embeds every `accepted` or `flagged` chunk of the version whose `embedding` is empty (768-dimension vectors from the embeddings server), in batches of `EMBEDDINGS_BATCH`, each batch committed in its own transaction, so a rerun after a failure only embeds what is left. `chunks.embedding` is indexed with HNSW for cosine distance (`chunks_embedding_hnsw`, created by the API's migration). When the embeddings server is unreachable the version is handed back without spending an attempt, like docling. The phase uses its own queue (`objects.processing.embedding` plus retry and DLQ queues), timeout (`WORKER_HANDLER_TIMEOUT`) and concurrency (`EMBEDDINGS_CONCURRENCY`).

The `indexing` phase is the last phase. It counts the terms of the version's searchable chunks (accepted or flagged, embedded) for search re-ranking: per chunk `chunk_terms` and `term_count`, per bucket the document frequencies (`bucket_terms`) and totals (`bucket_index_stats`). Counts are incremental: indexing a version adds only its own counts and deleting or reprocessing one subtracts only its own, so no existing row is recomputed as the bucket grows. Updates within a bucket are serialised by a transaction-scoped advisory lock. The phase is idempotent (a rerun first subtracts what the previous run counted) and uses its own queue (`objects.processing.indexing` plus retry and DLQ queues) with the default timeout and concurrency.

When the original of a skipped duplicate is deleted, the duplicate is queued again and processed as a regular version.

### Delivery: per-phase RabbitMQ queues

RabbitMQ guarantees every version gets processed and handles retries and parking. Both the API and the worker declare this topology at startup, so events published while the worker is down wait in the queues. For each phase `<p>`:

| Name | Kind | Notes |
|---|---|---|
| `archio.events` | topic exchange | Upload events and phase hand-offs are published here. |
| `objects.processing.<p>` | durable queue | Work queue, bound on `object.processing.<p>`. The first phase is also bound on `object.version.created`. |
| `archio.processing.retry` | direct exchange | Receives messages waiting for a retry. |
| `objects.processing.<p>.retry.<n>` | durable queue | Holds a failed message for the `n`-th retry delay, then expires it back into `objects.processing.<p>`. |
| `archio.processing.dlx` | direct exchange | Dead-letter target of the work queues. |
| `objects.processing.<p>.dlq` | durable queue | Messages of `<p>` that used all their attempts (or had an invalid body). |

Delivery rules:

- The worker first loads the row. A row that is already `completed` or `skipped`, or a duplicate of a message another worker is handling, is acked without running anything, so redeliveries are harmless.
- On success the worker records the result, publishes to the next phase (with publisher confirms), then acks. If that publish fails the message is requeued; the redelivery sees the recorded result and only re-publishes.
- On failure the message goes to the retry queue for its attempt, with `x-archio-attempt` incremented. After the last attempt it goes to the phase's DLQ and the row becomes `failed`.
- A version deleted before the worker gets to it is logged and acked.

On `SIGINT`/`SIGTERM` the worker stops taking messages, finishes the ones it holds and exits. If the broker connection drops it exits with an error and Compose restarts it.

To inspect parked messages, open the management UI at `http://127.0.0.1:15672`, go to **Queues and Streams**, select `objects.processing.<p>.dlq` and use **Get messages**. To replay them, use **Move messages** to send them to `objects.processing.<p>`: the worker sees the `failed` row and restarts that phase from attempt 1.

Upgrading from the single `objects.processing` queue: the old `objects.processing`, `objects.processing.dlq` and `archio.events.dlx` are no longer used. Delete them in the management UI, or reset local data with `docker compose down -v`.

### Quickstart

With the stack running and `ROOT_USERNAME=root` and `ROOT_PASSWORD=secret`:

```bash
# Create a group, a bucket and the bucket's API key (the key is shown only once)
curl -s -u root:secret -X POST http://127.0.0.1:3000/v1/admin/groups -d '{"name":"team-a"}'
curl -s -u root:secret -X POST http://127.0.0.1:3000/v1/admin/groups/<groupId>/buckets -d '{"name":"my-bucket"}'
curl -s -u root:secret -X POST http://127.0.0.1:3000/v1/admin/groups/<groupId>/buckets/my-bucket/keys -d '{"name":"laptop"}'
# {"id":"...","name":"laptop","prefix":"ak_AbCdEfGh","key":"ak_...","createdAt":"...",...}

export KEY=ak_...   # works for my-bucket only: uploads, listing, search, feedback, metrics

# Upload two versions of an object
curl -s -H "Authorization: Bearer $KEY" -H 'Content-Type: text/plain' -X PUT --data-binary 'v1' http://127.0.0.1:3000/v1/buckets/my-bucket/objects/doc.txt
curl -s -H "Authorization: Bearer $KEY" -H 'Content-Type: text/plain' -X PUT --data-binary 'v2' http://127.0.0.1:3000/v1/buckets/my-bucket/objects/doc.txt

# List versions, then download one through its public readUrl (no key needed)
curl -s -H "Authorization: Bearer $KEY" http://127.0.0.1:3000/v1/buckets/my-bucket/versions/doc.txt
curl -s <readUrl>
```

### Managing API keys

A bucket can have several keys, for example one per client, so each can be revoked on its own. Keys are only revoked, never deleted; they are deleted with their bucket.

```bash
# Issue another key for the bucket, list its keys, and revoke one (idempotent, 204)
curl -s -u root:secret -X POST http://127.0.0.1:3000/v1/admin/groups/<groupId>/buckets/my-bucket/keys -d '{"name":"docs-site"}'
curl -s -u root:secret http://127.0.0.1:3000/v1/admin/groups/<groupId>/buckets/my-bucket/keys
curl -s -u root:secret -X DELETE http://127.0.0.1:3000/v1/admin/groups/<groupId>/buckets/my-bucket/keys/<keyId>
```

A revoked key answers `401` at once. A key used on any bucket other than its own answers `404 bucket_not_found`.

## Semantic search

Search runs over the chunks of finished documents that the [quality filter](#quality) accepted or flagged, using vector similarity, and drops matches scoring below `minScore`. Callers search with the same bucket API key (`ak_...`) they upload with; it searches that one bucket and rates its results. To give a client its own credential (for example a docs site that only searches), issue it a separate key for the bucket and revoke it independently.

### Searching

`GET /v1/search` with `Authorization: Bearer $KEY`. The bucket comes from the key. Unknown parameters are rejected with `400 invalid_search`.

| Parameter | Description |
|---|---|
| `q` | Required. The query, 1 to 1000 characters. |
| `contentType` | Restrict to a content type. Repeat it for several (any of them matches). |
| `meta.<prop>.<op>` | Metadata filter. `<prop>` is `name`, `numberOfPages`, `wordCount` or `encodingFormat`. `<op>` is `eq`, `in` (comma-separated), and, on `numberOfPages` and `wordCount` only, `gte` and `lte`. |
| `limit` | 1 to 50. Defaults to 10. |
| `allVersions` | `true` searches every finished version of each object instead of only its current one. Defaults to `false`. |
| `groupBy` | `chunk` (default) returns the best chunks; `version` returns the best chunk of each version. |
| `minScore` | `0` to `1`. Hits with a lower cosine similarity are dropped, and the remaining ranks start at 1. Defaults to `SEARCH_MIN_SCORE` (`0.6`); `0` keeps every hit. |

```bash
# Documents of at least 2 pages, PDF or DOCX
curl -sG -H "Authorization: Bearer $KEY" http://127.0.0.1:3000/v1/search \
  --data-urlencode 'q=how do I rotate credentials' \
  --data-urlencode 'meta.numberOfPages.gte=2' \
  --data-urlencode 'contentType=application/pdf' \
  --data-urlencode 'contentType=application/vnd.openxmlformats-officedocument.wordprocessingml.document'
```

The response is `{"searchId", "query", "params", "count", "stats", "notice", "results"}`. `params` echoes the parameters as applied (defaults included), `stats` gives `versionsSearched` (versions in scope that pass the filters) and `belowMinScore` (hits the cutoff removed). `notice` is `null`, or, when there are no results, `{code, message}` explaining why: `no_searchable_versions` (nothing finished matches the filters), `current_versions_have_no_text` (each object's current version has no searchable text but older versions do: retry with `allVersions=true`), or `all_below_min_score` (matches exist but all scored under `minScore`). Each result has `rank`, `score` (cosine similarity), `chunk` (`position`, `content`, `headings`, `pages`, `quality`: `{verdict, reasons}`, where `verdict` is `accepted` or `flagged` and `reasons` lists the quality rules a flagged chunk failed), `version` (`id`, `contentType`, `createdAt`, `readUrl`), `object.key`, `metadata` and, for duplicates, `alsoAt`. If the embeddings server is down, or answers with an error or an unusable vector, the answer is `503 embeddings_unavailable` (the cause is logged).

```json
{
  "searchId": "81048256-f245-4411-aed4-b34a4f1e5ee3",
  "query": "meeting",
  "params": { "limit": 10, "minScore": 0.6, "allVersions": true, "groupBy": "chunk", "contentTypes": [], "metadata": [] },
  "count": 1,
  "stats": { "versionsSearched": 11, "belowMinScore": 4 },
  "notice": null,
  "results": [
    {
      "rank": 1,
      "score": 0.662821,
      "chunk": {
        "position": 0,
        "content": "Please wait until a meeting host brings you into the call",
        "headings": [],
        "pages": [1],
        "quality": { "verdict": "accepted", "reasons": [] }
      },
      "version": { "id": "c59aca5f-…", "contentType": "image/png", "createdAt": "2026-11-27T13:05:42Z", "readUrl": "http://127.0.0.1:3000/v1/objects/c59aca5f-…" },
      "object": { "key": "meeting" },
      "metadata": { "encodingFormat": "image/png", "wordCount": 11 }
    }
  ]
}
```

A flagged hit carries its reasons, for example `"quality": {"verdict": "flagged", "reasons": [{"rule": "alpha_ratio", "verdict": "flagged", "value": 0.12, "threshold": 0.3}]}`.

Numeric metadata values are plain decimals of at most 32 characters: zero, or a magnitude between `1e-300` and `1e300`. Every parameter value must be valid UTF-8 without NUL bytes. Anything else is `400 invalid_search`.

**Approximate search.** Chunk results come from an HNSW index, which is approximate. On a very large table with a selective filter (bucket, content type, metadata), the index scan can stop before it finds `limit` matches although more exist. When a chunk-mode search returns fewer than `limit` hits, it is re-run once without the index, which is exact, so a short result is always complete. Results that fill `limit` are the index's (near-)best matches.

**Which chunks are searchable.** Only chunks the quality phase accepted or flagged; rejected chunks (page numbers, isolated timestamps, repeated headers and footers, OCR fragments) are never returned. See [Quality](#quality).

**Which versions are searchable.** Only finished content: a version is searchable once it has completed processing, including embedding. While a new version of an object is still processing, the previous finished version keeps being served. A version skipped as a duplicate is not searched itself; its hits resolve to the original, and the duplicate's key is listed in `alsoAt`. `contentType` and `meta.*` filters on such a hit are evaluated against the original version's content type and metadata, not the duplicate's.

### Feedback

Rate a result of a search made in the key's bucket; any key of that bucket may rate it, not only the key that searched. Rating a rank again replaces the earlier rating. A search of another bucket answers `404 search_not_found`; a rank that is not a result, or a bad rating, answers `400 invalid_feedback`.

```bash
curl -s -H "Authorization: Bearer $KEY" -X POST http://127.0.0.1:3000/v1/search/<searchId>/feedback \
  -d '{"rank":1,"rating":"relevant","comment":"exactly the section I needed"}'   # 204
```

`rating` is `relevant` or `not_relevant`; `comment` is optional (up to 1000 characters).

### Metrics

```bash
curl -s -H "Authorization: Bearer $KEY" 'http://127.0.0.1:3000/v1/buckets/my-bucket/search-metrics?from=2026-11-01T00:00:00Z&to=2026-12-01T00:00:00Z'
```

`{bucket}` must be the key's own bucket; any other answers `404 bucket_not_found`. The range is half-open on search time: searches with `from <= time < to`. `from` and `to` are RFC 3339; they default to 7 days before `to` and to now. The response has:

- `searches`, `searchesWithFeedback`, `feedbackRate` (their ratio), `zeroResultSearches` (searches that returned nothing, including those whose every match fell below `minScore`).
- `precisionAtK` for `1`, `3`, `5`, `10` and `overall`: for each search, the share of its ratings at rank <= k that are `relevant`; then the mean (macro-average) over the searches that have at least one rating at rank <= k. `overall` has no rank cut-off.
- `meanReciprocalRank`: for each search, 1 / the lowest rank rated `relevant`; the mean over searches that have at least one relevant rating.
- `latencyMs` `p50` and `p95`: the time of the database search query only; embedding the query text is not included.

A value is `null` when no search qualifies.

### The embeddings service

Compose runs [text-embeddings-inference](https://github.com/huggingface/text-embeddings-inference) (`embeddings`, on `http://127.0.0.1:8081`) serving IBM's `granite-embedding-278m-multilingual` (768 dimensions) with CLS pooling. The official `ibm-granite` repository ships an ONNX whose output is already pooled, which TEI's ONNX backend cannot load. So Compose serves a third-party, unmodified ONNX re-export of the same model (`sirasagi62/granite-embedding-278m-multilingual-ONNX`, pinned to a fixed revision) that outputs `last_hidden_state`, and TEI pools it with CLS like the original model. The default image tag `cpu-arm64-1.10.0` is arm64-only (Apple silicon, Graviton). On amd64, set `EMBEDDINGS_IMAGE=ghcr.io/huggingface/text-embeddings-inference:cpu-1.10.0` (in `.env` or the shell); this ONNX export has only been verified on arm64. (The amd64 `cpu-*` tags fail with the official `ibm-granite` ONNX the same way the arm64 one does.)

TEI rejects requests with more than `--max-client-batch-size` inputs (32 by default). The client never sends more than 32 inputs per request; `EMBEDDINGS_BATCH` only sets how many chunks are written per transaction. If you lower `--max-client-batch-size` below 32 in the `embeddings` command, larger documents fail to embed.

The worker starts once the `embeddings` container has started, without waiting for it to be healthy: until the model is loaded, the embedding phase is put back and retried without spending attempts. The API never waits for it.

The `chunks.embedding` column is `vector(768)` with an HNSW index (`chunks_embedding_hnsw`).

#### Changing the embedding model

Changing the model, its revision or its pooling (the `embeddings` command in `docker-compose.yaml`) is not a Compose-only change. Vectors from different models are not comparable, and nothing records which model produced a stored vector, so after a swap old chunks keep their old vectors and rankings are silently wrong. Every chunk must be re-embedded. The model must still produce 768-dimension vectors (`embeddings.Dimensions`); a different size also needs a code change.

The supported path is a fresh volume, which deletes all data (objects, versions, keys, searches):

```bash
docker compose down -v
docker compose up -d --build
```

To keep the data, re-embed in place:

1. Stop the worker (`docker compose stop worker`) so no embedding with the old model is in flight, change the `embeddings` command, and restart the service (`docker compose up -d embeddings`).
2. Clear the vectors and put every completed version back on the embedding phase:

   ```sql
   BEGIN;
   UPDATE chunks SET embedding = NULL;
   UPDATE version_processing
      SET phase = 'embedding', status = 'pending', attempts = 0,
          finished_at = NULL, last_error = NULL, lease_until = NULL, updated_at = now()
    WHERE status = 'completed';
   COMMIT;
   ```

   Skipped duplicates need nothing: they resolve to their original's chunks. Rejected chunks stay without a vector: the embedding phase embeds only accepted and flagged chunks.
3. Start the worker (`docker compose start worker`) and publish one message per version to the embedding queue: routing key `object.processing.embedding` on `archio.events`, with body `{"versionId":"<id>"}`. The worker runs the embedding phase for a `pending` row at phase `embedding` whatever attempt the message carries; extra copies end without running it again. With the default Compose credentials:

   ```bash
   docker compose exec -T postgres psql -U archio_user -d archio -Atc \
     "SELECT object_version_processing FROM version_processing WHERE phase = 'embedding' AND status = 'pending'" |
   while read -r id; do
     curl -fsS -u archio:rabbitmq_local_password -H 'content-type: application/json' \
       -X POST http://127.0.0.1:15672/api/exchanges/%2F/archio.events/publish \
       -d "{\"properties\":{\"delivery_mode\":2},\"routing_key\":\"object.processing.embedding\",\"payload\":\"{\\\"versionId\\\":\\\"$id\\\"}\",\"payload_encoding\":\"string\"}"
     echo
   done
   ```

   Each call should print `{"routed":true}`. Until a version is re-embedded it is not searchable (only `completed` versions are), so search results are incomplete while this runs.

The same applies to a database whose `chunks.embedding` column was created with another dimension: use a fresh volume, or clear the vectors first and change the column type (`UPDATE chunks SET embedding = NULL; ALTER TABLE chunks ALTER COLUMN embedding TYPE vector(768);`, which also rebuilds the HNSW index), then re-queue as in steps 2 and 3, since every completed version is left without embeddings.

## Building from Source

To compile the API and worker into standalone executable binaries:

```bash
go build -o archio-api ./cmd/api
go build -o archio-worker ./cmd/worker
```

Run the binary:
```bash
./archio-api
```

## Running with Docker

A `Dockerfile` is provided that uses a multi-stage build to package the application efficiently.

### 1. Build the Docker Image

```bash
docker build -t archio-api .
```

### 2. Start the Docker Container

Provide your `.env` file to the container to pass the required configuration (it must point at reachable PostgreSQL, Redis and RabbitMQ hosts and set `STORAGE_PATH`), and bind the application port to your host machine. Mount a volume at the storage path to keep object bytes:

```bash
docker run -p 3000:3000 --env-file .env -v archio_objects:/data/objects archio-api
```

The same image runs the worker:

```bash
docker run --env-file .env -v archio_objects:/data/objects:ro archio-api ./archio-worker
```
