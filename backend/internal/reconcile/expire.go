package reconcile

import (
	"context"
	"database/sql"
	"errors"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

// Step 4: expire unpaid orders.
//
// Orders still pending or awaiting payment OrderExpiry after they were created are moved to
// expired, and their live PaymentIntent is cancelled so it can no longer be paid.
//
// This is safe against a customer paying at the same moment because Stripe decides atomically:
// either our cancel wins and their confirm fails, or their confirm wins and our cancel is
// refused. We expire the order only after Sync has seen the PaymentIntent canceled at Stripe.
func (s *Service) expireOrders(ctx context.Context, r *Report) error {
	return s.eachPage(ctx,
		`SELECT id::text, created_at FROM orders
		 WHERE status IN ('pending','awaiting_payment')
		   AND created_at < now() - make_interval(secs => $1)
		   AND (created_at, id::text) > ($3, $4)
		 ORDER BY created_at, id::text LIMIT $2`,
		s.cfg.OrderExpiry, func(id string) {
			if err := s.expireOne(ctx, r, id); err != nil {
				s.itemFailed(ctx, r, "order", id, err)
			}
		})
}

// expireOne expires one order in its own transaction. Locks are taken order, then payment, as
// /pay and the webhooks take them. While we hold the order lock, /pay cannot start a new
// PaymentIntent; once the order is expired, /pay refuses it.
func (s *Service) expireOne(ctx context.Context, r *Report, orderID string) error {
	var expired, cancelled bool
	var piID, flag string
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		o, err := s.deps.Orders.LockForPayment(ctx, tx, orderID)
		if err != nil {
			return err
		}
		if !o.CanPay() {
			return nil // paid or cancelled meanwhile
		}

		// At most one live payment, by uq_payments_one_live_per_order.
		var paymentID string
		err = tx.QueryRowContext(ctx,
			`SELECT id::text, stripe_payment_intent_id FROM payments
			 WHERE order_id = $1::uuid
			   AND status IN ('requires_payment_method','requires_confirmation','requires_action','processing','succeeded')
			 FOR UPDATE`, orderID).Scan(&paymentID, &piID)
		if errors.Is(err, sql.ErrNoRows) {
			expired = true // nothing to cancel at Stripe
			return s.deps.Orders.MarkExpired(ctx, tx, orderID)
		}
		if err != nil {
			return err
		}

		_, err = s.deps.Gateway.CancelPaymentIntent(ctx, piID, paymentID)
		switch {
		case err == nil:
			cancelled = true
		case errors.Is(err, payments.ErrRejected):
			// Stripe refused, e.g. the PaymentIntent is processing or succeeded. Sync tells us which.
		default:
			// Outcome unknown (timeout, network, 5xx): roll back. The next run sends the same key.
			return err
		}

		// Apply Stripe's current state with the webhook's own code. If the customer paid in
		// time, this marks the order paid, books it and queues fulfilment.
		res, err := s.deps.Payments.Sync(ctx, tx, piID)
		if err != nil {
			return err
		}
		if res.Outcome == payments.SyncFlagged {
			flag = res.Detail // Sync changed nothing; a person must look at it
			return nil
		}
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM payments WHERE id = $1::uuid`, paymentID).Scan(&status); err != nil {
			return err
		}
		if status != "canceled" {
			return nil // succeeded: the order is paid now; processing: try again next run
		}
		expired = true
		return s.deps.Orders.MarkExpired(ctx, tx, orderID)
	})
	if err != nil {
		return err
	}
	if flag != "" {
		r.addFlag(Flag{Kind: "payment", ID: piID, Detail: flag})
	}
	if cancelled {
		r.Did.IntentsCancelled++
	}
	if expired {
		r.Did.OrdersExpired++
	}
	return nil
}
