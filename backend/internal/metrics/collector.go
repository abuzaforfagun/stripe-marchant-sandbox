package metrics

import (
	"context"
	"database/sql"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/outbox"
)

// scrapeTimeout bounds the collector's queries, so a slow database cannot hang a scrape.
const scrapeTimeout = 2 * time.Second

// dbCollector reads work that is stuck or waiting for a person from the database on each scrape.
// It only reads. If the database is down the scrape still answers, without these gauges, and
// db_stats_scrape_success says why they are missing (/readyz reports the outage too).
type dbCollector struct {
	pool *sql.DB

	outboxPending   *prometheus.Desc
	outboxOldest    *prometheus.Desc
	outboxDead      *prometheus.Desc
	refundsPending  *prometheus.Desc
	refundsOldest   *prometheus.Desc
	webhookFlagged  *prometheus.Desc
	dbScrapeSuccess *prometheus.Desc
}

func newDBCollector(pool *sql.DB) *dbCollector {
	d := func(name, help string) *prometheus.Desc { return prometheus.NewDesc(name, help, nil, nil) }
	return &dbCollector{
		pool:            pool,
		outboxPending:   d("outbox_pending_messages", "Outbox messages not yet handled and still being retried."),
		outboxOldest:    d("outbox_oldest_pending_age_seconds", "Age of the oldest outbox message still being retried; 0 when none."),
		outboxDead:      d("outbox_dead_messages", "Outbox messages that reached the worker's maximum attempts and wait for a person."),
		refundsPending:  d("refunds_pending", "Refunds in status pending."),
		refundsOldest:   d("refunds_oldest_pending_age_seconds", "Age of the oldest pending refund; 0 when none."),
		webhookFlagged:  d("webhook_events_flagged", "Stored Stripe events in status flagged: failed safety checks waiting for a person."),
		dbScrapeSuccess: d("db_stats_scrape_success", "1 if the database gauges were read on this scrape, 0 if not."),
	}
}

func (c *dbCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{c.outboxPending, c.outboxOldest, c.outboxDead,
		c.refundsPending, c.refundsOldest, c.webhookFlagged, c.dbScrapeSuccess} {
		ch <- d
	}
}

func (c *dbCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), scrapeTimeout)
	defer cancel()
	ok := 1.0
	gauge := func(d *prometheus.Desc, v float64) { ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v) }

	// Outbox: the worker gives up on a message after outbox.DefaultMaxAttempts (the server uses the
	// worker's defaults). Uses ix_outbox_pending.
	var pending, dead int64
	var oldest float64
	if err := c.pool.QueryRowContext(ctx,
		`SELECT count(*) FILTER (WHERE attempts < $1),
		        COALESCE(EXTRACT(EPOCH FROM now() - min(created_at) FILTER (WHERE attempts < $1)), 0)::float8,
		        count(*) FILTER (WHERE attempts >= $1)
		 FROM outbox WHERE processed_at IS NULL`, outbox.DefaultMaxAttempts).
		Scan(&pending, &oldest, &dead); err != nil {
		ok = 0
	} else {
		gauge(c.outboxPending, float64(pending))
		gauge(c.outboxOldest, oldest)
		gauge(c.outboxDead, float64(dead))
	}

	var refunds int64
	var refundOldest float64
	if err := c.pool.QueryRowContext(ctx,
		`SELECT count(*), COALESCE(EXTRACT(EPOCH FROM now() - min(created_at)), 0)::float8
		 FROM refunds WHERE status = 'pending'`).Scan(&refunds, &refundOldest); err != nil {
		ok = 0
	} else {
		gauge(c.refundsPending, float64(refunds))
		gauge(c.refundsOldest, refundOldest)
	}

	// Uses ix_stripe_events_flagged.
	var flagged int64
	if err := c.pool.QueryRowContext(ctx,
		`SELECT count(*) FROM stripe_events WHERE status = 'flagged'`).Scan(&flagged); err != nil {
		ok = 0
	} else {
		gauge(c.webhookFlagged, float64(flagged))
	}
	gauge(c.dbScrapeSuccess, ok)
}
