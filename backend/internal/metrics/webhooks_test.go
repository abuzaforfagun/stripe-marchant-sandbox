package metrics_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/metrics"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/webhooks"
)

func TestWebhooksCountsEachResult(t *testing.T) {
	typ := "payment_intent.succeeded"
	base := webhooks.Result{EventID: "evt_123456789", Type: typ, OrderID: "8d3c6d0e-0000-4000-8000-000000000001"}
	with := func(f func(*webhooks.Result)) webhooks.Result { r := base; f(&r); return r }
	for _, tc := range []struct {
		name         string
		res          webhooks.Result
		err          error
		wantType     string
		wantResult   string
		wantErrMatch error
	}{
		{"processed", with(func(r *webhooks.Result) { r.Status = webhooks.StatusProcessed }), nil, typ, "processed", nil},
		{"ignored", with(func(r *webhooks.Result) { r.Status = webhooks.StatusIgnored }), nil, typ, "ignored", nil},
		{"flagged", with(func(r *webhooks.Result) { r.Status = webhooks.StatusFlagged }), nil, typ, "flagged", nil},
		{"duplicate", with(func(r *webhooks.Result) { r.Duplicate = true }), nil, typ, "duplicate", nil},
		{"failed", base, errors.New("db down"), typ, "failed", nil},
		{"rejected", webhooks.Result{}, fmt.Errorf("%w: bad", webhooks.ErrInvalidSignature), "unknown", "rejected", webhooks.ErrInvalidSignature},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := metrics.New(nil)
			res, err := m.WrapWebhooks(stubWebhooks{res: tc.res, err: tc.err}).Handle(context.Background(), nil, "")
			if res != tc.res || err != tc.err { //nolint:errorlint // must be the very same error value
				t.Fatalf("result or error changed: %+v, %v", res, err)
			}
			if got := value(t, m, "webhook_events_total", "type", tc.wantType, "result", tc.wantResult); got != 1 {
				t.Fatalf("webhook_events_total = %v", got)
			}
			checkLabelsSafe(t, m) // the event and order ids are never labels
		})
	}
}
