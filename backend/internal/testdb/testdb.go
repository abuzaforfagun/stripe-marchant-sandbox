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

// PurgeLedger deletes the ledger journals and entries of the orders selected by ordersQuery
// (a SELECT returning order ids, with args). The ledger is append-only, so it runs with
// triggers off (session_replication_role = replica), which needs a superuser. Test cleanup only.
func PurgeLedger(ctx context.Context, pool *sql.DB, ordersQuery string, args ...any) error {
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		return err
	}
	journals := `SELECT id FROM ledger_journals WHERE order_id IN (` + ordersQuery + `)`
	if _, err := tx.ExecContext(ctx, `DELETE FROM ledger_entries WHERE journal_id IN (`+journals+`)`, args...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM ledger_journals WHERE id IN (`+journals+`)`, args...); err != nil {
		return err
	}
	return tx.Commit()
}
