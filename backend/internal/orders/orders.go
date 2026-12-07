// Package orders holds the order domain: validation, price snapshotting and persistence.
package orders

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/products"
)

const (
	MaxItems         = 20  // distinct lines per order
	MaxQuantity      = 100 // units per line
	MaxCustomerIDLen = 64
)

var ErrNotFound = errors.New("order not found")

// ValidationError is a deterministic problem with the request; it is safe to show to the client.
type ValidationError struct{ Detail string }

func (e *ValidationError) Error() string { return e.Detail }

func invalid(format string, a ...any) error {
	return &ValidationError{Detail: fmt.Sprintf(format, a...)}
}

type Item struct {
	ProductID  string `json:"product_id"`
	Quantity   int    `json:"quantity"`
	UnitAmount int64  `json:"unit_amount"`
	Currency   string `json:"currency"`
}

type Order struct {
	ID            string     `json:"id"`
	CustomerID    string     `json:"customer_id"`
	Status        string     `json:"status"`
	PaymentStatus string     `json:"payment_status"`
	TotalAmount   int64      `json:"total_amount"`
	Currency      string     `json:"currency"`
	CreatedAt     time.Time  `json:"created_at"`
	PaidAt        *time.Time `json:"paid_at"`
	FulfilledAt   *time.Time `json:"fulfilled_at"`
	Items         []Item     `json:"items"`
}

// NewItem and NewOrder carry only what the client may choose: which products and how many.
type NewItem struct {
	ProductID string
	Quantity  int
}

type NewOrder struct {
	CustomerID string
	Items      []NewItem
}

// Validate checks the request shape. Product ids must already be canonical UUIDs.
func (n NewOrder) Validate() error {
	if strings.TrimSpace(n.CustomerID) == "" {
		return invalid("customer_id is required")
	}
	if len(n.CustomerID) > MaxCustomerIDLen {
		return invalid("customer_id must be at most %d characters", MaxCustomerIDLen)
	}
	if len(n.Items) == 0 {
		return invalid("items must contain at least one item")
	}
	if len(n.Items) > MaxItems {
		return invalid("items must contain at most %d items", MaxItems)
	}
	seen := make(map[string]bool, len(n.Items))
	for _, it := range n.Items {
		if _, err := uuid.Parse(it.ProductID); err != nil {
			return invalid("product_id %q is not a valid UUID", it.ProductID)
		}
		if seen[it.ProductID] {
			return invalid("product %s appears more than once; increase its quantity instead", it.ProductID)
		}
		seen[it.ProductID] = true
		if it.Quantity < 1 || it.Quantity > MaxQuantity {
			return invalid("quantity for product %s must be between 1 and %d", it.ProductID, MaxQuantity)
		}
	}
	return nil
}

// Pricer looks up current product prices. It runs on q so the lookup happens inside the
// caller's transaction. Unknown product ids are absent from the result.
type Pricer interface {
	Prices(ctx context.Context, q db.DBTX, ids []string) (map[string]products.Price, error)
}

type Repo struct {
	pool   *sql.DB
	pricer Pricer
}

func NewRepo(pool *sql.DB, pricer Pricer) *Repo { return &Repo{pool: pool, pricer: pricer} }

// Create prices the order from the product catalog and inserts it as pending.
// Totals, unit amounts and currency come only from our database.
// The caller must have run in.Validate first; the HTTP layer does so before claiming the
// idempotency key.
func (r *Repo) Create(ctx context.Context, q db.DBTX, in NewOrder) (Order, error) {
	ids := make([]string, len(in.Items))
	for i, it := range in.Items {
		ids[i] = it.ProductID
	}
	prices, err := r.pricer.Prices(ctx, q, ids)
	if err != nil {
		return Order{}, err
	}

	items := make([]Item, 0, len(in.Items))
	var total int64
	currency := ""
	for _, it := range in.Items {
		p, ok := prices[it.ProductID]
		if !ok {
			return Order{}, invalid("product %s does not exist", it.ProductID)
		}
		if currency == "" {
			currency = p.Currency
		} else if currency != p.Currency {
			return Order{}, invalid("all items must share one currency")
		}
		qty := int64(it.Quantity)
		if p.Amount > math.MaxInt64/qty || total > math.MaxInt64-p.Amount*qty {
			return Order{}, invalid("order total is too large")
		}
		total += p.Amount * qty
		items = append(items, Item{ProductID: it.ProductID, Quantity: it.Quantity, UnitAmount: p.Amount, Currency: p.Currency})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ProductID < items[j].ProductID })

	o := Order{CustomerID: in.CustomerID, Status: "pending", PaymentStatus: "unpaid", TotalAmount: total, Currency: currency, Items: items}
	err = q.QueryRowContext(ctx,
		`INSERT INTO orders (customer_id, total_amount, currency) VALUES ($1, $2, $3) RETURNING id::text, created_at`,
		o.CustomerID, o.TotalAmount, o.Currency).Scan(&o.ID, &o.CreatedAt)
	if err != nil {
		return Order{}, err
	}
	for _, it := range items {
		if _, err := q.ExecContext(ctx,
			`INSERT INTO order_items (order_id, product_id, quantity, unit_amount, currency) VALUES ($1::uuid, $2::uuid, $3, $4, $5)`,
			o.ID, it.ProductID, it.Quantity, it.UnitAmount, it.Currency); err != nil {
			return Order{}, err
		}
	}
	return o, nil
}

