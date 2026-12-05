package db_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"

	"github.com/lib/pq"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
)

// testPool connects to a migrated Postgres given by TEST_DATABASE_URL.
// Tests skip when it is unset so `go test ./...` works without a database.
func testPool(t *testing.T) *sql.DB {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	if err := db.Migrate(url); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	return pool
}

// wantConstraint asserts err is a Postgres error naming the given constraint.
func wantConstraint(t *testing.T, err error, name string) {
	t.Helper()
	var pgErr *pq.Error
	if !errors.As(err, &pgErr) {
		t.Fatalf("want constraint %s violation, got %v", name, err)
	}
	if pgErr.Constraint != name {
		t.Fatalf("want constraint %s, got %s (%s)", name, pgErr.Constraint, pgErr.Message)
	}
}

func newProduct(t *testing.T, pool *sql.DB, price int64, cur string) string {
	t.Helper()
	var id string
	err := pool.QueryRowContext(context.Background(),
		`INSERT INTO products (name, price_amount, currency) VALUES ('p', $1, $2) RETURNING id`, price, cur).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.ExecContext(context.Background(), `DELETE FROM products WHERE id = $1`, id) })
	return id
}

func newOrder(t *testing.T, pool *sql.DB, cur string) string {
	t.Helper()
	var id string
	err := pool.QueryRowContext(context.Background(),
		`INSERT INTO orders (customer_id, total_amount, currency) VALUES ('c1', 0, $1) RETURNING id`, cur).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	// Deleting the order cascades to its items, so it must go before its products.
	t.Cleanup(func() { pool.ExecContext(context.Background(), `DELETE FROM orders WHERE id = $1`, id) })
	return id
}

func TestProductConstraints(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		price int64
		cur   string
		want  string
	}{
		{"zero price", 0, "USD", "ck_products_price_positive"},
		{"negative price", -5, "USD", "ck_products_price_positive"},
		{"lowercase currency", 100, "usd", "ck_products_currency_iso"},
		{"digit currency", 100, "U5D", "ck_products_currency_iso"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pool.ExecContext(ctx,
				`INSERT INTO products (name, price_amount, currency) VALUES ('x', $1, $2)`, tc.price, tc.cur)
			wantConstraint(t, err, tc.want)
		})
	}
}

func TestOrderConstraints(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	_, err := pool.ExecContext(ctx, `INSERT INTO orders (customer_id, total_amount, currency) VALUES ('c', -1, 'USD')`)
	wantConstraint(t, err, "ck_orders_total_nonneg")

	_, err = pool.ExecContext(ctx, `INSERT INTO orders (customer_id, status, total_amount, currency) VALUES ('c', 'bogus', 0, 'USD')`)
	wantConstraint(t, err, "ck_orders_status")

	// paid without paid_at, and paid_at without paid status, are both rejected.
	_, err = pool.ExecContext(ctx, `INSERT INTO orders (customer_id, status, total_amount, currency) VALUES ('c', 'paid', 0, 'USD')`)
	wantConstraint(t, err, "ck_orders_paid_at_matches_status")
	_, err = pool.ExecContext(ctx, `INSERT INTO orders (customer_id, total_amount, currency, paid_at) VALUES ('c', 0, 'USD', now())`)
	wantConstraint(t, err, "ck_orders_paid_at_matches_status")
}

func TestOrderUpdatedAtTrigger(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	id := newOrder(t, pool, "USD")
	var advanced bool
	err := pool.QueryRowContext(ctx, `
		WITH u AS (UPDATE orders SET status = 'awaiting_payment', version = version + 1
		           WHERE id = $1 RETURNING updated_at, created_at)
		SELECT updated_at > created_at FROM u`, id).Scan(&advanced)
	if err != nil {
		t.Fatal(err)
	}
	if !advanced {
		t.Fatal("updated_at not advanced by trigger")
	}
}

