// Package webhooks receives Stripe webhook events (plans/06): it verifies the signature on the
// raw body, deduplicates by Stripe event id and processes each event in one transaction.
// Webhooks, not client redirects, are the source of truth for payment state.
package webhooks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/stripe/stripe-go/v87"
	"github.com/stripe/stripe-go/v87/webhook"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/disputes"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/logctx"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/refunds"
)

// ErrInvalidSignature: the body is not a genuine, recent Stripe event. Nothing was stored.
var ErrInvalidSignature = errors.New("invalid Stripe webhook signature")

// Event statuses, as stored in stripe_events.status.
const (
	StatusProcessed = "processed"
	StatusIgnored   = "ignored"
	StatusFlagged   = "flagged"
)

// paymentIntentEvents are the PaymentIntent events we act on. Each one only tells us that the
// PaymentIntent changed; payments.Sync fetches its current state from Stripe.
var paymentIntentEvents = map[string]bool{
	"payment_intent.succeeded":       true,
	"payment_intent.payment_failed":  true,
	"payment_intent.processing":      true,
	"payment_intent.requires_action": true,
	"payment_intent.canceled":        true,
}

// refundEvents name a refund; refunds.Sync fetches it from Stripe. charge.refund.updated is the
// deprecated twin of refund.updated, still sent for card refunds; handling both is harmless.
var refundEvents = map[string]bool{
	"refund.created":        true,
	"refund.updated":        true,
	"refund.failed":         true,
	"charge.refund.updated": true,
}

// disputeEvents name a dispute; disputes.Sync fetches it from Stripe.
var disputeEvents = map[string]bool{
	"charge.dispute.created":          true,
	"charge.dispute.updated":          true,
	"charge.dispute.closed":           true,
	"charge.dispute.funds_withdrawn":  true,
	"charge.dispute.funds_reinstated": true,
}

// HandledTypes lists every event type the processor acts on, sorted. Reconciliation replays
// exactly these, and the stripe-cli --events list in docker-compose.yml must match it (a test
// checks). Stripe's events list accepts at most 20 types.
func HandledTypes() []string {
	types := []string{"charge.refunded"}
	for _, m := range []map[string]bool{paymentIntentEvents, refundEvents, disputeEvents} {
		for t := range m {
			types = append(types, t)
		}
	}
	sort.Strings(types)
	return types
}

// Payments is the payment domain as webhooks need it.
type Payments interface {
	Sync(ctx context.Context, tx db.DBTX, piID string) (payments.SyncResult, error)
}

// Refunds is the refund domain as webhooks need it.
type Refunds interface {
	Sync(ctx context.Context, tx db.DBTX, stripeRefundID string) (refunds.Result, error)
	SyncPaymentIntent(ctx context.Context, tx db.DBTX, piID string) (refunds.Result, error)
}

// Disputes is the dispute domain as webhooks need it.
type Disputes interface {
	Sync(ctx context.Context, tx db.DBTX, disputeID string) (disputes.Result, error)
}

// Result describes a handled event, for logging.
type Result struct {
	EventID   string
	Type      string
	Duplicate bool   // already received earlier; nothing was done
	Status    string // stored status, empty for a duplicate
	Detail    string // why the event was flagged
	// OrderID is the object's metadata.order_id when it is a UUID (our PaymentIntents and
	// refunds carry it), else empty. For logs only: it is read from the payload, which is never
	// trusted for state.
	OrderID string
}

type Processor struct {
	pool     *sql.DB
	secret   string
	payments Payments
	refunds  Refunds
	disputes Disputes
}

func NewProcessor(pool *sql.DB, secret string, p Payments, r Refunds, d Disputes) *Processor {
	return &Processor{pool: pool, secret: secret, payments: p, refunds: r, disputes: d}
}

// Handle verifies and processes one webhook delivery. payload must be the raw request body.
// A returned error other than ErrInvalidSignature means the transaction was rolled back and
// nothing was stored, so the caller should answer 5xx and let Stripe retry.
func (p *Processor) Handle(ctx context.Context, payload []byte, signature string) (Result, error) {
	// Checks the HMAC and the timestamp tolerance (5 min) before anything is parsed. The API
	// version check is skipped: we read only the event id, type and object id, and fetch the
	// object itself from Stripe, so an account default version that differs from stripe-go's
	// must not reject every event.
	ev, err := webhook.ConstructEventWithOptions(payload, signature, p.secret,
		webhook.ConstructEventOptions{IgnoreAPIVersionMismatch: true})
	if err != nil {
		//nolint:errorlint // callers match ErrInvalidSignature; the library's cause is only context
		return Result{}, fmt.Errorf("%w: %v", ErrInvalidSignature, err)
	}
	return p.process(ctx, ev, payload)
}

// Process stores and processes an event that is already known to come from Stripe: one listed
// from Stripe's API by reconciliation (plans/09), which needs no signature. It is exactly what
// Handle does after the signature check, so a replayed event and a webhook delivery of the same
// event are deduplicated against each other.
func (p *Processor) Process(ctx context.Context, ev stripe.Event) (Result, error) {
	payload, err := json.Marshal(ev)
	if err != nil {
		return Result{EventID: ev.ID, Type: string(ev.Type)}, err
	}
	return p.process(ctx, ev, payload)
}