// Payable is what a payment needs from an order. Amount and currency come only from here.
type Payable struct {
	ID          string
	Status      string
	TotalAmount int64
	Currency    string
}

// CanPay reports whether a payment may be started or resumed for the order.
func (p Payable) CanPay() bool { return p.Status == "pending" || p.Status == "awaiting_payment" }

// LockForPayment locks the order row in the caller's transaction, so concurrent payment starts
// and webhook events for the same order run one at a time. FOR NO KEY UPDATE is exclusive
// between them, like FOR UPDATE, but does not block foreign-key checks from other tables (for
// example the outbox worker inserting a fulfilment for this order), since we never change keys.
func (r *Repo) LockForPayment(ctx context.Context, q db.DBTX, id string) (Payable, error) {
	var p Payable
	err := q.QueryRowContext(ctx,
		`SELECT id::text, status, total_amount, currency FROM orders WHERE id = $1::uuid FOR NO KEY UPDATE`, id).
		Scan(&p.ID, &p.Status, &p.TotalAmount, &p.Currency)
	if errors.Is(err, sql.ErrNoRows) {
		return Payable{}, ErrNotFound
	}
	return p, err
}

// MarkAwaitingPayment moves a pending order to awaiting_payment. The update is conditional, so
// it changes nothing unless the order is still pending.
func (r *Repo) MarkAwaitingPayment(ctx context.Context, q db.DBTX, id string) error {
	res, err := q.ExecContext(ctx,
		`UPDATE orders SET status = 'awaiting_payment', version = version + 1 WHERE id = $1::uuid AND status = 'pending'`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("order %s is no longer pending", id)
	}
	return nil
}

// MarkPaid moves an awaiting_payment order to paid. The update is conditional, so a replayed or
// concurrent success cannot pay an order twice; it fails unless the order was awaiting payment.
// Callers decide beforehand, under the order lock, whether the order should be paid.
func (r *Repo) MarkPaid(ctx context.Context, q db.DBTX, id string) error {
	res, err := q.ExecContext(ctx,
		`UPDATE orders SET status = 'paid', paid_at = now(), version = version + 1
		 WHERE id = $1::uuid AND status = 'awaiting_payment'`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("order %s is no longer awaiting payment", id)
	}
	return nil
}

// MarkExpired moves an unpaid order (pending or awaiting_payment) to expired. The update is
// conditional, so it fails unless the order is still unpaid. The caller holds the order lock and
// has made sure the order has no live PaymentIntent left (plans/09).
func (r *Repo) MarkExpired(ctx context.Context, q db.DBTX, id string) error {
	res, err := q.ExecContext(ctx,
		`UPDATE orders SET status = 'expired', version = version + 1
		 WHERE id = $1::uuid AND status IN ('pending','awaiting_payment')`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("order %s is no longer unpaid", id)
	}
	return nil
}

// CanRefund reports whether a refund may be started for the order.
func (p Payable) CanRefund() bool { return p.Status == "paid" || p.Status == "partially_refunded" }

// SetRefundStatus moves a paid order to status (paid, partially_refunded or refunded), which the
// caller works out from the order's succeeded refunds. The update is conditional: it changes
// nothing unless the order is in one of those three statuses and not already at status, so it
// is safe to run after every refund change, in any order.
func (r *Repo) SetRefundStatus(ctx context.Context, q db.DBTX, id, status string) error {
	switch status {
	case "paid", "partially_refunded", "refunded":
	default:
		return fmt.Errorf("order %s: %q is not a refund status", id, status)
	}
	_, err := q.ExecContext(ctx,
		`UPDATE orders SET status = $2, version = version + 1
		 WHERE id = $1::uuid AND status IN ('paid','partially_refunded','refunded') AND status <> $2`, id, status)
	return err
}

// Get returns an order with its items. The payment status is derived from the order, which the
// payment webhook (feature 06) moves to paid. FulfilledAt is set once the outbox worker has
// fulfilled the order (feature 07).
func (r *Repo) Get(ctx context.Context, id string) (Order, error) {
	var o Order
	err := r.pool.QueryRowContext(ctx,
		`SELECT o.id::text, o.customer_id, o.status, o.total_amount, o.currency, o.created_at, o.paid_at, f.created_at
		 FROM orders o LEFT JOIN fulfilments f ON f.order_id = o.id
		 WHERE o.id = $1::uuid`, id).
		Scan(&o.ID, &o.CustomerID, &o.Status, &o.TotalAmount, &o.Currency, &o.CreatedAt, &o.PaidAt, &o.FulfilledAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Order{}, ErrNotFound
	}
	if err != nil {
		return Order{}, err
	}
	o.PaymentStatus = "unpaid"
	if o.PaidAt != nil {
		o.PaymentStatus = "paid"
	}
	rows, err := r.pool.QueryContext(ctx,
		`SELECT product_id::text, quantity, unit_amount, currency FROM order_items WHERE order_id = $1::uuid ORDER BY product_id`, id)
	if err != nil {
		return Order{}, err
	}
	defer rows.Close()
	o.Items = []Item{}
	for rows.Next() {
		var it Item
		if err := rows.Scan(&it.ProductID, &it.Quantity, &it.UnitAmount, &it.Currency); err != nil {
			return Order{}, err
		}
		o.Items = append(o.Items, it)
	}
	return o, rows.Err()
}
