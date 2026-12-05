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
	return &StripeGateway{sc: stripe.NewClient(secretKey), timeout: timeout}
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
	}
}

// safeError returns an ErrGateway error that is safe to log. It never wraps a *stripe.Error:
// its Error() is the whole error as JSON, which can embed the PaymentIntent and its client secret.
func safeError(op string, err error) error {
	var se *stripe.Error
	if errors.As(err, &se) {
		return fmt.Errorf("%w: %s: %s %s (request %s): %s", ErrGateway, op, se.Type, se.Code, se.RequestID, se.Msg)
	}
	return fmt.Errorf("%w: %s: %v", ErrGateway, op, err) // network or timeout: no Stripe payload
}
