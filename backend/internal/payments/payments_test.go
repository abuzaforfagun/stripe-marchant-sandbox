package payments_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/outbox"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments/paymentstest"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/products"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/testdb"
)

func TestIdempotencyKeyIsDeterministic(t *testing.T) {
	if got := payments.IdempotencyKey("o1", 2); got != "pi-create:o1:2" {
		t.Fatalf("got %q", got)
	}
}

// newOrder inserts a pending order for total minor units of USD and removes it, its payments
// and its product afterwards.
func newOrder(t *testing.T, pool *sql.DB, total int64) string {
	t.Helper()
	ctx := context.Background()
	var pid, oid string
	if err := pool.QueryRowContext(ctx, `INSERT INTO products (name, price_amount, currency) VALUES ('pay-test', $1, 'USD') RETURNING id::text`, total).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRowContext(ctx, `INSERT INTO orders (customer_id, total_amount, currency) VALUES ('pay-test', $1, 'USD') RETURNING id::text`, total).Scan(&oid); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, `INSERT INTO order_items (order_id, product_id, quantity, unit_amount, currency) VALUES ($1, $2, 1, $3, 'USD')`, oid, pid, total); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.ExecContext(ctx, `DELETE FROM payments WHERE order_id = $1`, oid)
		pool.ExecContext(ctx, `DELETE FROM orders WHERE id = $1`, oid)
		pool.ExecContext(ctx, `DELETE FROM products WHERE id = $1`, pid)
	})
	return oid
}

func newService(pool *sql.DB, gw payments.Gateway) *payments.Service {
	return payments.NewService(pool, orders.NewRepo(pool, products.NewRepo(pool)), gw, ledger.NewRepo(pool), outbox.NewStore())
}

// start runs Service.Start in its own transaction, commits, and returns the PaymentIntent id.
func start(ctx context.Context, pool *sql.DB, svc *payments.Service, orderID string) (string, error) {
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	id, err := svc.Start(ctx, tx, orderID)
	if err != nil {
		return "", err
	}
	return id, tx.Commit()
}

