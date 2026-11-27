# Chunk Quality Filter Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Keep low-quality chunks out of search results. A deterministic `quality` pipeline phase gives every chunk a verdict and records its reasons. Rejected chunks are never embedded or returned. Search gains a minimum score, and its responses explain what they return.

**Architecture:**
- `internal/chunkquality` is a leaf package (no project imports). It holds the verdict and reason types, the settings struct and the defaults, so Ent, config and the phase can all use them without import cycles.
- `internal/processing/quality` holds the pure rules (`Assess`) and the pipeline phase that applies them to a version's stored chunks. The phase runs between `conversion` and `embedding`.
- The embedding phase and the search SQL accept only `accepted` and `flagged` chunks. Search drops hits below `minScore` in Go, then answers with richer DTOs.

**Tech Stack:** Go 1.25, Ent (PostgreSQL), raw SQL in `internal/modules/search`, RabbitMQ topology generated from `events.Phases`, Text Embeddings Inference (used only to record one test fixture).

**Spec:** `docs/superpowers/specs/2026-11-27-chunk-quality-filter-design.md`

## Global Constraints

- **Branch and commits:**
  - Branch: `git checkout -b feat/chunk-quality` from `main`.
  - Commit messages carry **no** Co-authored-by line and no mention of Claude.
  - A fresh database is allowed (`docker compose down -v`); there is no migration of old rows.
- **Test environment:** `DB_PORT=55432 REDIS_PORT=56379`. Integration tests skip when Postgres is unreachable (`testutil.OpenDB`).
- **Phase order:** `events.Phases = [deduplication, conversion, quality, embedding]`. The `version_processing.phase` Ent enum must list the same values in the same order.
- **Verdicts:** `accepted | flagged | rejected`. `chunks.quality` is **nullable**: NULL means not assessed yet.
- **Searchable chunks:** only `accepted` and `flagged` chunks are embedded and searched. A flag never changes the score.
- **Rule ids, in fixed order:** `min_chars`, `min_tokens`, `alpha_ratio`, `numeric_only`, `repeated`, `stopword_ratio`, `ocr_short_tokens`, `ocr_mixed_tokens`.
- **Defaults (worker):**

  | Variable | Default |
  |---|---|
  | `CHUNK_QUALITY_ENABLED` | `true` |
  | `CHUNK_QUALITY_MIN_CHARS` | `30` |
  | `CHUNK_QUALITY_MIN_TOKENS` | `5` |
  | `CHUNK_QUALITY_MIN_ALPHA_RATIO` | `0.30` |
  | `CHUNK_QUALITY_REJECT_NUMERIC_ONLY` | `true` |
  | `CHUNK_QUALITY_NUMERIC_ONLY_MAX_CHARS` | `50` |
  | `CHUNK_QUALITY_REPEAT_MIN` | `3` |
  | `CHUNK_QUALITY_REPEAT_MAX_CHARS` | `200` |
  | `CHUNK_QUALITY_MAX_STOPWORD_RATIO` | `0.60` |
  | `CHUNK_QUALITY_MAX_SHORT_TOKEN_RATIO` | `0.50` |
  | `CHUNK_QUALITY_MAX_MIXED_TOKEN_RATIO` | `0.30` |
  | `CHUNK_QUALITY_SOLE_CHUNK_MIN_WORDS` | `2` |

- **Default (API):** `SEARCH_MIN_SCORE=0.6`, a value from 0 to 1. `0` turns the cutoff off.
- **Fixtures:** no personal data in any fixture (no names, emails, phone numbers or CV text).
- **API compatibility:** response changes are additive only. No existing JSON field is renamed or retyped.

## Review Focus

