package metrics_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/metrics"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/outbox"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/testdb"
)

// The test database is shared with other packages' tests, so the gauges are checked for at
// least this test's own rows, never for exact counts.
func TestDBCollectorReadsStuckWork(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := context.Background()
	customer := "metrics-test-" + uuid.NewString()
	evtID := "evt_metricstest" + uuid.NewString()[:8]
	var orderID, paymentID string
	if err := pool.QueryRowContext(ctx,
		`INSERT INTO orders (customer_id, total_amount, currency, status, paid_at) VALUES ($1, 1000, 'USD', 'paid', now()) RETURNING id::text`,
		customer).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.ExecContext(ctx, `DELETE FROM refunds WHERE order_id = $1`, orderID)
		pool.ExecContext(ctx, `DELETE FROM payments WHERE order_id = $1`, orderID)
		pool.ExecContext(ctx, `DELETE FROM outbox WHERE order_id = $1`, orderID)
		pool.ExecContext(ctx, `DELETE FROM orders WHERE id = $1`, orderID)
		pool.ExecContext(ctx, `DELETE FROM stripe_events WHERE id = $1`, evtID)
	})
	// A dead outbox message: it reached the worker's maximum attempts.
	if _, err := pool.ExecContext(ctx,
		`INSERT INTO outbox (topic, order_id, attempts, created_at) VALUES ('order.paid', $1, $2, now() - interval '2 hours')`,
		orderID, outbox.DefaultMaxAttempts); err != nil {
		t.Fatal(err)
	}
	// A refund pending for two hours.
	if err := pool.QueryRowContext(ctx,
		`INSERT INTO payments (order_id, attempt, stripe_payment_intent_id, amount, currency, status)
		 VALUES ($1, 1, $2, 1000, 'USD', 'succeeded') RETURNING id::text`,
		orderID, "pi_metricstest"+strings.ReplaceAll(uuid.NewString()[:8], "-", "")).Scan(&paymentID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx,
		`INSERT INTO refunds (order_id, payment_id, amount, currency, status, source, created_at)
		 VALUES ($1, $2, 100, 'USD', 'pending', 'api', now() - interval '2 hours')`, orderID, paymentID); err != nil {
		t.Fatal(err)
	}
	// A flagged event.
	if _, err := pool.ExecContext(ctx,
		`INSERT INTO stripe_events (id, type, payload, status, processed_at) VALUES ($1, 'payment_intent.succeeded', '{}', 'flagged', now())`, evtID); err != nil {
		t.Fatal(err)
	}

	m := metrics.New(pool)
	if value(t, m, "db_stats_scrape_success") != 1 {
		t.Fatal("collector could not read the database")
	}
	if value(t, m, "outbox_dead_messages") < 1 {
		t.Fatal("dead outbox message not counted")
	}
	if value(t, m, "refunds_pending") < 1 || value(t, m, "refunds_oldest_pending_age_seconds") < 7000 {
		t.Fatal("pending refund not seen")
	}
	if value(t, m, "webhook_events_flagged") < 1 {
		t.Fatal("flagged event not counted")
	}
	// The dead message is not pending: the worker no longer retries it.
	for _, name := range []string{"outbox_pending_messages", "outbox_oldest_pending_age_seconds"} {
		if count(t, m, name) != 1 {
			t.Fatalf("%s missing", name)
		}
	}
	checkLabelsSafe(t, m)
}

func TestDBCollectorWithDatabaseDown(t *testing.T) {
	pool := testdb.Pool(t)
	m := metrics.New(pool)
	pool.Close() // every query now fails
	if value(t, m, "db_stats_scrape_success") != 0 {
		t.Fatal("want db_stats_scrape_success 0")
	}
	if count(t, m, "webhook_events_flagged") != 0 {
		t.Fatal("a gauge was reported without its data")
	}
	// The rest of the scrape still works.
	value(t, m, "reconcile_runs_total", "result", "clean")
}
