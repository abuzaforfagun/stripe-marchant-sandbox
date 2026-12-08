package metrics_test

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stripe/stripe-go/v87"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/idempotency"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/metrics"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/webhooks"
)

// Shared setup for the metrics tests: stubs for the wrapped interfaces and a reader for one
// series' value.

// value reads one series from the registry, by name and label pairs. A missing series fails.
func value(t *testing.T, m *metrics.Metrics, name string, labels ...string) float64 {
	t.Helper()
	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for i := 0; i+1 < len(labels); i += 2 {
		want[labels[i]] = labels[i+1]
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	series:
		for _, s := range mf.GetMetric() {
			got := map[string]string{}
			for _, l := range s.GetLabel() {
				got[l.GetName()] = l.GetValue()
			}
			if len(got) != len(want) {
				continue
			}
			for k, v := range want {
				if got[k] != v {
					continue series
				}
			}
			switch {
			case s.GetCounter() != nil:
				return s.GetCounter().GetValue()
			case s.GetGauge() != nil:
				return s.GetGauge().GetValue()
			case s.GetHistogram() != nil:
				return float64(s.GetHistogram().GetSampleCount())
			}
		}
	}
	t.Fatalf("no series %s%v", name, labels)
	return 0
}

// count is the number of series a metric has.
func count(t *testing.T, m *metrics.Metrics, name string) int {
	t.Helper()
	n, err := testutil.GatherAndCount(m.Registry(), name)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// stubGateway answers every call with err (nil: success). Methods a test does not use panic
// through the nil embedded interface.
type stubGateway struct {
	metrics.StripeGateway
	err error
}

func (g stubGateway) GetPaymentIntent(context.Context, string) (payments.Intent, error) {
	return payments.Intent{ID: "pi_1"}, g.err
}

func (g stubGateway) CreateRefund(context.Context, payments.CreateRefund) (payments.Refund, error) {
	return payments.Refund{ID: "re_1"}, g.err
}

func (g stubGateway) ListEvents(context.Context, time.Time, []string) ([]stripe.Event, error) {
	return nil, g.err
}

// stubWebhooks returns a fixed result and error.
type stubWebhooks struct {
	res webhooks.Result
	err error
}

func (s stubWebhooks) Handle(context.Context, []byte, string) (webhooks.Result, error) {
	return s.res, s.err
}

// stubIdem returns a fixed result and error.
type stubIdem struct {
	res idempotency.Result
	err error
}

func (s stubIdem) Do(context.Context, string, string, string, idempotency.Handler) (idempotency.Result, error) {
	return s.res, s.err
}

// unsafeLabel matches label values that must never be in a metric: ids and emails.
var unsafeLabel = regexp.MustCompile(
	`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}` + // UUID (our ids)
		`|\b(pi|re|pyr|evt|ch|py|cus|du|dp|txn|pm|seti|in)_[a-z0-9]{6,}` + // Stripe ids
		`|[^@\s]+@[^@\s]+\.[a-z]{2,}`) // email

// checkLabelsSafe fails on any label value in the registry that looks like an id or an email.
func checkLabelsSafe(t *testing.T, m *metrics.Metrics) {
	t.Helper()
	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		for _, s := range mf.GetMetric() {
			for _, l := range s.GetLabel() {
				if unsafeLabel.MatchString(l.GetValue()) {
					t.Errorf("%s has label %s=%q, which looks like an id or personal data", mf.GetName(), l.GetName(), l.GetValue())
				}
			}
		}
	}
}
