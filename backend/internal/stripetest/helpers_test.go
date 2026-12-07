//go:build stripe

// Package stripetest holds the Stripe contract tests (plans/10-testing.md): the few places where
// the fake gateway in payments/paymentstest must behave like real Stripe test mode. They call
// payments.StripeGateway directly, with no database and no webhooks.
//
// Run with `make test-stripe`. They skip without STRIPE_SECRET_KEY and refuse a live key.
package stripetest

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stripe/stripe-go/v87"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

// tag marks every object these tests create, so strays are easy to find in the Dashboard.
const tag = "contract-test"

// orderID is a fresh order id carrying the tag; Stripe stores it as metadata.order_id.
func orderID() string { return tag + "-" + uuid.NewString() }

type env struct {
	gw  *payments.StripeGateway
	sc  *stripe.Client // for what the Gateway interface does not cover (confirm)
	ctx context.Context
}

func newEnv(t *testing.T) *env {
	t.Helper()
	key := os.Getenv("STRIPE_SECRET_KEY")
	if key == "" {
		t.Skip("STRIPE_SECRET_KEY not set")
	}
	if !strings.HasPrefix(key, "sk_test_") && !strings.HasPrefix(key, "rk_test_") {
		t.Fatal("STRIPE_SECRET_KEY must be a test-mode key")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return &env{gw: payments.NewStripeGateway(key, 20*time.Second), sc: stripe.NewClient(key), ctx: ctx}
}

// newIntent creates a PaymentIntent through the gateway for a fresh order id. If the test leaves
// it open, it is cancelled afterwards.
func (e *env) newIntent(t *testing.T, amount int64) payments.Intent {
	t.Helper()
	in := payments.CreateIntent{OrderID: orderID(), Attempt: 1, Amount: amount, Currency: "USD"}
	it, err := e.gw.CreatePaymentIntent(e.ctx, in)
	if err != nil {
		t.Fatalf("create payment intent: %v", err)
	}
	t.Cleanup(func() {
		// Refused when already succeeded or canceled; nothing to clean up then.
		_, _ = e.gw.CancelPaymentIntent(context.Background(), it.ID, "cleanup-"+it.ID)
	})
	return it
}

// confirm confirms a PaymentIntent with a Stripe test payment method such as pm_card_visa.
func (e *env) confirm(piID, method string) error {
	_, err := e.sc.V1PaymentIntents.Confirm(e.ctx, piID, &stripe.PaymentIntentConfirmParams{
		PaymentMethod: stripe.String(method),
		ReturnURL:     stripe.String("https://example.com/return"), // required by automatic payment methods
	})
	return err
}

// paidIntent returns a succeeded PaymentIntent.
func (e *env) paidIntent(t *testing.T, amount int64) payments.Intent {
	t.Helper()
	it := e.newIntent(t, amount)
	if err := e.confirm(it.ID, "pm_card_visa"); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	got, err := e.gw.GetPaymentIntent(e.ctx, it.ID)
	if err != nil || got.Status != "succeeded" {
		t.Fatalf("want a succeeded payment intent, got %+v (%v)", got, err)
	}
	return got
}
