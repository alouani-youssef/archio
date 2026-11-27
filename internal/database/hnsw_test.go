package database_test

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"archio/internal/config"
	"archio/internal/database"
)

func TestSchema_HNSWIndexExists(t *testing.T) {
	port := 5432
	if v := os.Getenv("DB_PORT"); v != "" {
		port, _ = strconv.Atoi(v)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := database.Open(ctx, config.DBConfig{Host: "127.0.0.1", Port: port, Username: "archio_user", Password: "archio_local_password", Database: "archio"})
	if err != nil {
		t.Skipf("postgres unavailable: %v", err)
	}
	defer conn.Close()
	if err := conn.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var def string
	err = conn.DB().QueryRowContext(ctx, "SELECT indexdef FROM pg_indexes WHERE tablename = 'chunks' AND indexname = 'chunks_embedding_hnsw'").Scan(&def)
	if err != nil {
		t.Fatalf("hnsw index missing: %v", err)
	}
	if !strings.Contains(def, "USING hnsw") || !strings.Contains(def, "vector_cosine_ops") {
		t.Fatalf("indexdef = %s", def)
	}
}
