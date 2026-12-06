package refunds

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

// Outcome says what Apply or Sync did.
type Outcome string

const (
	// OK: our row now matches Stripe (it may already have matched).
	OK Outcome = "ok"
	// Ignored: the refund is not for one of our payments.
	Ignored Outcome = "ignored"
	// Flagged: a safety check failed. Nothing was changed; a person must review it.
	Flagged Outcome = "flagged"
)

type Result struct {
	Outcome Outcome
	// Detail explains a flagged result. Ids, amounts and statuses only.
	Detail string
}

func flagged(format string, a ...any) Result {
	return Result{Outcome: Flagged, Detail: fmt.Sprintf(format, a...)}
}

var knownStatuses = map[string]bool{
	"pending": true, "requires_action": true, "succeeded": true, "failed": true, "canceled": true,
}

// allowed reports whether a refund may move from one status to another (they differ).
// pending and requires_action follow Stripe anywhere; succeeded can only fail later (the money
// came back); failed and canceled are final.
func allowed(from, to string) bool {
	switch from {
	case "pending", "requires_action":
		return true
	case "succeeded":
		return to == "failed"
	default:
		return false
	}
}

// Apply brings a locked refund row up to Stripe's refund r. The order, the payment and the
// refund must already be locked by tx, in that order, and r must have been fetched from Stripe.
//
// It is the only code that changes a refund's status, books refund journals and moves the order
// between paid, partially_refunded and refunded. A repeat is a no-op.
func (s *Service) Apply(ctx context.Context, tx db.DBTX, row Row, r payments.Refund) (Result, error) {
	switch {
	case r.PaymentIntentID != row.PaymentIntentID:
		return flagged("refund %s is for payment intent %q at Stripe but our refund %s is for %s",
			r.ID, r.PaymentIntentID, row.ID, row.PaymentIntentID), nil
	case r.Amount != row.Amount || r.Currency != row.Currency:
		return flagged("refund %s is for %d %s at Stripe but our refund %s is for %d %s",
			r.ID, r.Amount, r.Currency, row.ID, row.Amount, row.Currency), nil
	case row.StripeRefundID != "" && row.StripeRefundID != r.ID:
		return flagged("our refund %s is Stripe refund %s, not %s", row.ID, row.StripeRefundID, r.ID), nil
	case r.RefundID != "" && r.RefundID != row.ID:
		return flagged("Stripe refund %s names refund_id %q, not our refund %s", r.ID, r.RefundID, row.ID), nil
	case !knownStatuses[r.Status]:
		return flagged("refund %s has unexpected status %q", r.ID, r.Status), nil
	case r.Status != row.Status && !allowed(row.Status, r.Status):
		return flagged("refund %s is %s but Stripe reports %s", row.ID, row.Status, r.Status), nil
	}
	if res, err := checkOrderBooked(r.ID, row.OrderID, row.OrderStatus); res.Outcome == Flagged || err != nil {
		return res, err
	}

	// All checks passed: save Stripe's id (unless saved before), then follow its status.
	if row.StripeRefundID == "" {
		if _, err := tx.ExecContext(ctx,
			`UPDATE refunds SET stripe_refund_id = $2 WHERE id = $1::uuid AND stripe_refund_id IS NULL`, row.ID, r.ID); err != nil {
			return Result{}, err
		}
	}
	if r.Status == row.Status {
		return Result{Outcome: OK}, nil // repeat or late event
	}

	failure := sql.NullString{String: r.FailureReason, Valid: r.FailureReason != ""}
	res, err := tx.ExecContext(ctx,
		`UPDATE refunds SET status = $2, failure_reason = coalesce($3, failure_reason)
		 WHERE id = $1::uuid AND status = $4`, row.ID, r.Status, failure, row.Status)
	if err != nil {
		return Result{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return Result{}, err
	} else if n == 0 {
		return Result{Outcome: OK}, nil // already moved by someone else
	}

	posted := ledger.RefundPosted{OrderID: row.OrderID, PaymentID: row.PaymentID, RefundID: row.ID, Amount: row.Amount, Currency: row.Currency}
	switch {
	case r.Status == "succeeded":
		err = s.ledger.RecordRefund(ctx, tx, posted)
	case row.Status == "succeeded" && r.Status == "failed":
		err = s.ledger.RecordRefundReversed(ctx, tx, posted)
	}
	if err != nil {
		return Result{}, err
	}

	// The order status is worked out from all succeeded refunds every time, so events can
	// arrive in any order and the order still ends up right.
	var refunded int64
	if err := tx.QueryRowContext(ctx,
		`SELECT coalesce(sum(amount), 0) FROM refunds WHERE payment_id = $1::uuid AND status = 'succeeded'`,
		row.PaymentID).Scan(&refunded); err != nil {
		return Result{}, err
	}
	target := "partially_refunded"
	switch {
	case refunded == 0:
		target = "paid"
	case refunded >= row.PaymentAmount:
		target = "refunded"
	}
	if err := s.orders.SetRefundStatus(ctx, tx, row.OrderID, target); err != nil {
		return Result{}, err
	}
	return Result{Outcome: OK}, nil
}

// checkOrderBooked allows only refunds of a paid order, whose payment revenue is booked. While
// the order still awaits payment, its payment_intent.succeeded is not processed yet: it returns
// an error so Stripe retries the event later. Any other status (e.g. a cancelled order whose
// payment 06 flagged) means revenue was never booked, so booking a refund against it would be
// wrong: flagged for a person.
func checkOrderBooked(stripeRefundID, orderID, orderStatus string) (Result, error) {
	switch orderStatus {
	case "paid", "partially_refunded", "refunded":
		return Result{Outcome: OK}, nil
	case "awaiting_payment":
		return Result{}, fmt.Errorf("refund %s: order %s is not marked paid yet; retry later", stripeRefundID, orderID)
	default:
		return flagged("refund %s is on order %s, which is %s: not booked", stripeRefundID, orderID, orderStatus), nil
	}
}

// Sync records a Stripe refund a webhook told us about, in the caller's transaction tx. It never
// trusts the payload: it locks the order and payment, fetches the refund from Stripe and applies
// it. A refund made outside our API (no metadata.refund_id) on one of our payments is inserted
// with source dashboard; a refund on a payment we do not know is ignored.
func (s *Service) Sync(ctx context.Context, tx db.DBTX, stripeRefundID string) (Result, error) {
	r, err := s.gateway.GetRefund(ctx, stripeRefundID)
	if err != nil {
		return Result{}, err
	}
	var paymentID, orderID, payCurrency string
	err = tx.QueryRowContext(ctx,
		`SELECT id::text, order_id::text, currency FROM payments WHERE stripe_payment_intent_id = $1`, r.PaymentIntentID).
		Scan(&paymentID, &orderID, &payCurrency)
	if r.PaymentIntentID == "" || errors.Is(err, sql.ErrNoRows) {
		return Result{Outcome: Ignored}, nil
	}
	if err != nil {
		return Result{}, err
	}

	if _, err := s.orders.LockForPayment(ctx, tx, orderID); err != nil {
		return Result{}, err
	}
	if err := lockPayment(ctx, tx, paymentID); err != nil {
		return Result{}, err
	}
	// Fetched again under the locks, so the last event to commit has seen Stripe's newest state.
	if r, err = s.gateway.GetRefund(ctx, stripeRefundID); err != nil {
		return Result{}, err
	}

	row, err := selectRow(ctx, tx, `r.stripe_refund_id = $1 FOR UPDATE OF r`, r.ID)
	switch {
	case err == nil:
	case !errors.Is(err, sql.ErrNoRows):
		return Result{}, err
	case r.RefundID != "":
		// Ours, but the API has not saved Stripe's id yet (its answer is in flight or was lost).
		if _, perr := uuid.Parse(r.RefundID); perr != nil {
			return flagged("Stripe refund %s has metadata refund_id %q, which is not ours", r.ID, r.RefundID), nil
		}
		row, err = selectRow(ctx, tx, `r.id = $1::uuid FOR UPDATE OF r`, r.RefundID)
		if errors.Is(err, sql.ErrNoRows) {
			return flagged("Stripe refund %s names refund_id %s, which we do not have", r.ID, r.RefundID), nil
		}
		if err != nil {
			return Result{}, err
		}
	default:
		if r.Amount <= 0 || r.Currency != payCurrency {
			return flagged("Stripe refund %s is for %d %s on a %s payment", r.ID, r.Amount, r.Currency, payCurrency), nil
		}
		var orderStatus string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM orders WHERE id = $1::uuid`, orderID).Scan(&orderStatus); err != nil {
			return Result{}, err
		}
		if res, err := checkOrderBooked(r.ID, orderID, orderStatus); res.Outcome == Flagged || err != nil {
			return res, err
		}
		if row, err = s.insertDashboard(ctx, tx, orderID, paymentID, r); err != nil {
			return Result{}, err
		}
	}
	return s.Apply(ctx, tx, row, r)
}

// insertDashboard records a refund made outside our API. An active refund starts as pending so
// Apply books it like any other; a failed or canceled one is recorded as it is (nothing to book).
// The over-refund trigger still applies: if our own pending refunds hold the rest of the
// payment, this fails (500) until one of them frees its amount, and Stripe retries the event.
func (s *Service) insertDashboard(ctx context.Context, tx db.DBTX, orderID, paymentID string, r payments.Refund) (Row, error) {
	status := "pending"
	if r.Status == "failed" || r.Status == "canceled" {
		status = r.Status
	}
	reason := sql.NullString{String: r.Reason, Valid: ValidReason(r.Reason)}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO refunds (order_id, payment_id, stripe_refund_id, amount, currency, reason, status, source)
		 VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, 'dashboard')
		 ON CONFLICT (stripe_refund_id) DO NOTHING`,
		orderID, paymentID, r.ID, r.Amount, r.Currency, reason, status); err != nil {
		return Row{}, err
	}
	return selectRow(ctx, tx, `r.stripe_refund_id = $1 FOR UPDATE OF r`, r.ID)
}

// SyncPaymentIntent syncs every Stripe refund of a PaymentIntent (for charge.refunded, which
// names the charge, not the refund). It catches refunds whose refund.* events were missed.
func (s *Service) SyncPaymentIntent(ctx context.Context, tx db.DBTX, piID string) (Result, error) {
	var known bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM payments WHERE stripe_payment_intent_id = $1)`, piID).Scan(&known); err != nil {
		return Result{}, err
	}
	if !known {
		return Result{Outcome: Ignored}, nil
	}
	list, err := s.gateway.ListRefunds(ctx, piID)
	if err != nil {
		return Result{}, err
	}
	var details []string
	for _, r := range list {
		res, err := s.Sync(ctx, tx, r.ID)
		if err != nil {
			return Result{}, err
		}
		if res.Outcome == Flagged {
			details = append(details, res.Detail)
		}
	}
	if len(details) > 0 {
		return Result{Outcome: Flagged, Detail: strings.Join(details, "; ")}, nil
	}
	return Result{Outcome: OK}, nil
}
