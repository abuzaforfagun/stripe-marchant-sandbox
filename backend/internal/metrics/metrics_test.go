package metrics_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/metrics"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/webhooks"
)

func nowish() time.Time { return time.Now() }

func TestObserveRequestUsesRouteTemplate(t *testing.T) {
	m := metrics.New(nil)
	m.ObserveRequest("/orders/:id/pay", "POST", 201, 30*time.Millisecond)
	m.ObserveRequest("", "GET", 404, time.Millisecond) // no route matched
	if value(t, m, "http_requests_total", "route", "/orders/:id/pay", "method", "POST", "status", "201") != 1 ||
		value(t, m, "http_requests_total", "route", "unmatched", "method", "GET", "status", "404") != 1 ||
		value(t, m, "http_request_duration_seconds", "route", "/orders/:id/pay", "method", "POST") != 1 {
		t.Fatal("http metrics")
	}
}

func TestTickSetsHeartbeat(t *testing.T) {
	m := metrics.New(nil)
	before := float64(time.Now().Unix())
	m.Tick(metrics.WorkerOutbox)
	if got := value(t, m, "worker_last_tick_timestamp_seconds", "worker", "outbox"); got < before {
		t.Fatalf("heartbeat %v before %v", got, before)
	}
}

// The alert rules read these series. A counter that first appears at 1 is invisible to
// increase(), and a missing gauge is "no data", so they must exist at 0 from the start.
func TestAlertedSeriesStartAtZero(t *testing.T) {
	m := metrics.New(nil)
	for _, k := range metrics.ProblemKinds {
		if value(t, m, "reconcile_problems", "kind", k) != 0 {
			t.Fatalf("reconcile_problems{kind=%q}", k)
		}
	}
	for _, k := range []string{"payment", "refund", "dispute", "event"} {
		value(t, m, "reconcile_healed_total", "kind", k)
	}
	for _, r := range []string{"clean", "problems", "failed", "skipped"} {
		value(t, m, "reconcile_runs_total", "result", r)
	}
	value(t, m, "webhook_events_total", "type", "unknown", "result", "rejected")
	for _, typ := range webhooks.HandledTypes() {
		value(t, m, "webhook_events_total", "type", typ, "result", "failed")
	}
	value(t, m, "stripe_requests_total", "operation", "create_refund", "outcome", "unknown")
	value(t, m, "reconcile_last_success_timestamp_seconds")
}

func TestHandlerServesTextFormat(t *testing.T) {
	m := metrics.New(nil)
	srv := httptest.NewServer(m.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "reconcile_problems{") || !strings.Contains(string(body), "go_goroutines") {
		t.Fatalf("%d %.300s", resp.StatusCode, body)
	}
}
