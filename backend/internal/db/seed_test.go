package db_test

import (
	"context"
	"os"
	"testing"
)

const seededCount = `SELECT count(*) FROM products WHERE id IN
	(SELECT md5('sandbox-product-' || n)::uuid FROM generate_series(1,100) n)`

// The dev seed must load cleanly and be repeatable (running it twice adds nothing).
func TestSeedIsRepeatable(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	sql, err := os.ReadFile("../../seed/seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	count := func(q string) int {
		var n int
		if err := pool.QueryRowContext(ctx, q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Leave a developer's own seeded database alone; remove the rows only if this test added them.
	if count(seededCount) < 100 {
		t.Cleanup(func() {
			pool.ExecContext(context.Background(), `DELETE FROM products WHERE id IN
				(SELECT md5('sandbox-product-' || n)::uuid FROM generate_series(1,100) n)`)
		})
	}
	if _, err := pool.ExecContext(ctx, string(sql)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if got := count(seededCount); got != 100 {
		t.Fatalf("want 100 seeded products, got %d", got)
	}
	// Judge the rerun by its own result, not by counting the whole table: other packages' tests
	// add and remove products in the same database at the same time.
	res, err := pool.ExecContext(ctx, string(sql))
	if err != nil {
		t.Fatalf("seed rerun: %v", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		t.Fatal(err)
	} else if n != 0 {
		t.Fatalf("rerun inserted %d rows, want 0", n)
	}
	if got := count(seededCount); got != 100 {
		t.Fatalf("after rerun: want 100 seeded products, got %d", got)
	}
}
