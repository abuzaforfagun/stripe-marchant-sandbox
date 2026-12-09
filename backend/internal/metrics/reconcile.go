package metrics

import (
	"errors"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/reconcile"
)

// ProblemKinds are the kind labels of reconcile_problems, one per list in reconcile.Report. The
// alert rules name them: keep observability/prometheus/alerts.yml in step.
var ProblemKinds = []string{
	// Money: our records and Stripe (or our own ledger) disagree.
	"unbalanced_journals",
	"payments_without_journal",
	"over_refunded_payments",
	"refunds_with_wrong_journals",
	"orders_with_wrong_refund_status",
	"amount_mismatch",
	"flagged",
	"money_on_unpaid_order",
	"paid_without_payment",
	"orphan_payment_intent",
	// Waiting for a person.
	"flagged_events",
	"dead_outbox_messages",
	"stuck_refunds",
	"unfulfilled_orders",
	"livemode_event",
	"item_errors",
}

// healedKinds are the kind labels of reconcile_healed_total: Report.Did.Changed's kinds and
// "event" for replayed events.
var healedKinds = []string{"payment", "refund", "dispute", "event"}

// problemCounts maps a report to the size of each problem list.
func problemCounts(r reconcile.Report) map[string]int {
	l, m, w := r.Money.Ledger, r.Money, r.Waiting
	return map[string]int{
		"unbalanced_journals":             len(l.UnbalancedJournals),
		"payments_without_journal":        len(l.PaymentsWithoutJournal),
		"over_refunded_payments":          len(l.OverRefundedPayments),
		"refunds_with_wrong_journals":     len(l.RefundsWithWrongJournals),
		"orders_with_wrong_refund_status": len(l.OrdersWithWrongRefundStatus),
		"amount_mismatch":                 len(m.PaidOrdersAmountMismatch),
		"flagged":                         len(m.Flagged),
		"money_on_unpaid_order":           len(m.PaidButOrderNotPaid),
		"paid_without_payment":            len(m.PaidOrdersWithoutPayment),
		"orphan_payment_intent":           len(m.IntentsWithoutPayment),
		"flagged_events":                  w.FlaggedEvents,
		"dead_outbox_messages":            len(w.DeadOutboxMessages),
		"stuck_refunds":                   len(w.StuckRefunds),
		"unfulfilled_orders":              len(w.UnfulfilledOrders),
		"livemode_event":                  len(w.LivemodeEvents),
		"item_errors":                     r.Did.Errors,
	}
}

// ObserveReconcile records one reconciliation run. It is reconcile.Config.OnRun in the server.
//
//   - skipped (another run held the lock): only the counter and the heartbeat.
//   - failed (a step error): the counter; the problem gauges keep the last complete report's
//     values, since a failed step leaves its lists empty and would hide a known problem.
//   - clean or problems: the counter, every problem gauge, the healed counters and the
//     last-success time.
func (m *Metrics) ObserveReconcile(r reconcile.Report, err error) {
	m.Tick(WorkerReconcile)
	switch {
	case errors.Is(err, reconcile.ErrAlreadyRunning):
		m.reconcileRuns.WithLabelValues("skipped").Inc()
		return
	case err != nil:
		m.reconcileRuns.WithLabelValues("failed").Inc()
		m.observeHealed(r) // what the run did before the failing step still happened
		return
	case r.HasProblems():
		m.reconcileRuns.WithLabelValues("problems").Inc()
	default:
		m.reconcileRuns.WithLabelValues("clean").Inc()
	}
	for kind, n := range problemCounts(r) {
		m.reconcileProblems.WithLabelValues(kind).Set(float64(n))
	}
	m.observeHealed(r)
	m.reconcileLastSuccess.SetToCurrentTime()
}

// observeHealed counts rows step 1 changed and events step 3 replayed: each one is a webhook we
// never got (or got and failed on). Expired orders are not counted: expiry is not healing.
func (m *Metrics) observeHealed(r reconcile.Report) {
	for kind, n := range r.Did.Changed {
		if n > 0 {
			m.reconcileHealed.WithLabelValues(kind).Add(float64(n))
		}
	}
	replayed := 0
	for _, n := range r.Did.EventsReplayed {
		replayed += n
	}
	if replayed > 0 {
		m.reconcileHealed.WithLabelValues("event").Add(float64(replayed))
	}
}
