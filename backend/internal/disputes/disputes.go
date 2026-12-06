// Package disputes records disputes (chargebacks and inquiries) that customers' banks open on our
// payments (plans/08). The bank starts them, not us: webhooks tell us, and Sync saves Stripe's
// current state and books the money each dispute balance transaction moved. Evidence is sent from
// the Stripe Dashboard.
package disputes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

// Outcome says what Sync did.
type Outcome string

const (
	OK      Outcome = "ok"
	Ignored Outcome = "ignored" // not a dispute on one of our payments
	Flagged Outcome = "flagged" // a safety check failed; nothing was changed
)

type Result struct {
	Outcome Outcome
	Detail  string // why it was flagged: ids, amounts and statuses only
}

func flagged(format string, a ...any) Result {
	return Result{Outcome: Flagged, Detail: fmt.Sprintf(format, a...)}
}

var knownStatuses = map[string]bool{
	"warning_needs_response": true, "warning_under_review": true, "warning_closed": true,
	"needs_response": true, "under_review": true, "won": true, "lost": true, "prevented": true,
}

// IsFinal reports whether a dispute status is final. A dispute never leaves a final status.
func IsFinal(status string) bool {
	return status == "won" || status == "lost" || status == "warning_closed" || status == "prevented"
}

// Gateway is the Stripe API as disputes need it.
type Gateway interface {
	GetDispute(ctx context.Context, id string) (payments.Dispute, error)
}

// Orders is the order domain as disputes need it.
type Orders interface {
	LockForPayment(ctx context.Context, q db.DBTX, id string) (orders.Payable, error)
}

// Ledger books dispute balance transactions.
type Ledger interface {
	RecordDisputeBalanceTransaction(ctx context.Context, q db.DBTX, p ledger.DisputePosted) (bool, error)
}

type Service struct {
	pool    *sql.DB
	orders  Orders
	gateway Gateway
	ledger  Ledger
}

func NewService(pool *sql.DB, o Orders, g Gateway, l Ledger) *Service {
	return &Service{pool: pool, orders: o, gateway: g, ledger: l}
}

