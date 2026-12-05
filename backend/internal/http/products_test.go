package http_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/products"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/testdb"
)

func TestListProducts(t *testing.T) {
	srv, _, _ := newServer(t)
	// newServer adds one product; add a second so limit=2 does not depend on seeded data.
	pool := testdb.Pool(t)
	var pid string
	if err := pool.QueryRowContext(context.Background(), `INSERT INTO products (name, price_amount, currency) VALUES ('http-test-2', 500, 'USD') RETURNING id::text`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.ExecContext(context.Background(), `DELETE FROM products WHERE id = $1::uuid`, pid) })

	resp, err := http.Get(srv.URL + "/products?limit=2")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var list struct{ Products []products.Product }
	json.NewDecoder(resp.Body).Decode(&list)
	if resp.StatusCode != 200 || len(list.Products) != 2 {
		t.Fatalf("products: %d %+v", resp.StatusCode, list)
	}

	for _, q := range []string{"limit=0", "limit=101", "limit=abc", "offset=-1"} {
		r, err := http.Get(srv.URL + "/products?" + q)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != 400 {
			t.Fatalf("GET /products?%s: want 400, got %d", q, r.StatusCode)
		}
	}
}
