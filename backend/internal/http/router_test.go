package http_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	apihttp "github.com/abuzaforfagun/stripe-marchant-sandbox/internal/http"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/logctx"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
)

// Middleware tests: the log context (request and order ids) and the request observer. No
// database: the orders dependency is a stub that fails.

type failingOrders struct{}

func (failingOrders) Get(context.Context, string) (orders.Order, error) {
	return orders.Order{}, errors.New("boom")
}

func (failingOrders) Create(context.Context, db.DBTX, orders.NewOrder) (orders.Order, error) {
	return orders.Order{}, errors.New("boom")
}

type observed struct {
	route, method string
	status        int
}

type recorder struct {
	mu   sync.Mutex
	seen []observed
}

func (r *recorder) ObserveRequest(route, method string, status int, _ time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, observed{route, method, status})
}

// logLines parses the JSON log lines written to buf.
func logLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(buf)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func TestLogContextCarriesRequestAndOrderIDs(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(logctx.NewHandler(slog.NewJSONHandler(&buf, nil)))
	rec := &recorder{}
	srv := httptest.NewServer(apihttp.NewRouter(pinger{}, "http://localhost", log,
		apihttp.Deps{Orders: failingOrders{}, Requests: rec}))
	defer srv.Close()

	oid := uuid.NewString()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/orders/"+oid, nil)
	req.Header.Set("X-Request-ID", "req-123")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError || resp.Header.Get("X-Request-ID") != "req-123" {
		t.Fatalf("got %d, X-Request-ID %q", resp.StatusCode, resp.Header.Get("X-Request-ID"))
	}

	lines := logLines(t, &buf)
	byMsg := map[string]map[string]any{}
	for _, l := range lines {
		byMsg[l["msg"].(string)] = l
	}
	// The handler's error line and the access log both carry the ids from the context.
	for _, msg := range []string{"request failed", "request"} {
		l := byMsg[msg]
		if l == nil || l["request_id"] != "req-123" || l["order_id"] != oid {
			t.Fatalf("%q line: %v (all: %v)", msg, l, lines)
		}
	}

	// The observer gets the route template, never the raw path with the id.
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.seen) != 1 || rec.seen[0] != (observed{"/orders/:id", "GET", 500}) {
		t.Fatalf("observed %v", rec.seen)
	}
}

func TestLogContextGeneratesRequestID(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(logctx.NewHandler(slog.NewJSONHandler(&buf, nil)))
	srv := httptest.NewServer(apihttp.NewRouter(pinger{}, "http://localhost", log, apihttp.Deps{}))
	defer srv.Close()

	for _, sent := range []string{"", string(bytes.Repeat([]byte("x"), 65))} { // absent, or too long
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/healthz", nil)
		if sent != "" {
			req.Header.Set("X-Request-ID", sent)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if _, err := uuid.Parse(resp.Header.Get("X-Request-ID")); err != nil {
			t.Fatalf("sent %q, got X-Request-ID %q", sent, resp.Header.Get("X-Request-ID"))
		}
	}
	for _, l := range logLines(t, &buf) {
		if l["order_id"] != nil {
			t.Fatalf("order_id on a non-order route: %v", l)
		}
	}
}
