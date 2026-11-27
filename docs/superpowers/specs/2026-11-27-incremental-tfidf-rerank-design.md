# Incremental TF-IDF Re-ranking Design

> **Status:** approved by the owner on 2026-11-27.

## Intent

Search today ranks chunks by cosine similarity alone (`internal/modules/search/repository.go`). Embedding similarity misses exact wording: for the query `meeting`, short or off-topic chunks can sit as close to the query vector as the passage that actually says "meeting" (fixture `internal/modules/search/testdata/meeting_case.json`). We add a **sparse, lexical re-ranker**: the vector search returns a candidate pool, and a TF-IDF score over the query's terms re-orders it before the response is built. *(Owner's call.)*

The statistics TF-IDF needs are computed **on every upload, incrementally**: processing a version only adds its own counts, and deleting one only subtracts its own counts. Nothing already indexed is ever recomputed when the corpus changes. *(Owner's call.)*

## Goals

- A new pipeline phase **`indexing`**, the last one (deduplication → conversion → quality → embedding → **indexing**), with its own queues and `version_processing` progress like every other phase.
- Store **counts, never weights**: per chunk, the frequency of each term; per bucket, the number of searchable chunks containing each term (document frequency), the number of searchable chunks and their total term count. IDF and length normalisation are derived from these at query time, only for the query's terms. This is what makes the index incremental: a new chunk changes `N` and a handful of `df` rows, and no stored row of any other chunk goes stale. *(Owner's call: approach A, counts in PostgreSQL, scoring in Go.)*
- Deleting an object subtracts its chunks' counts in the same transaction that deletes it.
- At query time: fetch a larger candidate pool from the vector search, load the counts for those candidates and the query terms in one round trip, score, fuse with cosine, re-rank.
- The tokenizer is shared between indexing and query parsing, and reuses the quality phase's notion of a token and its English/French stopword lists, so "what counts as a word" is the same everywhere.
- Tests showing that on the `meeting_case` fixture the relevant chunk ranks first after re-ranking.

## Non-goals

