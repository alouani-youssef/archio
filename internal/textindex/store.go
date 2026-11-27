package textindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
)

// DB runs raw SQL; *ent.Client, *ent.Tx (sql/execquery) and *sql.Tx satisfy it.
// Index and Unindex must run inside a transaction: the bucket lock they take
// is held until it ends.
type DB interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Chunk is a searchable chunk to index.
type Chunk struct {
	ID      int
	Content string
}

// lockClass namespaces the per-bucket advisory lock that serialises count
// updates within a bucket (and so prevents upsert deadlocks).
const lockClass = 4207

// insertBatch bounds the rows per unnest insert.
const insertBatch = 5000

func lock(ctx context.Context, db DB, bucketID int) error {
	if _, err := db.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, $2)`, lockClass, bucketID); err != nil {
		return fmt.Errorf("textindex: lock bucket %d: %w", bucketID, err)
	}
	return nil
}

// Index adds the counts of chunks, which must not be indexed yet (call
// Unindex on their version first), to the bucket: their chunk_terms and
// term_count, the bucket's document frequencies and totals.
func Index(ctx context.Context, db DB, bucketID int, chunks []Chunk) error {
	if err := lock(ctx, db, bucketID); err != nil {
		return err
	}
	if len(chunks) == 0 {
		return nil
	}
	var (
		ctChunk []int64
		ctTerm  []string
		ctTF    []int64
		ids     = make([]int64, len(chunks))
		lens    = make([]int64, len(chunks))
		df      = map[string]int64{}
		total   int64
	)
	for i, c := range chunks {
		terms := Terms(c.Content)
		ids[i], lens[i] = int64(c.ID), int64(len(terms))
		total += int64(len(terms))
		counts := Count(terms)
		keys := make([]string, 0, len(counts))
		for t := range counts {
			keys = append(keys, t)
		}
		sort.Strings(keys)
		for _, t := range keys {
			ctChunk, ctTerm, ctTF = append(ctChunk, int64(c.ID)), append(ctTerm, t), append(ctTF, int64(counts[t]))
			df[t]++
		}
	}
	for start := 0; start < len(ctTerm); start += insertBatch {
		end := min(start+insertBatch, len(ctTerm))
		if _, err := db.ExecContext(ctx, `INSERT INTO chunk_terms (chunk_id, term, tf)
SELECT * FROM unnest($1::bigint[], $2::text[], $3::bigint[])`, ctChunk[start:end], ctTerm[start:end], ctTF[start:end]); err != nil {
			return fmt.Errorf("textindex: insert chunk terms: %w", err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE chunks SET term_count = u.n
FROM unnest($1::bigint[], $2::bigint[]) AS u(id, n) WHERE chunks.id = u.id`, ids, lens); err != nil {
		return fmt.Errorf("textindex: set term counts: %w", err)
	}
	terms := make([]string, 0, len(df))
	for t := range df {
		terms = append(terms, t)
	}
	sort.Strings(terms) // a fixed lock order on bucket_terms rows
	for start := 0; start < len(terms); start += insertBatch {
		batch := terms[start:min(start+insertBatch, len(terms))]
		counts := make([]int64, len(batch))
		for i, t := range batch {
			counts[i] = df[t]
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO bucket_terms (bucket_id, term, df)
SELECT $1, u.term, u.df FROM unnest($2::text[], $3::bigint[]) AS u(term, df) ORDER BY u.term
ON CONFLICT (bucket_id, term) DO UPDATE SET df = bucket_terms.df + excluded.df`, bucketID, batch, counts); err != nil {
			return fmt.Errorf("textindex: add document frequencies: %w", err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO bucket_index_stats (bucket_id, chunks, terms) VALUES ($1, $2, $3)
ON CONFLICT (bucket_id) DO UPDATE SET chunks = bucket_index_stats.chunks + excluded.chunks,
	terms = bucket_index_stats.terms + excluded.terms`, bucketID, len(chunks), total); err != nil {
		return fmt.Errorf("textindex: add bucket totals: %w", err)
	}
	return nil
}

// versionChunks selects the ids of the chunks of the versions in $2.
const versionChunks = `SELECT id FROM chunks WHERE object_version_chunks = ANY($2::text[]::uuid[])`

