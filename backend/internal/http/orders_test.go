package http_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
)

func TestCreateOrderIdempotentAndServerPriced(t *testing.T) {
	srv, ids, price := newServer(t)
	pid, customer, _ := strings.Cut(ids, "|")
	key := uuid.NewString()
	body := `{"customer_id":"` + customer + `","items":[{"product_id":"` + pid + `","quantity":3}]}`

	r1, b1 := post(t, srv, key, body)
	if r1.StatusCode != 201 {
		t.Fatalf("want 201, got %d: %s", r1.StatusCode, b1)
	}
	r2, b2 := post(t, srv, key, body)
	if r2.StatusCode != 201 || r2.Header.Get("Idempotent-Replayed") != "true" || string(b1) != string(b2) {
		t.Fatalf("replay differs: %d %q %s vs %s", r2.StatusCode, r2.Header.Get("Idempotent-Replayed"), b1, b2)
	}

	var o orders.Order
	json.Unmarshal(b1, &o)
	if o.TotalAmount != 3*price || o.Status != "pending" {
		t.Fatalf("total must come from DB price: %+v", o)
	}
	resp, err := http.Get(srv.URL + "/orders/" + o.ID)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("get order: %v %v", resp, err)
	}

	// Client-supplied money is rejected, never used.
	bad := `{"customer_id":"` + customer + `","total_amount":1,"items":[{"product_id":"` + pid + `","quantity":1,"unit_amount":1}]}`
	if r, _ := post(t, srv, uuid.NewString(), bad); r.StatusCode != 400 {
		t.Fatalf("client amounts: want 400, got %d", r.StatusCode)
	}
	// Same key, different body -> 422.
	other := `{"customer_id":"` + customer + `","items":[{"product_id":"` + pid + `","quantity":4}]}`
	if r, _ := post(t, srv, key, other); r.StatusCode != 422 {
		t.Fatalf("changed body: want 422, got %d", r.StatusCode)
	}
}

func TestCreateOrderErrors(t *testing.T) {
	srv, ids, _ := newServer(t)
	pid, customer, _ := strings.Cut(ids, "|")
	ok := `{"customer_id":"` + customer + `","items":[{"product_id":"` + pid + `","quantity":1}]}`

	if r, _ := post(t, srv, "", ok); r.StatusCode != 400 {
		t.Fatalf("missing key: want 400, got %d", r.StatusCode)
	}
	if r, _ := post(t, srv, "not-a-uuid", ok); r.StatusCode != 400 {
		t.Fatalf("bad key: want 400, got %d", r.StatusCode)
	}
	r, b := post(t, srv, uuid.NewString(), `{"customer_id":"`+customer+`","items":[{"product_id":"`+pid+`","quantity":0}]}`)
	if r.StatusCode != 400 || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/problem+json") {
		t.Fatalf("zero quantity: %d %s %s", r.StatusCode, r.Header.Get("Content-Type"), b)
	}
	// Unknown product is a saved, replayable 400.
	key := uuid.NewString()
	unknown := `{"customer_id":"` + customer + `","items":[{"product_id":"` + uuid.NewString() + `","quantity":1}]}`
	r1, _ := post(t, srv, key, unknown)
	r2, _ := post(t, srv, key, unknown)
	if r1.StatusCode != 400 || r2.StatusCode != 400 || r2.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("unknown product: %d then %d", r1.StatusCode, r2.StatusCode)
	}
	for path, want := range map[string]int{"/orders/nope": 400, "/orders/" + uuid.NewString(): 404} {
		resp, _ := http.Get(srv.URL + path)
		if resp.StatusCode != want {
			t.Fatalf("GET %s: want %d, got %d", path, want, resp.StatusCode)
		}
	}
}
