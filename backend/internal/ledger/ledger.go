// Package ledger is the double-entry, append-only record of money (plans/07). Each business event
// is a journal with two or more entries, and every journal's debits equal its credits. The
// database enforces that (deferred constraint trigger), rejects updates and deletes, and keys
// each journal to what caused it: one payment_succeeded per payment, one refund journal of each
// kind per refund, one dispute journal per Stripe balance transaction (plans/08, refunds.go).
package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
)

// Accounts, as stored in ledger_entries.account.
const (
	// AccountStripeReceivable is an asset: money Stripe holds for us and will pay out.
	AccountStripeReceivable = "stripe_receivable"
	// AccountRevenue is income: what we earned from sales.
	AccountRevenue = "revenue"
)

// KindPaymentSucceeded is the journal written when a payment pays an order.
const KindPaymentSucceeded = "payment_succeeded"

// PaymentPosted is a successful payment to book. Amount and currency come from our payments row,
// already checked against Stripe and the order total.
type PaymentPosted struct {
	OrderID   string
	PaymentID string
	Amount    int64 // minor units
	Currency  string
}

type Repo struct {
	pool *sql.DB
}

func NewRepo(pool *sql.DB) *Repo { return &Repo{pool: pool} }

// RecordPaymentSucceeded books a successful payment in the caller's transaction q:
// debit stripe_receivable, credit revenue, for the payment amount. It must run in the same
// transaction that marks the order paid. A second call for the same payment fails on
// uq_ledger_journals_payment_succeeded, which rolls that transaction back.
func (r *Repo) RecordPaymentSucceeded(ctx context.Context, q db.DBTX, p PaymentPosted) error {
	if p.Amount <= 0 {
		return fmt.Errorf("ledger: payment %s has non-positive amount %d", p.PaymentID, p.Amount)
	}
	var journalID string
	if err := q.QueryRowContext(ctx,
		`INSERT INTO ledger_journals (kind, order_id, payment_id, currency)
		 VALUES ($1, $2::uuid, $3::uuid, $4) RETURNING id::text`,
		KindPaymentSucceeded, p.OrderID, p.PaymentID, p.Currency).Scan(&journalID); err != nil {
		return fmt.Errorf("ledger: insert journal for payment %s: %w", p.PaymentID, err)
	}
	if _, err := q.ExecContext(ctx,
		`INSERT INTO ledger_entries (journal_id, account, direction, amount, currency)
		 VALUES ($1::uuid, $2, 'debit', $4, $5), ($1::uuid, $3, 'credit', $4, $5)`,
		journalID, AccountStripeReceivable, AccountRevenue, p.Amount, p.Currency); err != nil {
		return fmt.Errorf("ledger: insert entries for payment %s: %w", p.PaymentID, err)
	}
	return nil
}

// Imbalances lists ledger and refund problems. Every list is empty when all is healthy.
type Imbalances struct {
	// UnbalancedJournals are journals whose debits differ from their credits.
	UnbalancedJournals []string `json:"unbalanced_journals"`
	// PaymentsWithoutJournal are succeeded payments on paid orders that do not have exactly one
	// payment_succeeded journal debiting stripe_receivable for the payment amount.
	PaymentsWithoutJournal []string `json:"payments_without_journal"`
	// OverRefundedPayments are payments whose active refunds add up to more than the payment.
	OverRefundedPayments []string `json:"over_refunded_payments"`
	// RefundsWithWrongJournals are refunds whose journals do not match their status: a succeeded
	// refund needs exactly one refund_succeeded journal for its amount and no reversal; a failed
	// one needs either none or one of each; any other status needs none.
	RefundsWithWrongJournals []string `json:"refunds_with_wrong_journals"`
	// OrdersWithWrongRefundStatus are paid orders whose status (paid, partially_refunded,
	// refunded) does not match the total of their succeeded refunds.
	OrdersWithWrongRefundStatus []string `json:"orders_with_wrong_refund_status"`
}

