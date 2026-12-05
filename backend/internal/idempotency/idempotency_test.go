package idempotency_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/idempotency"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/testdb"
)

// setup returns a store and a unique scope; business rows live in a temp table-free way:
// the "business write" inserts an order, so we can count rows per customer.
func setup(t *testing.T) (*idempotency.Store, *sql.DB, string) {
	t.Helper()
	pool := testdb.Pool(t)
	scope := "test:" + uuid.NewString()
	t.Cleanup(func() {
		ctx := context.Background()
		pool.ExecContext(ctx, `DELETE FROM orders WHERE customer_id = $1`, scope)
		pool.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE scope = $1`, scope)
	})
	return idempotency.NewStore(pool, time.Minute), pool, scope
}

func insertOrder(scope string) idempotency.Handler {
	return func(ctx context.Context, tx *sql.Tx) (int, []byte, error) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO orders (customer_id, total_amount, currency) VALUES ($1, 0, 'USD')`, scope); err != nil {
			return 0, nil, err
		}
		return 201, []byte(`{"ok":true}`), nil
	}
}

func orderCount(t *testing.T, pool *sql.DB, scope string) int {
	t.Helper()
	var n int
	if err := pool.QueryRowContext(context.Background(), `SELECT count(*) FROM orders WHERE customer_id = $1`, scope).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSameKeyTwiceReplays(t *testing.T) {
	s, pool, scope := setup(t)
	ctx := context.Background()
	first, err := s.Do(ctx, scope, "k", "h", insertOrder(scope))
	if err != nil || first.Replayed || first.Code != 201 {
		t.Fatalf("first: %+v %v", first, err)
	}
	second, err := s.Do(ctx, scope, "k", "h", insertOrder(scope))
	if err != nil || !second.Replayed || second.Code != 201 || string(second.Body) != string(first.Body) {
		t.Fatalf("second: %+v %v", second, err)
	}
	if n := orderCount(t, pool, scope); n != 1 {
		t.Fatalf("want 1 business row, got %d", n)
	}
	var code *int
	var body *string
	pool.QueryRowContext(ctx, `SELECT response_code, response_body::text FROM idempotency_keys WHERE scope=$1 AND key='k'`, scope).Scan(&code, &body)
	if code == nil || body == nil || *body == "null" {
		t.Fatalf("saved response must be non-null: %v %v", code, body)
	}
}

func TestChangedBodyIsMismatch(t *testing.T) {
	s, _, scope := setup(t)
	ctx := context.Background()
	if _, err := s.Do(ctx, scope, "k", "h1", insertOrder(scope)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Do(ctx, scope, "k", "h2", insertOrder(scope)); !errors.Is(err, idempotency.ErrMismatch) {
		t.Fatalf("want ErrMismatch, got %v", err)
	}
}

func TestParallelSameKeyOneBusinessRow(t *testing.T) {
	s, pool, scope := setup(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	var created, replayed, conflict atomic.Int32
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := s.Do(ctx, scope, "k", "h", func(ctx context.Context, tx *sql.Tx) (int, []byte, error) {
				time.Sleep(50 * time.Millisecond) // widen the race window
				return insertOrder(scope)(ctx, tx)
			})
			switch {
			case errors.Is(err, idempotency.ErrInProgress):
				conflict.Add(1)
			case err != nil:
				t.Error(err)
			case res.Replayed:
				replayed.Add(1)
			default:
				created.Add(1)
			}
		}()
	}
	wg.Wait()
	if created.Load() != 1 {
		t.Fatalf("want exactly one creator, got %d (replayed %d, conflict %d)", created.Load(), replayed.Load(), conflict.Load())
	}
	if n := orderCount(t, pool, scope); n != 1 {
		t.Fatalf("want 1 business row, got %d", n)
	}
}

func TestServerErrorReleasesClaim(t *testing.T) {
	s, pool, scope := setup(t)
	ctx := context.Background()
	boom := func(ctx context.Context, tx *sql.Tx) (int, []byte, error) {
		insertOrder(scope)(ctx, tx)
		return 0, nil, errors.New("boom")
	}
	if _, err := s.Do(ctx, scope, "k", "h", boom); err == nil {
		t.Fatal("want error")
	}
	// A handler returning 5xx is treated the same way.
	if _, err := s.Do(ctx, scope, "k", "h", func(context.Context, *sql.Tx) (int, []byte, error) {
		return 503, []byte(`{}`), nil
	}); err == nil {
		t.Fatal("want error for 5xx")
	}
	res, err := s.Do(ctx, scope, "k", "h", insertOrder(scope))
	if err != nil || res.Replayed {
		t.Fatalf("retry: %+v %v", res, err)
	}
	if n := orderCount(t, pool, scope); n != 1 {
		t.Fatalf("want 1 business row, got %d", n)
	}
}

func TestStaleLockTakeover(t *testing.T) {
	s, pool, scope := setup(t)
	ctx := context.Background()
	// Simulate a crash after the claim: a claim with no response and an old lock.
	if _, err := pool.ExecContext(ctx, `INSERT INTO idempotency_keys (scope, key, request_hash, locked_at) VALUES ($1,'k','h', now() - interval '1 hour')`, scope); err != nil {
		t.Fatal(err)
	}
	res, err := s.Do(ctx, scope, "k", "h", insertOrder(scope))
	if err != nil || res.Replayed {
		t.Fatalf("takeover: %+v %v", res, err)
	}
	if n := orderCount(t, pool, scope); n != 1 {
		t.Fatalf("want 1 business row, got %d", n)
	}
}

func TestFreshLockIsConflict(t *testing.T) {
	s, pool, scope := setup(t)
	pool.ExecContext(context.Background(), `INSERT INTO idempotency_keys (scope, key, request_hash, locked_at) VALUES ($1,'k','h', now())`, scope)
	if _, err := s.Do(context.Background(), scope, "k", "h", insertOrder(scope)); !errors.Is(err, idempotency.ErrInProgress) {
		t.Fatalf("want ErrInProgress, got %v", err)
	}
}

func TestRacingTakeoverExactlyOneWins(t *testing.T) {
	s, pool, scope := setup(t)
	ctx := context.Background()
	pool.ExecContext(ctx, `INSERT INTO idempotency_keys (scope, key, request_hash, locked_at) VALUES ($1,'k','h', now() - interval '1 hour')`, scope)
	var wg sync.WaitGroup
	var wins, losses atomic.Int32
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := s.Do(ctx, scope, "k", "h", func(ctx context.Context, tx *sql.Tx) (int, []byte, error) {
				time.Sleep(50 * time.Millisecond)
				return insertOrder(scope)(ctx, tx)
			})
			switch {
			case err == nil && !res.Replayed:
				wins.Add(1)
			case errors.Is(err, idempotency.ErrInProgress), err == nil && res.Replayed:
				losses.Add(1)
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("want exactly one winner, got %d", wins.Load())
	}
	if n := orderCount(t, pool, scope); n != 1 {
		t.Fatalf("want 1 business row, got %d", n)
	}
}

func TestLockLostDoesNotCommit(t *testing.T) {
	s, pool, scope := setup(t)
	ctx := context.Background()
	// While the first handler runs, its lock is taken over: it must not commit its business row.
	_, err := s.Do(ctx, scope, "k", "h", func(ctx context.Context, tx *sql.Tx) (int, []byte, error) {
		pool.ExecContext(ctx, `UPDATE idempotency_keys SET locked_at = now() + interval '1 second' WHERE scope=$1 AND key='k'`, scope)
		return insertOrder(scope)(ctx, tx)
	})
	if !errors.Is(err, idempotency.ErrLockLost) {
		t.Fatalf("want ErrLockLost, got %v", err)
	}
	if n := orderCount(t, pool, scope); n != 0 {
		t.Fatalf("lost-lock request committed %d rows", n)
	}
}

func TestDeleteExpired(t *testing.T) {
	s, pool, scope := setup(t)
	ctx := context.Background()
	pool.ExecContext(ctx, `INSERT INTO idempotency_keys (scope, key, request_hash, created_at) VALUES ($1,'old','h', now() - interval '2 days'), ($1,'new','h', now())`, scope)
	if _, err := s.DeleteExpired(ctx, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	var n int
	pool.QueryRowContext(ctx, `SELECT count(*) FROM idempotency_keys WHERE scope=$1`, scope).Scan(&n)
	if n != 1 {
		t.Fatalf("want only the new key left, got %d", n)
	}
}