func TestOrderItemConstraints(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	prod := newProduct(t, pool, 500, "USD")
	ord := newOrder(t, pool, "USD")

	insert := func(order, product string, qty, unit int64, cur string) error {
		_, err := pool.ExecContext(ctx,
			`INSERT INTO order_items (order_id, product_id, quantity, unit_amount, currency) VALUES ($1,$2,$3,$4,$5)`,
			order, product, qty, unit, cur)
		return err
	}

	wantConstraint(t, insert(ord, prod, 0, 500, "USD"), "ck_order_items_quantity_positive")
	wantConstraint(t, insert(ord, prod, -2, 500, "USD"), "ck_order_items_quantity_positive")
	wantConstraint(t, insert(ord, prod, 1, 0, "USD"), "ck_order_items_unit_amount_positive")
	// Currency must match the order and the product.
	wantConstraint(t, insert(ord, prod, 1, 500, "EUR"), "fk_order_items_order")

	if err := insert(ord, prod, 2, 500, "USD"); err != nil {
		t.Fatalf("valid item rejected: %v", err)
	}
	wantConstraint(t, insert(ord, prod, 1, 500, "USD"), "uq_order_items_order_product")

	// Order currency matches but product currency does not.
	eurProd := newProduct(t, pool, 500, "EUR")
	wantConstraint(t, insert(ord, eurProd, 1, 500, "USD"), "fk_order_items_product")
}

func TestIdempotencyKeyConstraints(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE scope = 'test-scope'`); err != nil {
		t.Fatal(err)
	}
	ins := `INSERT INTO idempotency_keys (scope, key, request_hash) VALUES ($1, $2, 'h')`

	if _, err := pool.ExecContext(ctx, ins, "test-scope", "k1"); err != nil {
		t.Fatal(err)
	}
	_, err := pool.ExecContext(ctx, ins, "test-scope", "k1")
	wantConstraint(t, err, "pk_idempotency_keys")

	// Same key in another scope is fine.
	if _, err := pool.ExecContext(ctx, ins, "test-scope-2", "k1"); err != nil {
		t.Fatalf("same key in other scope rejected: %v", err)
	}
	t.Cleanup(func() {
		pool.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE scope IN ('test-scope','test-scope-2')`)
	})

	_, err = pool.ExecContext(ctx, ins, "test-scope", "")
	wantConstraint(t, err, "ck_idempotency_key_not_blank")

	// Response code and body must be saved together.
	_, err = pool.ExecContext(ctx, `UPDATE idempotency_keys SET response_code = 201 WHERE scope='test-scope' AND key='k1'`)
	wantConstraint(t, err, "ck_idempotency_response_complete")
	_, err = pool.ExecContext(ctx, `UPDATE idempotency_keys SET response_code = 99, response_body = '{}' WHERE scope='test-scope' AND key='k1'`)
	wantConstraint(t, err, "ck_idempotency_response_code_http")
	if _, err := pool.ExecContext(ctx, `UPDATE idempotency_keys SET response_code = 201, response_body = '{"ok":true}' WHERE scope='test-scope' AND key='k1'`); err != nil {
		t.Fatal(err)
	}
}

