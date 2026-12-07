package payments

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v87"
)

// StripeGateway implements Gateway with the official stripe-go client. stripe-go retries
// network errors with the same idempotency key, so a retried create cannot make a second
// PaymentIntent.
type StripeGateway struct {
	sc      *stripe.Client
	timeout time.Duration
}

// NewStripeGateway returns a gateway whose calls, retries included, finish within timeout.
// /pay holds the order row lock during the call, so keep it short.
func NewStripeGateway(secretKey string, timeout time.Duration) *StripeGateway {
	// stripe-go's own logger prints every error response body, which can embed a PaymentIntent.
	// It is turned off: our callers log safeError's summary instead.
	quiet := stripe.NewBackendsWithConfig(&stripe.BackendConfig{LeveledLogger: &stripe.LeveledLogger{Level: stripe.LevelNull}})
	return &StripeGateway{sc: stripe.NewClient(secretKey, stripe.WithBackends(quiet)), timeout: timeout}
}

func (g *StripeGateway) CreatePaymentIntent(ctx context.Context, in CreateIntent) (Intent, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	params := &stripe.PaymentIntentCreateParams{
		Amount:                  stripe.Int64(in.Amount),
		Currency:                stripe.String(strings.ToLower(in.Currency)),
		AutomaticPaymentMethods: &stripe.PaymentIntentCreateAutomaticPaymentMethodsParams{Enabled: stripe.Bool(true)},
	}
	params.AddMetadata("order_id", in.OrderID)
	params.AddMetadata("attempt", strconv.Itoa(in.Attempt))
	params.SetIdempotencyKey(IdempotencyKey(in.OrderID, in.Attempt))
	pi, err := g.sc.V1PaymentIntents.Create(ctx, params)
	if err != nil {
		return Intent{}, safeError("create payment intent", err)
	}
	return toIntent(pi), nil
}

func (g *StripeGateway) GetPaymentIntent(ctx context.Context, id string) (Intent, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	pi, err := g.sc.V1PaymentIntents.Retrieve(ctx, id, &stripe.PaymentIntentRetrieveParams{})
	if err != nil {
		return Intent{}, safeError("retrieve payment intent "+id, err)
	}
	return toIntent(pi), nil
}

func (g *StripeGateway) CancelPaymentIntent(ctx context.Context, piID, paymentID string) (Intent, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	params := &stripe.PaymentIntentCancelParams{CancellationReason: stripe.String("abandoned")}
	params.SetIdempotencyKey(PICancelIdempotencyKey(paymentID))
	pi, err := g.sc.V1PaymentIntents.Cancel(ctx, piID, params)
	if err != nil {
		return Intent{}, safeError("cancel payment intent "+piID, err)
	}
	return toIntent(pi), nil
}

// ListPaymentIntents pages through every PaymentIntent created since the given time.
func (g *StripeGateway) ListPaymentIntents(ctx context.Context, since time.Time) ([]Intent, error) {
	params := &stripe.PaymentIntentListParams{CreatedRange: &stripe.RangeQueryParams{GreaterThanOrEqual: since.Unix()}}
	var out []Intent
	for pi, err := range g.sc.V1PaymentIntents.List(ctx, params).All(ctx) {
		if err != nil {
			return nil, safeError("list payment intents", err)
		}
		out = append(out, toIntent(pi))
	}
	return out, nil
}

// ListEvents pages through every event of the given types (at most 20) created since the given
// time. Stripe keeps events for 30 days. Only reconciliation uses it.
func (g *StripeGateway) ListEvents(ctx context.Context, since time.Time, types []string) ([]stripe.Event, error) {
	params := &stripe.EventListParams{
		CreatedRange: &stripe.RangeQueryParams{GreaterThanOrEqual: since.Unix()},
		Types:        stripe.StringSlice(types),
	}
	var out []stripe.Event
	for ev, err := range g.sc.V1Events.List(ctx, params).All(ctx) {
		if err != nil {
			return nil, safeError("list events", err)
		}
		out = append(out, *ev)
	}
	return out, nil
}

func toIntent(pi *stripe.PaymentIntent) Intent {
	var lastErr string
	if pi.LastPaymentError != nil {
		// Only the message: the rest of the error embeds the payment method.
		lastErr = pi.LastPaymentError.Msg
	}
	return Intent{
		LastError:    lastErr,
		ID:           pi.ID,
		ClientSecret: pi.ClientSecret,
		Status:       string(pi.Status),
		Amount:       pi.Amount,
		Currency:     strings.ToUpper(string(pi.Currency)),
		OrderID:      pi.Metadata["order_id"],
	}
}