// Sync brings our record of a Stripe dispute up to date, in the caller's transaction tx. Like
// payments.Sync it never trusts the payload: it locks the order, then the payment, fetches the
// dispute from Stripe, saves its status and books each of its balance transactions once
// (keyed by the balance transaction id). So money taken and money returned are each booked
// exactly once, whichever event brings them and in whatever order.
func (s *Service) Sync(ctx context.Context, tx db.DBTX, disputeID string) (Result, error) {
	d, err := s.gateway.GetDispute(ctx, disputeID)
	if err != nil {
		return Result{}, err
	}
	var paymentID, orderID, payCurrency string
	var payAmount int64
	err = tx.QueryRowContext(ctx,
		`SELECT id::text, order_id::text FROM payments WHERE stripe_payment_intent_id = $1`, d.PaymentIntentID).
		Scan(&paymentID, &orderID)
	if d.PaymentIntentID == "" || errors.Is(err, sql.ErrNoRows) {
		return Result{Outcome: Ignored}, nil
	}
	if err != nil {
		return Result{}, err
	}

	// Order, then payment, then the dispute row: the same lock order as everywhere else.
	if _, err := s.orders.LockForPayment(ctx, tx, orderID); err != nil {
		return Result{}, err
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT amount, currency FROM payments WHERE id = $1::uuid FOR UPDATE`, paymentID).Scan(&payAmount, &payCurrency); err != nil {
		return Result{}, err
	}
	// Fetched again under the locks, so the last event to commit has seen Stripe's newest state.
	if d, err = s.gateway.GetDispute(ctx, disputeID); err != nil {
		return Result{}, err
	}

	var rowID, oldStatus, rowPayment string
	err = tx.QueryRowContext(ctx,
		`SELECT id::text, status, payment_id::text FROM disputes WHERE stripe_dispute_id = $1 FOR UPDATE`, d.ID).
		Scan(&rowID, &oldStatus, &rowPayment)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Result{}, err
	}

	// Every check before any write, so a flagged dispute changes nothing.
	switch {
	case exists && rowPayment != paymentID:
		return flagged("dispute %s is recorded on payment %s but Stripe puts it on %s", d.ID, rowPayment, d.PaymentIntentID), nil
	case d.Currency != payCurrency || d.Amount <= 0 || d.Amount > payAmount:
		return flagged("dispute %s is for %d %s but payment %s is %d %s", d.ID, d.Amount, d.Currency, paymentID, payAmount, payCurrency), nil
	case !knownStatuses[d.Status]:
		return flagged("dispute %s has unexpected status %q", d.ID, d.Status), nil
	case exists && IsFinal(oldStatus) && d.Status != oldStatus:
		return flagged("dispute %s is %s but Stripe reports %s", d.ID, oldStatus, d.Status), nil
	}
	for _, bt := range d.BalanceTransactions {
		if bt.Currency != payCurrency || bt.Amount == 0 || bt.Net != bt.Amount-bt.Fee {
			return flagged("dispute %s balance transaction %s (%d %s, fee %d, net %d) cannot be booked on a %s payment",
				d.ID, bt.ID, bt.Amount, bt.Currency, bt.Fee, bt.Net, payCurrency), nil
		}
	}

	var closedAt *time.Time
	if IsFinal(d.Status) {
		now := time.Now()
		closedAt = &now
	}
	if !exists {
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO disputes (stripe_dispute_id, order_id, payment_id, amount, currency, reason, status, evidence_due_by, closed_at)
			 VALUES ($1, $2::uuid, $3::uuid, $4, $5, $6, $7, $8, $9)
			 RETURNING id::text`,
			d.ID, orderID, paymentID, d.Amount, d.Currency, d.Reason, d.Status, d.EvidenceDueBy, closedAt).Scan(&rowID); err != nil {
			return Result{}, err
		}
	} else {
		// Conditional: a dispute in a final status is never changed.
		if _, err := tx.ExecContext(ctx,
			`UPDATE disputes SET status = $2, amount = $3, reason = $4, evidence_due_by = $5,
			        closed_at = coalesce(closed_at, $6)
			 WHERE id = $1::uuid AND status NOT IN ('won','lost','warning_closed','prevented')`,
			rowID, d.Status, d.Amount, d.Reason, d.EvidenceDueBy, closedAt); err != nil {
			return Result{}, err
		}
	}

	for _, bt := range d.BalanceTransactions {
		if _, err := s.ledger.RecordDisputeBalanceTransaction(ctx, tx, ledger.DisputePosted{
			OrderID: orderID, PaymentID: paymentID, DisputeID: rowID, BalanceTransactionID: bt.ID,
			Amount: bt.Amount, Fee: bt.Fee, Net: bt.Net, Currency: bt.Currency,
		}); err != nil {
			return Result{}, err
		}
	}
	return Result{Outcome: OK}, nil
}

// Dispute is a dispute as GET /orders/{id} shows it.
type Dispute struct {
	Status        string     `json:"status"`
	Amount        int64      `json:"amount"`
	Currency      string     `json:"currency"`
	Reason        string     `json:"reason"`
	EvidenceDueBy *time.Time `json:"evidence_due_by"`
}

// ForOrder returns the order's most recent dispute, or nil if it has none.
func (s *Service) ForOrder(ctx context.Context, orderID string) (*Dispute, error) {
	var d Dispute
	err := s.pool.QueryRowContext(ctx,
		`SELECT status, amount, currency, reason, evidence_due_by FROM disputes
		 WHERE order_id = $1::uuid ORDER BY created_at DESC, id LIMIT 1`, orderID).
		Scan(&d.Status, &d.Amount, &d.Currency, &d.Reason, &d.EvidenceDueBy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}
