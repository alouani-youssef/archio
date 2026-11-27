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
	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"
)

// Hit is one search result: a chunk of a completed version.
type Hit struct {
	Rank             int
	Score            float64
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
}

// args collects positional parameters. Only placeholders ($n) are ever
// formatted into SQL; every value travels as a parameter.
type args []any

func (a *args) add(v any) string {
	*a = append(*a, v)
	return "$" + strconv.Itoa(len(*a))
}

// Fixed SQL fragments. $1 is always the search key's bucket and $2 the query vector.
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

	hitColumns = `c.position, c.content, c.headings, c.pages, ov.id AS version_id, ov.content_type,
	       ov.created_at, s.primary_key, s.also_at, c.embedding <=> $2 AS distance,
	       c.quality, c.quality_reasons`

	// Only searchable (accepted or flagged) chunks of completed versions are
	// ever returned. Rejected chunks have no embedding anyway; the quality
	// check is a safety net.
	hitFrom = `FROM chunks c
	JOIN sources s ON s.source_version = c.object_version_chunks
	JOIN object_versions ov ON ov.id = c.object_version_chunks
	JOIN version_processing cvp ON cvp.object_version_processing = ov.id
	WHERE c.embedding IS NOT NULL AND cvp.status = 'completed'
	  AND c.quality IN ('accepted', 'flagged')`

	outerSelect = `SELECT position, content, headings, pages, version_id, content_type, created_at,
       primary_key, also_at, distance, quality, quality_reasons
FROM hits`
)

// buildQuery returns the search SQL and its parameters.
func buildQuery(bucketID int, p Params, vec []float32) (string, []any) {
	a := args{}
	a.add(bucketID)
	a.add(pgvector.NewVector(vec))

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

	sel, order := newestOnlySelect, newestOnlyOrder
	if p.AllVersions {
		sel, order = "", ""
	}
	with := "WITH " + fmt.Sprintf(candidatesSQL, sel, order) + ",\n" + sourcesSQL + ",\n"

	var q string
	if p.GroupBy == groupByVersion {
		// One hit per version, its best chunk; then the best versions.
		q = with + `hits AS (
	SELECT DISTINCT ON (c.object_version_chunks) ` + hitColumns + `
	` + hitFrom + filters.String() + `
	ORDER BY c.object_version_chunks, c.embedding <=> $2, c.position
)
` + outerSelect + `
ORDER BY distance, version_id, position
LIMIT ` + a.add(p.Limit)
	} else {
		// MATERIALIZED keeps the index-ordered LIMIT inside; relaxed_order
		// iterative scans may return near-sorted rows, so re-sort outside.
		// The inner ORDER BY must stay the bare distance: any extra sort key
		// (even a tie-break) stops PostgreSQL from using the HNSW index.
		q = with + `hits AS MATERIALIZED (
	SELECT ` + hitColumns + `
	` + hitFrom + filters.String() + `
	ORDER BY c.embedding <=> $2
	LIMIT ` + a.add(p.Limit) + `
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

// search runs the query for the bucket of the caller's search key.
func (r *repository) search(ctx context.Context, bucketID int, p Params, vec []float32) ([]Hit, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("search: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "SET LOCAL hnsw.iterative_scan = relaxed_order"); err != nil {
		return nil, fmt.Errorf("search: set iterative scan: %w", err)
	}
	if err := r.applyTune(ctx, tx, false); err != nil {
		return nil, err
	}

	q, qargs := buildQuery(bucketID, p, vec)
	hits, err := queryHits(ctx, tx, q, qargs)
	if err != nil {
		return nil, err
	}
	// The HNSW scan is approximate: with a selective filter on a large table
	// it can stop before finding limit matches although more exist. A short
	// chunk-mode result is therefore re-run once without index scans, which
	// is exact (and cheap when few chunks match). Version mode never takes
	// the HNSW path (it orders by version first).
	if p.GroupBy == groupByChunk && len(hits) < p.Limit {
		if _, err := tx.ExecContext(ctx, "SET LOCAL enable_indexscan = off"); err != nil {
			return nil, fmt.Errorf("search: disable index scan: %w", err)
		}
		if err := r.applyTune(ctx, tx, true); err != nil {
			return nil, err
		}
		if hits, err = queryHits(ctx, tx, q, qargs); err != nil {
			return nil, err
		}
	}

	if err := loadMetadata(ctx, tx, hits); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("search: commit: %w", err)
	}
	return hits, nil
}

// queryHits runs the search SQL and scans its rows, ranked in order.
func queryHits(ctx context.Context, tx *sql.Tx, q string, qargs []any) ([]Hit, error) {
	rows, err := tx.QueryContext(ctx, q, qargs...)
	if err != nil {
		return nil, fmt.Errorf("search: query: %w", err)
	}
	hits := []Hit{}
	for rows.Next() {
		var (
			h                       Hit
			headings, pages, alsoAt []byte
			distance                float64
			quality                 sql.NullString
			reasons                 []byte
		)
		if err := rows.Scan(&h.ChunkPosition, &h.Content, &headings, &pages, &h.VersionID, &h.ContentType,
			&h.VersionCreatedAt, &h.ObjectKey, &alsoAt, &distance, &quality, &reasons); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("search: scan: %w", err)
		}
		if err := unmarshalNullable(headings, &h.Headings); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("search: headings: %w", err)
		}
		if err := unmarshalNullable(pages, &h.Pages); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("search: pages: %w", err)
		}
		if err := unmarshalNullable(alsoAt, &h.AlsoAt); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("search: also_at: %w", err)
		}
		h.Quality = chunkquality.Verdict(quality.String)
		if err := unmarshalNullable(reasons, &h.QualityReasons); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("search: quality_reasons: %w", err)
		}
		if h.QualityReasons == nil {
			h.QualityReasons = []chunkquality.Reason{}
		}
		if len(h.AlsoAt) == 0 {
			h.AlsoAt = nil
		}
		h.Rank = len(hits) + 1
		h.Score = math.Round((1-distance)*1e6) / 1e6
		h.Metadata = map[string]any{}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("search: close rows: %w", err)
	}
	return hits, nil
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
