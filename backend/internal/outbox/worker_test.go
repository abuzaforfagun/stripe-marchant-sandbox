package outbox_test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/outbox"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/testdb"
)

// The test database is shared with other packages' tests, so these tests only process their own
// orders' messages (ProcessNextFor), never the whole table.

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

// newOrder inserts an order and removes it and its outbox rows afterwards.
func newOrder(t *testing.T, pool *sql.DB) string {
	t.Helper()
	ctx := context.Background()
	var id string
	if err := pool.QueryRowContext(ctx,
		`INSERT INTO orders (customer_id, total_amount, currency) VALUES ('outbox-test', 1000, 'USD') RETURNING id::text`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.ExecContext(ctx, `DELETE FROM outbox WHERE order_id = $1`, id)
		pool.ExecContext(ctx, `DELETE FROM orders WHERE id = $1`, id)
	})
	return id
}

// enqueue writes an order.paid message for order in its own committed transaction.
func enqueue(t *testing.T, pool *sql.DB, order string) {
	t.Helper()
	if err := outbox.NewStore().Enqueue(t.Context(), pool, outbox.TopicOrderPaid, order, map[string]string{"payment_id": "p1"}); err != nil {
		t.Fatal(err)
	}
}

type row struct {
	attempts  int
	lastError sql.NullString
	processed bool
	delayed   bool // available_at is in the future
	payload   string
}

func rowOf(t *testing.T, pool *sql.DB, order string) row {
	t.Helper()
	var r row
	if err := pool.QueryRow(`SELECT attempts, last_error, processed_at IS NOT NULL, available_at > now(), payload::text
		FROM outbox WHERE order_id = $1`, order).Scan(&r.attempts, &r.lastError, &r.processed, &r.delayed, &r.payload); err != nil {
		t.Fatal(err)
	}
	return r
}

func worker(pool *sql.DB, h outbox.Handler, cfg outbox.Config) *outbox.Worker {
	return outbox.NewWorker(pool, map[string]outbox.Handler{outbox.TopicOrderPaid: h}, cfg, discard)
}

func TestEnqueueAllowsOneMessagePerOrderAndTopic(t *testing.T) {
	pool := testdb.Pool(t)
	order := newOrder(t, pool)
	enqueue(t, pool, order)
	err := outbox.NewStore().Enqueue(t.Context(), pool, outbox.TopicOrderPaid, order, nil)
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Constraint != "uq_outbox_topic_order" {
		t.Fatalf("second enqueue: want uq_outbox_topic_order, got %v", err)
	}
	if r := rowOf(t, pool, order); r.payload != `{"payment_id": "p1"}` {
		t.Fatalf("payload: %s", r.payload)
	}
}

func TestWorkerProcessesMessageOnce(t *testing.T) {
	pool := testdb.Pool(t)
	order := newOrder(t, pool)
	enqueue(t, pool, order)
	var calls atomic.Int32
	var got outbox.Message
	w := worker(pool, outbox.HandlerFunc(func(_ context.Context, _ db.DBTX, m outbox.Message) error {
		calls.Add(1)
		got = m
		return nil
	}), outbox.Config{})

	handled, err := w.ProcessNextFor(t.Context(), order)
	if err != nil || !handled {
		t.Fatalf("first: handled=%v err=%v", handled, err)
	}
	if got.OrderID != order || got.Topic != outbox.TopicOrderPaid || got.Attempts != 0 {
		t.Fatalf("message: %+v", got)
	}
	if handled, err := w.ProcessNextFor(t.Context(), order); err != nil || handled {
		t.Fatalf("second: handled=%v err=%v", handled, err)
	}
	if r := rowOf(t, pool, order); !r.processed || calls.Load() != 1 {
		t.Fatalf("want processed once, got %+v after %d calls", r, calls.Load())
	}
}