func TestPaymentConstraints(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	order := newOrder(t, pool, "USD")
	// Registered after newOrder, so it runs first: payments must go before their order.
	t.Cleanup(func() { pool.ExecContext(ctx, `DELETE FROM payments WHERE order_id = $1`, order) })

	insert := func(attempt int, pi, status string, amount int64, cur string) error {
		_, err := pool.ExecContext(ctx,
			`INSERT INTO payments (order_id, attempt, stripe_payment_intent_id, status, amount, currency) VALUES ($1, $2, $3, $4, $5, $6)`,
			order, attempt, pi, status, amount, cur)
		return err
	}

	if err := insert(1, "pi_first", "requires_payment_method", 1000, "USD"); err != nil {
		t.Fatal(err)
	}
	// A second live payment for the same order is rejected, whatever live status it has.
	for _, st := range []string{"requires_payment_method", "requires_action", "processing", "succeeded"} {
		wantConstraint(t, insert(2, "pi_second", st, 1000, "USD"), "uq_payments_one_live_per_order")
	}
	wantConstraint(t, insert(2, "pi_first", "canceled", 1000, "USD"), "uq_payments_stripe_payment_intent_id")
	wantConstraint(t, insert(1, "pi_other", "canceled", 1000, "USD"), "uq_payments_order_attempt")
	wantConstraint(t, insert(2, "pi_other", "canceled", 0, "USD"), "ck_payments_amount_positive")
	wantConstraint(t, insert(2, "pi_other", "canceled", 1000, "EUR"), "fk_payments_order")
	wantConstraint(t, insert(2, "pi_other", "paid", 1000, "USD"), "ck_payments_status")
	// No "failed": a declined PaymentIntent is still payable at Stripe, so it must stay live.
	wantConstraint(t, insert(2, "pi_other", "failed", 1000, "USD"), "ck_payments_status")
	wantConstraint(t, insert(2, "not-a-pi", "canceled", 1000, "USD"), "ck_payments_stripe_pi_id_format")
	wantConstraint(t, insert(0, "pi_other", "canceled", 1000, "USD"), "ck_payments_attempt_positive")

	// Once the live payment is canceled, a new attempt may go live.
	if _, err := pool.ExecContext(ctx, `UPDATE payments SET status = 'canceled' WHERE stripe_payment_intent_id = 'pi_first'`); err != nil {
		t.Fatal(err)
	}
	if err := insert(2, "pi_second", "requires_payment_method", 1000, "USD"); err != nil {
		t.Fatalf("new attempt after a canceled one: %v", err)
	}
}

func TestStripeEventConstraints(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	t.Cleanup(func() { pool.ExecContext(ctx, `DELETE FROM stripe_events WHERE id LIKE 'evt_schematest%'`) })

	insert := func(id, typ, status string, processed bool, errText any) error {
		_, err := pool.ExecContext(ctx,
			`INSERT INTO stripe_events (id, type, payload, status, processed_at, error)
			 VALUES ($1, $2, '{}', $3, CASE WHEN $4 THEN now() END, $5)`, id, typ, status, processed, errText)
		return err
	}

	if err := insert("evt_schematest1", "payment_intent.succeeded", "received", false, nil); err != nil {
		t.Fatal(err)
	}
	// The primary key is the webhook dedupe guard.
	wantConstraint(t, insert("evt_schematest1", "payment_intent.succeeded", "received", false, nil), "pk_stripe_events")
	var n int64
	res, err := pool.ExecContext(ctx, `INSERT INTO stripe_events (id, type, payload) VALUES ('evt_schematest1', 'x', '{}') ON CONFLICT (id) DO NOTHING`)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ = res.RowsAffected(); n != 0 {
		t.Fatalf("duplicate insert with ON CONFLICT must affect 0 rows, got %d", n)
	}

	wantConstraint(t, insert("not-an-event", "x", "received", false, nil), "ck_stripe_events_id_format")
	wantConstraint(t, insert("evt_schematest2", " ", "received", false, nil), "ck_stripe_events_type_not_blank")
	wantConstraint(t, insert("evt_schematest2", "x", "failed", true, nil), "ck_stripe_events_status")
	wantConstraint(t, insert("evt_schematest2", "x", "processed", false, nil), "ck_stripe_events_processed_at_matches_status")
	wantConstraint(t, insert("evt_schematest2", "x", "received", true, nil), "ck_stripe_events_processed_at_matches_status")
	wantConstraint(t, insert("evt_schematest2", "x", "processed", true, "boom"), "ck_stripe_events_error_only_when_flagged")
	if err := insert("evt_schematest2", "x", "flagged", true, "amount mismatch"); err != nil {
		t.Fatalf("flagged event with error: %v", err)
	}
}
