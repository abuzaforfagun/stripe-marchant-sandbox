package http_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	apihttp "github.com/abuzaforfagun/stripe-marchant-sandbox/internal/http"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/idempotency"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/products"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/testdb"
)

// Shared setup for the HTTP tests: a real router over a migrated test database.

type pinger struct{}

func (pinger) PingContext(context.Context) error { return nil }

func newServer(t *testing.T) (*httptest.Server, string, int64) {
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
		pool.ExecContext(ctx, `DELETE FROM orders WHERE customer_id = $1`, customer)
		pool.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE scope = $1`, "POST /orders:"+customer)
		pool.ExecContext(ctx, `DELETE FROM products WHERE id = $1::uuid`, pid)
	})
	productsRepo := products.NewRepo(pool)
	r := apihttp.NewRouter(pinger{}, "http://localhost", slog.New(slog.NewTextHandler(io.Discard, nil)),
		apihttp.Deps{Products: productsRepo, Orders: orders.NewRepo(pool, productsRepo), Idem: idempotency.NewStore(pool, time.Minute)})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv, pid + "|" + customer, price
}

func post(t *testing.T, srv *httptest.Server, key, body string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest("POST", srv.URL+"/orders", strings.NewReader(body))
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
