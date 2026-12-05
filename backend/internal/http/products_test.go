package http_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/products"
)

func TestListProducts(t *testing.T) {
	srv, _, _ := newServer(t)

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