// Imbalances runs the ledger check queries. Feature 09's reconciliation report uses it too.
func (r *Repo) Imbalances(ctx context.Context) (Imbalances, error) {
	var out Imbalances
	var err error
	out.UnbalancedJournals, err = r.ids(ctx,
		`SELECT journal_id::text
		 FROM ledger_entries
		 GROUP BY journal_id
		 HAVING sum(amount) FILTER (WHERE direction = 'debit')
		     IS DISTINCT FROM sum(amount) FILTER (WHERE direction = 'credit')
		 ORDER BY 1`)
	if err != nil {
		return Imbalances{}, err
	}
	out.PaymentsWithoutJournal, err = r.ids(ctx,
		`SELECT p.id::text
		 FROM payments p
		 JOIN orders o ON o.id = p.order_id
		 LEFT JOIN ledger_journals j ON j.payment_id = p.id AND j.kind = 'payment_succeeded'
		 LEFT JOIN ledger_entries e ON e.journal_id = j.id AND e.account = 'stripe_receivable' AND e.direction = 'debit'
		 WHERE p.status = 'succeeded' AND o.status IN ('paid','partially_refunded','refunded')
		 GROUP BY p.id, p.amount
		 HAVING count(DISTINCT j.id) <> 1 OR coalesce(sum(e.amount), 0) <> p.amount
		 ORDER BY 1`)
	if err != nil {
		return Imbalances{}, err
	}
	out.OverRefundedPayments, err = r.ids(ctx,
		`SELECT p.id::text
		 FROM payments p JOIN refunds r ON r.payment_id = p.id
		 WHERE r.status IN ('pending','requires_action','succeeded')
		 GROUP BY p.id, p.amount
		 HAVING sum(r.amount) > p.amount
		 ORDER BY 1`)
	if err != nil {
		return Imbalances{}, err
	}
	out.RefundsWithWrongJournals, err = r.ids(ctx,
		`WITH j AS (
		     SELECT j.refund_id,
		            count(DISTINCT j.id) FILTER (WHERE j.kind = 'refund_succeeded') AS succ,
		            count(DISTINCT j.id) FILTER (WHERE j.kind = 'refund_reversed')  AS rev,
		            coalesce(sum(e.amount) FILTER (WHERE j.kind = 'refund_succeeded'
		                     AND e.account = 'stripe_receivable' AND e.direction = 'credit'), 0) AS succ_amt,
		            coalesce(sum(e.amount) FILTER (WHERE j.kind = 'refund_reversed'
		                     AND e.account = 'stripe_receivable' AND e.direction = 'debit'), 0) AS rev_amt
		     FROM ledger_journals j JOIN ledger_entries e ON e.journal_id = j.id
		     WHERE j.refund_id IS NOT NULL
		     GROUP BY j.refund_id)
		 SELECT r.id::text
		 FROM refunds r LEFT JOIN j ON j.refund_id = r.id
		 WHERE NOT CASE r.status
		     WHEN 'succeeded' THEN coalesce(j.succ, 0) = 1 AND coalesce(j.rev, 0) = 0 AND coalesce(j.succ_amt, 0) = r.amount
		     WHEN 'failed' THEN coalesce(j.succ, 0) = coalesce(j.rev, 0) AND coalesce(j.succ, 0) <= 1
		                    AND coalesce(j.succ_amt, 0) = coalesce(j.rev_amt, 0) AND coalesce(j.succ_amt, 0) IN (0, r.amount)
		     ELSE j.refund_id IS NULL
		 END
		 ORDER BY 1`)
	if err != nil {
		return Imbalances{}, err
	}
	out.OrdersWithWrongRefundStatus, err = r.ids(ctx,
		`SELECT o.id::text
		 FROM orders o
		 JOIN payments p ON p.order_id = o.id AND p.status = 'succeeded'
		 LEFT JOIN refunds r ON r.payment_id = p.id AND r.status = 'succeeded'
		 WHERE o.status IN ('paid','partially_refunded','refunded')
		 GROUP BY o.id, o.status, p.amount
		 HAVING o.status <> CASE
		     WHEN coalesce(sum(r.amount), 0) = 0 THEN 'paid'
		     WHEN sum(r.amount) < p.amount THEN 'partially_refunded'
		     ELSE 'refunded' END
		 ORDER BY 1`)
	if err != nil {
		return Imbalances{}, err
	}
	return out, nil
}

func isNoRows(err error) bool { return errors.Is(err, sql.ErrNoRows) }

func (r *Repo) ids(ctx context.Context, query string) ([]string, error) {
	rows, err := r.pool.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
