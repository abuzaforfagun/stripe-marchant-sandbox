// Package testdb gives integration tests a migrated Postgres from TEST_DATABASE_URL.
package testdb

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
)

// Pool skips the test when TEST_DATABASE_URL is unset.
func Pool(t *testing.T) *sql.DB {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	if err := db.Migrate(url); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := db.Open(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	return pool
}
