package paymentstest

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/stripe/stripe-go/v87"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

// What reconciliation (plans/09) needs from the fake: cancelling and listing PaymentIntents, and
// listing events.

// CancelPaymentIntent cancels like Stripe: a PaymentIntent that is not yet paid becomes canceled;
// one that is processing or succeeded is refused with a *payments.RejectedError. Cancelling an
// already canceled PaymentIntent returns it unchanged, as a repeated idempotency key would.
func (g *Gateway) CancelPaymentIntent(_ context.Context, piID, paymentID string) (payments.Intent, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cancelKeys = append(g.cancelKeys, payments.PICancelIdempotencyKey(paymentID))
	if g.failCancel != nil {
		return payments.Intent{}, g.failCancel
	}
	it, ok := g.byID[piID]
	if !ok {
		return payments.Intent{}, &payments.RejectedError{Op: "cancel payment intent", Code: "resource_missing", Msg: "no such payment intent"}
	}
	switch it.Status {
	case "canceled":
		return it, nil
	case "processing", "succeeded":
		return payments.Intent{}, &payments.RejectedError{Op: "cancel payment intent", Code: "payment_intent_unexpected_state",
			Msg: "payment intent is " + it.Status}
	}
	g.setStatusLocked(piID, "canceled", "")
	return g.byID[piID], nil
}

// Confirm plays the customer paying: the PaymentIntent becomes succeeded, unless it was already
// cancelled. Like Stripe, cancel and confirm are atomic, so exactly one of them wins a race.
func (g *Gateway) Confirm(piID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.byID[piID].Status == "canceled" {
		return false
	}
	g.setStatusLocked(piID, "succeeded", "")
	return true
}

// SetFailCancel makes every cancel fail with err (e.g. a timeout) until called with nil. The
// key is still recorded, so a test can check that the next run sends the same one.
func (g *Gateway) SetFailCancel(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failCancel = err
}

// CancelKeys returns the idempotency key of every cancel call, in order.
func (g *Gateway) CancelKeys() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.cancelKeys...)
}

// ListPaymentIntents returns every PaymentIntent at "Stripe", oldest first. The fake does not
// track creation times, so since is ignored.
func (g *Gateway) ListPaymentIntents(_ context.Context, _ time.Time) ([]payments.Intent, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]payments.Intent, 0, len(g.intentOrder))
	for _, id := range g.intentOrder {
		out = append(out, g.byID[id])
	}
	return out, nil
}

// AddPaymentIntent makes a PaymentIntent at "Stripe" without our API, as the Stripe CLI or a
// lost /pay commit would. orderID is its metadata.order_id ("" for none).
func (g *Gateway) AddPaymentIntent(amount int64, currency, status, orderID string) payments.Intent {
	g.mu.Lock()
	defer g.mu.Unlock()
	it := payments.Intent{ID: newID("pi_"), Status: status, Amount: amount, Currency: currency, OrderID: orderID}
	g.byID[it.ID] = it
	g.intentOrder = append(g.intentOrder, it.ID)
	return it
}

// AddEvent records an event at "Stripe" for an object id, as if Stripe had sent (or failed to
// send) it. created is its creation time.
func (g *Gateway) AddEvent(evtID, typ, objectID string, created time.Time) stripe.Event {
	raw, _ := json.Marshal(map[string]any{"id": objectID})
	ev := stripe.Event{
		ID:      evtID,
		Object:  "event",
		Type:    stripe.EventType(typ),
		Created: created.Unix(),
		Data:    &stripe.EventData{Raw: raw, Object: map[string]any{"id": objectID}},
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.events = append(g.events, ev)
	return ev
}

// SetLivemode marks a recorded event as a live-mode event.
func (g *Gateway) SetLivemode(evtID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.events {
		if g.events[i].ID == evtID {
			g.events[i].Livemode = true
		}
	}
}

// ListEvents returns the recorded events of the given types, newest first, as Stripe does.
// since is ignored.
func (g *Gateway) ListEvents(_ context.Context, _ time.Time, types []string) ([]stripe.Event, error) {
	if len(types) > 20 {
		return nil, fmt.Errorf("%w: at most 20 event types", payments.ErrGateway)
	}
	want := map[string]bool{}
	for _, t := range types {
		want[t] = true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []stripe.Event
	for i := len(g.events) - 1; i >= 0; i-- {
		if want[string(g.events[i].Type)] {
			out = append(out, g.events[i])
		}
	}
	return out, nil
}
