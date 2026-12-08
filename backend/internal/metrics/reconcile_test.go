package metrics_test

import (
	"errors"
	"testing"
	"time"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/metrics"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/reconcile"
)

func report() reconcile.Report {
	return reconcile.Report{Did: reconcile.Activity{
		Synced: map[string]int{}, Changed: map[string]int{}, EventsReplayed: map[string]int{},
	}}
}

func TestObserveReconcileProblemsThenClean(t *testing.T) {
	m := metrics.New(nil)
	r := report()
	r.Money.PaidOrdersAmountMismatch = []string{"8d3c6d0e-0000-4000-8000-000000000001"}
	r.Money.Flagged = []reconcile.Flag{{Kind: "payment", ID: "pi_123456789", Detail: "amount differs"}}
	r.Waiting.FlaggedEvents = 3
	r.Did.Changed["payment"] = 2
	r.Did.EventsReplayed["processed"] = 1
	r.Did.EventsReplayed["ignored"] = 1
	r.Did.OrdersExpired = 4 // expiry is not healing

	before := float64(time.Now().Unix())
	m.ObserveReconcile(r, nil)
	if value(t, m, "reconcile_problems", "kind", "amount_mismatch") != 1 ||
		value(t, m, "reconcile_problems", "kind", "flagged") != 1 ||
		value(t, m, "reconcile_problems", "kind", "flagged_events") != 3 ||
		value(t, m, "reconcile_problems", "kind", "unbalanced_journals") != 0 {
		t.Fatal("problem gauges")
	}
	if value(t, m, "reconcile_runs_total", "result", "problems") != 1 {
		t.Fatal("run counter")
	}
	if value(t, m, "reconcile_healed_total", "kind", "payment") != 2 || value(t, m, "reconcile_healed_total", "kind", "event") != 2 {
		t.Fatal("healed counters")
	}
	if value(t, m, "reconcile_last_success_timestamp_seconds") < before ||
		value(t, m, "worker_last_tick_timestamp_seconds", "worker", "reconcile") < before {
		t.Fatal("timestamps")
	}
	checkLabelsSafe(t, m) // ids in the report never become labels

	// A clean run sets every gauge back to 0.
	m.ObserveReconcile(report(), nil)
	for _, k := range metrics.ProblemKinds {
		if value(t, m, "reconcile_problems", "kind", k) != 0 {
			t.Fatalf("%s not reset", k)
		}
	}
	if value(t, m, "reconcile_runs_total", "result", "clean") != 1 {
		t.Fatal("clean counter")
	}
}

func TestObserveReconcileFailedKeepsLastProblems(t *testing.T) {
	m := metrics.New(nil)
	r := report()
	r.Money.PaidButOrderNotPaid = []string{"8d3c6d0e-0000-4000-8000-000000000001"}
	m.ObserveReconcile(r, nil)
	last := value(t, m, "reconcile_last_success_timestamp_seconds")

	// A failed run's lists are incomplete: they must not clear a known problem.
	failed := report()
	failed.Did.Changed["refund"] = 1
	m.ObserveReconcile(failed, errors.New("stripe down"))
	if value(t, m, "reconcile_problems", "kind", "money_on_unpaid_order") != 1 {
		t.Fatal("failed run cleared a problem")
	}
	if value(t, m, "reconcile_runs_total", "result", "failed") != 1 || value(t, m, "reconcile_healed_total", "kind", "refund") != 1 {
		t.Fatal("failed run counters")
	}
	if value(t, m, "reconcile_last_success_timestamp_seconds") != last {
		t.Fatal("failed run moved the last-success time")
	}

	m.ObserveReconcile(reconcile.Report{}, reconcile.ErrAlreadyRunning)
	if value(t, m, "reconcile_runs_total", "result", "skipped") != 1 || value(t, m, "reconcile_runs_total", "result", "failed") != 1 {
		t.Fatal("skipped run")
	}
}
