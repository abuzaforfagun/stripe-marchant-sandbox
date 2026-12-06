package http_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments/paymentstest"
)

func disputeObject(id string) string {
	// Stale payload values and evidence with personal data: neither is trusted nor stored.
	return fmt.Sprintf(`{"id":%q,"object":"dispute","status":"won","amount":1,
		"evidence":{"customer_email_address":"someone@example.com"}}`, id)
}

type entry struct {
	account, direction string
	amount             int64
}

func disputeEntries(t *testing.T, e *env, oid, kind string) []entry {
	t.Helper()
	rows, err := e.pool.Query(`SELECT le.account, le.direction, le.amount FROM ledger_entries le
		JOIN ledger_journals lj ON lj.id = le.journal_id
		WHERE lj.order_id = $1 AND lj.kind = $2 ORDER BY le.account`, oid, kind)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []entry
	for rows.Next() {
		var en entry
		rows.Scan(&en.account, &en.direction, &en.amount)
		out = append(out, en)
	}
	return out
}

func TestDisputeLifecycle(t *testing.T) {
	e := newEnvPrice(t, 10000)
	oid, pi := paidOrder(t, e)
	due := time.Now().Add(7 * 24 * time.Hour).UTC().Truncate(time.Second)
	d := payments.Dispute{
		ID: paymentstest.NewID("du_"), PaymentIntentID: pi, Amount: 10000, Currency: "USD",
		Reason: "fraudulent", Status: "needs_response", EvidenceDueBy: &due,
	}

	// created: saved and shown on the order, no money moved.
	e.gw.SetDispute(d)
	evt := sendObject(t, e, "charge.dispute.created", disputeObject(d.ID))
	if st, _ := eventStatus(t, e, evt); st != "processed" {
		t.Fatalf("created: %s", st)
	}
	o := getOrderDetail(t, e, oid)
	if o.Dispute == nil || o.Dispute.Status != "needs_response" || o.Dispute.Amount != 10000 ||
		o.Dispute.Reason != "fraudulent" || o.Dispute.EvidenceDueBy == nil || !o.Dispute.EvidenceDueBy.Equal(due) || o.Status != "paid" {
		t.Fatalf("after created: %+v %+v", o, o.Dispute)
	}
	if n := countJournals(t, e, oid, "dispute_funds_withdrawn"); n != 0 {
		t.Fatalf("created should not book, got %d journals", n)
	}
	var stored string
	e.pool.QueryRow(`SELECT payload::text FROM stripe_events WHERE id = $1`, evt).Scan(&stored)
	if strings.Contains(stored, "someone@example.com") {
		t.Fatal("dispute evidence was stored")
	}

	// A refund during an open dispute is refused.
	if code, _, b := refund(t, e, oid, uuid.NewString(), `{"amount":100}`); code != 409 {
		t.Fatalf("refund during dispute: want 409, got %d %s", code, b)
	}

	// funds_withdrawn, repeated and out of order: one journal with the amount and the fee.
	d.BalanceTransactions = []payments.BalanceTransaction{{ID: paymentstest.NewID("txn_"), Amount: -10000, Fee: 1500, Net: -11500, Currency: "USD"}}
	e.gw.SetDispute(d)
	for _, typ := range []string{"charge.dispute.funds_withdrawn", "charge.dispute.funds_withdrawn", "charge.dispute.created", "charge.dispute.updated"} {
		sendObject(t, e, typ, disputeObject(d.ID))
	}
	if n := countJournals(t, e, oid, "dispute_funds_withdrawn"); n != 1 {
		t.Fatalf("want 1 withdrawn journal, got %d", n)
	}
	want := []entry{{"dispute_losses", "debit", 10000}, {"stripe_fees", "debit", 1500}, {"stripe_receivable", "credit", 11500}}
	if got := disputeEntries(t, e, oid, "dispute_funds_withdrawn"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("withdrawn entries: got %v, want %v", got, want)
	}

	// won, funds reinstated with the fee given back: the opposite journal, once.
	d.Status = "won"
	d.BalanceTransactions = append(d.BalanceTransactions, payments.BalanceTransaction{ID: paymentstest.NewID("txn_"), Amount: 10000, Fee: -1500, Net: 11500, Currency: "USD"})
	e.gw.SetDispute(d)
	sendObject(t, e, "charge.dispute.funds_reinstated", disputeObject(d.ID))
	sendObject(t, e, "charge.dispute.closed", disputeObject(d.ID))
	if n := countJournals(t, e, oid, "dispute_funds_reinstated"); n != 1 {
		t.Fatalf("want 1 reinstated journal, got %d", n)
	}
	want = []entry{{"dispute_losses", "credit", 10000}, {"stripe_fees", "credit", 1500}, {"stripe_receivable", "debit", 11500}}
	if got := disputeEntries(t, e, oid, "dispute_funds_reinstated"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("reinstated entries: got %v, want %v", got, want)
	}
	if o := getOrderDetail(t, e, oid); o.Dispute == nil || o.Dispute.Status != "won" {
		t.Fatalf("after won: %+v", o.Dispute)
	}

	// A dispute never leaves a final status: Stripe saying otherwise is flagged, nothing changes.
	d.Status = "under_review"
	e.gw.SetDispute(d)
	evt = sendObject(t, e, "charge.dispute.updated", disputeObject(d.ID))
	if st, detail := eventStatus(t, e, evt); st != "flagged" || !detail.Valid {
		t.Fatalf("leaving won: want flagged, got %s", st)
	}
	if o := getOrderDetail(t, e, oid); o.Dispute.Status != "won" {
		t.Fatalf("status changed to %s", o.Dispute.Status)
	}

	// Won: refunds are possible again.
	if code, _, b := refund(t, e, oid, uuid.NewString(), `{"amount":100}`); code != 202 {
		t.Fatalf("refund after won: %d %s", code, b)
	}
	checkQueries(t, e, oid)
}

