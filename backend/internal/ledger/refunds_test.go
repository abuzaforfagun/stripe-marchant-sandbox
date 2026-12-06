package ledger_test

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/testdb"
)

// inTx runs f in a transaction and commits, so the deferred balance check runs.
func inTx(ctx context.Context, pool *sql.DB, f func(tx *sql.Tx) error) error {
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func newRefund(t *testing.T, pool *sql.DB, oid, pid string, amount int64, status string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(`INSERT INTO refunds (order_id, payment_id, amount, currency, status, source)
		VALUES ($1, $2, $3, 'USD', $4, 'api') RETURNING id::text`, oid, pid, amount, status).Scan(&id); err != nil {
		t.Fatal(err)
	}
	// Runs before paidOrder's cleanup (LIFO); the journals that point at it go first.
	t.Cleanup(func() {
		testdb.PurgeLedger(context.Background(), pool, `SELECT $1::uuid`, oid)
		pool.Exec(`DELETE FROM refunds WHERE id = $1`, id)
	})
	return id
}

func TestImbalancesFindsRefundProblems(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := t.Context()
	r := ledger.NewRepo(pool)
	oid, pid := paidOrder(t, pool)
	if err := record(ctx, pool, r, ledger.PaymentPosted{OrderID: oid, PaymentID: pid, Amount: 1000, Currency: "USD"}); err != nil {
		t.Fatal(err)
	}
	// Succeeded, but never booked, and the order still says paid.
	unbooked := newRefund(t, pool, oid, pid, 400, "succeeded")
	// Booked correctly.
	booked := newRefund(t, pool, oid, pid, 100, "succeeded")
	if err := inTx(ctx, pool, func(tx *sql.Tx) error {
		return r.RecordRefund(ctx, tx, ledger.RefundPosted{OrderID: oid, PaymentID: pid, RefundID: booked, Amount: 100, Currency: "USD"})
	}); err != nil {
		t.Fatal(err)
	}
	// Failed after succeeding, but the reversal is missing.
	unreversed := newRefund(t, pool, oid, pid, 200, "failed")
	if err := inTx(ctx, pool, func(tx *sql.Tx) error {
		return r.RecordRefund(ctx, tx, ledger.RefundPosted{OrderID: oid, PaymentID: pid, RefundID: unreversed, Amount: 200, Currency: "USD"})
	}); err != nil {
		t.Fatal(err)
	}
	// A second booking of the same refund is refused by the unique key.
	if err := inTx(ctx, pool, func(tx *sql.Tx) error {
		return r.RecordRefund(ctx, tx, ledger.RefundPosted{OrderID: oid, PaymentID: pid, RefundID: booked, Amount: 100, Currency: "USD"})
	}); err == nil {
		t.Fatal("second refund_succeeded journal for one refund was accepted")
	}

	im, err := r.Imbalances(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(im.RefundsWithWrongJournals, unbooked) || !slices.Contains(im.RefundsWithWrongJournals, unreversed) ||
		slices.Contains(im.RefundsWithWrongJournals, booked) {
		t.Fatalf("refunds with wrong journals: %v", im.RefundsWithWrongJournals)
	}
	if !slices.Contains(im.OrdersWithWrongRefundStatus, oid) {
		t.Fatalf("order %s (paid, 500 refunded) not reported: %v", oid, im.OrdersWithWrongRefundStatus)
	}
	if len(im.UnbalancedJournals) != 0 {
		t.Fatalf("unbalanced: %v", im.UnbalancedJournals)
	}
}

func TestRecordDisputeBalanceTransactionOnce(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := t.Context()
	r := ledger.NewRepo(pool)
	oid, pid := paidOrder(t, pool)
	var did string
	if err := pool.QueryRow(`INSERT INTO disputes (stripe_dispute_id, order_id, payment_id, amount, currency, reason, status)
		VALUES ('du_ledgertest' || replace(gen_random_uuid()::text, '-', ''), $1, $2, 1000, 'USD', 'fraudulent', 'needs_response')
		RETURNING id::text`, oid, pid).Scan(&did); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		testdb.PurgeLedger(context.Background(), pool, `SELECT $1::uuid`, oid)
		pool.Exec(`DELETE FROM disputes WHERE id = $1`, did)
	})
	p := ledger.DisputePosted{OrderID: oid, PaymentID: pid, DisputeID: did, BalanceTransactionID: "txn_ledgertest" + did[:8],
		Amount: -1000, Fee: 1500, Net: -2500, Currency: "USD"}
	for i, want := range []bool{true, false} {
		var got bool
		if err := inTx(ctx, pool, func(tx *sql.Tx) (err error) {
			got, err = r.RecordDisputeBalanceTransaction(ctx, tx, p)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("call %d: booked = %v, want %v", i+1, got, want)
		}
	}
	bad := p
	bad.BalanceTransactionID, bad.Net = "txn_ledgertestbad", -1000
	if err := inTx(ctx, pool, func(tx *sql.Tx) error {
		_, err := r.RecordDisputeBalanceTransaction(ctx, tx, bad)
		return err
	}); err == nil {
		t.Fatal("net that is not amount minus fee was accepted")
	}
}
