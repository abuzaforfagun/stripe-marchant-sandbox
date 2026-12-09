// Package reconcile finds where our database has drifted from Stripe and heals it (plans/09).
// Webhooks are the source of truth, but they can be lost. A run, in the plan's step numbers:
//
//   - step 1 syncs payments, refunds and disputes stuck in a non-final status (stuck.go),
//   - step 3 replays handled events from Stripe that we never stored (events.go),
//   - step 4 expires old unpaid orders and cancels their PaymentIntents (expire.go),
//   - step 5 reports money problems and things waiting for a person (report.go).
//
// It adds no new way to change state: it calls the same Sync functions and the same event
// processor as the webhooks, with the same locks and conditional updates. So a run racing a
// webhook, or another run, cannot pay, book or fulfil anything twice.
package reconcile

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/stripe/stripe-go/v87"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/disputes"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/logctx"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/refunds"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/webhooks"
)

// ErrAlreadyRunning: another run holds the reconciliation lock. This run did nothing.
var ErrAlreadyRunning = errors.New("reconciliation is already running")

// pageSize is how many candidate rows a step reads per query (see eachPage).
const pageSize = 100

// LockKey is the Postgres advisory lock that lets only one run happen at a time. It only avoids
// duplicate Stripe calls; correctness comes from the row locks.
const LockKey int64 = 9_000_009

// PaymentSyncer applies a PaymentIntent's current state from Stripe (payments.Service).
type PaymentSyncer interface {
	Sync(ctx context.Context, tx db.DBTX, piID string) (payments.SyncResult, error)
}

// RefundSyncer applies a refund's current state from Stripe (refunds.Service).
type RefundSyncer interface {
	Sync(ctx context.Context, tx db.DBTX, stripeRefundID string) (refunds.Result, error)
}

// DisputeSyncer applies a dispute's current state from Stripe (disputes.Service).
type DisputeSyncer interface {
	Sync(ctx context.Context, tx db.DBTX, disputeID string) (disputes.Result, error)
}

// EventProcessor stores and processes a Stripe event exactly as a webhook would (webhooks.Processor).
type EventProcessor interface {
	Process(ctx context.Context, ev stripe.Event) (webhooks.Result, error)
}

// Gateway is the Stripe API as reconciliation needs it.
type Gateway interface {
	CancelPaymentIntent(ctx context.Context, piID, paymentID string) (payments.Intent, error)
	ListPaymentIntents(ctx context.Context, since time.Time) ([]payments.Intent, error)
	ListEvents(ctx context.Context, since time.Time, types []string) ([]stripe.Event, error)
}

// Ledger runs the ledger check queries (ledger.Repo).
type Ledger interface {
	Imbalances(ctx context.Context) (ledger.Imbalances, error)
}

// Orders is the order domain as reconciliation needs it (orders.Repo).
type Orders interface {
	LockForPayment(ctx context.Context, q db.DBTX, id string) (orders.Payable, error)
	MarkExpired(ctx context.Context, q db.DBTX, id string) error
}

// Deps are the services a run uses.
type Deps struct {
	Orders   Orders
	Payments PaymentSyncer
	Refunds  RefundSyncer
	Disputes DisputeSyncer
	Events   EventProcessor
	Gateway  Gateway
	Ledger   Ledger
}

// Config tunes a run. See RECONCILE_* and ORDER_EXPIRY in internal/config.
type Config struct {
	// StuckAfter: how long a row must have been unchanged before step 1 syncs it.
	StuckAfter time.Duration
	// EventLookback: how far back step 3 lists events and step 5 lists PaymentIntents (Stripe
	// keeps events 30 days).
	EventLookback time.Duration
	// OrderExpiry: how old an unpaid order must be before step 4 expires it.
	OrderExpiry time.Duration
	// OnRun, if set, is told about every run RunAndLog makes (the server records metrics with
	// it, plans/10b), except one cut short by shutdown.
	OnRun func(Report, error)
}

type Service struct {
	pool *sql.DB
	deps Deps
	cfg  Config
	log  *slog.Logger
}

