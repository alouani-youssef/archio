package search

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"archio/internal/testutil"
)

// approxSettings push the chunk-mode query onto the HNSW index and make that
// scan return a single candidate, the way a relaxed_order scan over a huge
// table with a selective filter can stop before finding limit matches.
var approxSettings = []string{
	"SET LOCAL enable_seqscan = off",
	"SET LOCAL enable_bitmapscan = off",
	"SET LOCAL enable_sort = off",
	"SET LOCAL hnsw.ef_search = 1",
	"SET LOCAL hnsw.iterative_scan = off",
}

// exactResets undo approxSettings for the exact re-run, leaving only the
// repository's own enable_indexscan = off in force.
var exactResets = []string{
	"SET LOCAL enable_seqscan = on",
	"SET LOCAL enable_bitmapscan = on",
	"SET LOCAL enable_sort = on",
}

func TestSearchRepo_ShortApproximateResultFallsBackToExact(t *testing.T) {
	e := setupSearch(t)
	// Decoys in another bucket sit exactly on the query, so the one HNSW
	// candidate is a decoy and the bucket filter drops it.
	decoys, _, _ := e.newBucket()
	for i := range 20 {
		e.doc(decoys, fmt.Sprintf("decoy%d", i), "text/plain", "decoy", unit(0))
	}
	for i := 1; i <= 5; i++ {
		e.doc(e.bkt, fmt.Sprintf("doc%d", i), "text/plain", fmt.Sprintf("doc%d", i), mix(0, i))
	}
	conn := testutil.OpenConn(t)
	ctx := context.Background()
	p := Params{Query: "e0", Limit: 5, GroupBy: groupByChunk}

	// The forced plan really is approximate and short.
	tx, err := conn.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, s := range approxSettings {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	q, args := buildQuery(e.bkt.ID, p, unit(0))
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM ("+q+") x", args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n >= p.Limit {
		t.Fatalf("could not force a short HNSW result: got %d rows", n)
	}
	_ = tx.Rollback()

	repo := &repository{db: conn.DB(), tune: func(exact bool) []string {
		if exact {
			return exactResets
		}
		return approxSettings
	}}
	hits, _, err := repo.search(ctx, e.bkt.ID, p, unit(0))
	if err != nil {
		t.Fatal(err)
	}
	if got := len(hits); got != 5 {
		t.Fatalf("got %d hits, want all 5", got)
	}
	for i, h := range hits {
		if h.Rank != i+1 {
			t.Fatalf("hit %d has rank %d", i, h.Rank)
		}
	}
}

// The chunk-mode query must stay usable by the HNSW index: an extra inner
// sort key (for example a tie-break after the distance) makes PostgreSQL
// fall back to a sequential scan and sort even with enable_seqscan off.
func TestSearchRepo_ChunkModeUsesHNSW(t *testing.T) {
	conn := testutil.OpenConn(t)
	ctx := context.Background()
	tx, err := conn.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, s := range []string{"SET LOCAL enable_seqscan = off", "SET LOCAL enable_bitmapscan = off", "SET LOCAL enable_sort = off"} {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	q, args := buildQuery(1, Params{Query: "x", Limit: 5, GroupBy: groupByChunk}, unit(0))
	rows, err := tx.QueryContext(ctx, "EXPLAIN (COSTS OFF) "+q, args...)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "Index Scan using chunks_embedding_hnsw") {
		t.Fatalf("chunk-mode query cannot use the HNSW index:\n%s", plan.String())
	}
}