1. **CJK text.** Chinese, Japanese and Korean have no spaces, so a real sentence is a single token, and `min_tokens` would reject it. Each Han, Hiragana, Katakana or Hangul rune counts as one meaningful token *(planner's call)*. Tested in Task 1 (`TestAssess_CJKCountsRunes`).
2. **Reconverting a version that was already embedded.** Conversion recreates the chunks with `quality` NULL and `embedding` NULL, so nothing stale stays searchable while quality runs again. Tested in Task 2 (`TestQualityPhase_AfterReconversion`).
3. **A large version.** A version with thousands of chunks must be updated in batches, not one statement per chunk outside a transaction. Tested in Task 2 (`TestQualityPhase_ManyChunks`, 1,200 chunks).
4. **`minScore` in `groupBy=version` mode, and a short result.** The cutoff must not trigger the exact re-run. Tested in Task 4 (`TestSearch_MinScoreDoesNotForceExactRerun`, which uses the `tune` hook to count queries).
5. **Filters that exclude everything.** A `contentType` filter matching nothing must not claim `current_versions_have_no_text`. Tested in Task 5 (`TestSearch_NoticeRespectsFilters`).

---

### Task 1: Quality types and rules (pure)

**Files:**
- Create: `internal/chunkquality/chunkquality.go`
- Create: `internal/processing/quality/assess.go`
- Create: `internal/processing/quality/stopwords_en.txt`
- Create: `internal/processing/quality/stopwords_fr.txt`
- Test: `internal/processing/quality/assess_test.go`

**Interfaces:**
- Produces, in `chunkquality`:
  ```go
  type Verdict string
  const (
      Accepted Verdict = "accepted"
      Flagged  Verdict = "flagged"
      Rejected Verdict = "rejected"
  )
  type Reason struct {
      Rule      string  `json:"rule"`
      Verdict   Verdict `json:"verdict"`
      Value     float64 `json:"value"`
      Threshold float64 `json:"threshold"`
  }
  type Config struct {
      Enabled                                bool
      MinChars, MinTokens                    int
      MinAlphaRatio                          float64
      RejectNumericOnly                      bool
      NumericOnlyMaxChars                    int
      RepeatMin, RepeatMaxChars              int
      MaxStopwordRatio                       float64
      MaxShortTokenRatio, MaxMixedTokenRatio float64
      SoleChunkMinWords                      int
  }
  func DefaultConfig() Config // the values in Global Constraints
  ```
- Produces, in `quality`:
  ```go
  type Input struct{ Text string; Headings []string }
  type Assessment struct{ Verdict chunkquality.Verdict; Reasons []chunkquality.Reason }
  func Assess(cfg chunkquality.Config, chunks []Input) []Assessment
  ```
  `Reasons` is a non-nil empty slice when the chunk is accepted.

- [ ] **Step 1: Write the failing table-driven tests** in `assess_test.go`. Use `DefaultConfig()` unless a case says otherwise. One case below gives the verdict and the rule ids of `Reasons`, in order:
  - `"Ö i"` alone in its version → `rejected`, `[min_chars, min_tokens]`. Values are `2` and `2`; thresholds are `30` and `5`.
  - `"A Software Factory Circa 2022"` alone in its version → `flagged`, `[min_chars(25), min_tokens(4)]`, each reason with `Verdict: flagged` (sole-chunk exception).
  - The same caption next to one 200-character paragraph → the caption is `rejected`.
  - With `SoleChunkMinWords=0`, the caption alone → `rejected`.
  - `"2024-01-05"`, `"10:45 AM"`, `"12 / 03 / 2024"`, `"lundi 5 mars 2024"` → `rejected`, with `numeric_only` among the reasons.
  - `"5 apples"` → no `numeric_only` reason.
  - A table body of 6 lines `"Jan 2024 | 1,234 | 5,678 | 12.5%"` → `flagged` with `[alpha_ratio]` only, and no `numeric_only` (over 50 meaningful characters).
  - `"Page 3 of 12"`, `"Page 4 of 12"`, `"Page 5 of 12"` plus two 200-character paragraphs → all three pages `rejected`, with `repeated` and a value of `3`. With only two page chunks → no `repeated` reason. A 250-character paragraph repeated 3 times → no `repeated` reason.
  - An English and a French stopword-heavy sentence (over 60% stopwords, at least 30 characters) → `flagged`, `[stopword_ratio]`.
  - `"T h e  r e p o r t  w a s  f i n e  t o d a y  o k"` → `flagged` with `ocr_short_tokens`. `"c0nt3nt w1th m4ny d1g1ts in th3 w0rds here"` → `flagged` with `ocr_mixed_tokens`.
  - Heading stripping: text `"Introduction to the quarterly report\nSee below"` with headings `["Introduction to the quarterly report"]` → `rejected` (the body is "See below"). The same text with headings `["Other"]` → `accepted` if the whole text passes.
  - Several failures on one chunk: all reasons appear in rule order, and the verdict is the most severe.
  - `Enabled=false` → every chunk `accepted` with `Reasons` equal to `[]`.
  - `TestAssess_CJKCountsRunes`: `"今天下午三点在会议室开会讨论项目进度"` → `accepted`.
  - `TestAssess_Deterministic`: running the same input twice gives `reflect.DeepEqual` results. Shuffling the other chunks doesn't change the verdict of a chunk that isn't repeated.

- [ ] **Step 2: Run the tests and check they fail**

  Run: `go test ./internal/processing/quality/ -run TestAssess -v`
  Expected: FAIL (the package doesn't compile yet).

- [ ] **Step 3: Implement `chunkquality` and `Assess`**, following the spec sections "What text is measured", "Tokens and characters", "Rules" and "Sole short chunk".
  - Embed the stopword lists with `//go:embed`: one lowercase word per line, about 150 common function words each.
  - Build the `repeated` counts in a first pass over all bodies, using the normalized body as the map key. Lookups are order-independent, so the result stays deterministic.
  - Round each `Value` to 4 decimals so stored reasons compare exactly.

- [ ] **Step 4: Run the tests and check they pass**

  Run: `go test ./internal/processing/quality/ ./internal/chunkquality/ -v`
  Expected: PASS.

- [ ] **Step 5: Commit**

  ```bash
  git add internal/chunkquality internal/processing/quality
  git commit -m "feat(quality): deterministic chunk quality rules"
  ```

---

### Task 2: Schema, quality phase, pipeline wiring and worker settings

**Files:**
- Modify: `internal/ent/schema/chunk.go`: add the `quality` and `quality_reasons` fields.
- Modify: `internal/ent/schema/version_processing.go`: add `quality` to the phase enum, between `conversion` and `embedding`.
- Modify: `internal/events/phase.go`: add `PhaseQuality = "quality"` and put it in `Phases`.
- Regenerate: `go generate ./internal/ent`
- Create: `internal/processing/quality/phase.go`
- Modify: `internal/worker/worker.go`: `defaultPhases` gains a `chunkquality.Config` parameter and maps `events.PhaseQuality: quality.NewPhase(client, cfg)`.
- Modify: `internal/config/config.go`: add `WorkerConfig.ChunkQuality chunkquality.Config`, loaded in `loadWorker` and validated in `ValidateWorker`.
- Modify: `.env.example` and `README.md` (worker settings table): document the `CHUNK_QUALITY_*` variables.
- Modify: `docs/database-schema.md`: document the two chunk fields, the new phase, and the "Inspecting" query from the spec.
- Tests:
  - `internal/processing/quality/phase_test.go`
  - `internal/config/config_test.go`
  - `internal/events/topology_test.go`, lines 39-42: the `Next()` chain now goes conversion → quality → embedding.
  - `internal/worker/phases_test.go` and `internal/worker/conversion_test.go`: `testPhases` and `withFakeEmbedding` add a fake `PhaseQuality`, and the expected next phase after conversion becomes `PhaseQuality`.

**Interfaces:**
- Consumes: `quality.Assess` and `chunkquality.*` from Task 1.
- Produces:
  - The Ent fields `chunk.FieldQuality`, with enum values `chunk.QualityAccepted`, `chunk.QualityFlagged` and `chunk.QualityRejected`, optional and nillable.
  - `chunk.FieldQualityReasons`, a JSON `[]chunkquality.Reason`, optional.
  - `func NewPhase(client *ent.Client, cfg chunkquality.Config) *Phase`, which implements `processing.Phase`.
  - `events.PhaseQuality`.

- [ ] **Step 1: Write the failing phase tests** in `phase_test.go`, using the `testutil.NewFixture` harness and seeding chunks like `embedding_test.go`'s `seed`:
  - `TestQualityPhase_WritesVerdicts`: seed `"Ö i"`, a 200-character paragraph, and `"Page 3 of 12"`, `"Page 4 of 12"`, `"Page 5 of 12"`. After `Run` the outcome is the zero value. The verdicts are `rejected, accepted, rejected, rejected, rejected`. Reason rule, value and threshold match Task 1. Positions are unchanged.
  - `TestQualityPhase_RerunIdentical`: running twice gives deeply equal `quality` and `quality_reasons` rows.
  - `TestQualityPhase_StricterRerunClearsEmbedding`: an accepted chunk with an embedding, rerun with `MinChars=500`, becomes `rejected` and its `embedding` becomes NULL.
  - `TestQualityPhase_NoChunks` and `TestQualityPhase_AllRejected`: both succeed with a zero outcome.
  - `TestQualityPhase_AfterReconversion`: run the real `docling.Conversion` with a fake converter on a version whose chunks are embedded and accepted. Afterwards every chunk has `quality` NULL and `embedding` NULL. Then run the quality phase, and verdicts are set.
  - `TestQualityPhase_ManyChunks`: 1,200 seeded chunks are all assessed in one `Run`.

- [ ] **Step 2: Write the failing config tests** in `config_test.go`:
  - With no variables set, `cfg.Worker.ChunkQuality == chunkquality.DefaultConfig()`.
  - Each variable overrides its field.
  - `CHUNK_QUALITY_MIN_ALPHA_RATIO=1.5`, `CHUNK_QUALITY_MIN_CHARS=-1`, `CHUNK_QUALITY_REPEAT_MIN=1` and `CHUNK_QUALITY_MAX_STOPWORD_RATIO=abc` each make `LoadWorkerFrom` return an error naming the variable.

- [ ] **Step 3: Run the tests and check they fail**

  Run: `go test ./internal/processing/quality/ ./internal/config/ -v`
  Expected: FAIL (no `NewPhase`, no `ChunkQuality` field).

- [ ] **Step 4: Implement**
  - Add the schema fields and the enum value, then run `go generate ./internal/ent`.
  - `Phase.Run`:
    1. Load `id, content, headings` ordered by `position`.
    2. Call `Assess`.
    3. In one transaction, update chunks grouped by identical (verdict, reasons JSON), using `UpdateMany` with `chunk.IDIn(...)` in batches of 500 IDs.
    4. Set `ClearEmbedding()` on the rejected group.
    5. Log `slog.Info("chunk quality", "versionId", …, "accepted", n, "flagged", n, "rejected", n)`.
  - The config loader parses floats with `strconv.ParseFloat`. Add a `floatOrDefault` helper next to `intOrDefault`. An unparsable value is kept as a sentinel so validation reports it, in the same way `EMBEDDINGS_BATCH` handles bad values.
  - Validation ranges come from the spec's configuration table.

- [ ] **Step 5: Fix the existing phase-list tests** (topology `Next()`, `testPhases`, `withFakeEmbedding`, `TestPipeline_EnumMatchesPhases`, `TestDefaultPhasesCoverAllPhases`) so they reflect the four-phase order.

- [ ] **Step 6: Run the tests and check they pass**

  Run: `go build ./... && go test ./internal/processing/... ./internal/config/ ./internal/events/ ./internal/worker/ ./internal/database/ -v`
  Expected: PASS.

- [ ] **Step 7: Commit**

  ```bash
  git add -A internal docs .env.example README.md
  git commit -m "feat(quality): quality pipeline phase with configurable thresholds"
  ```

---

### Task 3: Embed only searchable chunks

**Files:**
- Modify: `internal/processing/embedding/embedding.go`: the pending query adds `chunk.QualityIn(chunk.QualityAccepted, chunk.QualityFlagged)`.
- Test: `internal/processing/embedding/embedding_test.go`. The existing `seed` sets `SetQuality(chunk.QualityAccepted)`, and a new `seedWithQuality` helper is added.

**Interfaces:**
- Consumes: the chunk quality fields from Task 2.

- [ ] **Step 1: Write the failing test** `TestEmbedding_SkipsRejectedAndUnassessed`. Seed four chunks: accepted, flagged, rejected and NULL. After `Run`, the embedder received exactly the accepted and flagged texts, in position order. The rejected and NULL chunks keep `embedding` NULL.

- [ ] **Step 2: Run the test and check it fails**

  Run: `go test ./internal/processing/embedding/ -run TestEmbedding_SkipsRejectedAndUnassessed -v`
  Expected: FAIL (all four texts embedded).

- [ ] **Step 3: Add the predicate.**

- [ ] **Step 4: Run the embedding package tests and check they pass**

  Run: `go test ./internal/processing/embedding/ -v`
  Expected: PASS, including the existing tests with the updated `seed`.

- [ ] **Step 5: Commit**

  ```bash
  git commit -am "feat(embedding): embed only accepted and flagged chunks"
  ```

---

### Task 4: Search safety net, chunk quality in hits, minimum score

**Files:**
- Modify: `internal/modules/search/repository.go`:
  - `hitFrom` adds `AND c.quality IN ('accepted', 'flagged')`;
  - `hitColumns` adds `c.quality, c.quality_reasons`;
  - `Hit` gains `Quality chunkquality.Verdict` and `QualityReasons []chunkquality.Reason`;
  - `queryHits` scans both new columns.
- Modify: `internal/modules/search/params.go`: `Params.MinScore float64`, parsed from `minScore`. The value must be between 0 and 1; anything else returns `invalid("minScore must be a number between 0 and 1")`. The default comes from `Deps.MinScore`; see Step 3.
- Modify: `internal/modules/search/service.go`: apply the cutoff after `repo.search`, renumber ranks from 1, and count the removed hits. `storedParams` adds `"minScore"`.
- Modify: `internal/modules/search/controller.go`: `hitChunk.Quality chunkQuality` (`{verdict, reasons}`, with `reasons` never null).
- Modify: `internal/modules/search/route_v1.go`: add `Deps.MinScore float64`.
- Modify: `internal/config/config.go`: add `Config.Search SearchConfig{MinScore float64}`, loaded from `SEARCH_MIN_SCORE` (default `0.6`) and validated to 0–1 in `Validate`.
- Modify: `internal/app/app.go`: pass `MinScore: cfg.Search.MinScore`.
- Modify: `.env.example` and `README.md` (API settings table, noting the value must be re-tuned when the embedding model changes).
- Tests:
  - `internal/modules/search/search_api_test.go`: its chunk insert helper (line 177) adds `SetQuality(chunk.QualityAccepted)`;
  - `internal/modules/search/params_test.go`;
  - `internal/config/config_test.go`.

**Interfaces:**
- Consumes: the chunk quality fields from Task 2.
- Produces:
  - `func ParseParams(v url.Values, defaultMinScore float64) (Params, error)`. Its signature changes, so update every caller.
  - `service.run(ctx, pr, p) (*uuid.UUID, Result, error)`, where `type Result struct{ Hits []Hit; BelowMinScore int; VersionsSearched int; Notice *Notice }`. Task 4 fills `Hits` and `BelowMinScore`; Task 5 fills the rest.

- [ ] **Step 1: Write the failing tests:**
  - `TestSearch_RejectedNeverReturned`: a chunk set to `rejected` and a chunk with NULL quality, both given the query vector by hand, are absent from the results.
  - `TestSearch_ChunkQualityInResponse`: a flagged hit returns `chunk.quality = {"verdict":"flagged","reasons":[{"rule":"stopword_ratio","verdict":"flagged","value":0.7,"threshold":0.6}]}`. An accepted hit returns `{"verdict":"accepted","reasons":[]}`.
  - `TestSearch_MinScoreCuts`: hits with scores 1.0, about 0.707 and 0 (from `unit`/`mix`). With `minScore=0.6` there are 2 results, ranked 1 and 2. The stored `Search.result_count` is 2, and the stored params have `minScore` 0.6.
  - `TestSearch_MinScoreDefaultFromDeps`: with `Deps.MinScore=0.9` and no parameter, only the score-1.0 hit is returned. With `minScore=0`, all hits are returned.
  - `TestSearch_MinScoreDoesNotForceExactRerun`: `limit=3`, and the approximate query returns 3 hits of which 2 fall below the cutoff. The `tune` hook is called once with `exact=false` and never with `exact=true`.
  - `TestSearch_MinScoreGroupByVersion`: the cutoff applies to each version's best chunk.
  - In `params_test.go`: `minScore=1.5`, `minScore=-0.1` and `minScore=abc` give 400 `invalid_search`, and `minScore=0.25` parses.
  - In `config_test.go`: `SEARCH_MIN_SCORE` defaults to 0.6, accepts an override, and rejects 2.

- [ ] **Step 2: Run the tests and check they fail**

  Run: `go test ./internal/modules/search/ ./internal/config/ -v`
  Expected: FAIL.

- [ ] **Step 3: Implement.**
  - The cutoff keeps hits with `Score >= MinScore`.
  - The exact re-run inside `repository.search` stays based on the SQL row count, so the repository does not change for the cutoff.

- [ ] **Step 4: Run the tests and check they pass**

  Run: `go test ./internal/modules/search/ ./internal/config/ ./internal/app/ -v`
  Expected: PASS.

- [ ] **Step 5: Commit**

  ```bash
  git commit -am "feat(search): exclude rejected chunks, expose chunk quality, add minScore"
  ```

---

### Task 5: Search response: query, params, count, stats, notice

**Files:**
- Modify: `internal/modules/search/repository.go`: add `func (r *repository) scope(ctx context.Context, tx *sql.Tx, bucketID int, p Params) (versionsSearched int, olderHaveText bool, err error)`. It runs inside the same read-only transaction as `search`, so `search` calls it before `Commit` and returns it with the hits. It reuses the same `candidatesSQL`, filters and `sourcesSQL` built by `buildQuery`:
  - `versionsSearched` is the `count(*)` of `sources`;
  - `olderHaveText` is computed only when `!p.AllVersions`. It is true when a completed version with at least one searchable chunk exists among the objects in scope (built from the all-versions candidates with the same filters).
- Modify: `internal/modules/search/service.go`: fill `Result.VersionsSearched` and `Result.Notice`.
- Modify: `internal/modules/search/controller.go`: `searchResponse` gains `Query string`, `Params map[string]any` (the value of `storedParams(p)`), `Count int`, `Stats struct{VersionsSearched, BelowMinScore int}` and `Notice *notice` (`{"code","message"}`, encoded as `null` when absent).
- Modify: `internal/modules/docs/openapi.yaml`: update `SearchResponse` and `SearchHit`, and add the `ChunkQuality`, `SearchNotice` and `minScore` parameter. The description says rejected chunks are never searched.
- Test: `internal/modules/search/search_api_test.go`, and `internal/modules/docs/handler_test.go` if it validates the YAML.

**Interfaces:**
- Consumes: `Result` and `storedParams` from Task 4.
- Produces: the notice codes, as constants with fixed messages:
  - `no_searchable_versions`: "No finished versions in this bucket match the filters."
  - `current_versions_have_no_text`: "The current versions of the matching objects have no searchable text; older versions do. Retry with allVersions=true."
  - `all_below_min_score`: "Matches were found but all scored below minScore %.2f."

  Precedence when several apply: `no_searchable_versions`, then `current_versions_have_no_text`, then `all_below_min_score`. A notice is set only when `results` is empty.

- [ ] **Step 1: Write the failing tests:**
  - `TestSearch_ResponseEnvelope`: `query` is trimmed, and `params` contains `limit:10, minScore:0.6, allVersions:false, groupBy:"chunk", contentTypes:[], metadata:[]`. `count` equals `len(results)`. `stats.versionsSearched` equals the number of searchable versions, and `notice` is `null`.
  - `TestSearch_NoticeCurrentVersionsHaveNoText`: one object with an older completed version holding chunks and a newer completed version with none (the owner's `meeting` case). The response has 0 results and `notice.code = "current_versions_have_no_text"`. The same query with `allVersions=true` returns hits and `notice` null.
  - `TestSearch_NoticeAllBelowMinScore`: with `minScore=0.99` and only weaker hits, the response has 0 results, `notice.code = "all_below_min_score"`, and `stats.belowMinScore` above 0.
  - `TestSearch_NoticeNoSearchableVersions`: an empty bucket gives `no_searchable_versions` and `versionsSearched` 0.
  - `TestSearch_NoticeRespectsFilters`: the setup from the `current_versions_have_no_text` case plus `contentType=text/csv`, which nothing matches, gives `no_searchable_versions`.
  - Every existing response field keeps its name and type. The existing tests pass unchanged.

- [ ] **Step 2: Run the tests and check they fail**

  Run: `go test ./internal/modules/search/ -run 'TestSearch_(ResponseEnvelope|Notice)' -v`
  Expected: FAIL.

- [ ] **Step 3: Implement** the `scope` query, the notice selection and the DTO fields.

- [ ] **Step 4: Run the tests and check they pass**

  Run: `go test ./internal/modules/search/ ./internal/modules/docs/ -v`
  Expected: PASS.

- [ ] **Step 5: Commit**

  ```bash
  git commit -am "feat(search): response envelope with params, stats and notices"
  ```

---

### Task 6: Search improvement use cases

**Files:**
- Create: `internal/modules/search/quality_test.go`
- Create: `internal/modules/search/testdata/meeting_case.json` (recorded vectors)
- Create: `internal/modules/search/testdata/README.md` (how to re-record)
- Create: `internal/modules/search/testdata/record/main.go`. It reads a list of texts, calls `embeddings.New(...).Embed`, and writes `{"query":…, "queryVector":[…], "chunks":[{"text","relevant","vector"}]}`.

**Interfaces:**
- Consumes: `quality.Assess` and `chunkquality.DefaultConfig()` (Task 1); the search response (Tasks 4 and 5); the test env and `fakeEmbedder` pattern in `search_api_test.go`.
- Helper (test-only): `func seedVersion(t *testing.T, e *env, chunks []fixtureChunk, withFilter bool) *ent.ObjectVersion`. When `withFilter` is true, it stores each chunk with the verdicts from `quality.Assess(chunkquality.DefaultConfig(), …)` and embeds only searchable ones. When false, every chunk is `accepted` and embedded.

- [ ] **Step 1: Record the fixture.** Start the embeddings server with `docker compose up -d embeddings`. Then run `go run ./internal/modules/search/testdata/record` with these texts:
  - the query `meeting`;
  - "Please wait until a meeting host brings you into the call" (relevant);
  - "Ö i";
  - "A Software Factory Circa 2022";
  - "Historique des leads\nAucune interaction ouverte Vous pouvez en créer une nouvelle";
  - "Contact Data\nDémographique\nGéographique\nÂge Titre D'emploi Genre Ville Région Pays";
  - a generic product-spec paragraph with no personal data.

  Expected: `meeting_case.json` is written, with 768-dimensional vectors.

- [ ] **Step 2: Write the use-case tests.** Each one seeds the same content with and without the filter and runs the same query against both:
  1. `TestQualityCase_FooterOutranksContent`: the footer `Page N of 12`, repeated on 5 pages, embeds to `unit(1)`; the passages embed to `mix(1,2)` and `unit(2)`. The query `e1` without the filter returns footers in the top 5, starting at #1. With the filter no footer appears, and #1 is a passage.
  2. `TestQualityCase_TimestampNoise`: "2024-01-05 10:45" is nearest to the query. With the filter it is absent, and the relevant paragraph is #1.
  3. `TestQualityCase_GroupByVersion`: a version whose nearest chunk is junk is represented by its best real chunk with the filter.
  4. `TestQualityCase_FlaggedStaysSearchable`: a stopword-heavy relevant chunk is returned with `quality.verdict = "flagged"`.
  5. `TestQualityCase_PrecisionAt5`: 3 versions with labelled relevant chunks and 5 fixed queries. The test computes the mean precision@5 without and with the filter, logs both, and asserts `with > without`.
  6. `TestQualityCase_TablesStaySearchable`: a number-heavy table chunk nearest to the query is returned and flagged with `alpha_ratio`. A short timestamp chunk in the same version is not returned.
  7. `TestQualityCase_OwnerMeeting`: uses `meeting_case.json` with a fake embedder that returns the recorded vectors.
     - Without the filter and with `minScore=0`, "Ö i" is #2.
     - With the filter and `minScore=0`, "Ö i" is absent, and the caption is present and flagged.
     - With the filter and `minScore=0.6`, the only result is the relevant chunk, and `stats.belowMinScore` equals the number of other searchable chunks.

- [ ] **Step 3: Run the tests**

  Run: `go test ./internal/modules/search/ -run TestQualityCase -v`
  Expected: PASS. The log line for the precision@5 test shows the two values. Should a case fail, the failure is in the code of Tasks 1–5, not in the test: fix it there and record what changed.

- [ ] **Step 4: Run the full suite**

  Run: `go vet ./... && go test ./...`
  Expected: PASS.

- [ ] **Step 5: Commit**

  ```bash
  git add internal/modules/search
  git commit -m "test(search): quality filter use cases and recorded meeting fixture"
  ```

---

### Task 7: End-to-end check against the local stack

**Files:** none changed, unless the check finds a defect.

- [ ] **Step 1: Rebuild and reprocess.** Run `docker compose down -v && docker compose up -d --build`, then upload the owner's sample files again under **distinct keys**.

- [ ] **Step 2: Query.**
  - Run: `curl -s 'http://127.0.0.1:3000/v1/search?q=meeting' -H 'Authorization: Bearer <search key>'`
    Expected: the meeting-host chunk is #1, no chunk under 30 characters appears unless flagged, and `params.minScore` is `0.6`.
  - Run: `psql … -c "select quality, count(*) from chunks group by 1"`
    Expected: all three verdicts present, and rejected rows have `quality_reasons`.
  - Run: `psql … -c "select phase, status, count(*) from version_processing group by 1,2"`
    Expected: no version stuck in `quality`.

- [ ] **Step 3: Report the results** (the queries and their output) in the PR description.
