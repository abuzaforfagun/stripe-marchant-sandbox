// Package ledger is the double-entry, append-only record of money (plans/07). Each business event
// is a journal with two or more entries, and every journal's debits equal its credits. The
// database enforces that (deferred constraint trigger), rejects updates and deletes, and allows
// one journal per payment and kind.
package ledger

import (
	"context"
	"database/sql"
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
// uq_ledger_journals_kind_payment, which rolls that transaction back.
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

// Imbalances lists ledger problems. Both lists are empty when the ledger is healthy.
type Imbalances struct {
	// UnbalancedJournals are journals whose debits differ from their credits.
	UnbalancedJournals []string
	// PaymentsWithoutJournal are succeeded payments on paid orders that do not have exactly one
	// payment_succeeded journal debiting stripe_receivable for the payment amount.
	PaymentsWithoutJournal []string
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
	return out, nil
}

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
