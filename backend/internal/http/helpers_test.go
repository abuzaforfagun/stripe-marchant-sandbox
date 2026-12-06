package http_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/fulfilment"
	apihttp "github.com/abuzaforfagun/stripe-marchant-sandbox/internal/http"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/idempotency"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/outbox"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments/paymentstest"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/products"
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
	product  string
	customer string
	price    int64
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := testdb.Pool(t)
	ctx := context.Background()
	var pid string
	const price = 1999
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
		pool.ExecContext(ctx, `DELETE FROM payments WHERE order_id IN (`+mine+`)`, customer)
		pool.ExecContext(ctx, `DELETE FROM orders WHERE customer_id = $1`, customer)
		pool.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE scope = $1`, "POST /orders:"+customer)
		pool.ExecContext(ctx, `DELETE FROM products WHERE id = $1::uuid`, pid)
	})
	productsRepo := products.NewRepo(pool)
	ordersRepo := orders.NewRepo(pool, productsRepo)
	gw := paymentstest.New()
	paymentsSvc := payments.NewService(pool, ordersRepo, gw, ledger.NewRepo(pool), outbox.NewStore())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	worker := outbox.NewWorker(pool, map[string]outbox.Handler{
		outbox.TopicOrderPaid: fulfilment.NewHandler(fulfilment.LogEmailSender{Log: log}, log),
	}, outbox.Config{}, log)
	r := apihttp.NewRouter(pinger{}, "http://localhost", log,
		apihttp.Deps{
			Products:             productsRepo,
			Orders:               ordersRepo,
			Payments:             paymentsSvc,
			Webhooks:             webhooks.NewProcessor(pool, testWebhookSecret, paymentsSvc),
			Idem:                 idempotency.NewStore(pool, time.Minute),
			StripePublishableKey: testPublishableKey,
		})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return &env{srv: srv, pool: pool, gw: gw, worker: worker, product: pid, customer: customer, price: price}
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
