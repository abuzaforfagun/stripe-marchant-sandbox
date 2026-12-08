// Package fulfilment fulfils paid orders (plans/07). It handles the order.paid outbox message.
// The outbox may deliver a message more than once; the fulfilments table (one row per order) makes
// sure an order is fulfilled once.
package fulfilment

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/outbox"
)

// EmailSender sends the order confirmation. A real sender can't join our transaction: if the
// worker crashed after sending but before committing, the email would go out again. A real
// integration should therefore pass orderID to its provider as an idempotency key. Errors end up
// in outbox.last_error, so a real sender must not return the recipient's address in them.
type EmailSender interface {
	SendOrderConfirmation(ctx context.Context, orderID string) error
}

// LogEmailSender is the stub sender: it only logs.
type LogEmailSender struct{ Log *slog.Logger }

func (s LogEmailSender) SendOrderConfirmation(_ context.Context, orderID string) error {
	s.Log.Info("order confirmation email (stub)", "order_id", orderID)
	return nil
}

// Handler fulfils the order named by an order.paid message.
type Handler struct {
	email EmailSender
	log   *slog.Logger
}

func NewHandler(email EmailSender, log *slog.Logger) *Handler {
	return &Handler{email: email, log: log}
}

var _ outbox.Handler = (*Handler)(nil)

// Handle runs in the outbox worker's transaction q. It claims the order in fulfilments first: if
// the row was already there, the order has been fulfilled and this is a rerun, so it does
// nothing. Otherwise it does the work; if the work fails, the worker rolls the claim back and
// retries the message later.
func (h *Handler) Handle(ctx context.Context, q db.DBTX, m outbox.Message) error {
	res, err := q.ExecContext(ctx,
		`INSERT INTO fulfilments (order_id) VALUES ($1::uuid) ON CONFLICT (order_id) DO NOTHING`, m.OrderID)
	if err != nil {
		return fmt.Errorf("fulfilment: claim order %s: %w", m.OrderID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		h.log.InfoContext(ctx, "order already fulfilled", "order_id", m.OrderID)
		return nil
	}
	// The simulated fulfilment: a log line and a confirmation email.
	if err := h.email.SendOrderConfirmation(ctx, m.OrderID); err != nil {
		return fmt.Errorf("fulfilment: email for order %s: %w", m.OrderID, err)
	}
	h.log.InfoContext(ctx, "order fulfilled", "order_id", m.OrderID)
	return nil
}
