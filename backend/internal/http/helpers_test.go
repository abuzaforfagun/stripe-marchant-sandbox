package http_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/disputes"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/fulfilment"
	apihttp "github.com/abuzaforfagun/stripe-marchant-sandbox/internal/http"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/idempotency"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/outbox"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments/paymentstest"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/products"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/refunds"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/testdb"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/webhooks"
)

// Shared setup for the HTTP tests: a real router over a migrated test database.

type pinger struct{}

func (pinger) PingContext(context.Context) error { return nil }

const (
	testPublishableKey = "pk_test_fake"
	testWebhookSecret  = "whsec_test_fake"
)

// env is a real router over a migrated test database, with a fake Stripe gateway.
type env struct {
	srv      *httptest.Server
	pool     *sql.DB
	gw       *paymentstest.Gateway
	worker   *outbox.Worker
	refunds  *refunds.Service
	product  string
	customer string
	price    int64
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvPrice(t, 1999)
}

// newEnvPrice is newEnv with a product of the given price, so one-unit orders total price.
func newEnvPrice(t *testing.T, price int64) *env {
	t.Helper()
	pool := testdb.Pool(t)
	ctx := context.Background()
	var pid string
	if err := pool.QueryRowContext(ctx, `INSERT INTO products (name, price_amount, currency) VALUES ('http-test', $1, 'USD') RETURNING id::text`, price).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	customer := "http-test-" + uuid.NewString()
	t.Cleanup(func() {
		mine := `SELECT id FROM orders WHERE customer_id = $1`
		if err := testdb.PurgeLedger(ctx, pool, mine, customer); err != nil {
			t.Errorf("purge ledger: %v", err)
		}
		pool.ExecContext(ctx, `DELETE FROM outbox WHERE order_id IN (`+mine+`)`, customer)
		pool.ExecContext(ctx, `DELETE FROM fulfilments WHERE order_id IN (`+mine+`)`, customer)
		pool.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE scope IN (SELECT 'POST /orders/' || id || '/pay' FROM orders WHERE customer_id = $1)`, customer)
		pool.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE scope IN (SELECT 'POST /orders/' || id || '/refund' FROM orders WHERE customer_id = $1)`, customer)
		pool.ExecContext(ctx, `DELETE FROM refunds WHERE order_id IN (`+mine+`)`, customer)
		pool.ExecContext(ctx, `DELETE FROM disputes WHERE order_id IN (`+mine+`)`, customer)
		pool.ExecContext(ctx, `DELETE FROM payments WHERE order_id IN (`+mine+`)`, customer)
		pool.ExecContext(ctx, `DELETE FROM orders WHERE customer_id = $1`, customer)
		pool.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE scope = $1`, "POST /orders:"+customer)
		pool.ExecContext(ctx, `DELETE FROM products WHERE id = $1::uuid`, pid)
	})
	productsRepo := products.NewRepo(pool)
	ordersRepo := orders.NewRepo(pool, productsRepo)
	gw := paymentstest.New()
	ledgerRepo := ledger.NewRepo(pool)
	paymentsSvc := payments.NewService(pool, ordersRepo, gw, ledgerRepo, outbox.NewStore())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	refundsSvc := refunds.NewService(pool, ordersRepo, gw, ledgerRepo, log)
	disputesSvc := disputes.NewService(pool, ordersRepo, gw, ledgerRepo)
	worker := outbox.NewWorker(pool, map[string]outbox.Handler{
		outbox.TopicOrderPaid: fulfilment.NewHandler(fulfilment.LogEmailSender{Log: log}, log),
	}, outbox.Config{}, log)
	r := apihttp.NewRouter(pinger{}, "http://localhost", log,
		apihttp.Deps{
			Products:             productsRepo,
			Orders:               ordersRepo,
			Payments:             paymentsSvc,
			Refunds:              refundsSvc,
			Disputes:             disputesSvc,
			Webhooks:             webhooks.NewProcessor(pool, testWebhookSecret, paymentsSvc, refundsSvc, disputesSvc),
			Idem:                 idempotency.NewStore(pool, time.Minute),
			StripePublishableKey: testPublishableKey,
		})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return &env{srv: srv, pool: pool, gw: gw, worker: worker, refunds: refundsSvc, product: pid, customer: customer, price: price}
}

func newServer(t *testing.T) (*httptest.Server, string, int64) {
	t.Helper()
	e := newEnv(t)
	return e.srv, e.product + "|" + e.customer, e.price
}

// createOrder creates a pending order for one unit of the env's product and returns its id.
func (e *env) createOrder(t *testing.T) string {
	t.Helper()
	resp, body := post(t, e.srv, uuid.NewString(), `{"customer_id":"`+e.customer+`","items":[{"product_id":"`+e.product+`","quantity":1}]}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create order: %d %s", resp.StatusCode, body)
	}
	var o orders.Order
	if err := json.Unmarshal(body, &o); err != nil {
		t.Fatal(err)
	}
	return o.ID
}

