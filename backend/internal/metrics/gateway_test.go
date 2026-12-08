package metrics_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/metrics"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

func TestGatewayRecordsOutcomes(t *testing.T) {
	rejected := &payments.RejectedError{Op: "get_payment_intent", Code: "resource_missing"}
	unknown := fmt.Errorf("%w: get_payment_intent: timeout", payments.ErrGateway)
	for _, tc := range []struct {
		name    string
		err     error
		outcome string
	}{
		{"ok", nil, "ok"},
		{"rejected", rejected, "rejected"},
		{"unknown", unknown, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := metrics.New(nil)
			g := m.WrapGateway(stubGateway{err: tc.err})
			in, err := g.GetPaymentIntent(context.Background(), "pi_1")
			// The decorator returns the inner result and error unchanged.
			if !errors.Is(err, tc.err) || in.ID != "pi_1" {
				t.Fatalf("got %+v, %v", in, err)
			}
			if tc.err != nil && err != tc.err { //nolint:errorlint // must be the very same error value
				t.Fatal("error was wrapped")
			}
			if got := value(t, m, "stripe_requests_total", "operation", "get_payment_intent", "outcome", tc.outcome); got != 1 {
				t.Fatalf("stripe_requests_total = %v", got)
			}
			if got := value(t, m, "stripe_request_duration_seconds", "operation", "get_payment_intent"); got != 1 {
				t.Fatalf("duration samples = %v", got)
			}
		})
	}
}

func TestGatewayLabelsEachOperation(t *testing.T) {
	m := metrics.New(nil)
	g := m.WrapGateway(stubGateway{})
	if _, err := g.CreateRefund(context.Background(), payments.CreateRefund{RefundID: "8d3c6d0e-0000-4000-8000-000000000001"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.ListEvents(context.Background(), nowish(), nil); err != nil {
		t.Fatal(err)
	}
	if value(t, m, "stripe_requests_total", "operation", "create_refund", "outcome", "ok") != 1 ||
		value(t, m, "stripe_requests_total", "operation", "list_events", "outcome", "ok") != 1 {
		t.Fatal("operation labels")
	}
	checkLabelsSafe(t, m)
}
