package db_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lib/pq"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/testdb"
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

// newPayment inserts a payment for order and removes it (after its ledger rows) afterwards.
func newPayment(t *testing.T, pool *sql.DB, order string, attempt int, status string) string {
	t.Helper()
	ctx := context.Background()
	var id string
	pi := "pi_schematest" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := pool.QueryRowContext(ctx,
		`INSERT INTO payments (order_id, attempt, stripe_payment_intent_id, status, amount, currency)
		 VALUES ($1, $2, $3, $4, 1000, 'USD') RETURNING id`, order, attempt, pi, status).Scan(&id); err != nil {
		t.Fatal(err)
	}
	// Registered after newOrder: runs before the order is deleted.
	t.Cleanup(func() {
		if err := testdb.PurgeLedger(ctx, pool, `SELECT $1::uuid`, order); err != nil {
			t.Errorf("purge ledger: %v", err)
		}
		pool.ExecContext(ctx, `DELETE FROM payments WHERE id = $1`, id)
	})
	return id
}

type line struct {
	account, direction string
	amount             int64
	currency           string
}

// postJournal writes a journal and its lines in one transaction and commits, so the deferred
// balance check runs.
func postJournal(ctx context.Context, pool *sql.DB, order, payment string, lines ...line) error {
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var jid string
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO ledger_journals (kind, order_id, payment_id, currency)
		 VALUES ('payment_succeeded', $1, $2, 'USD') RETURNING id`, order, payment).Scan(&jid); err != nil {
		return err
	}
	for _, l := range lines {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO ledger_entries (journal_id, account, direction, amount, currency) VALUES ($1, $2, $3, $4, $5)`,
			jid, l.account, l.direction, l.amount, l.currency); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func wantAppendOnly(t *testing.T, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("want append-only rejection, got %v", err)
	}
}

func TestLedgerConstraints(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	order := newOrder(t, pool, "USD")
	paid := newPayment(t, pool, order, 1, "succeeded")
	other := newPayment(t, pool, order, 2, "canceled")
	debit := line{"stripe_receivable", "debit", 1000, "USD"}
	credit := line{"revenue", "credit", 1000, "USD"}

	if err := postJournal(ctx, pool, order, paid, debit, credit); err != nil {
		t.Fatalf("balanced journal: %v", err)
	}
	// One payment_succeeded journal per payment: the guard against booking a payment twice.
	wantConstraint(t, postJournal(ctx, pool, order, paid, debit, credit), "uq_ledger_journals_payment_succeeded")

	// Checked at commit: debits must equal credits, with at least two entries.
	wantConstraint(t, postJournal(ctx, pool, order, other, debit, line{"revenue", "credit", 900, "USD"}), "ck_ledger_journals_balanced")
	wantConstraint(t, postJournal(ctx, pool, order, other, debit), "ck_ledger_journals_balanced")
	wantConstraint(t, postJournal(ctx, pool, order, other), "ck_ledger_journals_balanced")

	wantConstraint(t, postJournal(ctx, pool, order, other, line{"stripe_receivable", "debit", 0, "USD"}, line{"revenue", "credit", 0, "USD"}), "ck_ledger_entries_amount_positive")
	wantConstraint(t, postJournal(ctx, pool, order, other, line{"cash", "debit", 1000, "USD"}, credit), "ck_ledger_entries_account")
	wantConstraint(t, postJournal(ctx, pool, order, other, line{"stripe_receivable", "up", 1000, "USD"}, credit), "ck_ledger_entries_direction")
	wantConstraint(t, postJournal(ctx, pool, order, other, line{"stripe_receivable", "debit", 1000, "EUR"}, credit), "fk_ledger_entries_journal")
	_, err := pool.ExecContext(ctx, `INSERT INTO ledger_journals (kind, order_id, payment_id, currency) VALUES ('refund', $1, $2, 'USD')`, order, other)
	wantConstraint(t, err, "ck_ledger_journals_kind")
	_, err = pool.ExecContext(ctx, `INSERT INTO ledger_journals (kind, order_id, payment_id, currency) VALUES ('payment_succeeded', $1, $2, 'EUR')`, order, other)
	wantConstraint(t, err, "fk_ledger_journals_order")
	// A journal's payment must belong to the journal's order.
	elsewhere := newPayment(t, pool, newOrder(t, pool, "USD"), 1, "succeeded")
	wantConstraint(t, postJournal(ctx, pool, order, elsewhere, debit, credit), "fk_ledger_journals_payment")

	// Append-only: no updates, deletes or truncates.
	for _, stmt := range []string{
		`UPDATE ledger_entries SET amount = 1 WHERE journal_id IN (SELECT id FROM ledger_journals WHERE payment_id = $1)`,
		`DELETE FROM ledger_entries WHERE journal_id IN (SELECT id FROM ledger_journals WHERE payment_id = $1)`,
		`UPDATE ledger_journals SET currency = 'USD' WHERE payment_id = $1`,
		`DELETE FROM ledger_journals WHERE payment_id = $1`,
	} {
		_, err := pool.ExecContext(ctx, stmt, paid)
		wantAppendOnly(t, err)
	}
	for _, table := range []string{"ledger_entries", "ledger_journals"} {
		_, err := pool.ExecContext(ctx, `TRUNCATE `+table+` CASCADE`)
		wantAppendOnly(t, err)
	}

	var journals, entries int
	if err := pool.QueryRowContext(ctx,
		`SELECT count(DISTINCT j.id), count(e.id) FROM ledger_journals j LEFT JOIN ledger_entries e ON e.journal_id = j.id WHERE j.order_id = $1`,
		order).Scan(&journals, &entries); err != nil {
		t.Fatal(err)
	}
	if journals != 1 || entries != 2 {
		t.Fatalf("only the first journal may remain: %d journals, %d entries", journals, entries)
	}
}