func (g *StripeGateway) CreateRefund(ctx context.Context, in CreateRefund) (Refund, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	params := &stripe.RefundCreateParams{
		PaymentIntent: stripe.String(in.PaymentIntentID),
		Amount:        stripe.Int64(in.Amount),
		Reason:        stripe.String(in.Reason),
	}
	params.AddMetadata("refund_id", in.RefundID)
	params.AddMetadata("order_id", in.OrderID)
	params.SetIdempotencyKey(RefundIdempotencyKey(in.RefundID))
	r, err := g.sc.V1Refunds.Create(ctx, params)
	if err != nil {
		return Refund{}, safeError("create refund", err)
	}
	return toRefund(r), nil
}

func (g *StripeGateway) GetRefund(ctx context.Context, id string) (Refund, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	r, err := g.sc.V1Refunds.Retrieve(ctx, id, &stripe.RefundRetrieveParams{})
	if err != nil {
		return Refund{}, safeError("retrieve refund "+id, err)
	}
	return toRefund(r), nil
}

func (g *StripeGateway) ListRefunds(ctx context.Context, piID string) ([]Refund, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	var out []Refund
	for r, err := range g.sc.V1Refunds.List(ctx, &stripe.RefundListParams{PaymentIntent: stripe.String(piID)}).All(ctx) {
		if err != nil {
			return nil, safeError("list refunds of "+piID, err)
		}
		out = append(out, toRefund(r))
	}
	return out, nil
}

// GetDispute retrieves a dispute. Its balance_transactions are always included in full (the
// field is not expandable), so no expand is needed.
func (g *StripeGateway) GetDispute(ctx context.Context, id string) (Dispute, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	d, err := g.sc.V1Disputes.Retrieve(ctx, id, &stripe.DisputeRetrieveParams{})
	if err != nil {
		return Dispute{}, safeError("retrieve dispute "+id, err)
	}
	out := Dispute{
		ID:       d.ID,
		Amount:   d.Amount,
		Currency: strings.ToUpper(string(d.Currency)),
		Reason:   string(d.Reason),
		Status:   string(d.Status),
	}
	if d.PaymentIntent != nil {
		out.PaymentIntentID = d.PaymentIntent.ID
	}
	if d.EvidenceDetails != nil && d.EvidenceDetails.DueBy > 0 {
		due := time.Unix(d.EvidenceDetails.DueBy, 0).UTC()
		out.EvidenceDueBy = &due
	}
	for _, bt := range d.BalanceTransactions {
		if bt == nil {
			continue
		}
		out.BalanceTransactions = append(out.BalanceTransactions, BalanceTransaction{
			ID: bt.ID, Amount: bt.Amount, Fee: bt.Fee, Net: bt.Net, Currency: strings.ToUpper(string(bt.Currency)),
		})
	}
	return out, nil
}

func toRefund(r *stripe.Refund) Refund {
	out := Refund{
		ID:            r.ID,
		Amount:        r.Amount,
		Currency:      strings.ToUpper(string(r.Currency)),
		Status:        string(r.Status),
		Reason:        string(r.Reason),
		FailureReason: string(r.FailureReason),
		RefundID:      r.Metadata["refund_id"],
	}
	if r.PaymentIntent != nil {
		out.PaymentIntentID = r.PaymentIntent.ID
	}
	return out
}

// safeError returns an ErrGateway error that is safe to log. It never wraps a *stripe.Error:
// its Error() is the whole error as JSON, which can embed the PaymentIntent and its client secret.
// A 4xx answer, other than an idempotency conflict, becomes a *RejectedError: Stripe certainly
// did not carry out the request. Anything else (network error, timeout, 5xx, 409) is unknown.
func safeError(op string, err error) error {
	var se *stripe.Error
	if errors.As(err, &se) {
		if se.HTTPStatusCode >= 400 && se.HTTPStatusCode < 500 && se.HTTPStatusCode != 409 &&
			se.Type != stripe.ErrorTypeIdempotency {
			return &RejectedError{Op: op, Code: string(se.Code), RequestID: se.RequestID, Msg: se.Msg}
		}
		return fmt.Errorf("%w: %s: %s %s (request %s): %s", ErrGateway, op, se.Type, se.Code, se.RequestID, se.Msg)
	}
	//nolint:errorlint // %v on purpose: the cause is not wrapped, so no caller can match on it
	return fmt.Errorf("%w: %s: %v", ErrGateway, op, err) // network or timeout: no Stripe payload
}
