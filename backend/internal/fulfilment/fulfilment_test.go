package fulfilment_test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/fulfilment"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/outbox"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/testdb"
)

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

// fakeEmail counts confirmations and fails while fail is set.
type fakeEmail struct {
	sent atomic.Int32
	fail atomic.Bool
}

func (f *fakeEmail) SendOrderConfirmation(context.Context, string) error {
	if f.fail.Load() {
		return errors.New("smtp down")
	}
	f.sent.Add(1)
	return nil
}

// paidOrder inserts a paid order with a queued order.paid message, and removes them afterwards.
func paidOrder(t *testing.T, pool *sql.DB) string {
	t.Helper()
	ctx := context.Background()
	var id string
	if err := pool.QueryRowContext(ctx,
		`INSERT INTO orders (customer_id, status, total_amount, currency, paid_at)
		 VALUES ('fulfilment-test', 'paid', 1000, 'USD', now()) RETURNING id::text`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.ExecContext(ctx, `DELETE FROM fulfilments WHERE order_id = $1`, id)
		pool.ExecContext(ctx, `DELETE FROM outbox WHERE order_id = $1`, id)
		pool.ExecContext(ctx, `DELETE FROM orders WHERE id = $1`, id)
	})
	if err := outbox.NewStore().Enqueue(ctx, pool, outbox.TopicOrderPaid, id, nil); err != nil {
		t.Fatal(err)
	}
	return id
}

func newWorker(pool *sql.DB, email fulfilment.EmailSender) *outbox.Worker {
	return outbox.NewWorker(pool, map[string]outbox.Handler{
		outbox.TopicOrderPaid: fulfilment.NewHandler(email, discard),
	}, outbox.Config{}, discard)
}

func count(t *testing.T, pool *sql.DB, order string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(`SELECT count(*) FROM fulfilments WHERE order_id = $1`, order).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The worker crashes after fulfilling but before marking the message processed, and runs it
// again: the order is still fulfilled once and the email is not sent twice.
func TestFulfilmentRunsOnceWhenMessageIsRedelivered(t *testing.T) {
	pool := testdb.Pool(t)
	order := paidOrder(t, pool)
	email := &fakeEmail{}
	w := newWorker(pool, email)

	if handled, err := w.ProcessNextFor(t.Context(), order); !handled || err != nil {
		t.Fatalf("first run: handled=%v err=%v", handled, err)
	}
	// Simulate the crash: the message looks unprocessed again.
	if _, err := pool.Exec(`UPDATE outbox SET processed_at = NULL WHERE order_id = $1`, order); err != nil {
		t.Fatal(err)
	}
	if handled, err := w.ProcessNextFor(t.Context(), order); !handled || err != nil {
		t.Fatalf("rerun: handled=%v err=%v", handled, err)
	}
	if n := count(t, pool, order); n != 1 || email.sent.Load() != 1 {
		t.Fatalf("want 1 fulfilment and 1 email, got %d and %d", n, email.sent.Load())
	}
}

// If the work fails, the fulfilment row is rolled back with it, so the retry does the work.
func TestFailedFulfilmentIsRetried(t *testing.T) {
	pool := testdb.Pool(t)
	order := paidOrder(t, pool)
	email := &fakeEmail{}
	email.fail.Store(true)
	w := newWorker(pool, email)

	if _, err := w.ProcessNextFor(t.Context(), order); err == nil {
		t.Fatal("want the email failure reported")
	}
	if n := count(t, pool, order); n != 0 {
		t.Fatalf("a failed fulfilment must not leave a row, got %d", n)
	}

	email.fail.Store(false)
	if _, err := pool.Exec(`UPDATE outbox SET available_at = now() WHERE order_id = $1`, order); err != nil {
		t.Fatal(err)
	}
	if handled, err := w.ProcessNextFor(t.Context(), order); !handled || err != nil {
		t.Fatalf("retry: handled=%v err=%v", handled, err)
	}
	if n := count(t, pool, order); n != 1 || email.sent.Load() != 1 {
		t.Fatalf("want 1 fulfilment and 1 email after retry, got %d and %d", n, email.sent.Load())
	}
}
