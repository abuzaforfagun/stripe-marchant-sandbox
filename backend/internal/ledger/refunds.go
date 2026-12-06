package ledger

import (
	"context"
	"fmt"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
)

// Accounts added by feature 08.
const (
	// AccountDisputeLosses is an expense: money a dispute took back.
	AccountDisputeLosses = "dispute_losses"
	// AccountStripeFees is an expense: fees Stripe charged (dispute fees so far).
	AccountStripeFees = "stripe_fees"
)

// Journal kinds added by feature 08.
const (
	KindRefundSucceeded        = "refund_succeeded"
	KindRefundReversed         = "refund_reversed"
	KindDisputeFundsWithdrawn  = "dispute_funds_withdrawn"
	KindDisputeFundsReinstated = "dispute_funds_reinstated"
)

// RefundPosted is a refund to book. Amount and currency come from our refunds row, already
// checked against Stripe.
type RefundPosted struct {
	OrderID   string
	PaymentID string
	RefundID  string
	Amount    int64
	Currency  string
}

// RecordRefund books a succeeded refund: debit revenue, credit stripe_receivable. A second call
// for the same refund fails on uq_ledger_journals_kind_refund.
func (r *Repo) RecordRefund(ctx context.Context, q db.DBTX, p RefundPosted) error {
	return r.recordRefund(ctx, q, KindRefundSucceeded, AccountRevenue, AccountStripeReceivable, p)
}

// RecordRefundReversed books a refund that failed after it succeeded, so the money came back:
// debit stripe_receivable, credit revenue.
func (r *Repo) RecordRefundReversed(ctx context.Context, q db.DBTX, p RefundPosted) error {
	return r.recordRefund(ctx, q, KindRefundReversed, AccountStripeReceivable, AccountRevenue, p)
}

func (r *Repo) recordRefund(ctx context.Context, q db.DBTX, kind, debit, credit string, p RefundPosted) error {
	if p.Amount <= 0 {
		return fmt.Errorf("ledger: refund %s has non-positive amount %d", p.RefundID, p.Amount)
	}
	var journalID string
	if err := q.QueryRowContext(ctx,
		`INSERT INTO ledger_journals (kind, order_id, payment_id, refund_id, currency)
		 VALUES ($1, $2::uuid, $3::uuid, $4::uuid, $5) RETURNING id::text`,
		kind, p.OrderID, p.PaymentID, p.RefundID, p.Currency).Scan(&journalID); err != nil {
		return fmt.Errorf("ledger: insert %s journal for refund %s: %w", kind, p.RefundID, err)
	}
	if _, err := q.ExecContext(ctx,
		`INSERT INTO ledger_entries (journal_id, account, direction, amount, currency)
		 VALUES ($1::uuid, $2, 'debit', $4, $5), ($1::uuid, $3, 'credit', $4, $5)`,
		journalID, debit, credit, p.Amount, p.Currency); err != nil {
		return fmt.Errorf("ledger: insert entries for refund %s: %w", p.RefundID, err)
	}
	return nil
}

// DisputePosted is one Stripe balance transaction of a dispute. Amount, Fee and Net are copied
// from Stripe, signed as Stripe gives them: Amount < 0 when funds were withdrawn, > 0 when
// reinstated; Fee > 0 when charged, < 0 when given back; Net = Amount - Fee.
type DisputePosted struct {
	OrderID              string
	PaymentID            string
	DisputeID            string
	BalanceTransactionID string
	Amount               int64
	Fee                  int64
	Net                  int64
	Currency             string
}

// RecordDisputeBalanceTransaction books a dispute balance transaction once. It returns false,
// and writes nothing, if that balance transaction is already booked.
//
// Withdrawn (Amount < 0): debit dispute_losses -Amount, debit stripe_fees Fee, credit
// stripe_receivable -Net. Reinstated (Amount > 0) is the mirror image from its own numbers.
// A zero fee writes no fee entry; the journal still balances.
func (r *Repo) RecordDisputeBalanceTransaction(ctx context.Context, q db.DBTX, p DisputePosted) (bool, error) {
	if p.Amount == 0 {
		return false, fmt.Errorf("ledger: balance transaction %s has zero amount", p.BalanceTransactionID)
	}
	if p.Net != p.Amount-p.Fee {
		return false, fmt.Errorf("ledger: balance transaction %s: net %d is not amount %d minus fee %d",
			p.BalanceTransactionID, p.Net, p.Amount, p.Fee)
	}
	kind := KindDisputeFundsWithdrawn
	if p.Amount > 0 {
		kind = KindDisputeFundsReinstated
	}
	var journalID string
	err := q.QueryRowContext(ctx,
		`INSERT INTO ledger_journals (kind, order_id, payment_id, dispute_id, stripe_balance_transaction_id, currency)
		 VALUES ($1, $2::uuid, $3::uuid, $4::uuid, $5, $6)
		 ON CONFLICT (stripe_balance_transaction_id) DO NOTHING
		 RETURNING id::text`,
		kind, p.OrderID, p.PaymentID, p.DisputeID, p.BalanceTransactionID, p.Currency).Scan(&journalID)
	if isNoRows(err) {
		return false, nil // already booked
	}
	if err != nil {
		return false, fmt.Errorf("ledger: insert journal for balance transaction %s: %w", p.BalanceTransactionID, err)
	}
	// Signed debit amounts (positive = debit, negative = credit). They sum to zero.
	lines := []struct {
		account string
		debit   int64
	}{
		{AccountDisputeLosses, -p.Amount},
		{AccountStripeFees, p.Fee},
		{AccountStripeReceivable, p.Net},
	}
	for _, l := range lines {
		if l.debit == 0 {
			continue
		}
		dir, amount := "debit", l.debit
		if amount < 0 {
			dir, amount = "credit", -amount
		}
		if _, err := q.ExecContext(ctx,
			`INSERT INTO ledger_entries (journal_id, account, direction, amount, currency) VALUES ($1::uuid, $2, $3, $4, $5)`,
			journalID, l.account, dir, amount, p.Currency); err != nil {
			return false, fmt.Errorf("ledger: insert entry for balance transaction %s: %w", p.BalanceTransactionID, err)
		}
	}
	return true, nil
}
