package outbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/lib/pq"
)

// Config tunes a Worker. Zero values take the defaults.
type Config struct {
	// Interval is how long the worker waits when there is nothing to do. Default 1s.
	Interval time.Duration
	// MaxAttempts is how many failed attempts a message gets before the worker stops retrying it
	// and leaves it for a person. Default DefaultMaxAttempts.
	MaxAttempts int
	// MaxBackoff caps the wait between attempts (1s, 2s, 4s, ...). Default 5m.
	MaxBackoff time.Duration
	// MessageTimeout bounds one message, handler included. A claimed message keeps running after
	// Run's ctx is cancelled, up to this long. Default 30s.
	MessageTimeout time.Duration
	// OnTick, if set, is called on every pass of Run's loop: a heartbeat (plans/10b).
	OnTick func()
}

// DefaultMaxAttempts is the attempts a message gets when Config.MaxAttempts is unset. The
// reconciliation report (plans/09) lists messages that reached it.
const DefaultMaxAttempts = 10

// Worker hands pending outbox messages to their handlers, one message per transaction. Several
// workers (or server replicas) can run at once: rows are claimed with FOR UPDATE SKIP LOCKED, so
// no two take the same message at the same time.
type Worker struct {
	pool     *sql.DB
	handlers map[string]Handler
	topics   []string
	cfg      Config
	log      *slog.Logger
}

// NewWorker returns a worker for the given topics. It only claims messages whose topic has a
// handler here, so a message for an unknown topic is never marked failed by the wrong worker.
func NewWorker(pool *sql.DB, handlers map[string]Handler, cfg Config, log *slog.Logger) *Worker {
	if cfg.Interval <= 0 {
		cfg.Interval = time.Second
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = DefaultMaxAttempts
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = 5 * time.Minute
	}
	if cfg.MessageTimeout <= 0 {
		cfg.MessageTimeout = 30 * time.Second
	}
	topics := make([]string, 0, len(handlers))
	for t := range handlers {
		topics = append(topics, t)
	}
	return &Worker{pool: pool, handlers: handlers, topics: topics, cfg: cfg, log: log}
}

// Run processes messages until ctx is cancelled. ctx is checked between messages: a message
// already claimed when ctx is cancelled is finished (within MessageTimeout), so a routine
// shutdown does not redo work that has already happened, such as a sent email.
func (w *Worker) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if w.cfg.OnTick != nil {
			w.cfg.OnTick()
		}
		handled, err := w.ProcessNext(ctx)
		if err != nil {
			w.log.ErrorContext(ctx, "outbox", "error", err)
		}
		if handled && err == nil {
			continue // there may be more: look again straight away
		}
		// Idle, or something failed: wait, so a persistent error cannot become a tight loop.
		select {
		case <-ctx.Done():
		case <-time.After(w.cfg.Interval):
		}
	}
}

// ProcessNext handles the next pending message, if any. handled reports whether a message was
// claimed. A handler failure is recorded on the message (attempts, last_error, backoff) and
// also returned.
func (w *Worker) ProcessNext(ctx context.Context) (handled bool, err error) {
	return w.process(ctx, "")
}

// ProcessNextFor is ProcessNext limited to one order's messages. Tests use it so they never take
// another test's messages; it can also back a manual "retry this order now" tool.
func (w *Worker) ProcessNextFor(ctx context.Context, orderID string) (handled bool, err error) {
	return w.process(ctx, orderID)
}

func (w *Worker) process(ctx context.Context, orderID string) (bool, error) {
	if len(w.topics) == 0 || ctx.Err() != nil {
		return false, ctx.Err()
	}
	// A claimed message runs to the end even if ctx is cancelled, bounded by MessageTimeout.
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.cfg.MessageTimeout)
	defer cancel()
	tx, err := w.pool.BeginTx(work, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Never wait long on another transaction's locks (e.g. a foreign-key check on an order a
	// webhook holds): fail, back off and retry instead of stalling every other message.
	if _, err := tx.ExecContext(work, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return false, err
	}

	var m Message
	var payload []byte
	err = tx.QueryRowContext(work,
		`SELECT id::text, topic, order_id::text, payload, attempts
		 FROM outbox
		 WHERE processed_at IS NULL AND available_at <= now() AND attempts < $1
		   AND topic = ANY($2) AND ($3 = '' OR order_id::text = $3)
		 ORDER BY available_at
		 LIMIT 1
		 FOR UPDATE SKIP LOCKED`,
		w.cfg.MaxAttempts, pq.Array(w.topics), orderID).Scan(&m.ID, &m.Topic, &m.OrderID, &payload, &m.Attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	m.Payload = payload

	// The savepoint lets a failed handler's writes be undone while this transaction keeps the
	// row lock to record the failure.
	if _, err := tx.ExecContext(work, `SAVEPOINT handler`); err != nil {
		return true, err
	}
	herr := w.handle(work, tx, m)
	if herr == nil {
		if _, err := tx.ExecContext(work, `UPDATE outbox SET processed_at = now() WHERE id = $1::uuid`, m.ID); err != nil {
			return true, err
		}
		return true, tx.Commit()
	}

	attempts := m.Attempts + 1
	if err := w.recordFailure(work, tx, m, attempts, herr); err != nil {
		// The transaction is unusable (e.g. MessageTimeout passed). Undo the handler's writes and
		// record the failure on its own, so a message that keeps failing still backs off.
		tx.Rollback()
		rec, cancelRec := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelRec()
		if err := w.recordFailure(rec, w.pool, m, attempts, herr); err != nil {
			//nolint:errorlint // the record error is wrapped; the handler error is only context
			return true, fmt.Errorf("outbox: record failure of %s for order %s: %w (handler error: %v)", m.Topic, m.OrderID, err, herr)
		}
	} else if err := tx.Commit(); err != nil {
		return true, err
	}
	if attempts >= w.cfg.MaxAttempts {
		w.log.ErrorContext(ctx, "outbox message gave up; needs a person", "message_id", m.ID, "topic", m.Topic,
			"order_id", m.OrderID, "attempts", attempts)
	}
	return true, fmt.Errorf("outbox: %s for order %s, attempt %d: %w", m.Topic, m.OrderID, attempts, herr)
}

// handle runs the topic's handler. A panic counts as a failed attempt instead of crashing the
// server, which would otherwise restart and claim the same message again.
func (w *Worker) handle(ctx context.Context, tx *sql.Tx, m Message) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("handler panic: %v", r)
		}
	}()
	return w.handlers[m.Topic].Handle(ctx, tx, m)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// recordFailure counts a failed attempt and pushes the message back. Inside the claiming
// transaction it first undoes the handler's writes (savepoint). On the pool it only updates a
// message that is still pending.
func (w *Worker) recordFailure(ctx context.Context, q execer, m Message, attempts int, herr error) error {
	if tx, ok := q.(*sql.Tx); ok {
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT handler`); err != nil {
			return err
		}
	}
	_, err := q.ExecContext(ctx,
		`UPDATE outbox SET attempts = $2, last_error = $3,
		        available_at = now() + make_interval(secs => $4)
		 WHERE id = $1::uuid AND processed_at IS NULL`,
		m.ID, attempts, truncate(herr.Error(), 500), w.backoff(attempts).Seconds())
	return err
}

// backoff is the wait after the given number of failed attempts: 1s, 2s, 4s, ... up to MaxBackoff.
func (w *Worker) backoff(attempts int) time.Duration {
	d := time.Second
	for i := 1; i < attempts && d < w.cfg.MaxBackoff; i++ {
		d *= 2
	}
	return min(d, w.cfg.MaxBackoff)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