- Lexical-only retrieval (finding chunks the vector search did not return). Re-ranking only reorders the candidate pool.
- Stemming, lemmatisation, language detection, synonyms, typo tolerance.
- PostgreSQL full-text search (`tsvector`, `ts_rank`).
- Backfilling existing databases: as with earlier schema changes, reset with `docker compose down -v`.
- Upload-time deduplication and the concurrent-identical-upload gap in the dedup phase. Discussed and deferred to its own design. *(Owner's call.)*
- Per-bucket tuning of weights.

## Anti-goals

- Counts drifting from the chunks they describe. Every change to `df`/`N` happens in the same transaction as the change to the chunks it accounts for, and reruns of the phase are exact (see Idempotency).
- Rejected chunks or duplicates affecting statistics. Only searchable chunks (`accepted`, `flagged`, with an embedding) are counted; skipped duplicates own no chunks, so they are never counted.
- Making a search noticeably slower: one extra query, bounded by pool size × query terms.
- Changing the meaning of `minScore` or of `score` in the response (see Response).

## Constraints

- Ent owns the schema (its migrations drop unknown tables and indexes), so new tables are Ent schemas; the hot-path upserts are raw SQL on the pool, as the search repository already does.
- Phases must be idempotent and can be redelivered or replayed (`internal/processing/phase.go`).
- Several workers may index versions of the same bucket concurrently.
- The HNSW query's inner `ORDER BY` must stay the bare distance (comment in `buildQuery`).

## Approaches considered

- **A. Count tables in PostgreSQL, scoring in Go (chosen).** Exact, durable, survives restarts and multiple instances, fits the leased, transactional phases. Cost: `chunk_terms` has one row per distinct term per chunk.
- **B. `tsvector` + GIN, plus a `df` table.** Fewer tables, but `ts_rank` has no IDF, needs a language config per chunk (the corpus mixes French and English), and its tokenizer would differ from the quality rules'.
- **C. In-memory index per bucket, fed by events.** Fastest queries, but rebuilt on every start, drifts on a lost event, one copy per instance. Works against the pipeline's durable-state design.

## Design

### Why BM25 stays incremental

No score is ever stored. Every BM25 input is either a per-chunk value written once, or a per-bucket sum that an upload or delete changes only by its own contribution:

| BM25 input | Stored in | On upload of a version | On delete |
|---|---|---|---|
| `tf(t,d)` | `chunk_terms` | insert rows for its chunks only | rows cascade away |
| `dl(d)` | `chunks.term_count` | set on its chunks only | goes with the chunk |
| `df(t)` | `bucket_terms` | `+1` per (term, new chunk) | `−1` per (term, removed chunk) |
| `N` | `bucket_index_stats.chunks` | `+` its chunk count | `−` its chunk count |
| `avgdl` | `bucket_index_stats.terms / chunks` | `terms +` its lengths | `terms −` its lengths |

The cost of an upload is proportional to the new version's own terms, independent of the bucket's size; no existing chunk's row is read or written. `idf`, length normalisation and the final score are computed at query time from the current counts, only for pool × query-term pairs, so they are always exact for the corpus as it is at that moment.

### Tokenizer (`internal/textindex`, new package)

- `Terms(text string) []string`: Unicode-aware split on non-letter/non-digit runes (same rule the quality assessor uses), lower-cased with `strings.ToLower`, Unicode NFC not applied (the conversion output is already NFC — *builder: verify, add NFC if not*). Drops stopwords (the embedded `stopwords_en.txt` + `stopwords_fr.txt`, moved here from `internal/processing/quality` and used by both), tokens of one rune, and pure-number tokens longer than 12 digits. *(My call: no stemming; keeps French and English identical and deterministic.)*
- The quality assessor keeps its own measures but takes the stopword set from this package.
- Indexed text is the chunk **content only**, not headings: headings repeat across every chunk of a section and would inflate their terms' tf everywhere. *(My call.)*

### Schema (Ent)

- `chunk_terms`: `id`, edge to `chunks` (ON DELETE CASCADE), `term text`, `tf int > 0`. Unique index on (chunk, term), which also serves query-time lookups.
- `bucket_terms`: `id`, edge to `buckets` (ON DELETE CASCADE), `term text`, `df int >= 0`. Unique index on (bucket, term). Rows reaching `df = 0` are deleted.
- `bucket_index_stats`: edge to `buckets` (unique, ON DELETE CASCADE), `chunks int`, `terms bigint` (sum of chunk lengths).
- `chunks.term_count int, nullable`: number of indexed terms (with repeats) of the chunk; NULL until indexed. Used as the BM25 document length.

### Indexing phase (`internal/processing/indexing`)

Runs for every version that reaches it (duplicates are skipped at deduplication and never get here). In **one transaction**:

1. Lock the bucket's `bucket_index_stats` row (`INSERT … ON CONFLICT DO NOTHING`, then `SELECT … FOR UPDATE`). This serialises indexing within a bucket, which removes deadlocks between concurrent `df` upserts. Indexing is cheap; contention is acceptable. *(My call.)*
2. **Undo any previous run** of this version: subtract its existing `chunk_terms` from `bucket_terms` (grouped by term), subtract its indexed chunks and their `term_count` from the stats, delete its `chunk_terms`, clear `term_count`.
3. Load the version's searchable chunks (`quality IN ('accepted','flagged') AND embedding IS NOT NULL`), tokenize, count.
4. Insert `chunk_terms` in batches (`unnest` arrays), set `term_count`, upsert `bucket_terms` with `df = df + excluded.df` (terms sorted), add to stats, delete `df = 0` rows.

Chunks with zero terms after tokenizing are counted in `chunks` with `term_count = 0` so `N` matches the searchable set.

### Idempotency and deletes

- Step 2 makes any rerun (redelivery, replay, a rerun after a stricter quality pass) exact: the version's contribution is replaced, never added twice.
- Step 2 is one shared function, `textindex.Unindex(ctx, tx, bucketID, versionIDs)` (takes the bucket lock, subtracts, deletes `chunk_terms`, clears `term_count`). **Rule: any code that deletes chunks or makes them unsearchable calls it first, in its own transaction.** Today that is:
  - `objects.repository.delete`, before deleting the object's versions (`chunk_terms` would otherwise vanish by cascade without decrementing `df`);
  - the conversion phase, before it deletes and recreates a version's chunks on a rerun (`docling/conversion.go`);
  - the quality phase, before it writes verdicts (a rerun may reject chunks and clear their embeddings);
  - the indexing phase itself (step 2).
- Requeued duplicates (versions that lost their original on delete) are reprocessed from deduplication and indexed by their own `indexing` run.
- Deleting a bucket cascades all three tables.

### Corpus

Statistics are per bucket, over **every** indexed version, including non-current ones. A default search (current versions only) therefore uses IDF computed over a slightly larger corpus. *(My call: keeping per-scope counts would multiply the bookkeeping; with IDF the difference is small.)*

### Query time

1. `ParseParams` unchanged except an optional `rerank` boolean (default `true`) so ranking can be compared with and without it.
2. Query terms: `textindex.Terms(q)`, deduplicated. No terms (e.g. a stopword-only query) or `rerank=false` → today's behaviour, unchanged.
3. Candidate pool: the vector query's `LIMIT` becomes `pool = min(limit × SEARCH_RERANK_POOL_FACTOR, SEARCH_RERANK_POOL_MAX)` (defaults 3 and 200). The exact re-run triggers when fewer than `pool` rows come back. In `groupBy=version` mode the pool is in versions, each represented by its best-cosine chunk.
4. `hitColumns` gains `c.id` and `c.term_count`. One more query in the same read-only transaction:
   `SELECT chunk_id, term, tf FROM chunk_terms WHERE chunk_id = ANY($1) AND term = ANY($2)`, plus the `df` rows for the query terms and the bucket's stats row.
5. Score per candidate with BM25 (TF-IDF with term-frequency saturation and length normalisation): `idf(t) = ln(1 + (N − df + 0.5)/(df + 0.5))`, `k1 = 1.2`, `b = 0.75`, `avgdl = terms/chunks`. *(My call: plain TF-IDF over-rewards short chunks such as "Ö i" in the fixture; BM25 is TF-IDF with that fixed.)*
6. Normalise lexical scores to [0,1] by dividing by the pool's maximum (0 when no candidate contains a query term). Fused score `= (1 − w)·cosine + w·lexical`, `w = SEARCH_RERANK_WEIGHT` (default 0.3).
7. `minScore` filters on **cosine** first (unchanged meaning), then candidates are sorted by fused score (ties: cosine, version id, position), truncated to `limit`, ranks renumbered.

### Performance and latency

Estimates, to be confirmed by the benchmark below.

- **Lean pool query.** The vector query returns only `c.id`, version id, position, `term_count` and distance for the pool. Content, headings, pages, keys and metadata are loaded afterwards for the final `limit` hits only, so a 3× pool adds almost no transfer. *(My call.)*
- **Extra query:** pool × query terms probes on the (chunk, term) unique index plus a few `df` rows: ~1–3 ms. Go scoring: microseconds.
- **Exact re-run:** now triggers when fewer than `pool` rows come back. This only happens when few chunks match, where the exact scan is cheap; the benchmark covers a large bucket with a selective filter.
- **Upload:** indexing cost is proportional to the version's own terms (~10–50 ms for a 40-chunk document), independent of bucket size. Per-bucket serialisation applies only to this step.
- **Storage:** ~30–60 `chunk_terms` rows per chunk (≈40M rows, a few GB with index, at 1M chunks). Fallback if it ever matters: one JSONB term map per chunk instead of rows.
- **Observability:** search metrics gain the re-rank duration and pool size next to the existing latency, so its cost is visible in production.
- **Benchmark:** a Go benchmark against PostgreSQL with a seeded bucket (e.g. 100k chunks) comparing `rerank=false` and `rerank=true` latency at limits 10/50, with and without a selective filter.

### Reliability of the query-time calculation

- **One snapshot.** The search transaction becomes `REPEATABLE READ, READ ONLY` (today: read-only at the default READ COMMITTED). The hits, `chunk_terms`, `bucket_terms` and stats are then read from the same snapshot, so a concurrent indexing commit can never make `N`/`df` disagree with the candidates.
- **Determinism.** Scoring is pure Go arithmetic over the snapshot, with the fixed tie-break above: the same data and query always give the same order.
- **Guards.** `N = 0` or no query terms → no re-rank (today's order). The `ln(1 + …)` IDF is never negative. A candidate with NULL `term_count` (should not happen: indexing is the last phase) scores lexical 0 instead of failing. No candidate containing a query term → lexical 0 for all, cosine order unchanged.
- **Drift check.** A test helper `recount(bucketID)` rebuilds `df`, `N` and `terms` from `chunk_terms`/`chunks` and compares them with the stored counts. Every indexing, delete, rerun and concurrency test, plus a randomized sequence of uploads/reruns/deletes, ends with this check, so a code path that removes chunks without `Unindex` fails the suite.

### Response

- `score` stays the cosine similarity, so `minScore` and existing clients keep their meaning.
- New per-hit fields: `lexicalScore` (normalised, 0–1) and `rerankScore` (fused). Without re-ranking, `rerankScore` equals `score` and `lexicalScore` is `0`.
- `params` echoes `rerank`; `stats` gains `candidates` (pool size actually scored).
- Stored `search_results` keep `score` = cosine and the final rank.

### Configuration (API, validated at startup)

`SEARCH_RERANK_ENABLED` (true), `SEARCH_RERANK_WEIGHT` (0.3, in [0,1]), `SEARCH_RERANK_POOL_FACTOR` (3, ≥ 1), `SEARCH_RERANK_POOL_MAX` (200, ≥ max limit). BM25 `k1`/`b` are constants.

### Tests

- `textindex`: tokenization, stopwords, French accents, determinism.
- BM25/fusion: pure functions, table tests; `meeting_case` fixture ranks the relevant chunk first with re-ranking and documents today's order without it.
- Indexing phase against PostgreSQL: counts after one version; rerun leaves counts unchanged; stricter quality rerun reduces them; two versions sharing terms; zero-term chunk.
- Delete: counts return exactly to their pre-upload values; requeued duplicate gets indexed.
- Concurrency: two versions in one bucket indexed in parallel end with the same counts as sequentially.
- Randomized sequence of uploads, phase reruns and deletes ends with `recount` matching the stored counts.
- Snapshot: an indexing commit between the vector query and the counts query does not change the scores of that search.
- Search API: `rerank=false` matches today; `lexicalScore`/`rerankScore` present; `minScore` still filters by cosine.

## Left to the builder

- Batch sizes for `unnest` inserts, exact SQL shape of the undo step.
- Whether the bucket lock uses the stats row or `pg_advisory_xact_lock(bucket_id)`; either is acceptable.
- Docs updates (`README.md` configuration, `docs/database-schema.md`, search response docs).
