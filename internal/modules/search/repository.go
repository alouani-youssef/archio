package search

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"archio/internal/chunkquality"
	"archio/internal/textindex"
	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
)

// Hit is one search result: a chunk of a completed version.
type Hit struct {
	Rank  int
	Score float64 // cosine similarity
	// LexicalScore is the BM25 score normalised by the pool's best (0 to 1);
	// RerankScore fuses it with Score and orders the results.
	LexicalScore     float64
	RerankScore      float64
	ChunkID          int
	VersionID        uuid.UUID
	ChunkPosition    int
	Content          string
	Headings         []string
	Pages            []int
	ContentType      string
	VersionCreatedAt time.Time
	ObjectKey        string
	AlsoAt           []string
	Metadata         map[string]any
	Quality          chunkquality.Verdict
	QualityReasons   []chunkquality.Reason
}

// repository runs the search SQL on the raw pool: pgvector ordering,
// DISTINCT ON and CTEs are beyond Ent's query builder.
type repository struct {
	db *sql.DB
	// tune, when set (tests only), returns extra SET LOCAL statements run
	// before the approximate query (exact=false) or its exact re-run.
	tune func(exact bool) []string
	// afterPool, when set (tests only), runs after the pool query.
	afterPool func()
}

// args collects positional parameters. Only placeholders ($n) are ever
// formatted into SQL; every value travels as a parameter.
type args []any

func (a *args) add(v any) string {
	*a = append(*a, v)
	return "$" + strconv.Itoa(len(*a))
}

// Fixed SQL fragments. $1 is always the API key's bucket and $2 the query vector.
const (
	// candidates: one row per (object, source version). An object's version
	// qualifies when it is completed, or skipped as a duplicate of a
	// completed version in the same bucket; the duplicate is searched
	// through the original's chunks (source_version). direct marks a source
	// owned by the object itself.
	candidatesSQL = `candidates AS (
	SELECT %s
	       o.identifier AS object_key,
	       CASE WHEN vp.status = 'completed' THEN ov.id ELSE dv.id END AS source_version,
	       (vp.status = 'completed' OR dv.object_versions = o.id) AS direct
	FROM objects o
	JOIN object_versions ov ON ov.object_versions = o.id
	JOIN version_processing vp ON vp.object_version_processing = ov.id
	LEFT JOIN object_versions dv ON dv.id = vp.object_version_duplicates
	LEFT JOIN objects dobj ON dobj.id = dv.object_versions
	LEFT JOIN version_processing dvp ON dvp.object_version_processing = dv.id
	WHERE o.bucket_objects = $1
	  AND (vp.status = 'completed'
	       OR (vp.status = 'skipped' AND vp.skip_reason = 'duplicate'
	           AND dvp.status = 'completed' AND dobj.bucket_objects = $1))
	%s
)`
	// The default scope keeps each object's newest qualifying version.
	newestOnlySelect = `DISTINCT ON (o.id)`
	newestOnlyOrder  = `ORDER BY o.id, ov.created_at DESC, ov.id DESC`

	// sources: one row per searched version. The key of an object owning the
	// version comes first, then the remaining keys in order.
	sourcesSQL = `keyed AS (
	SELECT source_version, object_key, bool_or(direct) AS direct
	FROM candidates
	GROUP BY source_version, object_key
),
sources AS (
	SELECT source_version, keys->>0 AS primary_key, keys - 0 AS also_at
	FROM (
		SELECT source_version, jsonb_agg(object_key ORDER BY direct DESC, object_key) AS keys
		FROM keyed
		GROUP BY source_version
	) k
)`

	// hitColumns is the lean pool row: content and the other display fields
	// are loaded (detailsSQL) for the final hits only.
	hitColumns = `c.id, c.position, ov.id AS version_id, s.primary_key, s.also_at, c.term_count,
	       c.embedding <=> $2 AS distance`

	// Only searchable (accepted or flagged) chunks of completed versions are
	// ever returned. Rejected chunks have no embedding anyway; the quality
	// check is a safety net.
	hitFrom = `FROM chunks c
	JOIN sources s ON s.source_version = c.object_version_chunks
	JOIN object_versions ov ON ov.id = c.object_version_chunks
	JOIN version_processing cvp ON cvp.object_version_processing = ov.id
	WHERE c.embedding IS NOT NULL AND cvp.status = 'completed'
	  AND c.quality IN ('accepted', 'flagged')`

	outerSelect = `SELECT id, position, version_id, primary_key, also_at, term_count, distance
FROM hits`
)