// process dedupes, dispatches and stores one event in one transaction. payload is the event body
// to store (stripped of secrets and personal data below).
func (p *Processor) process(ctx context.Context, ev stripe.Event, payload []byte) (Result, error) {
	res := Result{EventID: ev.ID, Type: string(ev.Type), OrderID: metadataOrderID(ev)}
	ctx = logctx.With(ctx, "event_id", ev.ID, "event_type", string(ev.Type))
	if res.OrderID != "" {
		ctx = logctx.With(ctx, "order_id", res.OrderID)
	}

	tx, err := p.pool.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	// Bounded lock waits: a delivery queued behind a slow one for the same order fails fast
	// with a 500, and Stripe retries it later, instead of holding a connection.
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return res, err
	}

	// The primary key is the dedupe guard. A concurrent delivery of the same event waits here
	// until this transaction ends, then sees the conflict (or inserts, if this one rolled back).
	// An event id is processed once, ever. To run a flagged event again after fixing the data,
	// delete its row and resend it (`stripe events resend <evt>`).
	// Never stored: the client secret, billing details (PII), payment method details, and the
	// personal data in charges (receipt_email, shipping) and dispute evidence, and the payment
	// method (with its billing details) inside a PaymentIntent's last_payment_error.
	ins, err := tx.ExecContext(ctx,
		`INSERT INTO stripe_events (id, type, payload)
		 VALUES ($1, $2, $3::jsonb #- '{data,object,client_secret}'
		                           #- '{data,object,billing_details}'
		                           #- '{data,object,payment_method_details}'
		                           #- '{data,object,receipt_email}'
		                           #- '{data,object,shipping}'
		                           #- '{data,object,evidence}'
		                           #- '{data,object,last_payment_error,payment_method}'
		                           #- '{data,previous_attributes,evidence}'
		                           #- '{data,previous_attributes,last_payment_error,payment_method}')
		 ON CONFLICT (id) DO NOTHING`, ev.ID, string(ev.Type), string(payload))
	if err != nil {
		return res, err
	}
	if n, err := ins.RowsAffected(); err != nil {
		return res, err
	} else if n == 0 {
		res.Duplicate = true
		return res, nil
	}

	res.Status, res.Detail, err = p.dispatch(ctx, tx, ev)
	if err != nil {
		return res, err
	}
	var detail sql.NullString
	if res.Status == StatusFlagged {
		detail = sql.NullString{String: res.Detail, Valid: true}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE stripe_events SET status = $2, error = $3, processed_at = now() WHERE id = $1 AND status = 'received'`,
		ev.ID, res.Status, detail); err != nil {
		return res, err
	}
	return res, tx.Commit()
}

func (p *Processor) dispatch(ctx context.Context, tx *sql.Tx, ev stripe.Event) (status, detail string, err error) {
	switch {
	case paymentIntentEvents[string(ev.Type)]:
		piID, _ := ev.Data.Object["id"].(string)
		if !strings.HasPrefix(piID, "pi_") {
			return StatusFlagged, fmt.Sprintf("event object id %q is not a PaymentIntent", piID), nil
		}
		r, err := p.payments.Sync(ctx, tx, piID)
		if err != nil {
			return "", "", err
		}
		switch r.Outcome {
		case payments.SyncOK:
			return StatusProcessed, "", nil
		case payments.SyncUnknownPayment:
			return StatusIgnored, "", nil
		default:
			return StatusFlagged, r.Detail, nil
		}
	case refundEvents[string(ev.Type)]:
		id, _ := ev.Data.Object["id"].(string)
		if !strings.HasPrefix(id, "re_") && !strings.HasPrefix(id, "pyr_") {
			return StatusFlagged, fmt.Sprintf("event object id %q is not a refund", id), nil
		}
		r, err := p.refunds.Sync(ctx, tx, id)
		if err != nil {
			return "", "", err
		}
		return eventStatus(string(r.Outcome), r.Detail)
	case ev.Type == "charge.refunded":
		// The object is a charge. Its payment_intent only says where to look; every refund of
		// that PaymentIntent is fetched from Stripe.
		piID, _ := ev.Data.Object["payment_intent"].(string)
		if !strings.HasPrefix(piID, "pi_") {
			return StatusIgnored, "", nil // a charge without a PaymentIntent is not ours
		}
		r, err := p.refunds.SyncPaymentIntent(ctx, tx, piID)
		if err != nil {
			return "", "", err
		}
		return eventStatus(string(r.Outcome), r.Detail)
	case disputeEvents[string(ev.Type)]:
		id, _ := ev.Data.Object["id"].(string)
		if !strings.HasPrefix(id, "du_") && !strings.HasPrefix(id, "dp_") {
			return StatusFlagged, fmt.Sprintf("event object id %q is not a dispute", id), nil
		}
		r, err := p.disputes.Sync(ctx, tx, id)
		if err != nil {
			return "", "", err
		}
		return eventStatus(string(r.Outcome), r.Detail)
	default:
		// Stored for audit only.
		return StatusIgnored, "", nil
	}
}

// eventStatus maps a refunds or disputes outcome (ok, ignored, flagged) to a stored event status.
func eventStatus(outcome, detail string) (string, string, error) {
	switch outcome {
	case "ok":
		return StatusProcessed, "", nil
	case "ignored":
		return StatusIgnored, "", nil
	default:
		return StatusFlagged, detail, nil
	}
}

// metadataOrderID returns the event object's metadata.order_id if it is a UUID, else "".
func metadataOrderID(ev stripe.Event) string {
	md, _ := ev.Data.Object["metadata"].(map[string]any)
	id, _ := md["order_id"].(string)
	if _, err := uuid.Parse(id); err != nil {
		return ""
	}
	return id
}
