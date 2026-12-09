package metrics

import (
	"context"
	"errors"
	"time"

	"github.com/stripe/stripe-go/v87"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

// StripeGateway is every Stripe call the server makes: payments.Gateway plus the event list
// reconciliation uses (payments.StripeGateway implements it).
type StripeGateway interface {
	payments.Gateway
	ListEvents(ctx context.Context, since time.Time, types []string) ([]stripe.Event, error)
}

// stripeOperations are the operation labels of stripe_requests_total, one per Gateway method.
var stripeOperations = []string{
	"create_payment_intent", "get_payment_intent", "cancel_payment_intent", "list_payment_intents",
	"create_refund", "get_refund", "list_refunds", "get_dispute", "list_events",
}

// Gateway records each call's outcome and latency, and returns the inner gateway's results and
// errors unchanged.
type Gateway struct {
	inner StripeGateway
	m     *Metrics
}

var _ StripeGateway = (*Gateway)(nil)

// WrapGateway returns g with metrics.
func (m *Metrics) WrapGateway(g StripeGateway) *Gateway { return &Gateway{inner: g, m: m} }

// observe records one call. ok: no error. rejected: Stripe answered and certainly did not do it
// (*payments.RejectedError). unknown: anything else (timeout, network, 5xx, 409).
func (g *Gateway) observe(op string, start time.Time, err error) {
	outcome := "ok"
	switch {
	case err == nil:
	case errors.Is(err, payments.ErrRejected):
		outcome = "rejected"
	default:
		outcome = "unknown"
	}
	g.m.stripeRequests.WithLabelValues(op, outcome).Inc()
	g.m.stripeDuration.WithLabelValues(op).Observe(time.Since(start).Seconds())
}

func (g *Gateway) CreatePaymentIntent(ctx context.Context, in payments.CreateIntent) (payments.Intent, error) {
	start := time.Now()
	out, err := g.inner.CreatePaymentIntent(ctx, in)
	g.observe("create_payment_intent", start, err)
	return out, err
}

func (g *Gateway) GetPaymentIntent(ctx context.Context, id string) (payments.Intent, error) {
	start := time.Now()
	out, err := g.inner.GetPaymentIntent(ctx, id)
	g.observe("get_payment_intent", start, err)
	return out, err
}

func (g *Gateway) CancelPaymentIntent(ctx context.Context, piID, paymentID string) (payments.Intent, error) {
	start := time.Now()
	out, err := g.inner.CancelPaymentIntent(ctx, piID, paymentID)
	g.observe("cancel_payment_intent", start, err)
	return out, err
}

func (g *Gateway) ListPaymentIntents(ctx context.Context, since time.Time) ([]payments.Intent, error) {
	start := time.Now()
	out, err := g.inner.ListPaymentIntents(ctx, since)
	g.observe("list_payment_intents", start, err)
	return out, err
}

func (g *Gateway) CreateRefund(ctx context.Context, in payments.CreateRefund) (payments.Refund, error) {
	start := time.Now()
	out, err := g.inner.CreateRefund(ctx, in)
	g.observe("create_refund", start, err)
	return out, err
}

func (g *Gateway) GetRefund(ctx context.Context, id string) (payments.Refund, error) {
	start := time.Now()
	out, err := g.inner.GetRefund(ctx, id)
	g.observe("get_refund", start, err)
	return out, err
}

func (g *Gateway) ListRefunds(ctx context.Context, piID string) ([]payments.Refund, error) {
	start := time.Now()
	out, err := g.inner.ListRefunds(ctx, piID)
	g.observe("list_refunds", start, err)
	return out, err
}

func (g *Gateway) GetDispute(ctx context.Context, id string) (payments.Dispute, error) {
	start := time.Now()
	out, err := g.inner.GetDispute(ctx, id)
	g.observe("get_dispute", start, err)
	return out, err
}

func (g *Gateway) ListEvents(ctx context.Context, since time.Time, types []string) ([]stripe.Event, error) {
	start := time.Now()
	out, err := g.inner.ListEvents(ctx, since, types)
	g.observe("list_events", start, err)
	return out, err
}
