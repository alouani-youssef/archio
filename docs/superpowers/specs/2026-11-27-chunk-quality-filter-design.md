# Chunk Quality Filter Design

## Intent

Docling's hybrid chunker produces some chunks that carry no useful content: page numbers ("Page 3 of 12"), isolated dates and timestamps, repeated headers and footers, table debris, and broken OCR output. Today the conversion phase keeps every non-blank chunk (`internal/processing/docling/conversion.go`), the embedding phase embeds them all, and `GET /v1/search` can return any of them. A short junk chunk often sits close to many queries in embedding space, so it can outrank real passages.

**The goal is to keep low-quality chunks out of search results.** We do this with a deterministic, rule-based filter: the same chunks and the same settings always give the same verdicts. Every rejected or flagged chunk is kept in the database together with the reasons it failed, so the rules can be checked and tuned with evidence.

## Goals

- A pure Go package `internal/processing/quality` (no I/O) that assesses all chunks of one version together and returns a verdict and reasons for each chunk.
- Verdicts: `accepted`, `flagged`, `rejected`.
  - **rejected**: stored, never embedded, never returned by search.
  - **flagged**: stored, embedded and searchable; the reasons are recorded so they can be reviewed. *(Owner's call: flagged stays searchable, because soft signals have false positives on tables, code and short clauses.)*
  - **accepted**: unchanged from today's behaviour.
- Reasons are stored on every non-accepted chunk as structured data: rule, measured value and threshold.
- Every threshold is configurable through `CHUNK_QUALITY_*` worker environment variables, with defaults and startup validation. The filter can be turned off completely.
- Number-heavy tables are not rejected (see Anti-goals).
- Tests that show the effect on search: with the filter, junk chunks no longer show up in or outrank real results for queries that previously hit them.

## Non-goals

- Rescoring existing chunks without converting again. A changed threshold applies to versions converted after the change.
- Model-based or language-detection-based quality scoring.
- Exposing verdicts or reasons over the HTTP API (they live in the database; see "Inspecting").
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

Within B, the filter runs **inside the conversion phase** rather than as a new pipeline phase: only conversion holds all of a version's chunks at once (needed for repetition), and a new phase would add an enum value, queues and topology for no gain now.

## Design

### Schema (`internal/ent/schema/chunk.go`)

New fields on `Chunk`:

- `quality` — enum `accepted | flagged | rejected`, default `accepted`.
- `quality_reasons` — JSON `[]QualityReason`, optional, empty for accepted chunks.

```go
type QualityReason struct {
    Rule      string  `json:"rule"`      // e.g. "min_chars"
    Verdict   string  `json:"verdict"`   // "rejected" | "flagged"
    Value     float64 `json:"value"`     // the measured value
    Threshold float64 `json:"threshold"` // the setting it was compared to
}
```

All failing rules are recorded, not only the first. The chunk verdict is the most severe one (`rejected` > `flagged` > `accepted`). An index on `(quality)` is not needed. Search filters on `embedding IS NOT NULL` already, plus the safety net below.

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

A threshold of `0` turns a minimum rule off. Values are parsed in `internal/config` (`WorkerConfig.ChunkQuality`) and validated in `ValidateWorker` (out-of-range or unparsable → startup error, like `EMBEDDINGS_BATCH`). `.env.example` and the README configuration tables are updated. The package takes a `quality.Config` struct, and `quality.DefaultConfig()` returns the defaults so tests and the config loader share them.

### Package API

```go
package quality

type Input struct { Text string; Headings []string }
type Assessment struct { Verdict Verdict; Reasons []Reason }

func Assess(cfg Config, chunks []Input) []Assessment // len(out) == len(chunks), same order
```

### Pipeline changes

- **Conversion** (`internal/processing/docling/conversion.go`): after the existing NUL stripping and blank-chunk removal, call `quality.Assess` on the chunk list and set `quality` and `quality_reasons` on each create. `Conversion` gets the `quality.Config` through `NewConversion`. It also logs one line per version with counts per verdict (`accepted`, `flagged`, `rejected`).
- **Embedding** (`internal/processing/embedding/embedding.go`): the pending query adds `chunk.QualityNEQ(chunk.QualityRejected)`. Rejected chunks keep `embedding = NULL`.
- **Search** (`internal/modules/search/repository.go`, `hitFrom`): add `AND c.quality <> 'rejected'`. This is a safety net; rejected chunks have no embedding already. It is a cheap check on the joined row and does not affect HNSW index use.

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

- heading stripping: a long heading over a two-word body is rejected; a heading that doesn't match the first line is not stripped;
- several failing rules on one chunk all appear in order, and the verdict is the most severe;
- `Enabled=false` and each rule's "off" value;
- determinism: the same input run twice gives deeply equal output, and shuffling *other* chunks doesn't change a non-repetition verdict.

### Conversion (`docling/conversion_test.go`, existing DB test harness)

A fake converter returns a mixed set of real paragraphs, footers, a timestamp, an OCR fragment and a stopword-heavy chunk. Assertions: all chunks are stored with contiguous positions, and `quality` / `quality_reasons` (rule, value, threshold) match. A rerun replaces them identically. With all chunks rejected, the phase succeeds.

### Embedding (`embedding/embedding_test.go`)

Rejected chunks are never sent to the embedder and keep a NULL embedding. Flagged and accepted chunks are embedded.

### Search improvement use cases (`internal/modules/search/search_api_test.go` plus a new `internal/modules/search/quality_test.go`)

These use the existing fake embedder, which maps text to fixed vectors, so the "junk is near the query" situation is reproduced exactly. Each case builds the same version twice, once as it would be stored without the filter (all chunks `accepted` and embedded) and once with the filter, then runs the same query:

1. **Footer outranks content**: a footer "Page 0 of 0" repeated on every page has the vector closest to the query. Without the filter it is hit #1 (and fills several of the top 5). With the filter, the top hits are the real passages, and no footer appears.
2. **Timestamp noise**: an isolated "2024-01-05 10:45" chunk that is nearest to the query. With the filter, it is gone and the relevant paragraph is #1.
3. **`groupBy=version`**: a version whose best chunk is junk is represented by its best *real* chunk, so its rank among versions reflects its content.
4. **Flagged stays searchable**: a stopword-heavy but relevant chunk is still returned.
5. **Precision at k**: a fixture bucket with labelled relevant chunks. The test computes precision@5 over a fixed query set without and with the filter, and asserts it improves (and logs both numbers).
6. **Safety net**: a chunk marked `rejected` but given an embedding by hand is never returned.
7. **Tables stay searchable**: a number-heavy table chunk nearest to the query is still returned (flagged, not rejected), while a short timestamp chunk in the same version is not.

### Config (`internal/config/config_test.go`)

Defaults, overrides, and each invalid value (negative, ratio > 1, unparsable) producing a startup error.

## Left to the builder

- The exact stopword lists (common function words; keep them short and fixed).
- How the fixtures in the search tests are laid out, and their helper functions.
- Log field names.