// buildFilters returns the content-type and metadata conditions on the
// version aliased ov, adding their values to a.
func buildFilters(a *args, p Params) string {
	var filters strings.Builder
	if len(p.ContentTypes) > 0 {
		fmt.Fprintf(&filters, "\n\t  AND lower(ov.content_type) = ANY(%s::text[])", a.add(p.ContentTypes))
	}
	for _, f := range p.Meta {
		filters.WriteString("\n\t  AND EXISTS (SELECT 1 FROM meta_data m WHERE m.object_version_metadata = ov.id")
		fmt.Fprintf(&filters, " AND m.property_iri = %s AND ", a.add(metaProps[f.Prop]))
		if numericProps[f.Prop] {
			// Non-numeric stored values never match instead of failing the cast.
			const num = `(CASE WHEN jsonb_typeof(m.value->'value') = 'number' THEN (m.value->>'value')::numeric END)`
			switch f.Op {
			case "gte":
				fmt.Fprintf(&filters, "%s >= %s::text::numeric", num, a.add(f.Values[0]))
			case "lte":
				fmt.Fprintf(&filters, "%s <= %s::text::numeric", num, a.add(f.Values[0]))
			default: // eq, in
				fmt.Fprintf(&filters, "%s = ANY(%s::text[]::numeric[])", num, a.add(f.Values))
			}
		} else { // eq, in; ParseParams allows nothing else on text properties
			fmt.Fprintf(&filters, "m.value->>'value' = ANY(%s::text[])", a.add(f.Values))
		}
		filters.WriteString(")")
	}
	return filters.String()
}

// withSQL is the candidates and sources CTEs for the scope (every finished
// version, or each object's current one), followed by a comma.
func withSQL(allVersions bool) string {
	sel, order := newestOnlySelect, newestOnlyOrder
	if allVersions {
		sel, order = "", ""
	}
	return "WITH " + fmt.Sprintf(candidatesSQL, sel, order) + ",\n" + sourcesSQL + ",\n"
}

// buildQuery returns the search SQL for a pool of up to pool candidates
// (chunks, or versions in version mode) and its parameters.
func buildQuery(bucketID int, p Params, vec []float32, pool int) (string, []any) {
	a := args{}
	a.add(bucketID)
	a.add(pgvector.NewVector(vec))
	filters := buildFilters(&a, p)
	with := withSQL(p.AllVersions)

	var q string
	if p.GroupBy == groupByVersion {
		// One hit per version, its best chunk; then the best versions.
		q = with + `hits AS (
	SELECT DISTINCT ON (c.object_version_chunks) ` + hitColumns + `
	` + hitFrom + filters + `
	ORDER BY c.object_version_chunks, c.embedding <=> $2, c.position
)
` + outerSelect + `
ORDER BY distance, version_id, position
LIMIT ` + a.add(pool)
	} else {
		// MATERIALIZED keeps the index-ordered LIMIT inside; relaxed_order
		// iterative scans may return near-sorted rows, so re-sort outside.
		// The inner ORDER BY must stay the bare distance: any extra sort key
		// (even a tie-break) stops PostgreSQL from using the HNSW index.
		q = with + `hits AS MATERIALIZED (
	SELECT ` + hitColumns + `
	` + hitFrom + filters + `
	ORDER BY c.embedding <=> $2
	LIMIT ` + a.add(pool) + `
)
` + outerSelect + `
ORDER BY distance, version_id, position`
	}
	return q, a
}

const metadataSQL = `SELECT object_version_metadata, property_iri, value
FROM meta_data
WHERE object_version_metadata = ANY($1::text[]::uuid[]) AND property_iri = ANY($2::text[])
ORDER BY id`

// Scope describes what a search looked at, to explain short results.
type Scope struct {
	// VersionsSearched is the number of versions in scope that pass the
	// request's filters.
	VersionsSearched int
	// HaveText reports whether any of them has a searchable chunk.
	HaveText bool
	// OlderHaveText reports, when only current versions were searched and
	// none has text, whether some finished version in scope does.
	OlderHaveText bool
}

// searchableChunk is true for a source version with a searchable chunk.
const searchableChunk = `EXISTS (SELECT 1 FROM chunks c WHERE c.object_version_chunks = s.source_version
	  AND c.embedding IS NOT NULL AND c.quality IN ('accepted', 'flagged'))`

// buildScopeQuery counts the versions in scope that pass the filters and
// whether any has a searchable chunk.
func buildScopeQuery(bucketID int, p Params) (string, []any) {
	a := args{}
	a.add(bucketID)
	filters := buildFilters(&a, p)
	return withSQL(p.AllVersions) + `scoped AS (
	SELECT s.source_version FROM sources s
	JOIN object_versions ov ON ov.id = s.source_version
	WHERE TRUE` + filters + `
)
SELECT count(*), COALESCE(bool_or(` + strings.ReplaceAll(searchableChunk, "s.source_version", "scoped.source_version") + `), false)
FROM scoped`, a
}