func TestOutboxAndFulfilmentConstraints(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	order := newOrder(t, pool, "USD")
	t.Cleanup(func() {
		pool.ExecContext(ctx, `DELETE FROM outbox WHERE order_id = $1`, order)
		pool.ExecContext(ctx, `DELETE FROM fulfilments WHERE order_id = $1`, order)
	})

	enqueue := func(topic string) error {
		_, err := pool.ExecContext(ctx, `INSERT INTO outbox (topic, order_id) VALUES ($1, $2)`, topic, order)
		return err
	}
	if err := enqueue("order.paid"); err != nil {
		t.Fatal(err)
	}
	// One order.paid message per order: an order can only be queued for fulfilment once.
	wantConstraint(t, enqueue("order.paid"), "uq_outbox_topic_order")
	wantConstraint(t, enqueue("order.shipped"), "ck_outbox_topic")
	_, err := pool.ExecContext(ctx, `UPDATE outbox SET attempts = -1 WHERE order_id = $1`, order)
	wantConstraint(t, err, "ck_outbox_attempts_nonneg")
	_, err = pool.ExecContext(ctx, `INSERT INTO outbox (topic, order_id) VALUES ('order.paid', $1)`, uuid.NewString())
	wantConstraint(t, err, "fk_outbox_order")

	fulfil := func() error {
		_, err := pool.ExecContext(ctx, `INSERT INTO fulfilments (order_id) VALUES ($1)`, order)
		return err
	}
	if err := fulfil(); err != nil {
		t.Fatal(err)
	}
	// One fulfilment per order, however often the outbox message runs.
	wantConstraint(t, fulfil(), "uq_fulfilments_order")
}

func TestRefundConstraints(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	order := newOrder(t, pool, "USD")
	payment := newPayment(t, pool, order, 1, "succeeded") // amount 1000
	t.Cleanup(func() {
		if err := testdb.PurgeLedger(ctx, pool, `SELECT $1::uuid`, order); err != nil {
			t.Errorf("purge ledger: %v", err)
		}
		pool.ExecContext(ctx, `DELETE FROM refunds WHERE order_id = $1`, order)
	})
	insert := func(q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}, amount int64, status string) (string, error) {
		var id string
		err := q.QueryRowContext(ctx,
			`INSERT INTO refunds (order_id, payment_id, amount, currency, reason, status, source)
			 VALUES ($1, $2, $3, 'USD', 'requested_by_customer', $4, 'api') RETURNING id`,
			order, payment, amount, status).Scan(&id)
		return id, err
	}

	// The safety trigger: active refunds never add up to more than the payment, even when rows
	// are written directly, skipping the service's own check.
	if _, err := insert(pool, 600, "pending"); err != nil {
		t.Fatal(err)
	}
	if _, err := insert(pool, 300, "succeeded"); err != nil {
		t.Fatal(err)
	}
	_, err := insert(pool, 200, "pending")
	wantConstraint(t, err, "ck_refunds_not_over_payment")
	failed, err := insert(pool, 900, "failed") // inactive: holds nothing back
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.ExecContext(ctx, `UPDATE refunds SET status = 'pending' WHERE id = $1`, failed)
	wantConstraint(t, err, "ck_refunds_not_over_payment")

	// Concurrent writers: the trigger locks the payment, so the second waits and then fails.
	if _, err := pool.ExecContext(ctx, `UPDATE refunds SET status = 'failed' WHERE order_id = $1`, order); err != nil {
		t.Fatal(err)
	}
	a, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Rollback()
	if _, err := insert(a, 700, "pending"); err != nil {
		t.Fatal(err)
	}
	second := make(chan error, 1)
	go func() {
		_, err := insert(pool, 700, "pending")
		second <- err
	}()
	time.Sleep(200 * time.Millisecond) // let the second writer block on the payment lock
	if err := a.Commit(); err != nil {
		t.Fatal(err)
	}
	wantConstraint(t, <-second, "ck_refunds_not_over_payment")

	_, err = insert(pool, 0, "failed")
	wantConstraint(t, err, "ck_refunds_amount_positive")
	_, err = insert(pool, 1, "refunded")
	wantConstraint(t, err, "ck_refunds_status")
	_, err = pool.ExecContext(ctx, `INSERT INTO refunds (order_id, payment_id, amount, currency, status, source)
		VALUES ($1, $2, 1, 'USD', 'failed', 'dashboard')`, order, payment)
	wantConstraint(t, err, "ck_refunds_dashboard_has_stripe_id")
	_, err = pool.ExecContext(ctx, `INSERT INTO refunds (order_id, payment_id, amount, currency, status, source)
		VALUES ($1, $2, 1, 'EUR', 'failed', 'api')`, order, payment)
	wantConstraint(t, err, "fk_refunds_payment")
	for range 2 {
		_, err = pool.ExecContext(ctx, `INSERT INTO refunds (order_id, payment_id, stripe_refund_id, amount, currency, status, source)
			VALUES ($1, $2, 're_dupeschematest', 1, 'USD', 'failed', 'dashboard')`, order, payment)
	}
	wantConstraint(t, err, "uq_refunds_stripe_refund_id")

	// Refund journals: one per kind and refund, and they must name the refund.
	refund, err := insert(pool, 1, "failed")
	if err != nil {
		t.Fatal(err)
	}
	postRefundJournal := func(kind string, refundID any) error {
		tx, err := pool.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var jid string
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO ledger_journals (kind, order_id, payment_id, refund_id, currency) VALUES ($1, $2, $3, $4, 'USD') RETURNING id`,
			kind, order, payment, refundID).Scan(&jid); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ledger_entries (journal_id, account, direction, amount, currency)
			VALUES ($1, 'revenue', 'debit', 1, 'USD'), ($1, 'stripe_receivable', 'credit', 1, 'USD')`, jid); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err := postRefundJournal("refund_succeeded", refund); err != nil {
		t.Fatal(err)
	}
	wantConstraint(t, postRefundJournal("refund_succeeded", refund), "uq_ledger_journals_kind_refund")
	wantConstraint(t, postRefundJournal("refund_reversed", nil), "ck_ledger_journals_kind_refs")
	wantConstraint(t, postRefundJournal("refund_bonus", refund), "ck_ledger_journals_kind")
}

