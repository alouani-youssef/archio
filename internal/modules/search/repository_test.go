package search

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"archio/internal/ent"
	"archio/internal/events"
	"archio/internal/processing/indexing"
	"archio/internal/schemaorg"
	"archio/internal/testutil"
	"archio/internal/textindex"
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
	q, args := buildQuery(e.bkt.ID, p, unit(0), p.Limit)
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
	hits, _, err := repo.search(ctx, e.bkt.ID, p, unit(0), p.Limit, nil, keepAll)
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
	q, args := buildQuery(1, Params{Query: "x", Limit: 5, GroupBy: groupByChunk}, unit(0), 15)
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

// keepAll returns every candidate as a hit, in pool order.
func keepAll(c []candidate, _ textindex.Stats) []Hit { return hitsOf(c) }

func TestBuildQuery_PoolLimit(t *testing.T) {
	q, args := buildQuery(1, Params{Query: "x", Limit: 5, GroupBy: groupByChunk}, unit(0), 30)
	if last := args[len(args)-1]; last != 30 {
		t.Fatalf("LIMIT arg = %v, want 30 (the pool)", last)
	}
	for _, want := range []string{"c.id", "c.term_count"} {
		if !strings.Contains(q, want) {
			t.Fatalf("pool query does not select %s", want)
		}
	}
	if strings.Contains(q, "c.content") {
		t.Fatal("pool query selects c.content; content is loaded for the final hits only")
	}
}

func TestSearchRepo_PoolAndDetails(t *testing.T) {
	e := setupSearch(t)
	for i := 1; i <= 5; i++ {
		v := e.doc(e.bkt, fmt.Sprintf("doc%d", i), "text/plain", fmt.Sprintf("content %d", i), mix(0, i))
		e.meta(v, schemaorg.Name, fmt.Sprintf("name %d", i))
	}
	conn := testutil.OpenConn(t)
	repo := &repository{db: conn.DB()}
	p := Params{Query: "e0", Limit: 2, GroupBy: groupByChunk}
	var pool int
	hits, _, err := repo.search(context.Background(), e.bkt.ID, p, unit(0), 5, nil, func(c []candidate, s textindex.Stats) []Hit {
		pool = len(c)
		for _, x := range c {
			if x.hit.Content != "" {
				t.Errorf("candidate %d carries content before picking", x.hit.ChunkID)
			}
		}
		return hitsOf(c)[:2]
	})
	if err != nil {
		t.Fatal(err)
	}
	if pool != 5 || len(hits) != 2 {
		t.Fatalf("pool %d, hits %d, want 5 and 2", pool, len(hits))
	}
	for _, h := range hits {
		if !strings.HasPrefix(h.Content, "content ") || h.Metadata["name"] == nil || h.ContentType != "text/plain" || len(h.Headings) == 0 {
			t.Fatalf("hit not filled: %+v", h)
		}
	}
}

func TestSearchRepo_ExactRerunUsesPool(t *testing.T) {
	e := setupSearch(t)
	for i := 1; i <= 5; i++ {
		e.doc(e.bkt, fmt.Sprintf("doc%d", i), "text/plain", fmt.Sprintf("doc%d", i), mix(0, i))
	}
	conn := testutil.OpenConn(t)
	exactRuns := 0
	repo := &repository{db: conn.DB(), tune: func(exact bool) []string {
		if exact {
			exactRuns++
		}
		return nil
	}}
	p := Params{Query: "e0", Limit: 2, GroupBy: groupByChunk}
	if _, _, err := repo.search(context.Background(), e.bkt.ID, p, unit(0), 10, nil, keepAll); err != nil {
		t.Fatal(err)
	}
	if exactRuns != 1 {
		t.Fatalf("exact reruns = %d, want 1 (5 matches < pool 10)", exactRuns)
	}
}

func TestSearchRepo_SnapshotIsolation(t *testing.T) {
	e := setupSearch(t)
	ctx := context.Background()
	v1 := e.doc(e.bkt, "one", "text/plain", "meeting agenda", unit(0))
	v2 := e.doc(e.bkt, "two", "text/plain", "meeting notes", unit(1))
	index := func(v *ent.ObjectVersion) {
		if _, err := indexing.New(e.client).Run(ctx, v, events.ObjectVersionCreatedEvent{VersionID: v.ID}); err != nil {
			t.Fatal(err)
		}
	}
	index(v1)
	conn := testutil.OpenConn(t)
	repo := &repository{db: conn.DB(), afterPool: func() { index(v2) }}
	var seen textindex.Stats
	p := Params{Query: "meeting", Limit: 5, GroupBy: groupByChunk}
	if _, _, err := repo.search(ctx, e.bkt.ID, p, unit(0), 5, []string{"meeting"}, func(c []candidate, s textindex.Stats) []Hit {
		seen = s
		return hitsOf(c)
	}); err != nil {
		t.Fatal(err)
	}
	if seen.Chunks != 1 || seen.DF["meeting"] != 1 {
		t.Fatalf("stats seen = %+v, want the pre-commit snapshot (1 chunk, df 1)", seen)
	}
	if s, _ := textindex.LoadStats(ctx, e.client, e.bkt.ID, nil); s.Chunks != 2 {
		t.Fatalf("concurrent indexing did not commit: %+v", s)
	}
}

func TestSearchRepo_LoadsTermFrequencies(t *testing.T) {
	e := setupSearch(t)
	ctx := context.Background()
	v := e.doc(e.bkt, "one", "text/plain", "meeting meeting agenda", unit(0))
	if _, err := indexing.New(e.client).Run(ctx, v, events.ObjectVersionCreatedEvent{VersionID: v.ID}); err != nil {
		t.Fatal(err)
	}
	conn := testutil.OpenConn(t)
	repo := &repository{db: conn.DB()}
	p := Params{Query: "meeting", Limit: 5, GroupBy: groupByChunk}
	var got []candidate
	if _, _, err := repo.search(ctx, e.bkt.ID, p, unit(0), 5, []string{"meeting"}, func(c []candidate, s textindex.Stats) []Hit {
		got = c
		return hitsOf(c)
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].doc.Len != 3 || got[0].doc.TF["meeting"] != 2 {
		t.Fatalf("candidate doc = %+v, want len 3, tf(meeting) 2", got)
	}
}
