package webhooks

import (
	"testing"

	"github.com/stripe/stripe-go/v87"
)

// The order id read from an event's metadata is for logs only, and only if it is a UUID: a
// PaymentIntent made in the Dashboard can carry any text there.
func TestMetadataOrderID(t *testing.T) {
	ev := func(obj map[string]any) stripe.Event {
		return stripe.Event{Data: &stripe.EventData{Object: obj}}
	}
	const oid = "8d3c6d0e-1234-4abc-8def-000000000001"
	for name, tc := range map[string]struct {
		obj  map[string]any
		want string
	}{
		"uuid":        {map[string]any{"metadata": map[string]any{"order_id": oid}}, oid},
		"not a uuid":  {map[string]any{"metadata": map[string]any{"order_id": "jane@example.com"}}, ""},
		"no metadata": {map[string]any{"id": "pi_1"}, ""},
		"wrong type":  {map[string]any{"metadata": "x"}, ""},
	} {
		if got := metadataOrderID(ev(tc.obj)); got != tc.want {
			t.Errorf("%s: got %q", name, got)
		}
	}
}
