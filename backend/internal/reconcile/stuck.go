package reconcile

import (
	"context"
	"database/sql"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/disputes"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/refunds"
)

// Step 1: sync rows stuck in a non-final status.
//
// If a row's webhook was lost, the row stays in a non-final status. Each row unchanged for
// longer than StuckAfter is synced with the same Sync its webhook would call. Rows are picked by
// updated_at, not created_at: a row that just changed probably has its webhook on the way.
// Pending refunds with no Stripe id are left to the refund sweeper (plans/08).

// stuckKind is one kind of row step 1 syncs.
type stuckKind struct {
	name string
	// list selects one page of stuck rows (Stripe id, updated_at), oldest change first. See
	// eachPage for its parameters.
	list string
	// status selects a row's status by its Stripe id ($1).
	status string
	// sync calls the kind's Sync and returns its flag detail, or "" when it was not flagged.
	sync func(ctx context.Context, tx *sql.Tx, stripeID string) (string, error)
}

func (s *Service) stuckKinds() []stuckKind {
	return []stuckKind{
		{
			name: "payment",
			list: `SELECT stripe_payment_intent_id, updated_at FROM payments
			       WHERE status IN ('requires_payment_method','requires_confirmation','requires_action','processing')
			         AND updated_at < now() - make_interval(secs => $1)
			         AND (updated_at, stripe_payment_intent_id) > ($3, $4)
			       ORDER BY updated_at, stripe_payment_intent_id LIMIT $2`,
			status: `SELECT status FROM payments WHERE stripe_payment_intent_id = $1`,
			sync: func(ctx context.Context, tx *sql.Tx, id string) (string, error) {
				res, err := s.deps.Payments.Sync(ctx, tx, id)
				if res.Outcome == payments.SyncFlagged {
					return res.Detail, err
				}
				return "", err
			},
		},
		{
			name: "refund",
			list: `SELECT stripe_refund_id, updated_at FROM refunds
			       WHERE status IN ('pending','requires_action') AND stripe_refund_id IS NOT NULL
			         AND updated_at < now() - make_interval(secs => $1)
			         AND (updated_at, stripe_refund_id) > ($3, $4)
			       ORDER BY updated_at, stripe_refund_id LIMIT $2`,
			status: `SELECT status FROM refunds WHERE stripe_refund_id = $1`,
			sync: func(ctx context.Context, tx *sql.Tx, id string) (string, error) {
				res, err := s.deps.Refunds.Sync(ctx, tx, id)
				if res.Outcome == refunds.Flagged {
					return res.Detail, err
				}
				return "", err
			},
		},
		{
			name: "dispute",
			list: `SELECT stripe_dispute_id, updated_at FROM disputes
			       WHERE status NOT IN ('won','lost','warning_closed','prevented')
			         AND updated_at < now() - make_interval(secs => $1)
			         AND (updated_at, stripe_dispute_id) > ($3, $4)
			       ORDER BY updated_at, stripe_dispute_id LIMIT $2`,
			status: `SELECT status FROM disputes WHERE stripe_dispute_id = $1`,
			sync: func(ctx context.Context, tx *sql.Tx, id string) (string, error) {
				res, err := s.deps.Disputes.Sync(ctx, tx, id)
				if res.Outcome == disputes.Flagged {
					return res.Detail, err
				}
				return "", err
			},
		},
	}
}

func (s *Service) syncStuck(ctx context.Context, r *Report) error {
	for _, k := range s.stuckKinds() {
		err := s.eachPage(ctx, k.list, s.cfg.StuckAfter, func(id string) {
			if err := s.syncOne(ctx, r, k, id); err != nil {
				s.itemFailed(ctx, r, k.name, id, err)
			}
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// syncOne syncs one row in its own transaction and counts whether its status changed.
// Sync takes its own locks (order, then payment, then refund or dispute), so a webhook for the
// same row waits for this transaction, or this one waits for it, and the second is a no-op.
func (s *Service) syncOne(ctx context.Context, r *Report, k stuckKind, id string) error {
	var before, after, flag string
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, k.status, id).Scan(&before); err != nil {
			return err
		}
		var err error
		if flag, err = k.sync(ctx, tx, id); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, k.status, id).Scan(&after)
	})
	if err != nil {
		return err
	}
	r.Did.Synced[k.name]++
	if after != before {
		r.Did.Changed[k.name]++
	}
	if flag != "" {
		// There is no event row to store the flag on, so it goes into the report.
		r.addFlag(Flag{Kind: k.name, ID: id, Detail: flag})
		s.log.ErrorContext(ctx, "reconcile flagged for review", "kind", k.name, "id", id, "detail", flag)
	}
	return nil
}