func NewService(pool *sql.DB, d Deps, cfg Config, log *slog.Logger) *Service {
	return &Service{pool: pool, deps: d, cfg: cfg, log: log}
}

// Run does one reconciliation pass and returns its report. It returns ErrAlreadyRunning if
// another run is in progress. A failed item is logged, counted in the report and tried again on
// the next run. A step that cannot run at all (database or Stripe down) does not stop the
// others: Run returns the report with every step's error joined.
func (s *Service) Run(ctx context.Context) (Report, error) {
	// The lock is taken in a transaction on its own connection and released when it ends, so it
	// can never be left behind on a pooled connection.
	lockTx, err := s.pool.BeginTx(ctx, nil)
	if err != nil {
		return Report{}, err
	}
	defer lockTx.Rollback()
	var got bool
	if err := lockTx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock($1)`, LockKey).Scan(&got); err != nil {
		return Report{}, err
	}
	if !got {
		return Report{}, ErrAlreadyRunning
	}

	r := newReport()
	steps := []func(context.Context, *Report) error{
		s.syncStuck,
		s.replayEvents,
		s.expireOrders,
		s.findProblems,
	}
	var errs []error
	for _, step := range steps {
		if err := step(ctx, &r); err != nil {
			errs = append(errs, err)
		}
	}
	return r, errors.Join(errs...)
}

// RunLoop runs and logs a pass every interval until ctx ends.
func (s *Service) RunLoop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_, _ = s.RunAndLog(ctx) // RunAndLog logs its own outcome
		}
	}
}

// RunAndLog runs one pass and logs its report as a single JSON line: warn when it found
// problems, info when clean.
func (s *Service) RunAndLog(ctx context.Context) (Report, error) {
	// Every line this run logs carries its run_id.
	ctx = logctx.With(ctx, "run_id", uuid.NewString())
	r, err := s.Run(ctx)
	if s.cfg.OnRun != nil && ctx.Err() == nil {
		s.cfg.OnRun(r, err)
	}
	switch {
	case errors.Is(err, ErrAlreadyRunning):
		s.log.InfoContext(ctx, "reconcile skipped: already running")
	case err != nil && ctx.Err() == nil:
		s.log.ErrorContext(ctx, "reconcile failed", "error", err, "report", r)
	case r.HasProblems():
		s.log.WarnContext(ctx, "reconcile report", "report", r)
	case err == nil:
		s.log.InfoContext(ctx, "reconcile report", "report", r)
	}
	return r, err
}

// inTx runs fn in its own transaction with bounded lock waits, as the webhooks do, and commits
// if fn succeeds.
func (s *Service) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// itemFailed logs a failed item and counts it. The item is tried again on the next run.
// Errors from the gateway are safe to log (they never wrap a raw *stripe.Error).
func (s *Service) itemFailed(ctx context.Context, r *Report, what, id string, err error) {
	r.Did.Errors++
	s.log.WarnContext(ctx, "reconcile item failed", "item", what, "id", id, "error", err)
}

// eachPage calls fn for every row of query, oldest first, reading pageSize rows at a time.
// query selects (id text, at timestamptz) ordered by (at, id), with parameters: $1 the minimum
// age in seconds, $2 the page size, and $3, $4 the (at, id) of the last row already seen.
//
// Walking every candidate, rather than taking only the oldest few, means rows that never heal
// (flagged, or failing every time) cannot keep the rows behind them waiting forever.
func (s *Service) eachPage(ctx context.Context, query string, age time.Duration, fn func(id string)) error {
	var lastAt time.Time
	lastID := ""
	for {
		rows, err := s.pool.QueryContext(ctx, query, age.Seconds(), pageSize, lastAt, lastID)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id, &lastAt); err != nil {
				rows.Close() //nolint:sqlclosecheck // must be closed before the tx runs its next query
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(ids) > 0 {
			lastID = ids[len(ids)-1]
		}
		for _, id := range ids {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			fn(id)
		}
		if len(ids) < pageSize {
			return nil
		}
	}
}

// ids runs a query that returns one text column.
func (s *Service) ids(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.pool.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