func scopeOf(ctx context.Context, tx *sql.Tx, bucketID int, p Params) (int, bool, error) {
	q, qargs := buildScopeQuery(bucketID, p)
	var n int
	var text bool
	if err := tx.QueryRowContext(ctx, q, qargs...).Scan(&n, &text); err != nil {
		return 0, false, fmt.Errorf("search: scope: %w", err)
	}
	return n, text, nil
}

// pickFunc chooses the final hits from the candidate pool, given the
// bucket's lexical stats (empty when no terms were requested).
type pickFunc func(cands []candidate, stats textindex.Stats) []Hit

// hitsOf returns the candidates' hits in pool order.
func hitsOf(cands []candidate) []Hit {
	hits := make([]Hit, len(cands))
	for i, c := range cands {
		hits[i] = c.hit
	}
	return hits
}

// search runs the query for the bucket of the caller's key in one
// read-only REPEATABLE READ transaction, so the scope, the candidate pool,
// the lexical counts and the details all come from one snapshot. It fetches
// a pool of up to pool candidates, loads their frequencies for terms and the
// bucket's stats (when terms is not empty), lets pick choose the final hits
// and fills in their content and metadata.
func (r *repository) search(ctx context.Context, bucketID int, p Params, vec []float32, pool int, terms []string, pick pickFunc) ([]Hit, Scope, error) {
	var scope Scope
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, scope, fmt.Errorf("search: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if scope.VersionsSearched, scope.HaveText, err = scopeOf(ctx, tx, bucketID, p); err != nil {
		return nil, scope, err
	}
	if !p.AllVersions && !scope.HaveText && scope.VersionsSearched > 0 {
		all := p
		all.AllVersions = true
		if _, scope.OlderHaveText, err = scopeOf(ctx, tx, bucketID, all); err != nil {
			return nil, scope, err
		}
	}

	if _, err := tx.ExecContext(ctx, "SET LOCAL hnsw.iterative_scan = relaxed_order"); err != nil {
		return nil, scope, fmt.Errorf("search: set iterative scan: %w", err)
	}
	if err := r.applyTune(ctx, tx, false); err != nil {
		return nil, scope, err
	}

	q, qargs := buildQuery(bucketID, p, vec, pool)
	cands, err := queryPool(ctx, tx, q, qargs)
	if err != nil {
		return nil, scope, err
	}
	// The HNSW scan is approximate: with a selective filter on a large table
	// it can stop before finding pool matches although more exist. A short
	// chunk-mode pool is therefore re-run once without index scans, which is
	// exact (and cheap when few chunks match). Version mode never takes the
	// HNSW path (it orders by version first).
	if p.GroupBy == groupByChunk && len(cands) < pool {
		if _, err := tx.ExecContext(ctx, "SET LOCAL enable_indexscan = off"); err != nil {
			return nil, scope, fmt.Errorf("search: disable index scan: %w", err)
		}
		if err := r.applyTune(ctx, tx, true); err != nil {
			return nil, scope, err
		}
		if cands, err = queryPool(ctx, tx, q, qargs); err != nil {
			return nil, scope, err
		}
	}
	if r.afterPool != nil {
		r.afterPool()
	}

	stats := textindex.Stats{DF: map[string]int{}}
	if len(terms) > 0 && len(cands) > 0 {
		ids := make([]int, len(cands))
		for i, c := range cands {
			ids[i] = c.hit.ChunkID
		}
		docs, err := textindex.LoadDocs(ctx, tx, ids, terms)
		if err != nil {
			return nil, scope, err
		}
		for i := range cands {
			cands[i].doc.TF = docs[cands[i].hit.ChunkID]
		}
		if stats, err = textindex.LoadStats(ctx, tx, bucketID, terms); err != nil {
			return nil, scope, err
		}
	}

	hits := pick(cands, stats)
	if err := loadDetails(ctx, tx, hits); err != nil {
		return nil, scope, err
	}
	if err := loadMetadata(ctx, tx, hits); err != nil {
		return nil, scope, err
	}
	if err := tx.Commit(); err != nil {
		return nil, scope, fmt.Errorf("search: commit: %w", err)
	}
	return hits, scope, nil
}

