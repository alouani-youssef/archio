# Database schema guide

Archio stores tenant and bucket data, immutable object versions, background processing state, extracted document content, and semantic-search history in PostgreSQL. Ent schema definitions are in [`internal/ent/schema`](../internal/ent/schema). The API enables pgvector and applies the Ent schema at startup through [`internal/database/connection.go`](../internal/database/connection.go).

## Tables

| Table | What it stores | Main relationships and behavior |
|---|---|---|
| `groups` | Tenant name and creation/update timestamps. | Owns buckets. A group cannot be deleted through the API while it still has buckets. |
| `buckets` | Bucket name, description, schema.org type and timestamps. | Belongs to one group and owns objects, `api_keys` and `searches`. Bucket names are unique across the instance. |
| `api_keys` | API key name, display prefix, hash, creation time, last use and revocation time. The plaintext key is never stored. | Belongs to one bucket and authorizes every request on it: uploads, reads, deletes, search, feedback and metrics. Revocation is recorded with `revoked_at`, preserving the record so search history keeps its key association. Deleted with the bucket. |
| `objects` | Stable object identifier, schema.org type, optional name/description and timestamps. | Belongs to one bucket. `(bucket, identifier)` is unique. References all `object_versions` and separately points to its current version. |
| `object_versions` | Immutable upload facts: UUID, byte size, SHA-256 checksum, declared content type, storage key and creation time. | Belongs to one object. Owns one `version_processing` row and optional content, metadata and chunks. Deleting a version cascades to its extracted content and chunks. |
| `version_processing` | Current pipeline phase (`deduplication`, `conversion`, `quality`, `embedding` or `indexing`) and status, skip reason, attempt count, last error, lease and lifecycle timestamps. | One row per version. `duplicate_of` may point to another version; when that original is deleted, the link is set to null. See the [processing lifecycle](../README.md#background-worker). |
| `version_content` | Markdown extracted from an object version and creation time. Empty Markdown is valid. | At most one row per version; removed when that version is deleted. |
| `chunks` | Ordered text passages, headings, page numbers, a quality verdict (`quality`: `accepted`, `flagged` or `rejected`, NULL until the quality phase runs) with its reasons (`quality_reasons`: `[{rule, verdict, value, threshold}]`), an optional 768 dimension embedding, and `term_count` (its number of index terms, NULL until the indexing phase counts it). | Belongs to one version. Position is unique per version and covers rejected chunks too. Only accepted and flagged chunks are embedded and searched. Embeddings use an HNSW index with cosine distance. |
| `chunk_terms` | How often each index term occurs in one indexed chunk (`term`, `tf`). Written once per chunk by the indexing phase, never updated. | Belongs to one chunk (cascade). Unique on (`chunk_id`, `term`), which also serves search-time lookups. |
| `bucket_terms` | Document frequency of each term in a bucket (`df`: indexed chunks containing it). Adjusted by +/- when versions are indexed or unindexed; rows reaching 0 are deleted. | Belongs to one bucket (cascade). Unique on (`bucket_id`, `term`). |
| `bucket_index_stats` | A bucket's BM25 totals: indexed chunks (`chunks`) and the sum of their `term_count` (`terms`). | One row per bucket (cascade). |
| `metadata` | schema.org `PropertyValue` records: property IRI, JSON value and creation time. | Belongs to one version; indexed by property IRI and version. |
| `exact_search_values` | A property's IRI, normalized scalar value and value type for exact object lookup. | Belongs to one object; indexed by property IRI, normalized value and object. |
| `searches` | Search UUID, query, immutable JSON filters/parameters, result count, latency and creation time. | Belongs to one bucket and the API key that ran it. Owns ranked `search_results` and `search_feedbacks`; those rows cascade if the search is deleted. |
| `search_results` | Rank, cosine similarity score, source version UUID and chunk position for a search hit. | Belongs to one search. `version_id` is intentionally not a foreign key, preserving search history if a source version is deleted. |
| `search_feedbacks` | Rank of the rated result, relevant/not relevant rating, optional comment and timestamps. | Belongs to a search. One rating per rank per search. |

## Relationships

```mermaid
erDiagram
    groups ||--o{ buckets : owns
    buckets ||--o{ objects : contains
    buckets ||--o{ api_keys : grants
    buckets ||--o{ searches : records
    objects ||--o{ object_versions : versions
    objects ||--o{ exact_search_values : indexes
    object_versions ||--|| version_processing : processes
    object_versions ||--o| version_content : converts
    object_versions ||--o{ chunks : splits_into
    object_versions ||--o{ metadata : describes
    object_versions o|--o{ version_processing : duplicate_of
    searches ||--o{ search_results : returns
    searches ||--o{ search_feedbacks : rates
    api_keys ||--o{ searches : authorizes
```

## Inspecting chunk quality

List the chunks of a version that the quality filter flagged or rejected, with the rules they failed:

```sql
SELECT position, quality, quality_reasons, left(content, 80)
FROM chunks WHERE object_version_chunks = '<version id>' AND quality <> 'accepted'
ORDER BY position;
```

## Migration and reset behavior

Archio currently uses Ent's automatic schema migration rather than a numbered SQL migration history. The API runs it at startup. After changing a schema file, run:

```bash
go generate ./internal/ent
```

Then restart the API. The migration enables `vector` and creates or updates Ent-managed tables and indexes. Adding the chunk quality filter only added nullable columns (`chunks.quality`, `chunks.quality_reasons`) and a phase value, so an existing database migrates in place. Its chunks have no verdict yet and are not searched until their versions run through the quality phase again (see [Re-running the quality phase](../README.md#re-running-the-quality-phase)). It is configured to drop removed columns and indexes, so back up data before deploying schema changes that remove or rename fields.

To reset only the local Archio PostgreSQL database while preserving Docker volumes for Redis, RabbitMQ and stored object bytes, stop the API and worker, drop and recreate the configured database, then start the API to rebuild an empty schema. A reset permanently deletes all Archio database records, including search history and API keys.
