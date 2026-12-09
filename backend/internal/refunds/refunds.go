// Package refunds records refunds of paid orders (plans/08): refunds we start through the API,
// and refunds made outside it (Stripe Dashboard or CLI) that webhooks tell us about.
//
// Rules:
//   - Locks are always taken in the order order -> payment -> refund, like /pay and payments.Sync.
//   - A pending refund holds back its amount, so the active refunds of a payment never exceed it.
//     The database trigger trg_refunds_not_over_payment backs this up.
//   - Apply is the only code that changes a refund's status, books refund journals or moves the
//     order between paid, partially_refunded and refunded. It is given Stripe's refund, fetched
//     from Stripe, never taken from a webhook payload.
package refunds

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

var (
	// ErrNotRefundable: the order is not paid or partially refunded.
	ErrNotRefundable = errors.New("order cannot be refunded in its current state")
	// ErrDisputed: the payment has an open or lost dispute.
	ErrDisputed = errors.New("payment has a dispute that is not closed in our favour")
	// ErrKeyReused: the request's Idempotency-Key already made a refund with other parameters.
	ErrKeyReused = errors.New("idempotency key was already used for a different refund")
)

// ExceedsError: the requested amount is more than what is left to refund.
type ExceedsError struct {
	Remaining int64
	Currency  string
}

func (e *ExceedsError) Error() string {
	return fmt.Sprintf("amount exceeds what is left to refund: %d %s", e.Remaining, e.Currency)
}

// Reasons Stripe accepts for a refund. The first is the default.
var Reasons = []string{"requested_by_customer", "duplicate", "fraudulent"}

// ValidReason reports whether r is a refund reason Stripe accepts.
func ValidReason(r string) bool {
	for _, v := range Reasons {
		if v == r {
			return true
		}
	}
	return false
}

// activeStatuses hold back their amount.
const activeStatuses = `('pending','requires_action','succeeded')`

// openDisputeStatuses block a refund: every dispute status except won, warning_closed and
// prevented. A lost dispute already gave the money back, so a refund would pay twice.
const blockingDispute = `status NOT IN ('won','warning_closed','prevented')`

// Gateway is the Stripe API as refunds need it.
type Gateway interface {
	CreateRefund(ctx context.Context, in payments.CreateRefund) (payments.Refund, error)
	GetRefund(ctx context.Context, id string) (payments.Refund, error)
	ListRefunds(ctx context.Context, piID string) ([]payments.Refund, error)
}

// Orders is the order domain as refunds need it.
type Orders interface {
	LockForPayment(ctx context.Context, q db.DBTX, id string) (orders.Payable, error)
	SetRefundStatus(ctx context.Context, q db.DBTX, id, status string) error
}

// Ledger books refunds.
type Ledger interface {
	RecordRefund(ctx context.Context, q db.DBTX, p ledger.RefundPosted) error
	RecordRefundReversed(ctx context.Context, q db.DBTX, p ledger.RefundPosted) error
}

type Service struct {
	pool    *sql.DB
	orders  Orders
	gateway Gateway
	ledger  Ledger
	log     *slog.Logger
}

func NewService(pool *sql.DB, o Orders, g Gateway, l Ledger, log *slog.Logger) *Service {
	return &Service{pool: pool, orders: o, gateway: g, ledger: l, log: log}
}

// Refund is a refund as the API shows it.
type Refund struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
	FailureReason string `json:"failure_reason,omitempty"`
}

// Row is a locked refunds row with what Apply needs from its payment.
type Row struct {
	ID              string
	OrderID         string
	PaymentID       string
	PaymentIntentID string
	StripeRefundID  string // empty until Stripe answers
	Amount          int64
	Currency        string
	Status          string
	Reason          string
	FailureReason   string
	PaymentAmount   int64
	OrderStatus     string
}

func (r Row) result() Refund {
	return Refund{ID: r.ID, Status: r.Status, Amount: r.Amount, Currency: r.Currency, FailureReason: r.FailureReason}
}

// NewID is the refunds row id for a request: derived from the order and the request's
// Idempotency-Key, so a retry whose first attempt reserved a row (and maybe created the refund at
// Stripe) finds that row and reuses its Stripe idempotency key, instead of reserving again.
func NewID(orderID, idempotencyKey string) string {
	return uuid.NewSHA1(idNamespace, []byte(orderID+"\n"+idempotencyKey)).String()
}

var idNamespace = uuid.MustParse("6f1c9a52-4b8e-4c55-9f0e-2d3a8e7b1c08")

// CreateInput is a refund request. Amount 0 means everything that is left.
type CreateInput struct {
	ID      string // from NewID
	OrderID string
	Amount  int64
	Reason  string
}

