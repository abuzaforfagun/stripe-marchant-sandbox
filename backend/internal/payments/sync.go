package payments

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/outbox"
)

// SyncOutcome says what Sync did.
type SyncOutcome string

const (
	// SyncOK: our payment row now matches Stripe (it may already have matched).
	SyncOK SyncOutcome = "ok"
	// SyncUnknownPayment: the PaymentIntent is not one of ours (e.g. made by `stripe trigger`).
	SyncUnknownPayment SyncOutcome = "unknown_payment"
	// SyncFlagged: a safety check failed. Nothing was changed; a person must review it.
	SyncFlagged SyncOutcome = "flagged"
)

type SyncResult struct {
	Outcome SyncOutcome
	// Detail explains a flagged result. It holds ids and amounts only, never secrets.
	Detail string
}

// knownStatuses are the PaymentIntent statuses our payments table accepts. Anything else
// (e.g. requires_capture, which we never request) is flagged.
var knownStatuses = map[string]bool{
	"requires_payment_method": true, "requires_confirmation": true, "requires_action": true,
	"processing": true, "succeeded": true, "canceled": true,
}

func isFinal(status string) bool { return status == "succeeded" || status == "canceled" }

// Sync brings our payment row for a PaymentIntent up to date with Stripe, in the caller's
// transaction tx. It never trusts the webhook payload: it locks the order and the payment, then
// fetches the PaymentIntent from Stripe and applies its current status. Holding the locks
// while fetching serializes concurrent events for one order, so the last one to commit has seen
// the newest state, and delivery order does not matter.
//
// The one transition rule: a payment never leaves succeeded or canceled. Between the other
// statuses it follows Stripe in any direction (a decline moves processing back to
// requires_payment_method, and the PaymentIntent stays payable).
//
// When a success pays the order, the same transaction marks the order paid, books the payment in
// the ledger and queues the order's fulfilment (plans/07). These three happen together or not at
// all, and only on the path that actually pays the order: never for a replay, an order that was
// already paid, or a flagged event.
func (s *Service) Sync(ctx context.Context, tx db.DBTX, piID string) (SyncResult, error) {
	var orderID string
	err := tx.QueryRowContext(ctx,
		`SELECT order_id::text FROM payments WHERE stripe_payment_intent_id = $1`, piID).Scan(&orderID)
	if errors.Is(err, sql.ErrNoRows) {
		return SyncResult{Outcome: SyncUnknownPayment}, nil
	}
	if err != nil {
		return SyncResult{}, err
	}

	// Lock order before payment, the same order /pay uses, so the two cannot deadlock.
	o, err := s.orders.LockForPayment(ctx, tx, orderID)
	if err != nil {
		return SyncResult{}, err
	}
	var payID, status, currency string
	var amount int64
	if err := tx.QueryRowContext(ctx,
		`SELECT id::text, status, amount, currency FROM payments WHERE stripe_payment_intent_id = $1 FOR UPDATE`, piID).
		Scan(&payID, &status, &amount, &currency); err != nil {
		return SyncResult{}, err
	}

	pi, err := s.gateway.GetPaymentIntent(ctx, piID)
	if err != nil {
		return SyncResult{}, err
	}
	switch {
	case pi.Amount != amount || pi.Currency != currency:
		return flagged("payment intent %s is for %d %s at Stripe but payment %s is for %d %s",
			piID, pi.Amount, pi.Currency, payID, amount, currency), nil
	case !knownStatuses[pi.Status]:
		return flagged("payment intent %s has unexpected status %q", piID, pi.Status), nil
	case isFinal(status) && pi.Status != status:
		// Stripe never leaves a final status, so our record or Stripe's answer is wrong.
		return flagged("payment %s is %s but Stripe reports %s", payID, status, pi.Status), nil
	case isFinal(status):
		return SyncResult{Outcome: SyncOK}, nil // replay or late event: nothing to do
	}

	payOrder := false
	if pi.Status == "succeeded" {
		switch o.Status {
		case "awaiting_payment":
			if o.TotalAmount != amount || o.Currency != currency {
				return flagged("payment %s is for %d %s but order %s totals %d %s",
					payID, amount, currency, o.ID, o.TotalAmount, o.Currency), nil
			}
			payOrder = true
		case "paid", "partially_refunded", "refunded":
			// Already paid; only the payment row is behind.
		default:
			// Money was taken for an order that cannot be paid (e.g. cancelled): needs a refund.
			return flagged("payment %s succeeded but order %s is %s", payID, o.ID, o.Status), nil
		}
	}

	lastErr := sql.NullString{String: pi.LastError, Valid: pi.LastError != ""}
	res, err := tx.ExecContext(ctx,
		`UPDATE payments SET status = $2, last_error = $3
		 WHERE id = $1::uuid AND status NOT IN ('succeeded', 'canceled')`, payID, pi.Status, lastErr)
	if err != nil {
		return SyncResult{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return SyncResult{}, err
	} else if n != 1 {
		return SyncResult{}, fmt.Errorf("payment %s changed while locked", payID)
	}
	if payOrder {
		// MarkPaid fails if the order is no longer awaiting payment. Under the order lock that
		// cannot happen, so an error means our assumptions are wrong: roll everything back.
		if err := s.orders.MarkPaid(ctx, tx, o.ID); err != nil {
			return SyncResult{}, err
		}
		// Both writes are also guarded by unique keys (one journal per payment, one order.paid
		// message per order), so even a logic bug cannot book or fulfil twice: the tx would fail.
		if err := s.ledger.RecordPaymentSucceeded(ctx, tx, ledger.PaymentPosted{
			OrderID: o.ID, PaymentID: payID, Amount: amount, Currency: currency,
		}); err != nil {
			return SyncResult{}, err
		}
		if err := s.outbox.Enqueue(ctx, tx, outbox.TopicOrderPaid, o.ID, map[string]string{"payment_id": payID}); err != nil {
			return SyncResult{}, err
		}
	}
	return SyncResult{Outcome: SyncOK}, nil
}

func flagged(format string, a ...any) SyncResult {
	return SyncResult{Outcome: SyncFlagged, Detail: fmt.Sprintf(format, a...)}
}
