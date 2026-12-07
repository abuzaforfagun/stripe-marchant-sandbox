package http_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

type payResponse struct {
	ClientSecret   string `json:"client_secret"`
	PublishableKey string `json:"publishable_key"`
}

func pay(t *testing.T, e *env, orderID, key string) (*http.Response, payResponse, []byte) {
	t.Helper()
	resp, body := postPath(t, e.srv, "/orders/"+orderID+"/pay", key, "")
	var pr payResponse
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, &pr); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
	}
	return resp, pr, body
}

func TestPayReturnsSameIntentAndNeverStoresSecret(t *testing.T) {
	e := newEnv(t)
	oid := e.createOrder(t)
	key := uuid.NewString()

	r1, p1, b1 := pay(t, e, oid, key)
	if r1.StatusCode != http.StatusOK || p1.ClientSecret == "" || p1.PublishableKey != testPublishableKey {
		t.Fatalf("want 200 with client_secret and publishable_key, got %d %s", r1.StatusCode, b1)
	}

	// Same key: replayed, same secret, fetched again rather than read from our DB.
	r2, p2, _ := pay(t, e, oid, key)
	if r2.StatusCode != http.StatusOK || r2.Header.Get("Idempotent-Replayed") != "true" || p2 != p1 {
		t.Fatalf("replay: %d %q %+v", r2.StatusCode, r2.Header.Get("Idempotent-Replayed"), p2)
	}
	// New key: the live PaymentIntent is reused.
	r3, p3, _ := pay(t, e, oid, uuid.NewString())
	if r3.StatusCode != http.StatusOK || p3.ClientSecret != p1.ClientSecret || r3.Header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("new key: %d %+v", r3.StatusCode, p3)
	}
	if e.gw.Created() != 1 || len(e.gw.Keys()) != 1 {
		t.Fatalf("want one PaymentIntent and one create call, got %d and %v", e.gw.Created(), e.gw.Keys())
	}

	var leaked int
	if err := e.pool.QueryRow(`SELECT count(*) FROM idempotency_keys WHERE scope = $1 AND response_body::text LIKE '%' || $2 || '%'`,
		"POST /orders/"+oid+"/pay", p1.ClientSecret).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 {
		t.Fatal("client secret must not be stored in idempotency_keys")
	}

	resp, err := http.Get(e.srv.URL + "/orders/" + oid)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var o struct {
		Status string `json:"status"`
	}
	json.NewDecoder(resp.Body).Decode(&o)
	if o.Status != "awaiting_payment" {
		t.Fatalf("order status: want awaiting_payment, got %s", o.Status)
	}
}