// Two workers race over the same messages: SKIP LOCKED means each message is handled once.
func TestConcurrentWorkersHandleEachMessageOnce(t *testing.T) {
	pool := testdb.Pool(t)
	var orders []string
	for range 10 {
		o := newOrder(t, pool)
		enqueue(t, pool, o)
		orders = append(orders, o)
	}
	var mu sync.Mutex
	calls := map[string]int{}
	h := outbox.HandlerFunc(func(_ context.Context, _ db.DBTX, m outbox.Message) error {
		time.Sleep(5 * time.Millisecond) // hold the row lock so the other worker meets it
		mu.Lock()
		calls[m.OrderID]++
		mu.Unlock()
		return nil
	})
	workers := []*outbox.Worker{worker(pool, h, outbox.Config{}), worker(pool, h, outbox.Config{})}

	var wg sync.WaitGroup
	startGun := make(chan struct{})
	errs := make(chan error, 2*len(orders))
	for _, w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGun
			for _, o := range orders {
				if _, err := w.ProcessNextFor(context.Background(), o); err != nil {
					errs <- err
				}
			}
		}()
	}
	close(startGun)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	for _, o := range orders {
		if calls[o] != 1 {
			t.Fatalf("order %s handled %d times", o, calls[o])
		}
		if !rowOf(t, pool, o).processed {
			t.Fatalf("order %s not processed", o)
		}
	}
}

func TestWorkerRetriesFailedMessageWithBackoff(t *testing.T) {
	pool := testdb.Pool(t)
	order := newOrder(t, pool)
	enqueue(t, pool, order)
	var fail atomic.Bool
	fail.Store(true)
	// The handler writes before failing, to prove a failed attempt's writes are rolled back.
	w := worker(pool, outbox.HandlerFunc(func(ctx context.Context, q db.DBTX, m outbox.Message) error {
		if _, err := q.ExecContext(ctx, `UPDATE outbox SET payload = '{"touched": true}' WHERE id = $1::uuid`, m.ID); err != nil {
			return err
		}
		if fail.Load() {
			return errors.New("warehouse unavailable")
		}
		return nil
	}), outbox.Config{})

	handled, err := w.ProcessNextFor(t.Context(), order)
	if !handled || err == nil {
		t.Fatalf("want a handled failure, got handled=%v err=%v", handled, err)
	}
	r := rowOf(t, pool, order)
	if r.processed || r.attempts != 1 || r.lastError.String != "warehouse unavailable" || !r.delayed {
		t.Fatalf("after failure: %+v", r)
	}
	if r.payload != `{"payment_id": "p1"}` {
		t.Fatalf("the failed attempt's writes must be rolled back, payload is %s", r.payload)
	}
	// Backed off: not picked again yet.
	if handled, err := w.ProcessNextFor(t.Context(), order); handled || err != nil {
		t.Fatalf("during backoff: handled=%v err=%v", handled, err)
	}

	// Time passes and the problem goes away.
	fail.Store(false)
	if _, err := pool.Exec(`UPDATE outbox SET available_at = now() WHERE order_id = $1`, order); err != nil {
		t.Fatal(err)
	}
	if handled, err := w.ProcessNextFor(t.Context(), order); !handled || err != nil {
		t.Fatalf("retry: handled=%v err=%v", handled, err)
	}
	if r := rowOf(t, pool, order); !r.processed || r.attempts != 1 {
		t.Fatalf("after retry: %+v", r)
	}
}

func TestWorkerStopsRetryingAtMaxAttempts(t *testing.T) {
	pool := testdb.Pool(t)
	order := newOrder(t, pool)
	enqueue(t, pool, order)
	if _, err := pool.Exec(`UPDATE outbox SET attempts = 3 WHERE order_id = $1`, order); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	w := worker(pool, outbox.HandlerFunc(func(context.Context, db.DBTX, outbox.Message) error {
		calls.Add(1)
		return nil
	}), outbox.Config{MaxAttempts: 3})
	if handled, err := w.ProcessNextFor(t.Context(), order); handled || err != nil || calls.Load() != 0 {
		t.Fatalf("a message at MaxAttempts must be left alone: handled=%v err=%v calls=%d", handled, err, calls.Load())
	}
}

