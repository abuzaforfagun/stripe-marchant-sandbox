package reconcile_test

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stripe/stripe-go/v87"
	"github.com/stripe/stripe-go/v87/webhook"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/disputes"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/outbox"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments/paymentstest"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/products"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/reconcile"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/refunds"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/testdb"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/webhooks"
)

// Shared setup: the real services over a migrated test database, with a fake Stripe gateway.
//
// A run scans the whole database, and other packages' tests share it. Their rows are young, so
// a run here only touches rows a test made old on purpose with e.age. Report lists are checked
// for this test's ids, never for being empty.

const (
	price         = 1999
	webhookSecret = "whsec_test_fake"
)

type env struct {
	pool     *sql.DB
	gw       *paymentstest.Gateway
	orders   *orders.Repo
	payments *payments.Service
	refunds  *refunds.Service
	webhooks *webhooks.Processor
	rec      *reconcile.Service
	product  string
	customer string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := testdb.Pool(t)
	ctx := context.Background()
	var pid string
	if err := pool.QueryRowContext(ctx,
		`INSERT INTO products (name, price_amount, currency) VALUES ('reconcile-test', $1, 'USD') RETURNING id::text`, price).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	customer := "reconcile-test-" + uuid.NewString()
	t.Cleanup(func() {
		mine := `SELECT id FROM orders WHERE customer_id = $1`
		if err := testdb.PurgeLedger(ctx, pool, mine, customer); err != nil {
			t.Errorf("purge ledger: %v", err)
		}
		for _, table := range []string{"outbox", "fulfilments", "refunds", "disputes", "payments", "order_items"} {
			pool.ExecContext(ctx, `DELETE FROM `+table+` WHERE order_id IN (`+mine+`)`, customer)
		}
		pool.ExecContext(ctx, `DELETE FROM orders WHERE customer_id = $1`, customer)
		pool.ExecContext(ctx, `DELETE FROM products WHERE id = $1::uuid`, pid)
	})

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	gw := paymentstest.New()
	ordersRepo := orders.NewRepo(pool, products.NewRepo(pool))
	ledgerRepo := ledger.NewRepo(pool)
	paymentsSvc := payments.NewService(pool, ordersRepo, gw, ledgerRepo, outbox.NewStore())
	refundsSvc := refunds.NewService(pool, ordersRepo, gw, ledgerRepo, log)
	disputesSvc := disputes.NewService(pool, ordersRepo, gw, ledgerRepo)
	processor := webhooks.NewProcessor(pool, webhookSecret, paymentsSvc, refundsSvc, disputesSvc)
	rec := reconcile.NewService(pool, reconcile.Deps{
		Orders: ordersRepo, Payments: paymentsSvc, Refunds: refundsSvc, Disputes: disputesSvc,
		Events: processor, Gateway: gw, Ledger: ledgerRepo,
	}, reconcile.Config{StuckAfter: 15 * time.Minute, EventLookback: 72 * time.Hour, OrderExpiry: 24 * time.Hour}, log)

	return &env{pool: pool, gw: gw, orders: ordersRepo, payments: paymentsSvc, refunds: refundsSvc,
		webhooks: processor, rec: rec, product: pid, customer: customer}
}