func TestPayIgnoresAmountSentByClient(t *testing.T) {
	e := newEnv(t)
	oid := e.createOrder(t)

	resp, b := postPath(t, e.srv, "/orders/"+oid+"/pay", uuid.NewString(), `{"amount":1,"currency":"eur","total_amount":1}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pay: %d %s", resp.StatusCode, b)
	}

	var total int64
	var currency string
	if err := e.pool.QueryRow(`SELECT total_amount, currency FROM orders WHERE id = $1`, oid).Scan(&total, &currency); err != nil {
		t.Fatal(err)
	}
	var amount int64
	var payCurrency, pi string
	if err := e.pool.QueryRow(`SELECT amount, currency, stripe_payment_intent_id FROM payments WHERE order_id = $1`, oid).Scan(&amount, &payCurrency, &pi); err != nil {
		t.Fatal(err)
	}
	if amount != total || payCurrency != currency {
		t.Fatalf("payment row must copy the order: want %d %s, got %d %s", total, currency, amount, payCurrency)
	}
	it, err := e.gw.GetPaymentIntent(context.Background(), pi)
	if err != nil {
		t.Fatal(err)
	}
	if it.Amount != total || it.Currency != currency {
		t.Fatalf("PaymentIntent must carry the order amount: want %d %s, got %d %s", total, currency, it.Amount, it.Currency)
	}
}

func TestPayErrors(t *testing.T) {
	e := newEnv(t)
	oid := e.createOrder(t)

	if r, _, _ := pay(t, e, oid, ""); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing key: want 400, got %d", r.StatusCode)
	}
	if r, _, _ := pay(t, e, "not-a-uuid", uuid.NewString()); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad id: want 400, got %d", r.StatusCode)
	}
	if r, _, b := pay(t, e, uuid.NewString(), uuid.NewString()); r.StatusCode != http.StatusNotFound || !strings.Contains(r.Header.Get("Content-Type"), "problem+json") {
		t.Fatalf("unknown order: want 404 problem, got %d %s", r.StatusCode, b)
	}

	// Stripe down: 502, nothing saved, and a retry with the same key succeeds.
	key := uuid.NewString()
	e.gw.FailCreate = errors.Join(payments.ErrGateway, errors.New("stripe unavailable"))
	if r, _, b := pay(t, e, oid, key); r.StatusCode != http.StatusBadGateway || strings.Contains(string(b), "stripe unavailable") {
		t.Fatalf("gateway down: want 502 without internals, got %d %s", r.StatusCode, b)
	}
	e.gw.FailCreate = nil
	if r, p, b := pay(t, e, oid, key); r.StatusCode != http.StatusOK || p.ClientSecret == "" {
		t.Fatalf("retry after outage: want 200, got %d %s", r.StatusCode, b)
	}

	// A paid order cannot be paid again.
	paid := e.createOrder(t)
	if _, err := e.pool.Exec(`UPDATE orders SET status = 'paid', paid_at = now() WHERE id = $1`, paid); err != nil {
		t.Fatal(err)
	}
	if r, _, _ := pay(t, e, paid, uuid.NewString()); r.StatusCode != http.StatusConflict {
		t.Fatalf("paid order: want 409, got %d", r.StatusCode)
	}
}

func TestPayReplayOfReplacedIntentIsRefused(t *testing.T) {
	e := newEnv(t)
	oid := e.createOrder(t)
	oldKey := uuid.NewString()
	_, first, _ := pay(t, e, oid, oldKey)

	var piID string
	e.pool.QueryRow(`SELECT stripe_payment_intent_id FROM payments WHERE order_id = $1`, oid).Scan(&piID)
	e.pool.Exec(`UPDATE payments SET status = 'canceled' WHERE stripe_payment_intent_id = $1`, piID) // as the 06 webhook will
	r, second, b := pay(t, e, oid, uuid.NewString())
	if r.StatusCode != http.StatusOK || second.ClientSecret == first.ClientSecret {
		t.Fatalf("after cancel: want a new PaymentIntent, got %d %s", r.StatusCode, b)
	}
	if r, _, b := pay(t, e, oid, oldKey); r.StatusCode != http.StatusConflict || strings.Contains(string(b), first.ClientSecret) {
		t.Fatalf("replay of replaced PaymentIntent: want 409 without its secret, got %d %s", r.StatusCode, b)
	}
}

func TestPayConcurrentRequestsCreateOneIntent(t *testing.T) {
	e := newEnv(t)
	oid := e.createOrder(t)
	e.gw.Delay = 20 * time.Millisecond

	const n = 10
	codes := make([]int, n)
	secrets := make([]string, n)
	var wg sync.WaitGroup
	ready := make(chan struct{})
	for i := range n {
		wg.Go(func() {
			<-ready
			req, _ := http.NewRequest("POST", e.srv.URL+"/orders/"+oid+"/pay", nil)
			req.Header.Set("Idempotency-Key", uuid.NewString())
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			var pr payResponse
			json.Unmarshal(b, &pr)
			codes[i], secrets[i] = resp.StatusCode, pr.ClientSecret
		})
	}
	close(ready)
	wg.Wait()

	for i := range n {
		if codes[i] != http.StatusOK || secrets[i] != secrets[0] {
			t.Fatalf("request %d: %d %q, want 200 %q", i, codes[i], secrets[i], secrets[0])
		}
	}
	var rows int
	e.pool.QueryRow(`SELECT count(*) FROM payments WHERE order_id = $1`, oid).Scan(&rows)
	if e.gw.Created() != 1 || rows != 1 {
		t.Fatalf("want one PaymentIntent and one payments row, got %d and %d", e.gw.Created(), rows)
	}
}
