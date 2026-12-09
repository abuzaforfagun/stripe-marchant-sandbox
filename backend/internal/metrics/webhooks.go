package metrics

import (
	"context"
	"errors"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/webhooks"
)

// WebhookHandler is the webhook processor as the HTTP layer calls it (webhooks.Processor).
type WebhookHandler interface {
	Handle(ctx context.Context, payload []byte, signature string) (webhooks.Result, error)
}

// Webhooks counts every webhook delivery by event type and result.
type Webhooks struct {
	inner WebhookHandler
	m     *Metrics
}

// WrapWebhooks returns h with metrics.
func (m *Metrics) WrapWebhooks(h WebhookHandler) *Webhooks { return &Webhooks{inner: h, m: m} }

func (w *Webhooks) Handle(ctx context.Context, payload []byte, signature string) (webhooks.Result, error) {
	res, err := w.inner.Handle(ctx, payload, signature)
	typ, result := res.Type, ""
	switch {
	case errors.Is(err, webhooks.ErrInvalidSignature):
		// Unverified: the body's type is not trusted, and must not grow the label set.
		typ, result = "unknown", "rejected"
	case err != nil:
		result = "failed"
	case res.Duplicate:
		result = "duplicate"
	default:
		result = res.Status // processed, ignored or flagged
	}
	if typ == "" {
		typ = "unknown"
	}
	w.m.webhookEvents.WithLabelValues(typ, result).Inc()
	return res, err
}
