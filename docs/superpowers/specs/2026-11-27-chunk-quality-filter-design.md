# Chunk Quality Filter Design

> **Status:** implemented (merged to `main` at `a4b1c05`). See "Implementation notes" at the end for the decisions made while building it.

## Intent

Docling's hybrid chunker produces some chunks that carry no useful content: page numbers ("Page 3 of 12"), isolated dates and timestamps, repeated headers and footers, table debris, and broken OCR output. Today the conversion phase keeps every non-blank chunk (`internal/processing/docling/conversion.go`), the embedding phase embeds them all, and `GET /v1/search` can return any of them. A short junk chunk often sits close to many queries in embedding space, so it can outrank real passages.

**The goal is to keep low-quality chunks out of search results.** We do this with a deterministic, rule-based filter: the same chunks and the same settings always give the same verdicts. Every rejected or flagged chunk is kept in the database together with the reasons it failed, so the rules can be checked and tuned with evidence.

## Goals

- A new pipeline phase **`quality`**, between `conversion` and `embedding` (deduplication → conversion → **quality** → embedding), with its own queues and its own `version_processing` progress like every other phase. *(Owner's call.)*
- Inside it, a pure Go assessor in `internal/processing/quality` (rules have no I/O) that assesses all chunks of one version together and returns a verdict and reasons for each chunk.
- Verdicts: `accepted`, `flagged`, `rejected`.
  - **rejected**: stored, never embedded, never returned by search.
  - **flagged**: stored, embedded and **searchable**; the reasons are recorded so they can be reviewed. A flag never changes ranking. *(Owner's call: confirmed.)*
  - **accepted**: unchanged from today's behaviour.
- Reasons are stored on every non-accepted chunk as structured data: rule, measured value and threshold.
- Every threshold is configurable through `CHUNK_QUALITY_*` worker environment variables, with defaults and startup validation. The filter can be turned off completely.
- Number-heavy tables are not rejected (see Anti-goals).
- A version whose only chunk is a short but real caption keeps it (flagged), so a captioned image stays searchable. *(Owner's call.)*
- **Minimum score**: search drops hits below a configurable cosine similarity, so weak, irrelevant nearest neighbours stop filling the results. *(Owner's call.)*
- **Richer search responses**: each hit carries its chunk's quality verdict and reasons, and the response echoes the applied parameters and explains short or empty results. *(Owner's call.)*
- Tests that show the effect on search: with the filter, junk chunks no longer show up in or outrank real results for queries that previously hit them.

## Non-goals

- A command or endpoint to rerun the quality phase on existing versions. The phase is idempotent and supports a rerun (redelivery, replay), but triggering one for already-completed versions is future work. A changed threshold applies to versions processed after the change.
- Model-based or language-detection-based quality scoring.
- An endpoint to list rejected chunks (they live in the database; see "Inspecting"). Search hits expose the verdict of the chunks they return.
- Ranking changes for flagged chunks. A flag never changes the score.
- Per-bucket or per-request thresholds.
- Migrating existing databases: as with earlier schema changes, reset with `docker compose down -v`.

## Anti-goals

- Rejecting real content. Conservative defaults, and the soft signals (alphabetic ratio, stopwords, OCR) only flag. In particular, number-heavy tables (financial statements, price lists, timetables) must stay searchable. *(Owner's call: `alpha_ratio` flags instead of rejecting, and `numeric_only` rejects only short bodies.)*
- Non-deterministic verdicts (any dependence on map iteration order, time or locale).
- A version with every chunk rejected failing the pipeline. That version completes normally; it just has nothing searchable.
- Changing chunk `position` values. Positions stay contiguous over *all* stored chunks, rejected ones included, so neighbours keep their order.

## Approaches considered

| | Approach | Trade-off |
|---|---|---|
| A | Drop failing chunks at conversion | Simplest and cheapest, but nothing to inspect, and a threshold change needs reconversion with no evidence to tune from. |
| **B** | **Store a verdict and reasons; skip embedding rejected chunks** | **Chosen.** Junk never reaches search, rejected chunks stay visible with reasons, and no embedding is spent on them. Costs a schema change. |
| C | Store a score; filter at query time | Thresholds change without reprocessing, but junk is still embedded and every search query gets more complex. |

Within B, the filter is **its own pipeline phase** *(owner's call)* rather than code inside conversion. It gets its own status, retries and errors in `version_processing`, a docling failure and a quality failure are told apart, and rerunning quality never calls docling again. It loads all of a version's chunks from the database, so the repetition rule still sees the whole document.

## Design

### Schema (`internal/ent/schema/chunk.go`)

New fields on `Chunk`:

- `quality` — enum `accepted | flagged | rejected`, **optional and nillable**. NULL means "not assessed yet": conversion writes chunks without it, and the quality phase fills it in.
- `quality_reasons` — JSON `[]QualityReason`, optional, empty for accepted chunks.

```go
type QualityReason struct {
    Rule      string  `json:"rule"`      // e.g. "min_chars"
    Verdict   string  `json:"verdict"`   // "rejected" | "flagged"
    Value     float64 `json:"value"`     // the measured value
    Threshold float64 `json:"threshold"` // the setting it was compared to
}
```

All failing rules are recorded, not only the first. The chunk verdict is the most severe one (`rejected` > `flagged` > `accepted`). An index on `(quality)` is not needed: per-version loads already use the version index, and search filters on `embedding IS NOT NULL` plus the safety net below.

`internal/ent/schema/version_processing.go`: the `phase` enum gains `quality` (between `conversion` and `embedding`). `internal/events/phase.go`: `PhaseQuality = "quality"` and `Phases = {deduplication, conversion, quality, embedding}`. The queues and retry queues come from `events.Phases`, so the topology follows automatically.

### What text is measured

Docling's `text` is contextualized: the heading line(s) come first, then the body. The rules measure the **body**: the text with its leading lines removed when they equal the chunk's `headings` entries (trimmed). Leading lines are stripped in order, stopping at the first line that doesn't match the next heading. If the headings are empty or the first line doesn't match, the whole text is the body. *(Builder's call.)* The stored `content` is unchanged.

### Tokens and characters

- **Meaningful characters**: Unicode letters and digits in the body (`unicode.IsLetter || unicode.IsDigit`). Whitespace, punctuation and symbols are not counted.
- **Tokens**: the body split on any rune that is not a letter, digit, `'` or `-` (after lowercasing with `strings.ToLower`). Tokens of length 0 are dropped. The typographic apostrophe `’` is treated as `'`. *(Builder's call.)*
- **Meaningful tokens**: tokens that contain at least one letter.
- All counts are in runes, not bytes.
- A ratio rule whose denominator is 0 does not trip (an empty body is already rejected by `min_chars`). *(Builder's call.)*

### Rules

| Rule id | Signal | Measure | Default | Verdict |
|---|---|---|---|---|
| `min_chars` | Minimum length | meaningful characters in the body | `< 30` | reject |
| `min_tokens` | Token count | meaningful tokens | `< 5` | reject |
| `alpha_ratio` | Alphabetic ratio | letters / non-space runes | `< 0.30` | flag |
| `numeric_only` | Numeric-only content | the body has no letters apart from allowed date/time words (see below), **and** has at most `numeric_only_max_chars` meaningful chars | `numeric_only_max_chars` 50; value = meaningful chars, threshold = the max | reject |
| `repeated` | Repetition (headers/footers) | number of chunks in the version with the same *normalized* body, counted only for bodies of at most `max_repeated_chars` meaningful chars | `>= 3` occurrences, `max_repeated_chars` 200 | reject |
| `stopword_ratio` | Stopword ratio | stopword tokens / tokens (checked only when tokens ≥ 5) | `> 0.60` | flag |
| `ocr_short_tokens` | OCR quality | share of meaningful tokens that are 1–2 letters long (checked only when tokens ≥ 5) | `> 0.50` | flag |
| `ocr_mixed_tokens` | OCR quality | share of tokens that mix letters and digits, e.g. `c0nt3nt` (checked only when tokens ≥ 5) | `> 0.30` | flag |

`numeric_only`: the body, after removing digits, punctuation, whitespace and the tokens `am pm h min sec utc gmt` plus month and weekday names (English and French, full and three-letter forms), is empty. "12/03/2024", "10:45 AM", "3 / 12" all count. "Page 3" does **not** ("page" is not in the list); it is caught by `min_chars`/`min_tokens` and `repeated` instead.

**Normalization for `repeated`**: lowercase, every run of digits replaced by `0`, every run of whitespace collapsed to one space, trimmed. So "Page 3 of 12" and "Page 4 of 12" are the same footer. All occurrences are rejected (none is "the original").

**Stopwords**: embedded English and French lists (`//go:embed stopwords_en.txt stopwords_fr.txt`), merged into one set. Short, fixed lists (~150 words each) so the result is reproducible.

Rules run in a fixed order (the table order), and reasons are stored in that order.

### Sole short chunk

When a version has **exactly one** stored chunk, a reject caused only by `min_chars` and/or `min_tokens` becomes a **flag**, provided the body has at least `sole_chunk_min_words` words of 3 or more letters (default 2) and trips neither OCR rule. The reasons are still recorded with `verdict: "flagged"`. Any other reject (`numeric_only`, `repeated`) still rejects.

Measured on the owner's data: "A Software Factory Circa 2022" (the only text of an image; words `software`, `factory`, `circa`) is flagged and stays searchable. "Ö i" (the only text of another image; no word of 3+ letters) stays rejected.

### Configuration (worker only)

| Variable | Default | Meaning |
|---|---|---|
| `CHUNK_QUALITY_ENABLED` | `true` | `false` marks every chunk `accepted` with no reasons. |
| `CHUNK_QUALITY_MIN_CHARS` | `30` | `min_chars` threshold (≥ 0). |
| `CHUNK_QUALITY_MIN_TOKENS` | `5` | `min_tokens` threshold (≥ 0). |
| `CHUNK_QUALITY_MIN_ALPHA_RATIO` | `0.30` | `alpha_ratio` flag threshold (0–1; `0` turns it off). |
| `CHUNK_QUALITY_REJECT_NUMERIC_ONLY` | `true` | turns `numeric_only` on or off. |
| `CHUNK_QUALITY_NUMERIC_ONLY_MAX_CHARS` | `50` | longest body (meaningful chars) `numeric_only` may reject (> 0). |
| `CHUNK_QUALITY_REPEAT_MIN` | `3` | occurrences for `repeated` (≥ 2; `0` turns it off). |
| `CHUNK_QUALITY_REPEAT_MAX_CHARS` | `200` | longest body considered for repetition (> 0). |
| `CHUNK_QUALITY_MAX_STOPWORD_RATIO` | `0.60` | `stopword_ratio` threshold (0–1; `1` turns it off). |
| `CHUNK_QUALITY_MAX_SHORT_TOKEN_RATIO` | `0.50` | `ocr_short_tokens` threshold (0–1; `1` turns it off). |
| `CHUNK_QUALITY_MAX_MIXED_TOKEN_RATIO` | `0.30` | `ocr_mixed_tokens` threshold (0–1; `1` turns it off). |
| `CHUNK_QUALITY_SOLE_CHUNK_MIN_WORDS` | `2` | words of 3+ letters a version's only chunk needs to be flagged instead of rejected (≥ 0; `0` turns the exception off). |

A threshold of `0` turns a minimum rule off. Values are parsed in `internal/config` (`WorkerConfig.ChunkQuality`) and validated in `ValidateWorker` (out-of-range or unparsable → startup error, like `EMBEDDINGS_BATCH`). `.env.example` and the README configuration tables are updated. The package takes a `quality.Config` struct, and `quality.DefaultConfig()` returns the defaults so tests and the config loader share them.

### Package API

```go
package quality

type Input struct { Text string; Headings []string }
type Assessment struct { Verdict Verdict; Reasons []Reason }

func Assess(cfg Config, chunks []Input) []Assessment // len(out) == len(chunks), same order
```

### Pipeline changes

- **Conversion** (`internal/processing/docling/conversion.go`): unchanged. It stores chunks with `quality` NULL. A rerun of conversion deletes and recreates the chunks, so they are NULL again until the quality phase runs after it.
- **Quality phase** (new, `internal/processing/quality/phase.go`, implements `processing.Phase`): loads all chunks of the version ordered by `position` (`id`, `content`, `headings`), calls `Assess`, then, in one transaction, sets `quality` and `quality_reasons` on every chunk, and sets `embedding = NULL` on chunks that are now `rejected` (so a rerun with stricter settings also takes them out of search). It is idempotent: a rerun overwrites every verdict. A version with no chunks, or with every chunk rejected, succeeds. It logs one line per version with counts per verdict. Built with `quality.NewPhase(client, cfg)` and wired in `internal/worker/worker.go` with the default handler timeout and concurrency (no docling or embeddings dependency, so it never returns `ErrUnavailable`).
- **Embedding** (`internal/processing/embedding/embedding.go`): the pending query embeds only chunks with `quality IN (accepted, flagged)`. Rejected chunks, and chunks not yet assessed, are never embedded.
- **Search** (`internal/modules/search/repository.go`, `hitFrom`): add `AND c.quality IN ('accepted', 'flagged')`. This is a safety net: rejected chunks already have no embedding. It is a cheap check on the joined row and does not affect HNSW index use. Flagged chunks are returned like accepted ones.

### Search: minimum score (API)

- New API setting `SEARCH_MIN_SCORE` (cosine similarity, 0–1, default `0.6`). The default was chosen from the owner's data, where the one relevant hit for `q=meeting` scored 0.663 and every irrelevant one scored 0.602 or less. Scores depend on the embedding model, so the README says to re-tune it whenever `EMBEDDINGS_URL` points at a different model. `0` turns the cutoff off. Validated at startup (out of range → error).
- New query parameter `minScore` (0–1) overrides it per request. Invalid values → `400 invalid_search`.
- Applied **in Go after the SQL**, not in SQL: the HNSW query and its exact re-run stay as they are, and the re-run decision (`len(hits) < limit`) uses the count **before** the cutoff. Otherwise every cut result would trigger a pointless exact scan. Hits below the cutoff are removed and the ranks renumbered from 1. The stored `Search.result_count` and `SearchResult` rows hold what was returned (after the cutoff). `storedParams` gains `minScore` (the applied value).
- In `groupBy=version` mode it applies the same way to each version's best chunk.

### Search response (DTOs, `internal/modules/search/controller.go`, OpenAPI)

```json
{
  "searchId": "…",
  "query": "meeting",
  "params": {
    "limit": 10, "minScore": 0.6, "allVersions": true, "groupBy": "chunk",
    "contentTypes": [], "metadata": []
  },
  "count": 1,
  "stats": { "versionsSearched": 11, "belowMinScore": 9 },
  "notice": null,
  "results": [
    {
      "rank": 1, "score": 0.663,
      "chunk": {
        "position": 0, "content": "Please wait until a meeting host brings you into the call",
        "headings": [], "pages": [1],
        "quality": { "verdict": "accepted", "reasons": [] }
      },
      "version": { "id": "…", "contentType": "image/png", "createdAt": "…", "readUrl": "…" },
      "object": { "key": "meeting" },
      "metadata": { "encodingFormat": "image/png", "wordCount": 11 }
    }
  ]
}
```

- `query`, `params`: the trimmed query and the parameters as applied, including defaults (same shape as `storedParams`).
- `count`: `len(results)`.
- `stats.versionsSearched`: how many versions were in scope (versions in the `sources` CTE that also pass the request's `contentType` and `meta.*` filters, i.e. the same scope and filters as the hit query). Computed by one extra `SELECT count(*)` over the same CTEs in the same read-only transaction. `stats.belowMinScore`: how many hits the cutoff removed.
- `chunk.quality`: `verdict` (`accepted` or `flagged`; rejected chunks are never returned) and `reasons` (the stored reasons; `[]` when accepted). This gives callers a reason to treat a flagged hit with care, without changing its rank.
- `notice`: `null`, or a short, fixed machine code with a message that explains an empty result:
  - `no_searchable_versions`: `versionsSearched` is 0;
  - `current_versions_have_no_text`: `allVersions=false`, no hits, and some object in scope has an older completed version with chunks. The message suggests `allVersions=true`. (Found by the same extra count query: versions with chunks across all versions vs. current ones. This is the owner's case: 16 uploads under one key, and the newest has no text.)
  - `all_below_min_score`: hits were found but all fell under the cutoff. The message names the applied `minScore`.
  Codes and messages are constants. The notice is only informational: the status stays 200.
- The `Hit` struct gains `Quality` and `QualityReasons`, and the SQL selects `c.quality, c.quality_reasons`.
- `internal/modules/docs/openapi.yaml`: `SearchResponse` and `SearchHit` are updated with the new fields, the `minScore` parameter, and a `ChunkQuality` schema. The description says that rejected chunks are never searched.
- Additive only: no existing field changes name or type.

### Inspecting

```sql
SELECT position, quality, quality_reasons, left(content, 80)
FROM chunks WHERE object_version_chunks = '<version id>' AND quality <> 'accepted'
ORDER BY position;
```

The database schema guide (`docs/database-schema.md`) documents the two fields and this query.

## Tests

### Unit (`internal/processing/quality`, table-driven, no DB)

One case per rule, triggering and not triggering at the boundary: `min_chars`, `min_tokens`, `alpha_ratio`, `numeric_only` ("2024-01-05", "10:45 AM", "12 / 03 / 2024", "lundi 5 mars 2024" rejected; "5 apples" kept; a long table body such as several rows of "Jan 2024 | 1,234 | 5,678 | 12.5%" kept, only flagged by `alpha_ratio`), `repeated` ("Page 3 of 12" ×3 rejected, ×2 kept, a long repeated paragraph kept), `stopword_ratio` (EN and FR), `ocr_short_tokens`, `ocr_mixed_tokens`. Plus:

- sole short chunk: a version's only chunk "A Software Factory Circa 2022" is flagged; "Ö i" is rejected; the same caption alongside other chunks is rejected; the exception turned off with `0`;
- heading stripping: a long heading over a two-word body is rejected; a heading that doesn't match the first line is not stripped;
- several failing rules on one chunk all appear in order, and the verdict is the most severe;
- `Enabled=false` and each rule's "off" value;
- determinism: the same input run twice gives deeply equal output, and shuffling *other* chunks doesn't change a non-repetition verdict.

### Quality phase (`internal/processing/quality/phase_test.go`, existing DB test harness)

A version is seeded with chunks of real paragraphs, footers, a timestamp, an OCR fragment and a stopword-heavy chunk, all with `quality` NULL. Assertions: after `Run`, `quality` / `quality_reasons` (rule, value, threshold) match on every chunk and positions are untouched. A rerun gives identical rows. A rerun with stricter settings rejects an already-embedded chunk and clears its embedding. A version with no chunks, and one with every chunk rejected, both succeed.

### Pipeline (`internal/worker`, existing phase and topology tests)

The phase order is deduplication → conversion → quality → embedding. A version moves through all four and completes. A failure in the quality phase is retried and recorded on the `quality` phase. The topology declares the quality queues.

### Embedding (`embedding/embedding_test.go`)

Rejected chunks and chunks not assessed yet (NULL) are never sent to the embedder and keep a NULL embedding. Flagged and accepted chunks are embedded.

### Search improvement use cases (`internal/modules/search/search_api_test.go` plus a new `internal/modules/search/quality_test.go`)

These use the existing fake embedder, which maps text to fixed vectors, so the "junk is near the query" situation is reproduced exactly. Each case builds the same version twice and runs the same query on both. The first copy is stored as it would be without the filter: every chunk `accepted` and embedded. The second copy has the verdicts the quality phase gives, which `quality.Assess` with default settings computes, so the tests exercise the real rules:

1. **Footer outranks content**: a footer "Page 0 of 0" repeated on every page has the vector closest to the query. Without the filter it is hit #1 (and fills several of the top 5). With the filter, the top hits are the real passages, and no footer appears.
2. **Timestamp noise**: an isolated "2024-01-05 10:45" chunk that is nearest to the query. With the filter, it is gone and the relevant paragraph is #1.
3. **`groupBy=version`**: a version whose best chunk is junk is represented by its best *real* chunk, so its rank among versions reflects its content.
4. **Flagged stays searchable**: a stopword-heavy but relevant chunk is still returned.
5. **Precision at k**: a fixture bucket with labelled relevant chunks. The test computes precision@5 over a fixed query set without and with the filter, and asserts it improves (and logs both numbers).
6. **Safety net**: a chunk marked `rejected`, or not assessed yet, but given an embedding by hand is never returned.
7. **Tables stay searchable**: a number-heavy table chunk nearest to the query is still returned (flagged, not rejected), while a short timestamp chunk in the same version is not.

8. **Owner's real case (recorded vectors)**: `internal/modules/search/testdata/meeting_case.json` holds the query `meeting` and these chunks with their vectors, recorded once from the Compose embeddings server (like the docling fixtures, with a README telling how to re-record):
   - "Please wait until a meeting host brings you into the call" (relevant)
   - "Ö i"
   - "A Software Factory Circa 2022"
   - the generic French CRM lines ("Historique des leads…", "Contact Data / Démographique…")
   - one generic spec paragraph

   **No personal data** goes into the fixture: no names, emails, phone numbers or CV text. The test uses a fake embedder that returns the recorded vectors for the recorded texts. Assertions:
   - without the filter and cutoff, "Ö i" is #2;
   - with the quality verdicts, "Ö i" is gone and the caption is still present (flagged);
   - with `minScore=0.6`, only the relevant chunk is returned, and `stats.belowMinScore` matches.
9. **Empty-result notices**: an object whose newest completed version has no chunks while an older one does gives `current_versions_have_no_text`; a cutoff that removes everything gives `all_below_min_score`; an empty bucket gives `no_searchable_versions`.
10. **Response shape**: `query`, `params` (with defaults), `count`, `stats`, and `chunk.quality` with reasons for a flagged hit. Existing fields are unchanged. The `minScore` parameter is parsed and validated (`params_test.go`).

### Config (`internal/config/config_test.go`)

Defaults, overrides, and each invalid value (negative, ratio > 1, unparsable) producing a startup error, for both the `CHUNK_QUALITY_*` worker settings and `SEARCH_MIN_SCORE`.

## Left to the builder

- The exact stopword lists (common function words; keep them short and fixed).
- How the fixtures in the search tests are laid out, and their helper functions.
- Log field names.

## Implementation notes

Decisions made while building, which refine the design above:

- **CJK text.** Each Han, Hiragana, Katakana or Hangul character is its own token, counts as 3 meaningful characters for `min_chars`, and is never an OCR "short token". A run of CJK characters counts as one word per 2 characters for the sole-chunk exception. So a 14-character Chinese sentence is accepted, a 4-character CJK caption alone in its version is flagged, and a single character is rejected. Thai, Lao, Khmer and Myanmar (no spaces, not CJK) are not handled yet: a sentence becomes one token and fails `min_tokens`.
- **`numeric_only`** also requires at least one digit in the body.
- **Sole-chunk exception** applies only when the reject came from `min_chars` and/or `min_tokens`, and not when `numeric_only`, `repeated` or an OCR rule also fired.
- **`minScore=0`** keeps every hit, including negative similarities. `NaN` is rejected for `minScore`, `SEARCH_MIN_SCORE` and every `CHUNK_QUALITY_*` ratio.
- **Default `minScore` in code** is 0 (`search.Deps.MinScore`). The 0.6 default comes from `SEARCH_MIN_SCORE` in config.
- **Response notice** is `null` when results are empty for a reason none of the three codes describes.
- **Existing databases** keep working: chunks without a verdict are simply not searched. The README's "Re-running the quality phase" puts completed versions back on the `quality` phase without calling docling again. The same procedure applies changed thresholds to existing documents, which the design listed as future work for a dedicated command.
- **Known costs (deferred):**
  - The quality phase writes one `UPDATE` per distinct (verdict, reasons) group, and each group is batched in 500 ids.
  - The scope query behind `stats` and `notice` runs on every search.

