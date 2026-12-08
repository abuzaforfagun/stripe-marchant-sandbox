// Package metrics defines the Prometheus metrics of the API server (plans/10b) and records them
// at the edges: decorators around the Stripe gateway, the webhook processor and the idempotency
// store, an HTTP observer, worker heartbeats, the reconciliation report, and a collector that
// reads stuck work from the database on each scrape.
//
// Metrics only watch: nothing here changes state or calls Stripe. Labels are small fixed sets
// (route, event type, result, operation, kind). Never put an id (order, payment, refund,
// customer, event) or personal data in a label: each value is a new time series, and customer
// ids are personal data. Ids belong in logs and the reconciliation report.
package metrics

import (
	"database/sql"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/webhooks"
)

// Worker names for Tick.
const (
	WorkerOutbox        = "outbox"
	WorkerRefundSweeper = "refund_sweeper"
	WorkerReconcile     = "reconcile"
)

// Metrics holds the registry and every metric the server records.
type Metrics struct {
	reg *prometheus.Registry

	httpRequests *prometheus.CounterVec
	httpDuration *prometheus.HistogramVec

	webhookEvents *prometheus.CounterVec

	stripeRequests *prometheus.CounterVec
	stripeDuration *prometheus.HistogramVec

	idempotency *prometheus.CounterVec

	reconcileRuns        *prometheus.CounterVec
	reconcileLastSuccess prometheus.Gauge
	reconcileProblems    *prometheus.GaugeVec
	reconcileHealed      *prometheus.CounterVec

	workerTick *prometheus.GaugeVec
}

// New registers every metric, the Go runtime and process collectors and, if pool is not nil, the
// database collector.
func New(pool *sql.DB) *Metrics {
	m := &Metrics{
		reg: prometheus.NewRegistry(),
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "http_requests_total",
			Help: "HTTP requests by route template, method and status code.",
		}, []string{"route", "method", "status"}),
		httpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "http_request_duration_seconds",
			Help:    "HTTP request latency by route template and method.",
			Buckets: prometheus.DefBuckets,
		}, []string{"route", "method"}),
		webhookEvents: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "webhook_events_total",
			Help: "Stripe webhook deliveries by event type and result (processed, ignored, flagged, duplicate, failed, rejected).",
		}, []string{"type", "result"}),
		stripeRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "stripe_requests_total",
			Help: "Stripe API calls by operation and outcome (ok, rejected, unknown). unknown: Stripe may or may not have applied the call.",
		}, []string{"operation", "outcome"}),
		stripeDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "stripe_request_duration_seconds",
			Help:    "Stripe API call latency by operation, retries included.",
			Buckets: []float64{.05, .1, .25, .5, 1, 2, 5, 10},
		}, []string{"operation"}),
		idempotency: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "idempotency_requests_total",
			Help: "Idempotency-Key handling by result (new, replayed, conflict, in_progress, error).",
		}, []string{"result"}),
		reconcileRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "reconcile_runs_total",
			Help: "Reconciliation runs by result (clean, problems, failed, skipped).",
		}, []string{"result"}),
		reconcileLastSuccess: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "reconcile_last_success_timestamp_seconds",
			Help: "Unix time the last reconciliation run finished without a step error.",
		}),
		reconcileProblems: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "reconcile_problems",
			Help: "Size of each problem list in the last reconciliation report.",
		}, []string{"kind"}),
		reconcileHealed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "reconcile_healed_total",
			Help: "Rows reconciliation changed or events it replayed, by kind. Each one was a lost webhook.",
		}, []string{"kind"}),
		workerTick: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "worker_last_tick_timestamp_seconds",
			Help: "Unix time of each background worker's last loop pass.",
		}, []string{"worker"}),
	}
	m.reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.httpRequests, m.httpDuration, m.webhookEvents, m.stripeRequests, m.stripeDuration,
		m.idempotency, m.reconcileRuns, m.reconcileLastSuccess, m.reconcileProblems,
		m.reconcileHealed, m.workerTick,
	)
	m.initSeries()
	if pool != nil {
		m.reg.MustRegister(newDBCollector(pool))
	}
	return m
}

// initSeries creates, at 0, every series an alert reads. increase() cannot see a counter's first
// sample, so a counter that first appears at 1 would never fire an alert; and a gauge that is
// missing reads as "no data", not as 0.
func (m *Metrics) initSeries() {
	for _, k := range ProblemKinds {
		m.reconcileProblems.WithLabelValues(k).Set(0)
	}
	for _, k := range healedKinds {
		m.reconcileHealed.WithLabelValues(k)
	}
	for _, r := range []string{"clean", "problems", "failed", "skipped"} {
		m.reconcileRuns.WithLabelValues(r)
	}
	m.webhookEvents.WithLabelValues("unknown", "rejected")
	for _, t := range webhooks.HandledTypes() {
		m.webhookEvents.WithLabelValues(t, "failed")
	}
	for _, op := range stripeOperations {
		m.stripeRequests.WithLabelValues(op, "unknown")
	}
}

// Registry is the registry the metrics are in (tests read it).
func (m *Metrics) Registry() *prometheus.Registry { return m.reg }

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{Registry: m.reg})
}

// ObserveRequest records one HTTP request. route is the route template (e.g. /orders/:id/pay),
// never the raw path, which holds ids.
func (m *Metrics) ObserveRequest(route, method string, status int, d time.Duration) {
	if route == "" {
		route = "unmatched"
	}
	m.httpRequests.WithLabelValues(route, method, strconv.Itoa(status)).Inc()
	m.httpDuration.WithLabelValues(route, method).Observe(d.Seconds())
}

// Tick records a background worker's loop pass. WorkerStalled fires when it stops.
func (m *Metrics) Tick(worker string) {
	m.workerTick.WithLabelValues(worker).SetToCurrentTime()
}