// Create refunds part or all of an order's payment:
//
//  1. Its own transaction reserves the amount: a pending row, committed at once.
//  2. Stripe is called with no lock held, with the idempotency key refund:{id}.
//  3. tx (the caller's transaction, which also saves the API response) records Stripe's answer
//     through Apply.
//
// If Stripe's answer is unknown (timeout, 5xx) the row stays pending and Create still succeeds;
// the sweeper (RetryStuck) finishes it. A refund Stripe rejected comes back with status failed.
func (s *Service) Create(ctx context.Context, tx *sql.Tx, in CreateInput) (Refund, error) {
	if in.Reason == "" {
		in.Reason = Reasons[0]
	}
	if !ValidReason(in.Reason) || in.Amount < 0 {
		return Refund{}, fmt.Errorf("refunds: invalid input")
	}
	row, fresh, err := s.reserve(ctx, in)
	if err != nil {
		return Refund{}, err
	}
	if !fresh {
		return s.resume(ctx, tx, row)
	}

	r, callErr := s.gateway.CreateRefund(ctx, payments.CreateRefund{
		RefundID: row.ID, OrderID: row.OrderID, PaymentIntentID: row.PaymentIntentID, Amount: row.Amount, Reason: row.Reason,
	})

	if err := lockTimeout(ctx, tx); err != nil {
		return Refund{}, err
	}
	row, err = s.lock(ctx, tx, row.OrderID, row.PaymentID, `r.id = $1::uuid`, row.ID)
	if err != nil {
		return Refund{}, err
	}
	if callErr != nil {
		if errors.Is(callErr, payments.ErrRejected) {
			return s.markRejected(ctx, tx, row, callErr)
		}
		// Stripe may or may not have made the refund: never mark it failed. It stays pending and
		// keeps holding its amount until the sweeper finds out.
		s.log.WarnContext(ctx, "refund outcome unknown; left pending for the sweeper", "refund_id", row.ID, "error", callErr)
		return row.result(), nil
	}
	row, err = s.attachAndApply(ctx, tx, row, r)
	return row.result(), err
}

// resume handles a retried request whose row already exists. If Stripe's answer was saved, it
// returns the row as it is. Otherwise Stripe may have made the refund long ago (the key may have
// expired), so it never just creates again: like the sweeper, it looks for the refund at Stripe
// first, under the locks.
func (s *Service) resume(ctx context.Context, tx *sql.Tx, row Row) (Refund, error) {
	if row.Status != "pending" || row.StripeRefundID != "" {
		return row.result(), nil
	}
	if err := lockTimeout(ctx, tx); err != nil {
		return Refund{}, err
	}
	row, err := s.lock(ctx, tx, row.OrderID, row.PaymentID, `r.id = $1::uuid`, row.ID)
	if err != nil {
		return Refund{}, err
	}
	if row.Status != "pending" || row.StripeRefundID != "" {
		return row.result(), nil // finished meanwhile
	}
	row, err = s.findOrCreate(ctx, tx, row)
	if errors.Is(err, errOutcomeUnknown) {
		s.log.WarnContext(ctx, "refund outcome unknown; left pending for the sweeper", "refund_id", row.ID, "error", err)
		return row.result(), nil
	}
	return row.result(), err
}

// reserve is transaction 1. It returns the row and whether this call inserted it.
func (s *Service) reserve(ctx context.Context, in CreateInput) (Row, bool, error) {
	tx, err := s.pool.BeginTx(ctx, nil)
	if err != nil {
		return Row{}, false, err
	}
	defer tx.Rollback()
	if err := lockTimeout(ctx, tx); err != nil {
		return Row{}, false, err
	}
	o, err := s.orders.LockForPayment(ctx, tx, in.OrderID)
	if err != nil {
		return Row{}, false, err
	}

	// A retry of a request that already reserved its row.
	var paymentID string
	err = tx.QueryRowContext(ctx, `SELECT payment_id::text FROM refunds WHERE id = $1::uuid AND order_id = $2::uuid`, in.ID, o.ID).Scan(&paymentID)
	if err == nil {
		row, err := s.lock(ctx, tx, o.ID, paymentID, `r.id = $1::uuid`, in.ID)
		if err != nil {
			return Row{}, false, err
		}
		if (in.Amount != 0 && in.Amount != row.Amount) || in.Reason != row.Reason {
			return Row{}, false, ErrKeyReused
		}
		return row, false, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Row{}, false, err
	}

	if !o.CanRefund() {
		return Row{}, false, ErrNotRefundable
	}
	var payAmount int64
	var currency, piID string
	err = tx.QueryRowContext(ctx,
		`SELECT id::text, amount, currency, stripe_payment_intent_id FROM payments
		 WHERE order_id = $1::uuid AND status = 'succeeded' FOR UPDATE`, o.ID).Scan(&paymentID, &payAmount, &currency, &piID)
	if errors.Is(err, sql.ErrNoRows) {
		return Row{}, false, ErrNotRefundable
	}
	if err != nil {
		return Row{}, false, err
	}
	var disputed bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM disputes WHERE payment_id = $1::uuid AND `+blockingDispute+`)`, paymentID).Scan(&disputed); err != nil {
		return Row{}, false, err
	}
	if disputed {
		return Row{}, false, ErrDisputed
	}
	remaining, err := remainingOn(ctx, tx, paymentID, payAmount)
	if err != nil {
		return Row{}, false, err
	}
	amount := in.Amount
	if amount == 0 {
		amount = remaining
	}
	if remaining <= 0 || amount > remaining {
		return Row{}, false, &ExceedsError{Remaining: max(remaining, 0), Currency: currency}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO refunds (id, order_id, payment_id, amount, currency, reason, status, source)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, 'pending', 'api')`,
		in.ID, o.ID, paymentID, amount, currency, in.Reason); err != nil {
		return Row{}, false, err
	}
	row := Row{
		ID: in.ID, OrderID: o.ID, PaymentID: paymentID, PaymentIntentID: piID, Amount: amount,
		Currency: currency, Status: "pending", Reason: in.Reason, PaymentAmount: payAmount,
	}
	return row, true, tx.Commit()
}

