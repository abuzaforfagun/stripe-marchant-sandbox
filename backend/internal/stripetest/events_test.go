//go:build stripe

package stripetest

import (
	"testing"
	"time"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/webhooks"
)

// Reconcile lists events with every handled type. Stripe allows at most 20 types in one call;
// this fails the day we add a 21st handled type without splitting the call.
func TestListEventsAcceptsAllHandledTypes(t *testing.T) {
	e := newEnv(t)
	types := webhooks.HandledTypes()
	if len(types) > 20 {
		t.Fatalf("%d handled types: Stripe's events list takes at most 20", len(types))
	}

	if _, err := e.gw.ListEvents(e.ctx, time.Now().Add(-time.Hour), types); err != nil {
		t.Fatalf("list events with %d types: %v", len(types), err)
	}
}
