package reconcile_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/outbox"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/reconcile"
)

// Each kind of problem, built on purpose, appears in its list.
func TestReportListsProblems(t *testing.T) {
	e := newEnv(t)

	// A PaymentIntent at Stripe with no payment row.
	orphan := e.gw.AddPaymentIntent(500, "USD", "succeeded", "3f2c1a8e-1111-4c2b-9a3d-000000000001")
	junk := e.gw.AddPaymentIntent(700, "USD", "processing", "Jane Doe, 1 Main St")

	// Money taken for an order that is expired.
	expiredOid, expiredPayment, expiredPI := e.payingOrder(t)
	e.gw.SetStatus(expiredPI, "succeeded", "")
	if _, err := e.pool.Exec(`UPDATE payments SET status = 'succeeded' WHERE id = $1::uuid`, expiredPayment); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(`UPDATE orders SET status = 'expired' WHERE id = $1::uuid`, expiredOid); err != nil {
		t.Fatal(err)
	}

	// A flagged event.
	evt := e.event(t, "payment_intent.succeeded", "pi_none")
	if _, err := e.pool.Exec(`INSERT INTO stripe_events (id, type, payload, status, error, processed_at)
		VALUES ($1, 'payment_intent.succeeded', '{}', 'flagged', 'test', now())`, evt); err != nil {
		t.Fatal(err)
	}

	// An outbox message that hit the worker's max attempts.
	paidOid, _, _ := e.paidOrder(t)
	var msgID string
	e.scan(t, `UPDATE outbox SET attempts = $2 WHERE order_id = $1::uuid RETURNING id::text`,
		[]any{paidOid, outbox.DefaultMaxAttempts}, &msgID)

	r := e.run(t)
	if !slices.ContainsFunc(r.Money.IntentsWithoutPayment, func(o reconcile.OrphanIntent) bool {
		return o.ID == orphan.ID && o.OrderID == "3f2c1a8e-1111-4c2b-9a3d-000000000001" && o.Amount == 500
	}) {
		t.Errorf("orphan PaymentIntent not listed: %+v", r.Money.IntentsWithoutPayment)
	}
	// Free-text metadata never reaches the report.
	if !slices.ContainsFunc(r.Money.IntentsWithoutPayment, func(o reconcile.OrphanIntent) bool { return o.ID == junk.ID && o.OrderID == "" }) {
		t.Errorf("orphan with free-text metadata: %+v", r.Money.IntentsWithoutPayment)
	}
	if !slices.Contains(r.Money.PaidButOrderNotPaid, expiredPayment) {
		t.Errorf("payment on expired order not listed: %v", r.Money.PaidButOrderNotPaid)
	}
	if r.Waiting.FlaggedEvents < 1 || r.Waiting.OldestFlaggedEvent == nil {
		t.Errorf("flagged event not counted: %+v", r.Waiting)
	}
	if !slices.Contains(r.Waiting.DeadOutboxMessages, msgID) {
		t.Errorf("dead outbox message not listed: %v", r.Waiting.DeadOutboxMessages)
	}
	if !r.HasProblems() {
		t.Error("report should have problems")
	}
	// A paid order's own PaymentIntent is not an orphan.
	if slices.ContainsFunc(r.Money.IntentsWithoutPayment, func(o reconcile.OrphanIntent) bool { return o.ID != orphan.ID && o.ID != junk.ID }) {
		t.Errorf("known PaymentIntent listed as orphan: %+v", r.Money.IntentsWithoutPayment)
	}
}

// An empty report has no problems: `make reconcile` exits 0.
func TestEmptyReportIsClean(t *testing.T) {
	if (reconcile.Report{}).HasProblems() {
		t.Fatal("empty report has problems")
	}
}

// While one run holds the lock, another does nothing.
func TestOneRunAtATime(t *testing.T) {
	e := newEnv(t)
	oid := e.order(t)
	e.age(t, oid)

	tx, err := e.pool.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, reconcile.LockKey); err != nil {
		t.Fatal(err)
	}
	if _, err := e.rec.Run(t.Context()); !errors.Is(err, reconcile.ErrAlreadyRunning) {
		t.Fatalf("want ErrAlreadyRunning, got %v", err)
	}
	if got := e.orderStatus(t, oid); got != "pending" {
		t.Fatalf("a skipped run changed the order: %s", got)
	}

	tx.Rollback() // the first run ends
	e.run(t)
	if got := e.orderStatus(t, oid); got != "expired" {
		t.Fatalf("next run: want expired, got %s", got)
	}
}