func TestDisputeConstraints(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	order := newOrder(t, pool, "USD")
	payment := newPayment(t, pool, order, 1, "succeeded")
	t.Cleanup(func() {
		if err := testdb.PurgeLedger(ctx, pool, `SELECT $1::uuid`, order); err != nil {
			t.Errorf("purge ledger: %v", err)
		}
		pool.ExecContext(ctx, `DELETE FROM disputes WHERE order_id = $1`, order)
	})
	insert := func(stripeID, status string, closed bool) (string, error) {
		var id string
		err := pool.QueryRowContext(ctx,
			`INSERT INTO disputes (stripe_dispute_id, order_id, payment_id, amount, currency, reason, status, closed_at)
			 VALUES ($1, $2, $3, 500, 'USD', 'fraudulent', $4, CASE WHEN $5 THEN now() END) RETURNING id`,
			stripeID, order, payment, status, closed).Scan(&id)
		return id, err
	}
	sid := "du_schematest" + strings.ReplaceAll(uuid.NewString(), "-", "")
	dispute, err := insert(sid, "needs_response", false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = insert(sid, "needs_response", false)
	wantConstraint(t, err, "uq_disputes_stripe_dispute_id")
	_, err = insert("du_schematest2"+sid[13:], "won", false)
	wantConstraint(t, err, "ck_disputes_closed_at_matches_status")
	_, err = insert("du_schematest3"+sid[13:], "reversed", false)
	wantConstraint(t, err, "ck_disputes_status")
	_, err = insert("ch_schematest", "needs_response", false)
	wantConstraint(t, err, "ck_disputes_stripe_dispute_id_format")

	// Dispute journals: one per Stripe balance transaction.
	post := func(btID any) error {
		tx, err := pool.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var jid string
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO ledger_journals (kind, order_id, payment_id, dispute_id, stripe_balance_transaction_id, currency)
			 VALUES ('dispute_funds_withdrawn', $1, $2, $3, $4, 'USD') RETURNING id`, order, payment, dispute, btID).Scan(&jid); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ledger_entries (journal_id, account, direction, amount, currency)
			VALUES ($1, 'dispute_losses', 'debit', 500, 'USD'), ($1, 'stripe_receivable', 'credit', 500, 'USD')`, jid); err != nil {
			return err
		}
		return tx.Commit()
	}
	bt := "txn_schematest" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := post(bt); err != nil {
		t.Fatal(err)
	}
	wantConstraint(t, post(bt), "uq_ledger_journals_stripe_balance_transaction_id")
	wantConstraint(t, post(nil), "ck_ledger_journals_kind_refs")
}