func remainingOn(ctx context.Context, q db.DBTX, paymentID string, payAmount int64) (int64, error) {
	var active int64
	err := q.QueryRowContext(ctx,
		`SELECT coalesce(sum(amount), 0) FROM refunds WHERE payment_id = $1::uuid AND status IN `+activeStatuses, paymentID).Scan(&active)
	return payAmount - active, err
}

// markRejected records a refund Stripe refused: it was certainly not made, so its amount is free.
func (s *Service) markRejected(ctx context.Context, tx db.DBTX, row Row, callErr error) (Refund, error) {
	code := "rejected"
	var re *payments.RejectedError
	if errors.As(callErr, &re) && re.Code != "" {
		code = re.Code
	}
	s.log.WarnContext(ctx, "refund rejected by Stripe", "refund_id", row.ID, "error", callErr)
	res, err := tx.ExecContext(ctx,
		`UPDATE refunds SET status = 'failed', failure_reason = $2
		 WHERE id = $1::uuid AND status = 'pending' AND stripe_refund_id IS NULL`, row.ID, code)
	if err != nil {
		return Refund{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return Refund{}, err
	} else if n == 1 {
		row.Status, row.FailureReason = "failed", code
	}
	return row.result(), nil
}

// attachAndApply applies Stripe's refund to our row through Apply, which also saves Stripe's
// refund id if its checks pass. A flagged result is logged; the row keeps its last good state.
func (s *Service) attachAndApply(ctx context.Context, tx db.DBTX, row Row, r payments.Refund) (Row, error) {
	res, err := s.Apply(ctx, tx, row, r)
	if err != nil {
		return row, err
	}
	if res.Outcome == Flagged {
		s.log.ErrorContext(ctx, "refund flagged for review", "refund_id", row.ID, "detail", res.Detail)
	}
	return s.relock(ctx, tx, row)
}

// lock locks the order, then the payment, then the refund matched by where (with $1 = arg), in
// that order, and returns the refund. The caller's transaction must not have locked them in
// another order. skipLocked makes a refund row locked by someone else count as not found.
func (s *Service) lock(ctx context.Context, tx db.DBTX, orderID, paymentID, where string, arg any, skipLocked ...bool) (Row, error) {
	if _, err := s.orders.LockForPayment(ctx, tx, orderID); err != nil {
		return Row{}, err
	}
	if err := lockPayment(ctx, tx, paymentID); err != nil {
		return Row{}, err
	}
	clause := ` FOR UPDATE OF r`
	if len(skipLocked) > 0 && skipLocked[0] {
		clause += ` SKIP LOCKED`
	}
	return selectRow(ctx, tx, where+clause, arg)
}

func (s *Service) relock(ctx context.Context, tx db.DBTX, row Row) (Row, error) {
	return selectRow(ctx, tx, `r.id = $1::uuid`, row.ID)
}

func lockPayment(ctx context.Context, tx db.DBTX, paymentID string) error {
	var id string
	return tx.QueryRowContext(ctx, `SELECT id::text FROM payments WHERE id = $1::uuid FOR UPDATE`, paymentID).Scan(&id)
}

func selectRow(ctx context.Context, q db.DBTX, where string, arg any) (Row, error) {
	var row Row
	var stripeID, reason, failure sql.NullString
	err := q.QueryRowContext(ctx,
		`SELECT r.id::text, r.order_id::text, r.payment_id::text, p.stripe_payment_intent_id, r.stripe_refund_id,
		        r.amount, r.currency, r.status, r.reason, r.failure_reason, p.amount, o.status
		 FROM refunds r JOIN payments p ON p.id = r.payment_id JOIN orders o ON o.id = r.order_id
		 WHERE `+where, arg).
		Scan(&row.ID, &row.OrderID, &row.PaymentID, &row.PaymentIntentID, &stripeID,
			&row.Amount, &row.Currency, &row.Status, &reason, &failure, &row.PaymentAmount, &row.OrderStatus)
	row.StripeRefundID, row.Reason, row.FailureReason = stripeID.String, reason.String, failure.String
	return row, err
}

func lockTimeout(ctx context.Context, tx db.DBTX) error {
	// Bounded lock waits, as in the webhook handler: a request stuck behind a slow one fails fast.
	_, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`)
	return err
}
