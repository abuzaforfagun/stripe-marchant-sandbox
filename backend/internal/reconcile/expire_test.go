package reconcile_test

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

func TestExpirePendingOrderWithoutPayment(t *testing.T) {
	e := newEnv(t)
	oid := e.order(t)
	e.age(t, oid)

	r := e.run(t)
	if got := e.orderStatus(t, oid); got != "expired" {
		t.Fatalf("want expired, got %s", got)
	}
	if r.Did.OrdersExpired < 1 || len(e.gw.CancelKeys()) != 0 {
		t.Fatalf("expired %d orders, %d cancel calls", r.Did.OrdersExpired, len(e.gw.CancelKeys()))
	}
}

// An unpaid PaymentIntent is cancelled with the deterministic key, then the order expires and
// can no longer be paid.
func TestExpireCancelsUnpaidIntent(t *testing.T) {
	e := newEnv(t)
	oid, paymentID, pi := e.payingOrder(t)
	e.age(t, oid)

	r := e.run(t)
	if keys := e.gw.CancelKeys(); !slices.Equal(keys, []string{"pi-cancel:" + paymentID}) {
		t.Fatalf("cancel keys: %v", keys)
	}
	if e.paymentStatus(t, pi) != "canceled" || e.orderStatus(t, oid) != "expired" {
		t.Fatalf("payment %s, order %s", e.paymentStatus(t, pi), e.orderStatus(t, oid))
	}
	if r.Did.IntentsCancelled < 1 {
		t.Fatalf("cancel not counted: %+v", r.Did)
	}
	// /pay answers 409 for ErrNotPayable.
	if err := e.start(oid); !errors.Is(err, payments.ErrNotPayable) {
		t.Fatalf("pay after expiry: want ErrNotPayable, got %v", err)
	}
}

// The customer paid at the last moment: Stripe refuses the cancel, and the order is paid, not
// expired.
func TestExpireRefusedBecauseSucceeded(t *testing.T) {
	e := newEnv(t)
	oid, paymentID, pi := e.payingOrder(t)
	e.gw.SetStatus(pi, "succeeded", "") // the webhook has not arrived
	e.age(t, oid)

	e.run(t)
	if got := e.orderStatus(t, oid); got != "paid" {
		t.Fatalf("want paid, got %s", got)
	}
	if e.journals(t, oid, "payment_succeeded") != 1 || e.outboxRows(t, oid) != 1 {
		t.Fatal("want one journal and one outbox row")
	}
	e.noImbalancesFor(t, oid, paymentID)
}

func TestExpireRefusedBecauseProcessing(t *testing.T) {
	e := newEnv(t)
	oid, _, pi := e.payingOrder(t)
	e.gw.SetStatus(pi, "processing", "")
	e.age(t, oid)

	e.run(t)
	if e.orderStatus(t, oid) != "awaiting_payment" || e.paymentStatus(t, pi) != "processing" {
		t.Fatalf("order %s, payment %s", e.orderStatus(t, oid), e.paymentStatus(t, pi))
	}
}

// A cancel whose outcome is unknown changes nothing; the next run sends the same key.
func TestExpireCancelTimeout(t *testing.T) {
	e := newEnv(t)
	oid, paymentID, pi := e.payingOrder(t)
	e.age(t, oid)
	e.gw.SetFailCancel(fmt.Errorf("%w: cancel payment intent: timeout", payments.ErrGateway))

	r := e.run(t)
	if r.Did.Errors < 1 {
		t.Fatalf("timeout not counted: %+v", r.Did)
	}
	if e.orderStatus(t, oid) != "awaiting_payment" || e.paymentStatus(t, pi) != "requires_payment_method" {
		t.Fatalf("order %s, payment %s", e.orderStatus(t, oid), e.paymentStatus(t, pi))
	}

	e.gw.SetFailCancel(nil)
	e.run(t)
	want := "pi-cancel:" + paymentID
	if keys := e.gw.CancelKeys(); !slices.Equal(keys, []string{want, want}) {
		t.Fatalf("cancel keys: %v", keys)
	}
	if got := e.orderStatus(t, oid); got != "expired" {
		t.Fatalf("want expired, got %s", got)
	}
}

func TestExpireLeavesYoungOrders(t *testing.T) {
	e := newEnv(t)
	pending := e.order(t)
	awaiting, _, _ := e.payingOrder(t)

	e.run(t)
	if e.orderStatus(t, pending) != "pending" || e.orderStatus(t, awaiting) != "awaiting_payment" || len(e.gw.CancelKeys()) != 0 {
		t.Fatal("a young order was touched")
	}
}

// Expiry racing the customer paying at the same moment: either the cancel wins and the order is
// expired with nothing booked, or the payment wins and the order is paid once. Never both.
func TestExpireRacesCustomerPaying(t *testing.T) {
	e := newEnv(t)
	for range 15 {
		oid, _, pi := e.payingOrder(t)
		evt := e.event(t, "payment_intent.succeeded", pi)
		e.age(t, oid)

		var wg sync.WaitGroup
		var runErr, hookErr error
		wg.Add(2)
		go func() { defer wg.Done(); _, runErr = e.rec.Run(t.Context()) }()
		go func() {
			defer wg.Done()
			if e.gw.Confirm(pi) {
				_, hookErr = e.deliverErr(evt)
			}
		}()
		wg.Wait()
		if runErr != nil || hookErr != nil {
			t.Fatalf("run: %v, webhook: %v", runErr, hookErr)
		}
		e.run(t) // settle: a run that started before the payment pays the order now

		order, payment := e.orderStatus(t, oid), e.paymentStatus(t, pi)
		journals := e.journals(t, oid, "payment_succeeded")
		switch {
		case order == "expired" && payment == "canceled" && journals == 0:
		case order == "paid" && payment == "succeeded" && journals == 1 && e.outboxRows(t, oid) == 1:
		default:
			t.Fatalf("order %s, payment %s, %d journals", order, payment, journals)
		}
		e.noImbalancesFor(t, oid)
	}
}