// paidOrder creates an order and pays it through the real webhook path. It returns the order
// and PaymentIntent ids.
func paidOrder(t *testing.T, e *env) (string, string) {
	t.Helper()
	oid, pi := payingOrder(t, e)
	e.gw.SetStatus(pi, "succeeded", "")
	send(t, e, newEventID(t, e), "payment_intent.succeeded", pi)
	return oid, pi
}

// orderDetail is GET /orders/{id} with what feature 08 adds.
type orderDetail struct {
	orders.Order
	RefundedAmount int64 `json:"refunded_amount"`
	Refunds        []struct {
		ID            string  `json:"id"`
		Status        string  `json:"status"`
		Amount        int64   `json:"amount"`
		Source        string  `json:"source"`
		FailureReason *string `json:"failure_reason"`
	} `json:"refunds"`
	Dispute *struct {
		Status        string     `json:"status"`
		Amount        int64      `json:"amount"`
		Reason        string     `json:"reason"`
		EvidenceDueBy *time.Time `json:"evidence_due_by"`
	} `json:"dispute"`
}

func getOrderDetail(t *testing.T, e *env, oid string) orderDetail {
	t.Helper()
	resp, err := http.Get(e.srv.URL + "/orders/" + oid)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var o orderDetail
	if err := json.NewDecoder(resp.Body).Decode(&o); err != nil {
		t.Fatal(err)
	}
	return o
}

// objectEvent is a signed-ready Stripe event whose data.object is the given JSON.
func objectEvent(evtID, typ, object string) []byte {
	return fmt.Appendf(nil, `{"id":%q,"object":"event","api_version":"2020-08-27","created":%d,"livemode":false,"type":%q,
		"data":{"object":%s}}`, evtID, time.Now().Unix(), typ, object)
}

// sendObject signs and delivers an event for a Stripe object and requires a 200.
func sendObject(t *testing.T, e *env, typ, object string) string {
	t.Helper()
	evt := newEventID(t, e)
	body := objectEvent(evt, typ, object)
	if code, b := deliver(t, e, body, signature(body, testWebhookSecret, time.Now())); code != http.StatusOK {
		t.Fatalf("deliver %s: %d %s", typ, code, b)
	}
	return evt
}

func eventStatus(t *testing.T, e *env, evtID string) (status string, detail sql.NullString) {
	t.Helper()
	if err := e.pool.QueryRow(`SELECT status, error FROM stripe_events WHERE id = $1`, evtID).Scan(&status, &detail); err != nil {
		t.Fatal(err)
	}
	return status, detail
}

// checkQueries runs the ledger and refund check queries and fails if any of them reports one
// of the given orders (other packages' tests may share the database).
func checkQueries(t *testing.T, e *env, oids ...string) {
	t.Helper()
	im, err := ledger.NewRepo(e.pool).Imbalances(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	mine := map[string]bool{}
	for _, oid := range oids {
		mine[oid] = true
		rows, err := e.pool.Query(`SELECT id::text FROM payments WHERE order_id = $1
			UNION ALL SELECT id::text FROM refunds WHERE order_id = $1
			UNION ALL SELECT id::text FROM ledger_journals WHERE order_id = $1`, oid)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id string
			rows.Scan(&id)
			mine[id] = true
		}
		rows.Close()
	}
	for name, ids := range map[string][]string{
		"unbalanced journals":         im.UnbalancedJournals,
		"payments without journal":    im.PaymentsWithoutJournal,
		"over-refunded payments":      im.OverRefundedPayments,
		"refunds with wrong journals": im.RefundsWithWrongJournals,
		"orders with wrong status":    im.OrdersWithWrongRefundStatus,
	} {
		for _, id := range ids {
			if mine[id] {
				t.Errorf("check query %q reports %s", name, id)
			}
		}
	}
}

func post(t *testing.T, srv *httptest.Server, key, body string) (*http.Response, []byte) {
	t.Helper()
	return postPath(t, srv, "/orders", key, body)
}

func postPath(t *testing.T, srv *httptest.Server, path, key, body string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}