// Unindex subtracts every indexed chunk of the versions from the bucket's
// counts and removes their chunk_terms and term_count. It is a no-op for
// versions with nothing indexed. Call it before deleting chunks or making
// them unsearchable.
func Unindex(ctx context.Context, db DB, bucketID int, versionIDs []uuid.UUID) error {
	if err := lock(ctx, db, bucketID); err != nil {
		return err
	}
	if len(versionIDs) == 0 {
		return nil
	}
	ids := make([]string, len(versionIDs))
	for i, v := range versionIDs {
		ids[i] = v.String()
	}
	chunksOf := strings.ReplaceAll(versionChunks, "$2", "$1")
	steps := []struct {
		what, sql string
		args      []any
	}{
		{"subtract document frequencies", `UPDATE bucket_terms b SET df = b.df - x.n
FROM (SELECT term, count(*) AS n FROM chunk_terms WHERE chunk_id IN (` + versionChunks + `) GROUP BY term) x
WHERE b.bucket_id = $1 AND b.term = x.term`, []any{bucketID, ids}},
		{"subtract bucket totals", `UPDATE bucket_index_stats s SET chunks = s.chunks - x.n, terms = s.terms - x.total
FROM (SELECT count(*) AS n, COALESCE(sum(term_count), 0) AS total FROM chunks
      WHERE object_version_chunks = ANY($2::text[]::uuid[]) AND term_count IS NOT NULL) x
WHERE s.bucket_id = $1 AND x.n > 0`, []any{bucketID, ids}},
		{"drop unused terms", `DELETE FROM bucket_terms WHERE bucket_id = $1 AND df <= 0`, []any{bucketID}},
		{"delete chunk terms", `DELETE FROM chunk_terms WHERE chunk_id IN (` + chunksOf + `)`, []any{ids}},
		{"clear term counts", `UPDATE chunks SET term_count = NULL
WHERE object_version_chunks = ANY($1::text[]::uuid[]) AND term_count IS NOT NULL`, []any{ids}},
	}
	for _, st := range steps {
		if _, err := db.ExecContext(ctx, st.sql, st.args...); err != nil {
			return fmt.Errorf("textindex: %s: %w", st.what, err)
		}
	}
	return nil
}

// LoadStats returns the bucket's totals and the document frequencies of the
// given terms (absent terms are left out of DF).
func LoadStats(ctx context.Context, db DB, bucketID int, terms []string) (Stats, error) {
	s := Stats{DF: map[string]int{}}
	rows, err := db.QueryContext(ctx, `SELECT chunks, terms FROM bucket_index_stats WHERE bucket_id = $1`, bucketID)
	if err != nil {
		return s, fmt.Errorf("textindex: load totals: %w", err)
	}
	for rows.Next() {
		if err := rows.Scan(&s.Chunks, &s.Terms); err != nil {
			_ = rows.Close()
			return s, fmt.Errorf("textindex: scan totals: %w", err)
		}
	}
	if err := closeRows(rows); err != nil {
		return s, err
	}
	if len(terms) == 0 {
		return s, nil
	}
	rows, err = db.QueryContext(ctx, `SELECT term, df FROM bucket_terms WHERE bucket_id = $1 AND term = ANY($2::text[])`, bucketID, terms)
	if err != nil {
		return s, fmt.Errorf("textindex: load document frequencies: %w", err)
	}
	for rows.Next() {
		var t string
		var df int
		if err := rows.Scan(&t, &df); err != nil {
			_ = rows.Close()
			return s, fmt.Errorf("textindex: scan document frequency: %w", err)
		}
		s.DF[t] = df
	}
	return s, closeRows(rows)
}

