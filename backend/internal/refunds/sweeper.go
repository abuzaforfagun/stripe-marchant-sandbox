package refunds

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

// StuckAfter is how old a pending refund without a Stripe id must be before the sweeper takes
// it. It is far longer than a request takes, so the sweeper never races a live request.
const StuckAfter = 2 * time.Minute

// RetryStuck finishes API refunds whose Stripe answer was lost (a crash or timeout between the
// Stripe call and saving its answer): pending rows with no stripe_refund_id, older than
// StuckAfter. For each one it first looks for the refund at Stripe by metadata.refund_id, and
// only if it is not there creates it again with the same idempotency key. Looking first matters:
// Stripe forgets idempotency keys after 24 hours, and creating again after that would refund the
// customer twice.
//
// Each row is handled in its own transaction; it returns how many rows it finished and the first
// error. A row whose Stripe outcome is still unknown stays pending for the next run.
func (s *Service) RetryStuck(ctx context.Context) (int, error) {
	return s.retryStuck(ctx, nil)
}

// retryStuck is RetryStuck calling onTick (if not nil) after each row, so a long pass still
// shows the sweeper alive (plans/10b).
func (s *Service) retryStuck(ctx context.Context, onTick func()) (int, error) {
	rows, err := s.pool.QueryContext(ctx,
		`SELECT id::text, order_id::text, payment_id::text FROM refunds
		 WHERE status = 'pending' AND stripe_refund_id IS NULL AND created_at < now() - make_interval(secs => $1)
		 ORDER BY created_at LIMIT 100`, StuckAfter.Seconds())
	if err != nil {
		return 0, err
	}
	type stuck struct{ id, orderID, paymentID string }
	var todo []stuck
	for rows.Next() {
		var st stuck
		if err := rows.Scan(&st.id, &st.orderID, &st.paymentID); err != nil {
			rows.Close() //nolint:sqlclosecheck // must be closed before the tx runs its next query
			return 0, err
		}
		todo = append(todo, st)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	done := 0
	var firstErr error
	for _, st := range todo {
		if onTick != nil {
			onTick()
		}
		ok, err := s.retryOne(ctx, st.id, st.orderID, st.paymentID)
		if err != nil {
			s.log.WarnContext(ctx, "stuck refund not finished", "refund_id", st.id, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if ok {
			done++
		}
	}
	return done, firstErr
}

func (s *Service) retryOne(ctx context.Context, id, orderID, paymentID string) (bool, error) {
	tx, err := s.pool.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := lockTimeout(ctx, tx); err != nil {
		return false, err
	}
	// Order, then payment, then the refund. SKIP LOCKED: another server copy has this row.
	row, err := s.lock(ctx, tx, orderID, paymentID,
		`r.id = $1::uuid AND r.status = 'pending' AND r.stripe_refund_id IS NULL`, id, true)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil // finished meanwhile, or taken by another sweeper
	}
	if err != nil {
		return false, err
	}

	if _, err := s.findOrCreate(ctx, tx, row); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// errOutcomeUnknown: Stripe could not be asked, or did not answer; the row stays pending.
var errOutcomeUnknown = errors.New("refund outcome at Stripe is still unknown")

// findOrCreate finishes a locked pending row that has no Stripe id. It looks for the refund at
// Stripe by metadata.refund_id first, and creates it (same idempotency key) only if it is not
// there. Looking first is what keeps this safe after Stripe has forgotten the key. Used by the
// sweeper and by a retried API request.
func (s *Service) findOrCreate(ctx context.Context, tx db.DBTX, row Row) (Row, error) {
	list, err := s.gateway.ListRefunds(ctx, row.PaymentIntentID)
	if err != nil {
		//nolint:errorlint // one sentinel is enough: callers match errOutcomeUnknown, never the cause
		return row, fmt.Errorf("%w: %v", errOutcomeUnknown, err)
	}
	for _, r := range list {
		if r.RefundID == row.ID {
			return s.attachAndApply(ctx, tx, row, r)
		}
	}
	r, err := s.gateway.CreateRefund(ctx, payments.CreateRefund{
		RefundID: row.ID, OrderID: row.OrderID, PaymentIntentID: row.PaymentIntentID, Amount: row.Amount, Reason: row.Reason,
	})
	if errors.Is(err, payments.ErrRejected) {
		// Not at Stripe, and Stripe refuses to make it: the amount is free again.
		res, err := s.markRejected(ctx, tx, row, err)
		row.Status, row.FailureReason = res.Status, res.FailureReason
		return row, err
	}
	if err != nil {
		//nolint:errorlint // same as above: callers match errOutcomeUnknown, never the cause
		return row, fmt.Errorf("%w: %v", errOutcomeUnknown, err)
	}
	return s.attachAndApply(ctx, tx, row, r)
}

// RunSweeper calls RetryStuck every interval until ctx ends. onTick, if not nil, is a heartbeat
// (plans/10b): called at the start, after each refund of a pass, and after every pass, so a long
// pass over a backlog does not look like a stalled sweeper.
func (s *Service) RunSweeper(ctx context.Context, every time.Duration, onTick func()) {
	t := time.NewTicker(every)
	defer t.Stop()
	if onTick != nil {
		onTick()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := s.retryStuck(ctx, onTick); err != nil && ctx.Err() == nil {
				s.log.ErrorContext(ctx, "refund sweeper", "finished", n, "error", err)
			} else if n > 0 {
				s.log.InfoContext(ctx, "refund sweeper", "finished", n)
			}
			if onTick != nil {
				onTick()
			}
		}
	}
}
