package reconcile_test

import (
	"slices"
	"sync"
	"testing"
)

// A processed event whose stripe_events row was deleted is stored again by a run, and the
// order is still paid exactly once.
func TestRunRestoresDeletedEvent(t *testing.T) {
	e := newEnv(t)
	oid, _, pi := e.payingOrder(t)
	e.gw.SetStatus(pi, "succeeded", "")
	evt := e.event(t, "payment_intent.succeeded", pi)
	e.deliver(t, evt)
	if _, err := e.pool.Exec(`DELETE FROM stripe_events WHERE id = $1`, evt); err != nil {
		t.Fatal(err)
	}

	e.run(t)
	if got := e.eventStatus(t, evt); got != "processed" {
		t.Fatalf("event: want processed, got %s", got)
	}
	if e.journals(t, oid, "payment_succeeded") != 1 || e.outboxRows(t, oid) != 1 {
		t.Fatalf("want one journal and one outbox row, got %d and %d", e.journals(t, oid, "payment_succeeded"), e.outboxRows(t, oid))
	}
	// The webhook arriving afterwards is a duplicate.
	if res := e.deliver(t, evt); !res.Duplicate {
		t.Fatalf("resent event should be a duplicate: %+v", res)
	}
}

// A run and the same event's webhook at the same moment: one of them is a duplicate, and the
// order is paid, booked and queued exactly once.
func TestRunRacesWebhook(t *testing.T) {
	e := newEnv(t)
	var oids []string
	for range 15 {
		oid, _, pi := e.payingOrder(t)
		e.gw.SetStatus(pi, "succeeded", "")
		evt := e.event(t, "payment_intent.succeeded", pi)
		oids = append(oids, oid)

		var wg sync.WaitGroup
		var runErr, hookErr error
		wg.Add(2)
		go func() { defer wg.Done(); _, runErr = e.rec.Run(t.Context()) }()
		go func() { defer wg.Done(); _, hookErr = e.deliverErr(evt) }()
		wg.Wait()
		if runErr != nil || hookErr != nil {
			t.Fatalf("run: %v, webhook: %v", runErr, hookErr)
		}

		if e.journals(t, oid, "payment_succeeded") != 1 || e.outboxRows(t, oid) != 1 ||
			e.count(t, `SELECT count(*) FROM stripe_events WHERE id = $1`, evt) != 1 {
			t.Fatalf("want one journal, outbox row and event row; got %d, %d, %d", e.journals(t, oid, "payment_succeeded"),
				e.outboxRows(t, oid), e.count(t, `SELECT count(*) FROM stripe_events WHERE id = $1`, evt))
		}
		if got := e.orderStatus(t, oid); got != "paid" {
			t.Fatalf("order: want paid, got %s", got)
		}
	}
	e.noImbalancesFor(t, oids...)
}

// A live-mode event is never processed: it is listed for a person instead.
func TestRunSkipsLivemodeEvent(t *testing.T) {
	e := newEnv(t)
	_, _, pi := e.payingOrder(t)
	evt := e.event(t, "payment_intent.succeeded", pi)
	e.gw.SetLivemode(evt)

	r := e.run(t)
	if !slices.Contains(r.Waiting.LivemodeEvents, evt) {
		t.Fatalf("live event not reported: %+v", r.Waiting)
	}
	if n := e.count(t, `SELECT count(*) FROM stripe_events WHERE id = $1`, evt); n != 0 {
		t.Fatal("live event was stored")
	}
}