// queryPool runs the pool SQL and scans its lean rows, ranked by distance.
func queryPool(ctx context.Context, tx *sql.Tx, q string, qargs []any) ([]candidate, error) {
	rows, err := tx.QueryContext(ctx, q, qargs...)
	if err != nil {
		return nil, fmt.Errorf("search: query: %w", err)
	}
	cands := []candidate{}
	for rows.Next() {
		var (
			h         Hit
			alsoAt    []byte
			termCount sql.NullInt64
			distance  float64
		)
		if err := rows.Scan(&h.ChunkID, &h.ChunkPosition, &h.VersionID, &h.ObjectKey, &alsoAt, &termCount, &distance); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("search: scan: %w", err)
		}
		if err := unmarshalNullable(alsoAt, &h.AlsoAt); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("search: also_at: %w", err)
		}
		if len(h.AlsoAt) == 0 {
			h.AlsoAt = nil
		}
		h.Rank = len(cands) + 1
		h.Score = math.Round((1-distance)*1e6) / 1e6
		h.RerankScore = h.Score
		h.Metadata = map[string]any{}
		// A chunk not yet indexed (NULL term_count) has length 0 and no terms.
		cands = append(cands, candidate{hit: h, doc: textindex.Doc{Len: int(termCount.Int64)}})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("search: close rows: %w", err)
	}
	return cands, nil
}

const detailsSQL = `SELECT c.id, c.content, c.headings, c.pages, ov.content_type, ov.created_at, c.quality, c.quality_reasons
FROM chunks c JOIN object_versions ov ON ov.id = c.object_version_chunks
WHERE c.id = ANY($1::bigint[])`

// loadDetails fills each hit's content, headings, pages, version fields and
// quality from its chunk, in one query.
func loadDetails(ctx context.Context, tx *sql.Tx, hits []Hit) error {
	if len(hits) == 0 {
		return nil
	}
	byID := make(map[int]int, len(hits))
	ids := make([]int64, len(hits))
	for i, h := range hits {
		byID[h.ChunkID] = i
		ids[i] = int64(h.ChunkID)
	}
	rows, err := tx.QueryContext(ctx, detailsSQL, ids)
	if err != nil {
		return fmt.Errorf("search: details: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			id              int
			headings, pages []byte
			quality         sql.NullString
			reasons         []byte
			d               Hit
		)
		if err := rows.Scan(&id, &d.Content, &headings, &pages, &d.ContentType, &d.VersionCreatedAt, &quality, &reasons); err != nil {
			return fmt.Errorf("search: scan details: %w", err)
		}
		h := &hits[byID[id]]
		h.Content, h.ContentType, h.VersionCreatedAt = d.Content, d.ContentType, d.VersionCreatedAt
		if err := unmarshalNullable(headings, &h.Headings); err != nil {
			return fmt.Errorf("search: headings: %w", err)
		}
		if err := unmarshalNullable(pages, &h.Pages); err != nil {
			return fmt.Errorf("search: pages: %w", err)
		}
		h.Quality = chunkquality.Verdict(quality.String)
		if err := unmarshalNullable(reasons, &h.QualityReasons); err != nil {
			return fmt.Errorf("search: quality_reasons: %w", err)
		}
		if h.QualityReasons == nil {
			h.QualityReasons = []chunkquality.Reason{}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("search: details rows: %w", err)
	}
	return nil
}

// loadMetadata fills each hit's metadata from its (chunks') version in one query.
func loadMetadata(ctx context.Context, tx *sql.Tx, hits []Hit) error {
	if len(hits) == 0 {
		return nil
	}
	byVersion := map[uuid.UUID][]int{}
	ids := []string{}
	for i, h := range hits {
		if _, seen := byVersion[h.VersionID]; !seen {
			ids = append(ids, h.VersionID.String())
		}
		byVersion[h.VersionID] = append(byVersion[h.VersionID], i)
	}
	short := make(map[string]string, len(metaProps))
	iris := make([]string, 0, len(metaProps))
	for name, iri := range metaProps {
		short[iri] = name
		iris = append(iris, iri)
	}
	rows, err := tx.QueryContext(ctx, metadataSQL, ids, iris)
	if err != nil {
		return fmt.Errorf("search: metadata: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			vid   uuid.UUID
			iri   string
			value []byte
		)
		if err := rows.Scan(&vid, &iri, &value); err != nil {
			return fmt.Errorf("search: scan metadata: %w", err)
		}
		var wrapped struct {
			Value any `json:"value"`
		}
		if len(value) > 0 {
			d := json.NewDecoder(bytes.NewReader(value))
			d.UseNumber()
			if err := d.Decode(&wrapped); err != nil {
				return fmt.Errorf("search: decode metadata: %w", err)
			}
		}
		if wrapped.Value == nil {
			continue
		}
		for _, i := range byVersion[vid] {
			hits[i].Metadata[short[iri]] = wrapped.Value
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("search: metadata rows: %w", err)
	}
	return nil
}

func (r *repository) applyTune(ctx context.Context, tx *sql.Tx, exact bool) error {
	if r.tune == nil {
		return nil
	}
	for _, stmt := range r.tune(exact) {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("search: tune: %w", err)
		}
	}
	return nil
}

func unmarshalNullable(b []byte, v any) error {
	if len(b) == 0 {
		return nil
	}
	return json.Unmarshal(b, v)
}