// LoadDocs returns, per chunk, the frequencies of the given terms. Chunks
// containing none of them are absent.
func LoadDocs(ctx context.Context, db DB, chunkIDs []int, terms []string) (map[int]map[string]int, error) {
	out := map[int]map[string]int{}
	if len(chunkIDs) == 0 || len(terms) == 0 {
		return out, nil
	}
	ids := make([]int64, len(chunkIDs))
	for i, id := range chunkIDs {
		ids[i] = int64(id)
	}
	rows, err := db.QueryContext(ctx, `SELECT chunk_id, term, tf FROM chunk_terms
WHERE chunk_id = ANY($1::bigint[]) AND term = ANY($2::text[])`, ids, terms)
	if err != nil {
		return nil, fmt.Errorf("textindex: load term frequencies: %w", err)
	}
	for rows.Next() {
		var (
			id, tf int
			t      string
		)
		if err := rows.Scan(&id, &t, &tf); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("textindex: scan term frequency: %w", err)
		}
		if out[id] == nil {
			out[id] = map[string]int{}
		}
		out[id][t] = tf
	}
	return out, closeRows(rows)
}

// Verify recounts the bucket's document frequencies and totals from its
// chunk_terms and indexed chunks, reports the first differences with the
// stored counts, and reports indexed chunks that are no longer searchable.
// nil means the counts are exact.
func Verify(ctx context.Context, db DB, bucketID int) error {
	const inBucket = `FROM chunks c
JOIN object_versions ov ON ov.id = c.object_version_chunks
JOIN objects o ON o.id = ov.object_versions
WHERE o.bucket_objects = $1`
	var diffs []string
	rows, err := db.QueryContext(ctx, `WITH recount AS (
	SELECT t.term, count(*) AS df FROM chunk_terms t WHERE t.chunk_id IN (SELECT c.id `+inBucket+`) GROUP BY t.term
), stored AS (SELECT term, df FROM bucket_terms WHERE bucket_id = $1)
SELECT COALESCE(r.term, s.term), COALESCE(r.df, 0), COALESCE(s.df, 0)
FROM recount r FULL JOIN stored s ON s.term = r.term
WHERE COALESCE(r.df, 0) <> COALESCE(s.df, 0) OR s.term IS NULL
ORDER BY 1 LIMIT 10`, bucketID)
	if err != nil {
		return fmt.Errorf("textindex: recount document frequencies: %w", err)
	}
	for rows.Next() {
		var t string
		var want, got int
		if err := rows.Scan(&t, &want, &got); err != nil {
			_ = rows.Close()
			return err
		}
		diffs = append(diffs, fmt.Sprintf("df(%q) stored %d, recount %d", t, got, want))
	}
	if err := closeRows(rows); err != nil {
		return err
	}
	rows, err = db.QueryContext(ctx, `SELECT
	(SELECT count(*) `+inBucket+` AND c.term_count IS NOT NULL),
	(SELECT COALESCE(sum(c.term_count), 0) `+inBucket+`),
	COALESCE((SELECT chunks FROM bucket_index_stats WHERE bucket_id = $1), 0),
	COALESCE((SELECT terms FROM bucket_index_stats WHERE bucket_id = $1), 0)`, bucketID)
	if err != nil {
		return fmt.Errorf("textindex: recount totals: %w", err)
	}
	for rows.Next() {
		var wantN, gotN int
		var wantT, gotT int64
		if err := rows.Scan(&wantN, &wantT, &gotN, &gotT); err != nil {
			_ = rows.Close()
			return err
		}
		if wantN != gotN || wantT != gotT {
			diffs = append(diffs, fmt.Sprintf("totals stored %d chunks/%d terms, recount %d/%d", gotN, gotT, wantN, wantT))
		}
	}
	if err := closeRows(rows); err != nil {
		return err
	}
	rows, err = db.QueryContext(ctx, `SELECT count(*) `+inBucket+` AND c.term_count IS NOT NULL
	AND (c.embedding IS NULL OR c.quality IS NULL OR c.quality NOT IN ('accepted', 'flagged'))`, bucketID)
	if err != nil {
		return fmt.Errorf("textindex: check searchability: %w", err)
	}
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			_ = rows.Close()
			return err
		}
		if n > 0 {
			diffs = append(diffs, fmt.Sprintf("%d indexed chunks are not searchable", n))
		}
	}
	if err := closeRows(rows); err != nil {
		return err
	}
	if len(diffs) > 0 {
		return errors.New("textindex: bucket counts drifted: " + strings.Join(diffs, "; "))
	}
	return nil
}

func closeRows(rows *sql.Rows) error {
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("textindex: rows: %w", err)
	}
	return rows.Close()
}