// Shutdown in the middle of a message: the claimed message is finished, not abandoned, so work
// that already happened (an email) is not redone after a deploy.
func TestWorkerFinishesMessageInProgressOnCancel(t *testing.T) {
	pool := testdb.Pool(t)
	order := newOrder(t, pool)
	enqueue(t, pool, order)
	ctx, cancel := context.WithCancel(t.Context())
	w := worker(pool, outbox.HandlerFunc(func(hctx context.Context, q db.DBTX, m outbox.Message) error {
		cancel() // shutdown starts while the handler runs
		_, err := q.ExecContext(hctx, `UPDATE outbox SET payload = '{"done": true}' WHERE id = $1::uuid`, m.ID)
		return err
	}), outbox.Config{})

	if handled, err := w.ProcessNextFor(ctx, order); !handled || err != nil {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if r := rowOf(t, pool, order); !r.processed || r.payload != `{"done": true}` {
		t.Fatalf("want the message finished, got %+v", r)
	}
	// After the cancel, nothing new is claimed.
	if handled, _ := w.ProcessNextFor(ctx, order); handled {
		t.Fatal("no message may be claimed after cancel")
	}
}

// A handler that overruns MessageTimeout is rolled back and counted as a failed attempt, so a
// message that always hangs still backs off and eventually stops.
func TestWorkerTimeoutCountsAsFailedAttempt(t *testing.T) {
	pool := testdb.Pool(t)
	order := newOrder(t, pool)
	enqueue(t, pool, order)
	w := worker(pool, outbox.HandlerFunc(func(hctx context.Context, q db.DBTX, m outbox.Message) error {
		if _, err := q.ExecContext(hctx, `UPDATE outbox SET payload = '{"touched": true}' WHERE id = $1::uuid`, m.ID); err != nil {
			return err
		}
		<-hctx.Done()
		return hctx.Err()
	}), outbox.Config{MessageTimeout: 200 * time.Millisecond})

	if handled, err := w.ProcessNextFor(t.Context(), order); !handled || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want a handled timeout, got handled=%v err=%v", handled, err)
	}
	r := rowOf(t, pool, order)
	if r.processed || r.attempts != 1 || !r.delayed || r.payload != `{"payment_id": "p1"}` {
		t.Fatalf("want one failed attempt with the handler's writes undone, got %+v", r)
	}
}

// A panicking handler is a failed attempt, not a crashed server.
func TestWorkerRecoversHandlerPanic(t *testing.T) {
	pool := testdb.Pool(t)
	order := newOrder(t, pool)
	enqueue(t, pool, order)
	w := worker(pool, outbox.HandlerFunc(func(context.Context, db.DBTX, outbox.Message) error {
		panic("nil client")
	}), outbox.Config{})

	if handled, err := w.ProcessNextFor(t.Context(), order); !handled || err == nil {
		t.Fatalf("want a handled failure, got handled=%v err=%v", handled, err)
	}
	if r := rowOf(t, pool, order); r.processed || r.attempts != 1 || r.lastError.String != "handler panic: nil client" {
		t.Fatalf("after panic: %+v", r)
	}
}

func TestWorkerRunStopsOnCancel(t *testing.T) {
	pool := testdb.Pool(t)
	// No handlers: this worker claims nothing, so it cannot touch other tests' messages.
	var ticks atomic.Int32
	w := outbox.NewWorker(pool, nil, outbox.Config{Interval: 10 * time.Millisecond, OnTick: func() { ticks.Add(1) }}, discard)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(done)
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	// The heartbeat (plans/10b) beats on every pass, idle ones included.
	if ticks.Load() < 2 {
		t.Fatalf("OnTick called %d times", ticks.Load())
	}
}