func TestDisputeInquiryAndZeroFee(t *testing.T) {
	e := newEnvPrice(t, 10000)
	oid, pi := paidOrder(t, e)
	d := payments.Dispute{ID: paymentstest.NewID("du_"), PaymentIntentID: pi, Amount: 4000, Currency: "USD",
		Reason: "general", Status: "warning_needs_response"}
	e.gw.SetDispute(d)
	sendObject(t, e, "charge.dispute.created", disputeObject(d.ID))
	if code, _, _ := refund(t, e, oid, uuid.NewString(), `{}`); code != 409 {
		t.Fatalf("refund during inquiry: want 409, got %d", code)
	}

	// Lost with no fee: the journal has no fee entry and still balances.
	d.Status = "lost"
	d.BalanceTransactions = []payments.BalanceTransaction{{ID: paymentstest.NewID("txn_"), Amount: -4000, Fee: 0, Net: -4000, Currency: "USD"}}
	e.gw.SetDispute(d)
	sendObject(t, e, "charge.dispute.closed", disputeObject(d.ID))
	want := []entry{{"dispute_losses", "debit", 4000}, {"stripe_receivable", "credit", 4000}}
	if got := disputeEntries(t, e, oid, "dispute_funds_withdrawn"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("entries: got %v, want %v", got, want)
	}
	// Lost: the customer already has the money back, so a refund would pay twice.
	if code, _, _ := refund(t, e, oid, uuid.NewString(), `{}`); code != 409 {
		t.Fatalf("refund after lost: want 409, got %d", code)
	}
	checkQueries(t, e, oid)
}

func TestDisputeOnUnknownPaymentIsIgnored(t *testing.T) {
	e := newEnv(t)
	d := payments.Dispute{ID: paymentstest.NewID("du_"), PaymentIntentID: "pi_notours", Amount: 100, Currency: "USD", Reason: "general", Status: "needs_response"}
	e.gw.SetDispute(d)
	evt := sendObject(t, e, "charge.dispute.created", disputeObject(d.ID))
	if st, _ := eventStatus(t, e, evt); st != "ignored" {
		t.Fatalf("want ignored, got %s", st)
	}
}