// order creates a pending order for one unit of the env's product.
func (e *env) order(t *testing.T) string {
	t.Helper()
	o, err := e.orders.Create(context.Background(), e.pool, orders.NewOrder{
		CustomerID: e.customer, Items: []orders.NewItem{{ProductID: e.product, Quantity: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return o.ID
}

// payingOrder creates an order and starts its payment, as /pay does. It returns the order id,
// the payment id and the PaymentIntent id. The order is awaiting_payment.
func (e *env) payingOrder(t *testing.T) (oid, paymentID, pi string) {
	t.Helper()
	oid = e.order(t)
	if err := e.start(oid); err != nil {
		t.Fatal(err)
	}
	e.scan(t, `SELECT id::text, stripe_payment_intent_id FROM payments WHERE order_id = $1::uuid`, []any{oid}, &paymentID, &pi)
	return oid, paymentID, pi
}

// start runs payments.Start (the body of /pay) in its own transaction.
func (e *env) start(oid string) error {
	ctx := context.Background()
	tx, err := e.pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := e.payments.Start(ctx, tx, oid); err != nil {
		return err
	}
	return tx.Commit()
}

// paidOrder creates an order and pays it through the real webhook path.
func (e *env) paidOrder(t *testing.T) (oid, paymentID, pi string) {
	t.Helper()
	oid, paymentID, pi = e.payingOrder(t)
	e.gw.SetStatus(pi, "succeeded", "")
	e.deliver(t, e.event(t, "payment_intent.succeeded", pi))
	return oid, paymentID, pi
}

// event records a Stripe event at the fake for objectID and returns its id. Like Stripe, the
// fake lists it whether or not it was delivered.
func (e *env) event(t *testing.T, typ, objectID string) string {
	t.Helper()
	id := "evt_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	t.Cleanup(func() { e.pool.Exec(`DELETE FROM stripe_events WHERE id = $1`, id) })
	e.gw.AddEvent(id, typ, objectID, time.Now())
	return id
}

// deliver sends an event recorded with e.event as a signed webhook.
func (e *env) deliver(t *testing.T, evtID string) webhooks.Result {
	t.Helper()
	res, err := e.deliverErr(evtID)
	if err != nil {
		t.Fatalf("deliver %s: %v", evtID, err)
	}
	return res
}

func (e *env) deliverErr(evtID string) (webhooks.Result, error) {
	evs, _ := e.gw.ListEvents(context.Background(), time.Time{}, webhooks.HandledTypes())
	i := slices.IndexFunc(evs, func(ev stripe.Event) bool { return ev.ID == evtID })
	if i < 0 {
		return webhooks.Result{}, fmt.Errorf("no event %s at the fake", evtID)
	}
	ev := evs[i]
	body := fmt.Appendf(nil, `{"id":%q,"object":"event","api_version":"2020-08-27","created":%d,"livemode":false,"type":%q,"data":{"object":%s}}`,
		ev.ID, ev.Created, ev.Type, ev.Data.Raw)
	now := time.Now()
	sig := fmt.Sprintf("t=%d,v1=%s", now.Unix(), hex.EncodeToString(webhook.ComputeSignature(now, body, webhookSecret)))
	return e.webhooks.Handle(context.Background(), body, sig)
}

// age makes an order and everything about it old: created two days ago, last changed an hour
// ago. updated_at is kept current by a trigger, so this runs with triggers off
// (session_replication_role = replica, superuser only). Test setup only.
func (e *env) age(t *testing.T, oid string) {
	t.Helper()
	ctx := context.Background()
	tx, err := e.pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE orders SET created_at = now() - interval '2 days', updated_at = now() - interval '1 hour' WHERE id = $1::uuid`,
		`UPDATE payments SET updated_at = now() - interval '1 hour' WHERE order_id = $1::uuid`,
		`UPDATE refunds SET updated_at = now() - interval '1 hour' WHERE order_id = $1::uuid`,
		`UPDATE disputes SET updated_at = now() - interval '1 hour' WHERE order_id = $1::uuid`,
	} {
		if _, err := tx.ExecContext(ctx, q, oid); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// run does one reconciliation pass and fails the test if it could not run.
func (e *env) run(t *testing.T) reconcile.Report {
	t.Helper()
	r, err := e.rec.Run(context.Background())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return r
}

func (e *env) scan(t *testing.T, query string, args []any, dest ...any) {
	t.Helper()
	if err := e.pool.QueryRow(query, args...).Scan(dest...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func (e *env) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	e.scan(t, query, args, &n)
	return n
}

func (e *env) orderStatus(t *testing.T, oid string) string {
	t.Helper()
	var s string
	e.scan(t, `SELECT status FROM orders WHERE id = $1::uuid`, []any{oid}, &s)
	return s
}

func (e *env) paymentStatus(t *testing.T, pi string) string {
	t.Helper()
	var s string
	e.scan(t, `SELECT status FROM payments WHERE stripe_payment_intent_id = $1`, []any{pi}, &s)
	return s
}

func (e *env) eventStatus(t *testing.T, evtID string) string {
	t.Helper()
	var s string
	e.scan(t, `SELECT status FROM stripe_events WHERE id = $1`, []any{evtID}, &s)
	return s
}

// journals counts an order's ledger journals of a kind.
func (e *env) journals(t *testing.T, oid, kind string) int {
	t.Helper()
	return e.count(t, `SELECT count(*) FROM ledger_journals WHERE order_id = $1::uuid AND kind = $2`, oid, kind)
}

// outboxRows counts an order's outbox messages.
func (e *env) outboxRows(t *testing.T, oid string) int {
	t.Helper()
	return e.count(t, `SELECT count(*) FROM outbox WHERE order_id = $1::uuid`, oid)
}

// noImbalancesFor fails if any ledger check lists one of ids.
func (e *env) noImbalancesFor(t *testing.T, ids ...string) {
	t.Helper()
	im, err := ledger.NewRepo(e.pool).Imbalances(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, list := range [][]string{im.UnbalancedJournals, im.PaymentsWithoutJournal, im.OverRefundedPayments,
		im.RefundsWithWrongJournals, im.OrdersWithWrongRefundStatus} {
		for _, id := range ids {
			if slices.Contains(list, id) {
				t.Fatalf("ledger check lists %s: %+v", id, im)
			}
		}
	}
}
