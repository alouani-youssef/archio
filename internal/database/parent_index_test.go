package database_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"archio/internal/testutil"
)

// Deleting a parent cascades to its children and per-parent loads filter on
// the foreign key, so each of these tables needs an index led by it.
func TestSchema_ParentLeadingIndexes(t *testing.T) {
	conn := testutil.OpenConn(t)
	ctx := context.Background()
	cases := []struct {
		table string
		want  []string // leading columns, in order
	}{
		{"chunks", []string{"object_version_chunks"}},
		{"search_results", []string{"search_results"}},
		{"search_feedbacks", []string{"search_feedback"}},
		{"searches", []string{"bucket_searches", "created_at"}},
	}
	for _, c := range cases {
		rows, err := conn.DB().QueryContext(ctx, `
SELECT i.relname, array_to_string(array(
         SELECT a.attname FROM unnest(ix.indkey) WITH ORDINALITY k(attnum, ord)
         JOIN pg_attribute a ON a.attrelid = ix.indrelid AND a.attnum = k.attnum
         ORDER BY k.ord), ',')
FROM pg_index ix
JOIN pg_class i ON i.oid = ix.indexrelid
JOIN pg_class t ON t.oid = ix.indrelid
WHERE t.relname = $1`, c.table)
		if err != nil {
			t.Fatal(err)
		}
		var found []string
		ok := false
		for rows.Next() {
			var name, cols string
			if err := rows.Scan(&name, &cols); err != nil {
				t.Fatal(err)
			}
			found = append(found, name+"("+cols+")")
			lead := strings.Split(cols, ",")
			if len(lead) >= len(c.want) && slices.Equal(lead[:len(c.want)], c.want) {
				ok = true
			}
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if !ok {
			t.Errorf("%s: no index led by %v; have %v", c.table, c.want, found)
		}
	}
}
