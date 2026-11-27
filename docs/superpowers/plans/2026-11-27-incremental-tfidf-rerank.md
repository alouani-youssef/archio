# Incremental TF-IDF (BM25) Re-ranking Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Re-rank vector-search candidates with a BM25 lexical score whose statistics are maintained incrementally on every upload and delete, never recomputed.

**Architecture:**
- `internal/textindex` is the one place that knows terms and counts: the tokenizer (`Terms`), the pure BM25 scorer, and the SQL that adds (`Index`) and subtracts (`Unindex`) a version's counts, plus `Verify` (recount and compare) for tests.
- A new last pipeline phase `indexing` (`internal/processing/indexing`) calls `Unindex` then `Index`. Every other code path that deletes chunks or makes them unsearchable (object delete, conversion rerun, quality rerun) calls `Unindex` first, in its own transaction.
- Search fetches a lean candidate pool (ids, distance, lengths), loads tf/df/stats for the pool and the query terms in the same `REPEATABLE READ` snapshot, fuses scores in Go, then loads content only for the final hits.

**Tech Stack:** Go 1.25, Ent (PostgreSQL) with `sql/execquery` added, raw SQL on `*sql.DB`/`*ent.Tx`, `golang.org/x/text/unicode/norm` (already an indirect dependency, becomes direct), RabbitMQ topology generated from `events.Phases`.

**Spec:** `docs/superpowers/specs/2026-11-27-incremental-tfidf-rerank-design.md`

## Global Constraints

