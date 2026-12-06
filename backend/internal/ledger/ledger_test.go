package ledger_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/testdb"
)

// paidOrder inserts a paid order of 1000 USD with a succeeded payment, and removes both (and any
// ledger rows) afterwards. It returns the order and payment ids.
func paidOrder(t *testing.T, pool *sql.DB) (string, string) {
	t.Helper()
	ctx := context.Background()
	var oid, pid string
	if err := pool.QueryRowContext(ctx,
		`INSERT INTO orders (customer_id, status, total_amount, currency, paid_at)
		 VALUES ('ledger-test', 'paid', 1000, 'USD', now()) RETURNING id::text`).Scan(&oid); err != nil {
		t.Fatal(err)
	}
	pi := "pi_ledgertest" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := pool.QueryRowContext(ctx,
		`INSERT INTO payments (order_id, attempt, stripe_payment_intent_id, status, amount, currency)
		 VALUES ($1, 1, $2, 'succeeded', 1000, 'USD') RETURNING id::text`, oid, pi).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := testdb.PurgeLedger(ctx, pool, `SELECT $1::uuid`, oid); err != nil {
			t.Errorf("purge ledger: %v", err)
		}
		pool.ExecContext(ctx, `DELETE FROM payments WHERE id = $1`, pid)
		pool.ExecContext(ctx, `DELETE FROM orders WHERE id = $1`, oid)
	})
	return oid, pid
}

// record runs RecordPaymentSucceeded in its own transaction and commits.
func record(ctx context.Context, pool *sql.DB, r *ledger.Repo, p ledger.PaymentPosted) error {
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := r.RecordPaymentSucceeded(ctx, tx, p); err != nil {
		return err
	}
	return tx.Commit()
}

func TestRecordPaymentSucceededWritesOneBalancedPair(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := t.Context()
	r := ledger.NewRepo(pool)
	oid, pid := paidOrder(t, pool)
	p := ledger.PaymentPosted{OrderID: oid, PaymentID: pid, Amount: 1000, Currency: "USD"}

	if err := record(ctx, pool, r, p); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.QueryContext(ctx,
		`SELECT e.account, e.direction, e.amount, e.currency
		 FROM ledger_entries e JOIN ledger_journals j ON j.id = e.journal_id
		 WHERE j.payment_id = $1 AND j.kind = 'payment_succeeded' ORDER BY e.direction DESC`, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var account, direction, currency string
		var amount int64
		if err := rows.Scan(&account, &direction, &amount, &currency); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s %s %s %d", account, direction, currency, amount))
	}
	want := []string{"stripe_receivable debit USD 1000", "revenue credit USD 1000"}
	if !slices.Equal(got, want) {
		t.Fatalf("entries: got %v, want %v", got, want)
	}

	// A second booking of the same payment is refused by the database.
	err = record(ctx, pool, r, p)
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Constraint != "uq_ledger_journals_payment_succeeded" {
		t.Fatalf("second booking: want uq_ledger_journals_payment_succeeded, got %v", err)
	}

	im, err := r.Imbalances(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(im.PaymentsWithoutJournal, pid) {
		t.Fatalf("booked payment reported as missing: %+v", im)
	}
	if len(im.UnbalancedJournals) != 0 {
		t.Fatalf("unbalanced journals: %v", im.UnbalancedJournals)
	}
}

func TestRecordPaymentSucceededRejectsNonPositiveAmount(t *testing.T) {
	pool := testdb.Pool(t)
	oid, pid := paidOrder(t, pool)
	err := record(t.Context(), pool, ledger.NewRepo(pool), ledger.PaymentPosted{OrderID: oid, PaymentID: pid, Amount: 0, Currency: "USD"})
	if err == nil {
		t.Fatal("want an error for a zero amount")
	}
}

func TestImbalancesFindsPaidPaymentWithoutJournal(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := t.Context()
	r := ledger.NewRepo(pool)
	_, missing := paidOrder(t, pool)
	oid, wrong := paidOrder(t, pool)
	// Booked for the wrong amount: the journal balances but does not match the payment.
	if err := record(ctx, pool, r, ledger.PaymentPosted{OrderID: oid, PaymentID: wrong, Amount: 999, Currency: "USD"}); err != nil {
		t.Fatal(err)
	}

	im, err := r.Imbalances(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{missing, wrong} {
		if !slices.Contains(im.PaymentsWithoutJournal, id) {
			t.Fatalf("payment %s should be reported, got %+v", id, im)
		}
	}
}