func countPayments(t *testing.T, pool *sql.DB, orderID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(`SELECT count(*) FROM payments WHERE order_id = $1`, orderID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestStartCreatesOnePaymentIntentFromOrderAmount(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := t.Context()
	oid := newOrder(t, pool, 4250)
	gw := paymentstest.New()
	svc := newService(pool, gw)

	first, err := start(ctx, pool, svc, oid)
	if err != nil {
		t.Fatal(err)
	}
	pi, _ := gw.GetPaymentIntent(ctx, first)
	if pi.Amount != 4250 || pi.Currency != "USD" {
		t.Fatalf("intent must use the order's amount and currency: %+v", pi)
	}
	var status, piID string
	var amount int64
	if err := pool.QueryRow(`SELECT o.status, p.stripe_payment_intent_id, p.amount FROM orders o JOIN payments p ON p.order_id = o.id WHERE o.id = $1`, oid).
		Scan(&status, &piID, &amount); err != nil {
		t.Fatal(err)
	}
	if status != "awaiting_payment" || piID != first || amount != 4250 {
		t.Fatalf("got order %s, payment %s for %d", status, piID, amount)
	}

	for range 3 {
		if again, err := start(ctx, pool, svc, oid); err != nil || again != first {
			t.Fatalf("repeat must return the same PaymentIntent: %s, %v", again, err)
		}
	}
	if secret, err := svc.ClientSecret(ctx, oid, first); err != nil || secret != pi.ClientSecret {
		t.Fatalf("client secret: %v", err)
	}
	if gw.Created() != 1 || countPayments(t, pool, oid) != 1 {
		t.Fatalf("want 1 PaymentIntent and 1 row, got %d and %d", gw.Created(), countPayments(t, pool, oid))
	}
	if keys := gw.Keys(); len(keys) != 1 || keys[0] != "pi-create:"+oid+":1" {
		t.Fatalf("want one create with the deterministic key, got %v", keys)
	}
}

func TestStartConcurrentCallsCreateOnePaymentIntent(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := t.Context()
	oid := newOrder(t, pool, 1999)
	gw := paymentstest.New()
	gw.Delay = 20 * time.Millisecond // keep the first caller inside its lock while others queue
	svc := newService(pool, gw)

	const n = 20
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	ready := make(chan struct{})
	for i := range n {
		wg.Go(func() {
			<-ready
			ids[i], errs[i] = start(ctx, pool, svc, oid)
		})
	}
	close(ready)
	wg.Wait()

	for i := range n {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("call %d: got %q, %v; want %q", i, ids[i], errs[i], ids[0])
		}
	}
	if gw.Created() != 1 || len(gw.Keys()) != 1 || countPayments(t, pool, oid) != 1 {
		t.Fatalf("want exactly one PaymentIntent, create call and row; got %d, %d, %d",
			gw.Created(), len(gw.Keys()), countPayments(t, pool, oid))
	}
}

func TestStartRetryAfterLostResponseReusesPaymentIntent(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := t.Context()
	oid := newOrder(t, pool, 1000)
	gw := paymentstest.New()
	gw.LoseNextResponse = true
	svc := newService(pool, gw)

	if _, err := start(ctx, pool, svc, oid); !errors.Is(err, payments.ErrGateway) {
		t.Fatalf("want gateway error, got %v", err)
	}
	if countPayments(t, pool, oid) != 0 {
		t.Fatal("a failed start must roll back")
	}
	id, err := start(ctx, pool, svc, oid)
	if err != nil {
		t.Fatal(err)
	}
	keys := gw.Keys()
	if gw.Created() != 1 || len(keys) != 2 || keys[0] != keys[1] {
		t.Fatalf("retry must reuse the idempotency key and get the same PaymentIntent; created %d, keys %v", gw.Created(), keys)
	}
	var piID string
	pool.QueryRow(`SELECT stripe_payment_intent_id FROM payments WHERE order_id = $1`, oid).Scan(&piID)
	if piID != id {
		t.Fatalf("stored %s, returned %s", piID, id)
	}
}

func TestNewAttemptAfterCancelAndOldSecretIsRefused(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := t.Context()
	oid := newOrder(t, pool, 1500)
	gw := paymentstest.New()
	svc := newService(pool, gw)

	first, err := start(ctx, pool, svc, oid)
	if err != nil {
		t.Fatal(err)
	}
	// Feature 06 sets canceled from the webhook; only then may a new attempt start.
	if _, err := pool.Exec(`UPDATE payments SET status = 'canceled' WHERE stripe_payment_intent_id = $1`, first); err != nil {
		t.Fatal(err)
	}
	second, err := start(ctx, pool, svc, oid)
	if err != nil {
		t.Fatal(err)
	}
	if keys := gw.Keys(); second == first || len(keys) != 2 || keys[1] != "pi-create:"+oid+":2" {
		t.Fatalf("want a new PaymentIntent for attempt 2, got %s keys %v", second, keys)
	}
	if _, err := svc.ClientSecret(ctx, oid, first); !errors.Is(err, payments.ErrSuperseded) {
		t.Fatalf("replaced PaymentIntent: want ErrSuperseded, got %v", err)
	}
}

func TestStartRejectsOrdersThatCannotBePaid(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := t.Context()
	gw := paymentstest.New()
	svc := newService(pool, gw)

	for _, st := range []string{"paid", "cancelled", "expired"} {
		oid := newOrder(t, pool, 1000)
		q := `UPDATE orders SET status = $2 WHERE id = $1`
		if st == "paid" {
			q = `UPDATE orders SET status = $2, paid_at = now() WHERE id = $1`
		}
		if _, err := pool.Exec(q, oid, st); err != nil {
			t.Fatal(err)
		}
		if _, err := start(ctx, pool, svc, oid); !errors.Is(err, payments.ErrNotPayable) {
			t.Fatalf("%s order: want ErrNotPayable, got %v", st, err)
		}
	}
	if _, err := start(ctx, pool, svc, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, orders.ErrNotFound) {
		t.Fatalf("unknown order: want ErrNotFound, got %v", err)
	}
	if gw.Created() != 0 {
		t.Fatal("no PaymentIntent may be created for an unpayable order")
	}
}