- **Branch and commits:** work on `feat/chunk-quality` (current branch). Commit messages carry **no** Co-authored-by line and no mention of Claude. A fresh database is allowed (`docker compose down -v`); no backfill of existing rows.
- **Test environment:** `DB_PORT=55432 REDIS_PORT=56379`. Integration tests skip when Postgres is unreachable (`testutil.OpenDB`).
- **Phase order:** `events.Phases = [deduplication, conversion, quality, embedding, indexing]`. The `version_processing.phase` Ent enum lists the same values in the same order.
- **Searchable chunk** (the only chunks counted): `quality IN ('accepted','flagged') AND embedding IS NOT NULL`.
- **Counts, never scores, are stored.** `chunk_terms(chunk, term, tf)`, `bucket_terms(bucket, term, df)`, `bucket_index_stats(bucket, chunks, terms)`, `chunks.term_count` (nullable).
- **Rule:** any code that deletes chunks or makes them unsearchable calls `textindex.Unindex` first, in the same transaction.
- **Bucket lock:** `SELECT pg_advisory_xact_lock(4207, $bucketID)` at the start of `Index` and `Unindex` (planner's choice of the two options the spec allows).
- **BM25:** `idf(t) = ln(1 + (N − df + 0.5)/(df + 0.5))`, `k1 = 1.2`, `b = 0.75`, `avgdl = terms/chunks`.
- **Fusion:** lexical normalised by the pool's max (0 if max is 0); `rerankScore = (1 − w)·cosine + w·lexical`; sort by `rerankScore`, ties by cosine desc, version id, position.
- **API defaults:** `SEARCH_RERANK_ENABLED=true`, `SEARCH_RERANK_WEIGHT=0.3` (0..1), `SEARCH_RERANK_POOL_FACTOR=3` (≥ 1), `SEARCH_RERANK_POOL_MAX=200` (50..1000; 50 is `maxLimit`).
- **API compatibility:** additive only. `score` stays cosine; `minScore` filters on cosine. New hit fields `lexicalScore`, `rerankScore`; `params.rerank`; `stats.candidates`.

## Review Focus

1. **Decomposed accents.** A query typed on macOS may arrive in NFD (`réunion`) while the chunk is NFC (`réunion`); a reasonable user expects them to match. `Terms` applies `norm.NFC` before lower-casing. Tested in Task 1 (`TestTerms_NFDMatchesNFC`).
2. **French elision and hyphens.** `l'agenda` and `réunion-bilan` must match the queries `agenda` and `bilan`. `Terms` splits on `'`, `’` and `-` (unlike the quality tokenizer). Tested in Task 1 (`TestTerms_SplitsElisionAndHyphen`).
3. **A query term that appears in every chunk.** It must not push chunks down or produce NaN. Tested in Task 2 (`TestBM25_TermInEveryChunkNonNegative`).
4. **Deleting an object whose version is the original of another object's duplicate.** The requeued duplicate is reindexed from scratch, and counts must still match `Verify`. Tested in Task 5 (`TestDelete_RequeuedDuplicateReindexed`).
5. **`groupBy=version` with re-ranking.** Version mode must re-rank versions (by their best-cosine chunk), never return two chunks of a version. Tested in Task 7 (`TestSearch_RerankVersionModeOneHitPerVersion`).

---

### Task 1: Tokenizer (`internal/textindex`)

**Files:**
- Create: `internal/textindex/terms.go`, `internal/textindex/terms_test.go`
- Move: `internal/processing/quality/stopwords_en.txt`, `stopwords_fr.txt` → `internal/textindex/`
- Modify: `internal/processing/quality/assess.go:36-42`: drop the embeds; `stopwords` becomes `textindex.Stopwords`.
- Modify: `go.mod` (`golang.org/x/text` direct).

**Interfaces:**
- Produces:
  - `var Stopwords map[string]bool` (lower-cased EN+FR set).
  - `func Terms(text string) []string`: terms in text order, with repeats.
  - `func Count(terms []string) map[string]int`.

- [ ] **Step 1: Write failing tests** in `terms_test.go`:
  - `TestTerms_Basic`: `Terms("Please wait until a meeting host brings you into the call")` == `["please","wait","meeting","host","brings","call"]` (adjust only if a listed word is absent from the stopword files; assert against the files, not memory).
  - `TestTerms_NFDMatchesNFC`: `Terms("réunion")` == `Terms("réunion")` == `["réunion"]`.
  - `TestTerms_SplitsElisionAndHyphen`: `Terms("l'agenda réunion-bilan")` == `["agenda","réunion","bilan"]`; same with `’`.
  - `TestTerms_DropsShortAndLongNumbers`: `Terms("a 7 2024 1234567890123")` == `["2024"]`.
  - `TestTerms_CJKRunesKept`: `Terms("会议")` == `["会","议"]`.
  - `TestTerms_StopwordOnly`: `Terms("the and le la")` is empty (non-nil, len 0).
  - `TestCount`: `Count(["a","b","a"])` == `{"a":2,"b":1}`.
- [ ] **Step 2: Run** `go test ./internal/textindex/...` → FAIL (package missing).
- [ ] **Step 3: Implement.** NFC, `strings.ToLower`, split on any rune that is not `unicode.IsLetter`/`unicode.IsDigit`; each CJK rune (Han, Hiragana, Katakana, Hangul) is its own term; drop stopwords, non-CJK terms of one rune, all-digit terms longer than 12 runes. Move the stopword files; quality uses `textindex.Stopwords`.
- [ ] **Step 4: Run** `go test ./internal/textindex/... ./internal/processing/quality/...` → PASS (quality tests unchanged).
- [ ] **Step 5: Commit** `feat(textindex): shared tokenizer and stopwords`.

---

### Task 2: BM25 scorer and fusion (pure)

**Files:**
- Create: `internal/textindex/bm25.go`, `internal/textindex/bm25_test.go`
- Create: `internal/modules/search/rerank.go`, `internal/modules/search/rerank_test.go`
- Add to git: `internal/modules/search/testdata/meeting_case.input.json`, `meeting_case.json`, `testdata/record/main.go` (already present, untracked).

**Interfaces:**
- Produces (textindex):
  - `type Stats struct { Chunks int; Terms int64; DF map[string]int }`
  - `type Doc struct { Len int; TF map[string]int }`
  - `func BM25(s Stats, query []string, d Doc) float64` (query terms deduplicated by the caller; 0 when `s.Chunks == 0`).
- Produces (search):
  - `type candidate struct { hit Hit; doc textindex.Doc }` (internal).
  - `func rerank(cands []candidate, s textindex.Stats, query []string, w float64) []Hit`: sets `LexicalScore`, `RerankScore`, sorts per Global Constraints, renumbers `Rank` from 1. Does not truncate.
  - `Hit` gains `ChunkID int`, `LexicalScore float64`, `RerankScore float64` (in `repository.go`).

- [ ] **Step 1: Write failing tests.**
  - `TestBM25_KnownValue`: `Stats{Chunks:2, Terms:10, DF:{"meeting":1}}`, `Doc{Len:5, TF:{"meeting":1}}`, query `["meeting"]` → `ln(1+(2-1+0.5)/1.5) · (1·2.2)/(1+1.2·(0.25+0.75·5/5))` within 1e-9.
  - `TestBM25_TermInEveryChunkNonNegative`: `df == N` → result ≥ 0 and not NaN.
  - `TestBM25_EmptyStats`: `Chunks:0` → 0.
  - `TestBM25_LongerDocScoresLower`: same tf, `Len` 5 vs 50 → shorter scores higher.
  - `TestRerank_MeetingCase`: load `testdata/meeting_case.json`; cosine from the stored vectors; build `Stats`/`Doc` from `textindex.Terms` over the six texts; `rerank(..., w=0.3)` → first hit is the chunk with `relevant: true`. Also assert, as documentation, the cosine-only order computed in the test.
  - `TestRerank_NoQueryTermInPool`: all lexical 0 → order equals cosine order, `RerankScore == 0.7·cosine`.
  - `TestRerank_TieBreak`: equal rerank and cosine → version id then position order.
- [ ] **Step 2: Run** `go test ./internal/textindex/... ./internal/modules/search/ -run 'BM25|Rerank'` → FAIL.
- [ ] **Step 3: Implement** `BM25` and `rerank` per Global Constraints.
- [ ] **Step 4: Run** the same command → PASS.
- [ ] **Step 5: Commit** `feat(search): BM25 scorer and score fusion` (include the fixture files).

---

### Task 3: Schema and count store (`Index`, `Unindex`, `Verify`)

**Files:**
- Create: `internal/ent/schema/chunk_term.go`, `bucket_term.go`, `bucket_index_stats.go`
- Modify: `internal/ent/schema/chunk.go` (add `term_count`, edge `terms`), `bucket.go` (edges `terms`, `index_stats`), `internal/ent/generate.go` (add `sql/execquery` to `--feature`).
- Regenerate: `go generate ./internal/ent`
- Create: `internal/textindex/store.go`, `internal/textindex/store_test.go`

**Interfaces:**
- Consumes: `Terms`, `Count`, `Stats` (Tasks 1–2).
- Produces:
  - Tables `chunk_terms` (`term text`, `tf int > 0`; unique index on (chunk edge, term)), `bucket_terms` (unique on (bucket edge, term), `df >= 0`), `bucket_index_stats` (unique bucket edge, `chunks int`, `terms int64`). All edges ON DELETE CASCADE (`entsql.OnDelete(entsql.Cascade)`). `chunks.term_count` `field.Int().Optional().Nillable().NonNegative()`.
  - `type DB interface { ExecContext(context.Context, string, ...any) (sql.Result, error); QueryContext(context.Context, string, ...any) (*sql.Rows, error) }` (satisfied by `*ent.Tx` and `*sql.Tx`).
  - `type Chunk struct { ID int; Content string }`
  - `func Index(ctx context.Context, db DB, bucketID int, chunks []Chunk) error`
  - `func Unindex(ctx context.Context, db DB, bucketID int, versionIDs []uuid.UUID) error`
  - `func Verify(ctx context.Context, db DB, bucketID int) error` (nil when stored `df`, `chunks`, `terms` equal a recount from `chunk_terms` and indexed `chunks`; error lists the first differences).
  - `func LoadStats(ctx context.Context, db DB, bucketID int, terms []string) (Stats, error)`
  - `func LoadDocs(ctx context.Context, db DB, chunkIDs []int, terms []string) (map[int]map[string]int, error)` (tf per chunk for the given terms only; lengths come from the pool query).

- [ ] **Step 1: Write failing tests** in `store_test.go` (seed a bucket, version and chunks via `testutil.NewFixture`, mark chunks accepted with an embedding):
  - `TestIndex_Counts`: two chunks `"meeting agenda meeting"`, `"agenda review"` → `df{meeting:1, agenda:2, review:1}`, `chunks=2`, `terms=5`, `term_count` 3 and 2, `chunk_terms` tf `meeting=2`; `Verify` nil.
  - `TestUnindex_RestoresZero`: Index then Unindex → no `bucket_terms` rows, stats `0/0`, no `chunk_terms`, `term_count` NULL; `Verify` nil.
  - `TestIndex_ZeroTermChunk`: chunk `"the and"` → `chunks=1`, `terms=0`, `term_count=0`.
  - `TestIndex_TwoVersionsShareTerms` then `Unindex` one → the other's counts remain exactly; `Verify` nil.
  - `TestVerify_DetectsDrift`: manual `UPDATE bucket_terms SET df = df + 1` → `Verify` non-nil.
  - `TestLoadStatsAndDocs`: returns only requested terms; missing term → absent from `DF`.
- [ ] **Step 2: Run** `go test ./internal/textindex/ -run 'Index|Unindex|Verify|Load'` → FAIL.
- [ ] **Step 3: Implement.** Lock first. `Index`: insert `chunk_terms` via `unnest($1::int[], $2::text[], $3::int[])` in batches of 5,000 rows; `UPDATE chunks SET term_count`; upsert `bucket_terms` with terms sorted, `ON CONFLICT … DO UPDATE SET df = bucket_terms.df + excluded.df`; upsert stats adding chunks/terms. `Unindex`: aggregate the versions' `chunk_terms` by term and subtract from `df`; subtract indexed chunk count and `sum(term_count)` from stats; delete `df = 0` rows; delete the versions' `chunk_terms`; clear `term_count`. No-op (lock aside) when nothing is indexed.
- [ ] **Step 4: Run** the same command → PASS; `go build ./...`.
- [ ] **Step 5: Docs:** `docs/database-schema.md` gains the three tables and `term_count`.
- [ ] **Step 6: Commit** `feat(textindex): incremental term counts store`.

---

### Task 4: Indexing phase and pipeline wiring

**Files:**
- Create: `internal/processing/indexing/phase.go`, `phase_test.go`
- Modify: `internal/events/phase.go` (`PhaseIndexing = "indexing"`, last in `Phases`), `internal/ent/schema/version_processing.go:28` (enum adds `indexing` last), regenerate.
- Modify: `internal/worker/worker.go` `defaultPhases`: `events.PhaseIndexing: indexing.New(client)`.
- Tests to update: `internal/events/topology_test.go` (`Next()` chain embedding → indexing, indexing last), `internal/worker/phases_test.go` / `conversion_test.go` (`testPhases` gains a fake `PhaseIndexing`; expected next after embedding is indexing).

**Interfaces:**
- Consumes: `textindex.Index`, `textindex.Unindex`, `textindex.Verify` (Task 3).
- Produces: `func New(client *ent.Client) *Phase` implementing `processing.Phase`; `events.PhaseIndexing`.

- [ ] **Step 1: Write failing tests** in `phase_test.go`:
  - `TestIndexingPhase_IndexesSearchableOnly`: accepted+embedded, flagged+embedded, rejected (no embedding) → only the first two counted; zero outcome; `Verify` nil.
  - `TestIndexingPhase_RerunIdentical`: two runs → identical `bucket_terms`/stats.
  - `TestIndexingPhase_Concurrent`: two versions of one bucket run in parallel goroutines → counts equal those of sequential runs; `Verify` nil.
  - `TestIndexingPhase_NoChunks`: zero outcome, no stats change.
- [ ] **Step 2: Run** `go test ./internal/processing/indexing/ ./internal/events/ ./internal/worker/` → FAIL.
- [ ] **Step 3: Implement** `Run`: resolve bucket from the version (as `dedup` does), one `client.Tx`, `Unindex(tx, bucket, [v.ID])`, load searchable chunks (`id`, `content`), `Index`, commit. Log one line with chunk and term counts.
- [ ] **Step 4: Run** the same command → PASS.
- [ ] **Step 5: Commit** `feat(indexing): indexing pipeline phase`.

---

### Task 5: Unindex on every chunk removal

**Files:**
- Modify: `internal/modules/objects/repository.go` `delete` (after `requeueDuplicates`, before deleting versions: `textindex.Unindex(ctx, tx, bucketID, ids of vs)`).
- Modify: `internal/processing/docling/conversion.go:~100` (before `tx.Chunk.Delete()`: `Unindex(tx, bucket, [v.ID])`; resolve bucket as `dedup` does).
- Modify: `internal/processing/quality/phase.go` `write` (call `Unindex` at the start of the transaction; the indexing phase re-adds after embedding).
- Create: `internal/textindex/lifecycle_test.go` (randomized test; lives here to reach every phase).
- Tests: `internal/modules/objects/objects_test.go`, `internal/processing/docling/conversion_test.go`, `internal/processing/quality/phase_test.go`.

**Interfaces:**
- Consumes: `textindex.Unindex`, `textindex.Verify`, `indexing.New` (Tasks 3–4).
- Produces: nothing new.

- [ ] **Step 1: Write failing tests:**
  - `TestDelete_SubtractsCounts` (objects): index an object's version, delete it via the API → stats `0/0`, `Verify` nil.
  - `TestDelete_RequeuedDuplicateReindexed`: object A original, B duplicate of A; delete A → after running B through all phases with fakes, B's chunks are counted once; `Verify` nil.
  - `TestConversion_RerunUnindexes`: indexed version, rerun conversion → its counts are gone; `Verify` nil.
  - `TestQualityPhase_RerunUnindexes`: indexed version, rerun quality → counts gone until indexing reruns; `Verify` nil.
  - `TestLifecycle_RandomSequence` (seeded `math/rand`, 200 steps over 3 buckets): random uploads (quality+indexing with fixed texts), quality reruns, indexing reruns, deletes; after each step `Verify` nil for every bucket.
- [ ] **Step 2: Run** `go test ./internal/modules/objects/ ./internal/processing/... ./internal/textindex/` → FAIL.
- [ ] **Step 3: Implement** the three `Unindex` calls.
- [ ] **Step 4: Run** the same command → PASS.
- [ ] **Step 5: Commit** `feat(textindex): keep counts exact on delete and reruns`.

---

### Task 6: Lean candidate pool and snapshot reads (repository)

**Files:**
- Modify: `internal/modules/search/repository.go`
- Test: `internal/modules/search/repository_test.go`, `search_test.go`

**Interfaces:**
- Consumes: `textindex.LoadStats`, `textindex.LoadDocs`, `textindex.Doc`, `textindex.Stats`.
- Produces:
  - `func (r *repository) search(ctx context.Context, bucketID int, p Params, vec []float32, pool int, terms []string) ([]candidate, textindex.Stats, Scope, error)` returning the pool ordered by distance (lean: `ChunkID`, `VersionID`, `ChunkPosition`, `ObjectKey`, `AlsoAt`, `Score`, `doc.Len` from `term_count` (NULL → 0, `TF` nil)). When `terms` is empty, stats and TF are not loaded.
  - `func (r *repository) details(ctx context.Context, hits []Hit) error`: fills `Content`, `Headings`, `Pages`, `ContentType`, `VersionCreatedAt`, `Quality`, `QualityReasons`, `Metadata` by `ChunkID` (replaces the inline loading; reuses `loadMetadata`).
  - Test hook field `afterPool func()` on `repository`, called after the pool query (tests only).

- [ ] **Step 1: Write failing tests:**
  - `TestBuildQuery_PoolLimit`: `buildQuery(…, pool=30)` binds 30 as the `LIMIT`, selects `c.id` and `c.term_count`, and no longer selects `c.content`.
  - `TestSearch_PoolAndDetails`: seed 5 chunks, `pool=5`, `limit=2` → 5 candidates; `details` on 2 fills content and metadata.
  - `TestSearch_ExactRerunUsesPool`: `tune` hook counts queries; fewer than `pool` matches → exact rerun runs once.
  - `TestSearch_SnapshotIsolation`: `afterPool` indexes a new version in the same bucket on another connection and commits; the returned `Stats.Chunks` equals the pre-commit value.
- [ ] **Step 2: Run** `go test ./internal/modules/search/ -run 'BuildQuery|Search_'` → FAIL.
- [ ] **Step 3: Implement.** `BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})`. `hitColumns` becomes the lean list; `LIMIT pool`; exact rerun when `len < pool` (chunk mode only, as today). After the pool, `LoadDocs` and `LoadStats` in the same tx; `details` in the same tx before commit (signature takes the tx internally; split as convenient but keep one transaction).
- [ ] **Step 4: Run** the full package tests → PASS (existing API tests may fail until Task 7 wires the service; if so, keep `service.run` compiling by passing `pool = p.Limit` and `terms = nil` here).
- [ ] **Step 5: Commit** `feat(search): lean candidate pool in one snapshot`.

---

### Task 7: Re-ranking in the service, params, config, response, metrics

**Files:**
- Modify: `internal/modules/search/params.go` (`Params.Rerank bool`, query param `rerank=true|false`, default `true`), `service.go` (`run`, `cutoff`, `storedParams`), `controller.go` (DTOs), `route_v1.go` (`Deps.Rerank RerankSettings`), `metrics.go`.
- Modify: `internal/config/config.go` (`SearchConfig.Rerank` with the four variables, loaded and validated), app wiring that builds `search.Deps`.
- Modify: `internal/ent/schema/search.go` (`rerank_ms int`, `candidates int`, both `Optional().Nillable().NonNegative().Immutable()`), regenerate.
- Modify: `.env.example`, `README.md` (API settings table, search response fields).
- Tests: `params_test.go`, `search_api_test.go`, `internal/config/config_test.go`, `metrics` tests in `search_api_test.go`.

**Interfaces:**
- Consumes: `rerank`, `candidate` (Task 2); `repository.search`, `repository.details` (Task 6); `textindex.Terms`.
- Produces:
  - `type RerankSettings struct { Enabled bool; Weight float64; PoolFactor int; PoolMax int }` (search package); `config.SearchConfig.Rerank` with the same fields.
  - `Result.Candidates int`, `searchStats.Candidates int \`json:"candidates"\``, `hitResult.LexicalScore float64 \`json:"lexicalScore"\``, `hitResult.RerankScore float64 \`json:"rerankScore"\``, `params.rerank`.
  - Metrics response gains `rerankMs: {p50, p95}`.

- [ ] **Step 1: Write failing tests:**
  - Params: `rerank=false` parsed; `rerank=maybe` → 400 `invalid_search`; default `true`.
  - Config: defaults per Global Constraints; `SEARCH_RERANK_WEIGHT=1.5`, `SEARCH_RERANK_POOL_FACTOR=0`, `SEARCH_RERANK_POOL_MAX=10` each produce a validation error.
  - `TestSearch_RerankPromotesLexicalMatch`: bucket seeded from `meeting_case.json` (vectors as embeddings, chunks accepted, indexed via `textindex.Index`), fake embedder returns `queryVector` → first result is the relevant chunk; `score` equals its cosine; `rerankScore` and `lexicalScore` present; `stats.candidates` = min(limit×3, 200, matches).
  - `TestSearch_RerankFalseMatchesCosineOrder`: `rerank=false` → order by `score`, `rerankScore == score`, `lexicalScore == 0`, `params.rerank == false`.
  - `TestSearch_RerankDisabledByConfig`: `Enabled=false` → same as above even with `rerank=true`.
  - `TestSearch_MinScoreStillCosine`: a lexically strong chunk with cosine below `minScore` is dropped.
  - `TestSearch_StopwordOnlyQuery`: `q=the` → cosine order, no error.
  - `TestSearch_RerankVersionModeOneHitPerVersion`: `groupBy=version` → distinct version ids, re-ranked.
  - `TestMetrics_RerankLatency`: stored searches carry `rerank_ms`/`candidates`; metrics returns `rerankMs.p50`.
- [ ] **Step 2: Run** `go test ./internal/modules/search/ ./internal/config/` → FAIL.
- [ ] **Step 3: Implement.** `run`: `terms := dedup(textindex.Terms(p.Query))`; effective rerank = `settings.Enabled && p.Rerank && len(terms) > 0`; `pool = min(p.Limit*PoolFactor, PoolMax)` when effective, else `p.Limit`. After `repo.search`: drop candidates with cosine < `minScore` (count them in `BelowMinScore`, over the pool — *planner's call*), time `rerank(...)` (or set `RerankScore = Score` when not effective), truncate to `p.Limit`, renumber ranks, `repo.details`, then `notice` and `store` (with `rerank_ms`, `candidates`). `storedParams` adds `"rerank"`. Controller echoes `params.rerank` as the effective value.
- [ ] **Step 4: Run** `go test ./...` → PASS.
- [ ] **Step 5: Commit** `feat(search): BM25 re-ranking of the candidate pool`.

---

### Task 8: Benchmark

**Files:**
- Create: `internal/modules/search/rerank_bench_test.go`

**Interfaces:**
- Consumes: `service.run` via the test harness used by `search_api_test.go`; `textindex.Index`.

- [ ] **Step 1: Write** `BenchmarkSearch` with sub-benchmarks `rerank={false,true}` × `limit={10,50}` × `filter={none,selective}` over one bucket seeded once per process with 100,000 chunks (random unit vectors, texts from a fixed 2,000-word vocabulary, 1% of versions with `contentType=text/csv` for the selective filter), indexed through `textindex.Index` in batches. Skip unless `ARCHIO_BENCH=1`. Report `b.ReportMetric` for p95 ms.
- [ ] **Step 2: Run** `ARCHIO_BENCH=1 DB_PORT=55432 go test ./internal/modules/search/ -run '^$' -bench BenchmarkSearch -benchtime 200x` → completes; record the numbers in the spec's Performance section as "measured" next to the estimates.
- [ ] **Step 3: Commit** `test(search): re-ranking latency benchmark`.
