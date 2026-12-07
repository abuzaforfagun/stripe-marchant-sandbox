package reconcile_test

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments/paymentstest"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/reconcile"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/refunds"
)

// The plan's main test: a payment's succeeded webhook was lost. A run pays the order exactly
// once and stores the event; a second run changes nothing.
func TestRunHealsLostPaymentSucceeded(t *testing.T) {
	e := newEnv(t)
	oid, _, pi := e.payingOrder(t)
	if _, err := e.pool.Exec(`UPDATE payments SET status = 'processing' WHERE stripe_payment_intent_id = $1`, pi); err != nil {
		t.Fatal(err)
	}
	e.gw.SetStatus(pi, "succeeded", "")
	evt := e.event(t, "payment_intent.succeeded", pi) // at Stripe, never delivered
	e.age(t, oid)

	r := e.run(t)
	if got := e.orderStatus(t, oid); got != "paid" {
		t.Fatalf("order: want paid, got %s", got)
	}
	if e.journals(t, oid, "payment_succeeded") != 1 || e.outboxRows(t, oid) != 1 {
		t.Fatalf("want one journal and one outbox row, got %d and %d", e.journals(t, oid, "payment_succeeded"), e.outboxRows(t, oid))
	}
	if got := e.eventStatus(t, evt); got != "processed" {
		t.Fatalf("event: want processed, got %s", got)
	}
	if r.Did.Synced["payment"] < 1 || r.Did.Changed["payment"] < 1 || r.Did.EventsReplayed["processed"] < 1 {
		t.Fatalf("report did not count the work: %+v", r.Did)
	}

	var version int
	e.scan(t, `SELECT version FROM orders WHERE id = $1::uuid`, []any{oid}, &version)
	e.run(t)
	var after int
	e.scan(t, `SELECT version FROM orders WHERE id = $1::uuid`, []any{oid}, &after)
	if after != version || e.journals(t, oid, "payment_succeeded") != 1 || e.outboxRows(t, oid) != 1 {
		t.Fatalf("second run changed something: version %d -> %d", version, after)
	}
	e.noImbalancesFor(t, oid)
}

// A pending refund whose refund.updated was lost becomes succeeded, with one journal.
func TestRunHealsStuckRefund(t *testing.T) {
	e := newEnv(t)
	oid, _, _ := e.paidOrder(t)
	e.gw.SetRefundCreate(paymentstest.RefundCreate{Status: "pending"})
	ctx := context.Background()
	tx, err := e.pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := e.refunds.Create(ctx, tx, refunds.CreateInput{ID: refunds.NewID(oid, uuid.NewString()), OrderID: oid}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var reID, status string
	e.scan(t, `SELECT stripe_refund_id, status FROM refunds WHERE order_id = $1::uuid`, []any{oid}, &reID, &status)
	if status != "pending" {
		t.Fatalf("refund should start pending, got %s", status)
	}
	e.gw.SetRefundStatus(reID, "succeeded", "")
	e.age(t, oid)

	e.run(t)
	e.scan(t, `SELECT status FROM refunds WHERE stripe_refund_id = $1`, []any{reID}, &status)
	if status != "succeeded" || e.journals(t, oid, "refund_succeeded") != 1 {
		t.Fatalf("refund %s with %d journals", status, e.journals(t, oid, "refund_succeeded"))
	}
	if got := e.orderStatus(t, oid); got != "refunded" {
		t.Fatalf("order: want refunded, got %s", got)
	}
	e.run(t)
	if n := e.journals(t, oid, "refund_succeeded"); n != 1 {
		t.Fatalf("second run booked again: %d journals", n)
	}
	e.noImbalancesFor(t, oid)
}

// A dispute whose funds_withdrawn event was lost gets its journal.
func TestRunHealsStuckDispute(t *testing.T) {
	e := newEnv(t)
	oid, _, pi := e.paidOrder(t)
	d := payments.Dispute{ID: paymentstest.NewID("du_"), PaymentIntentID: pi, Amount: price, Currency: "USD",
		Reason: "fraudulent", Status: "needs_response"}
	e.gw.SetDispute(d)
	e.deliver(t, e.event(t, "charge.dispute.created", d.ID))

	d.BalanceTransactions = []payments.BalanceTransaction{{ID: paymentstest.NewID("txn_"), Amount: -price, Fee: 1500, Net: -price - 1500, Currency: "USD"}}
	e.gw.SetDispute(d) // funds withdrawn at Stripe; the event never came
	e.age(t, oid)

	e.run(t)
	e.run(t)
	if n := e.journals(t, oid, "dispute_funds_withdrawn"); n != 1 {
		t.Fatalf("want one dispute_funds_withdrawn journal, got %d", n)
	}
}

// A stuck payment whose amount differs at Stripe is flagged in the report, and nothing changes.
func TestRunFlagsAmountMismatch(t *testing.T) {
	e := newEnv(t)
	oid, _, pi := e.payingOrder(t)
	e.gw.SetStatus(pi, "succeeded", "")
	e.gw.SetAmount(pi, price+1)
	e.age(t, oid)

	r := e.run(t)
	if !slices.ContainsFunc(r.Money.Flagged, func(f reconcile.Flag) bool { return f.Kind == "payment" && f.ID == pi }) {
		t.Fatalf("payment %s not flagged: %+v", pi, r.Money.Flagged)
	}
	if !r.HasProblems() {
		t.Fatal("a flag is a problem")
	}
	if e.orderStatus(t, oid) != "awaiting_payment" || e.paymentStatus(t, pi) != "requires_payment_method" {
		t.Fatalf("flagged sync changed state: order %s, payment %s", e.orderStatus(t, oid), e.paymentStatus(t, pi))
	}
}
