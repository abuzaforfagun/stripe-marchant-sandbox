// Package payments starts Stripe PaymentIntents for orders (plans/05) and syncs their state
// from Stripe when a webhook arrives (plans/06, sync.go). Stripe sits behind the Gateway
// interface so tests can use a fake. Payment state changes come from webhooks, never from the
// client.
package payments

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
)

var (
	ErrNotPayable = errors.New("order cannot be paid in its current state")
	ErrGateway    = errors.New("payment provider request failed")
	// ErrSuperseded: a replayed request's PaymentIntent is no longer the order's live payment.
	ErrSuperseded = errors.New("payment intent is no longer the order's live payment")
)

// Intent is the part of a Stripe PaymentIntent we use. ClientSecret goes to the browser and is
// never stored or logged. Currency is upper case, as in our database.
type Intent struct {
	ID           string
	ClientSecret string
	Status       string
	Amount       int64
	Currency     string
	// LastError is Stripe's last_payment_error message (no card data), empty when none.
	LastError string
}

// CreateIntent describes a PaymentIntent to create. Amount and currency come from the order row.
type CreateIntent struct {
	OrderID  string
	Attempt  int
	Amount   int64
	Currency string
}

// Gateway is the Stripe API as this package needs it.
type Gateway interface {
	// CreatePaymentIntent must send IdempotencyKey(in.OrderID, in.Attempt) to Stripe.
	CreatePaymentIntent(ctx context.Context, in CreateIntent) (Intent, error)
	GetPaymentIntent(ctx context.Context, id string) (Intent, error)
}

// IdempotencyKey is the deterministic Stripe Idempotency-Key for creating an order's
// PaymentIntent. A retry of the same attempt gets the same PaymentIntent back from Stripe.
func IdempotencyKey(orderID string, attempt int) string {
	return fmt.Sprintf("pi-create:%s:%d", orderID, attempt)
}

// Orders is the order domain as payments needs it.
type Orders interface {
	LockForPayment(ctx context.Context, q db.DBTX, id string) (orders.Payable, error)
	MarkAwaitingPayment(ctx context.Context, q db.DBTX, id string) error
	MarkPaid(ctx context.Context, q db.DBTX, id string) error
}

// Ledger books money. Sync calls it in the transaction that marks the order paid.
type Ledger interface {
	RecordPaymentSucceeded(ctx context.Context, q db.DBTX, p ledger.PaymentPosted) error
}

// Outbox queues work to run after commit. Sync queues the order's fulfilment in the
// transaction that marks the order paid.
type Outbox interface {
	Enqueue(ctx context.Context, q db.DBTX, topic, orderID string, payload any) error
}

// liveStatuses must match the predicate of uq_payments_one_live_per_order.
const liveStatuses = `('requires_payment_method','requires_confirmation','requires_action','processing','succeeded')`

type Service struct {
	pool    *sql.DB
	orders  Orders
	gateway Gateway
	ledger  Ledger
	outbox  Outbox
}

func NewService(pool *sql.DB, o Orders, g Gateway, l Ledger, ob Outbox) *Service {
	return &Service{pool: pool, orders: o, gateway: g, ledger: l, outbox: ob}
}

// Start returns the id of the order's live PaymentIntent, creating one if there is none.
// tx must be a transaction: the order row stays locked until the caller commits, so concurrent
// calls for the same order run one at a time and only the first creates a PaymentIntent.
//
// If the commit fails after Stripe created the PaymentIntent, nothing is saved, so a retry
// computes the same attempt number, sends the same Stripe idempotency key and gets that
// PaymentIntent back instead of a new one.
func (s *Service) Start(ctx context.Context, tx db.DBTX, orderID string) (string, error) {
	o, err := s.orders.LockForPayment(ctx, tx, orderID)
	if err != nil {
		return "", err
	}
	if !o.CanPay() {
		return "", ErrNotPayable
	}

	var piID string
	err = tx.QueryRowContext(ctx,
		`SELECT stripe_payment_intent_id FROM payments WHERE order_id = $1::uuid AND status IN `+liveStatuses, o.ID).Scan(&piID)
	if err == nil {
		return piID, nil // reuse: never a second live PaymentIntent
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	var attempt int
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(attempt), 0) + 1 FROM payments WHERE order_id = $1::uuid`, o.ID).Scan(&attempt); err != nil {
		return "", err
	}
	in, err := s.gateway.CreatePaymentIntent(ctx, CreateIntent{OrderID: o.ID, Attempt: attempt, Amount: o.TotalAmount, Currency: o.Currency})
	if err != nil {
		return "", err
	}
	if in.Amount != o.TotalAmount || in.Currency != o.Currency {
		return "", fmt.Errorf("payment intent %s is for %d %s but order %s totals %d %s",
			in.ID, in.Amount, in.Currency, o.ID, o.TotalAmount, o.Currency)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO payments (order_id, attempt, stripe_payment_intent_id, status, amount, currency)
		 VALUES ($1::uuid, $2, $3, $4, $5, $6)`,
		o.ID, attempt, in.ID, in.Status, in.Amount, in.Currency); err != nil {
		return "", err
	}
	if o.Status == "pending" {
		if err := s.orders.MarkAwaitingPayment(ctx, tx, o.ID); err != nil {
			return "", err
		}
	}
	return in.ID, nil
}

// ClientSecret fetches a PaymentIntent's client secret from Stripe, so the secret is never
// stored. It returns ErrSuperseded unless piID is still the order's live payment, so a replayed
// request can never hand out the secret of a PaymentIntent that was replaced.
func (s *Service) ClientSecret(ctx context.Context, orderID, piID string) (string, error) {
	var live bool
	if err := s.pool.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM payments WHERE order_id = $1::uuid AND stripe_payment_intent_id = $2 AND status IN `+liveStatuses+`)`,
		orderID, piID).Scan(&live); err != nil {
		return "", err
	}
	if !live {
		return "", ErrSuperseded
	}
	in, err := s.gateway.GetPaymentIntent(ctx, piID)
	return in.ClientSecret, err
}
