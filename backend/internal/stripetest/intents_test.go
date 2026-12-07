//go:build stripe

package stripetest

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

// Fake: the same key returns the same PaymentIntent (paymentstest.Gateway.CreatePaymentIntent).
func TestCreateWithSameKeyReturnsSameIntent(t *testing.T) {
	e := newEnv(t)
	in := payments.CreateIntent{OrderID: orderID(), Attempt: 1, Amount: 1999, Currency: "USD"}

	first, err := e.gw.CreatePaymentIntent(e.ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.gw.CancelPaymentIntent(e.ctx, first.ID, "cleanup-"+first.ID) })
	second, err := e.gw.CreatePaymentIntent(e.ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || first.Amount != 1999 || first.Currency != "USD" || first.OrderID != in.OrderID {
		t.Fatalf("same key must return the same intent: %+v vs %+v", first, second)
	}
}

// The same key with another body is an idempotency error. It must not become a *RejectedError:
// callers read that as "Stripe certainly did nothing" and would mark the work failed.
func TestSameKeyDifferentBodyIsNotRejected(t *testing.T) {
	e := newEnv(t)
	in := payments.CreateIntent{OrderID: orderID(), Attempt: 1, Amount: 1000, Currency: "USD"}

	it, err := e.gw.CreatePaymentIntent(e.ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.gw.CancelPaymentIntent(e.ctx, it.ID, "cleanup-"+it.ID) })

	in.Amount = 2000
	_, err = e.gw.CreatePaymentIntent(e.ctx, in)
	if err == nil {
		t.Fatal("same key with a different amount must fail")
	}
	var rej *payments.RejectedError
	if errors.As(err, &rej) || !errors.Is(err, payments.ErrGateway) {
		t.Fatalf("want an unknown-outcome gateway error, not a rejection: %v", err)
	}
}

// Reconcile relies on this: a PaymentIntent that can no longer be cancelled is refused with a
// 4xx, which becomes a *RejectedError.
func TestCancelStates(t *testing.T) {
	e := newEnv(t)

	open := e.newIntent(t, 1500)
	got, err := e.gw.CancelPaymentIntent(e.ctx, open.ID, uuid.NewString())
	if err != nil || got.Status != "canceled" {
		t.Fatalf("cancel of an open intent: want canceled, got %+v (%v)", got, err)
	}

	paid := e.paidIntent(t, 1500)
	_, err = e.gw.CancelPaymentIntent(e.ctx, paid.ID, uuid.NewString())
	var rej *payments.RejectedError
	if !errors.As(err, &rej) || rej.Code != "payment_intent_unexpected_state" {
		t.Fatalf("cancel of a succeeded intent: want payment_intent_unexpected_state, got %v", err)
	}
}

// CLAUDE.md: there is no "failed" payment status. A declined card leaves the PaymentIntent
// payable (requires_payment_method), with the decline in last_payment_error.
func TestDeclinedCardKeepsIntentLive(t *testing.T) {
	e := newEnv(t)
	it := e.newIntent(t, 2500)

	if err := e.confirm(it.ID, "pm_card_chargeDeclined"); err == nil {
		t.Fatal("a declined card must fail the confirm")
	}
	got, err := e.gw.GetPaymentIntent(e.ctx, it.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "requires_payment_method" || got.LastError == "" {
		t.Fatalf("want requires_payment_method with a last error, got %+v", got)
	}
}

// Errors are logged by callers, so they must never carry a client secret or an object body.
func TestErrorsCarryNoSecrets(t *testing.T) {
	e := newEnv(t)
	paid := e.paidIntent(t, 1200)
	if paid.ClientSecret == "" {
		t.Fatal("expected the gateway to return a client secret")
	}

	_, err := e.gw.CancelPaymentIntent(e.ctx, paid.ID, uuid.NewString())
	if err == nil {
		t.Fatal("expected a refusal")
	}
	msg := err.Error()
	if strings.Contains(msg, paid.ClientSecret) || strings.Contains(msg, "_secret_") || strings.Contains(msg, `"object"`) {
		t.Fatalf("error text leaks Stripe payload: %s", msg)
	}
}
