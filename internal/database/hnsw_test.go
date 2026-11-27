package database_test

import (
	"context"
	"strings"
	"testing"

	"archio/internal/testutil"
)

func TestSchema_HNSWIndexExists(t *testing.T) {
	conn := testutil.OpenConn(t)
	ctx := context.Background()
	var def string
	err := conn.DB().QueryRowContext(ctx, "SELECT indexdef FROM pg_indexes WHERE tablename = 'chunks' AND indexname = 'chunks_embedding_hnsw'").Scan(&def)
	if err != nil {
		t.Fatalf("hnsw index missing: %v", err)
	}
	if !strings.Contains(def, "USING hnsw") || !strings.Contains(def, "vector_cosine_ops") {
		t.Fatalf("indexdef = %s", def)
	}
}

func TestSchema_MigrateKeepsHNSWIndex(t *testing.T) {
	conn := testutil.OpenConn(t)
	oid := func() uint32 {
		var o uint32
		if err := conn.DB().QueryRow("SELECT 'chunks_embedding_hnsw'::regclass::oid").Scan(&o); err != nil {
			t.Fatalf("index oid: %v", err)
		}
		return o
	}
	before := oid()
	testutil.MigrateLocked(t, conn)
	if after := oid(); after != before {
		t.Fatalf("Migrate rebuilt the HNSW index: oid %d -> %d", before, after)
	}
}
