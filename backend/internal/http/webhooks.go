package http

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/logctx"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/webhooks"
)

// maxWebhookBody caps a webhook body. Stripe events are far smaller; the cap only stops a
// client from making us buffer an unbounded body before the signature check.
const maxWebhookBody = 512 << 10

// Webhooks verifies and processes one Stripe webhook delivery.
type Webhooks interface {
	Handle(ctx context.Context, payload []byte, signature string) (webhooks.Result, error)
}

// registerWebhookRoutes adds POST /webhooks/stripe. It is called by Stripe, not the browser, so
// it has no Idempotency-Key: events are deduplicated by their Stripe event id instead.
// 200 tells Stripe the event is handled (including duplicates, ignored and flagged events);
// 400 means a bad signature; 5xx makes Stripe retry later.
func registerWebhookRoutes(r *gin.Engine, d Deps, log *slog.Logger) {
	r.POST("/webhooks/stripe", func(c *gin.Context) {
		payload, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxWebhookBody))
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				writeProblem(c, http.StatusRequestEntityTooLarge, "webhook body too large")
				return
			}
			writeProblem(c, http.StatusBadRequest, "could not read body")
			return
		}
		ctx := c.Request.Context()
		res, err := d.Webhooks.Handle(ctx, payload, c.GetHeader("Stripe-Signature"))
		if errors.Is(err, webhooks.ErrInvalidSignature) {
			log.WarnContext(ctx, "webhook rejected", "error", err)
			writeProblem(c, http.StatusBadRequest, "invalid Stripe-Signature")
			return
		}
		ctx = logctx.With(ctx, "event_id", res.EventID, "event_type", res.Type)
		if res.OrderID != "" {
			ctx = logctx.With(ctx, "order_id", res.OrderID)
		}
		// The access log is written after this handler, with the request's context: give it the
		// event and order ids too.
		c.Request = c.Request.WithContext(ctx)
		switch {
		case err != nil:
			log.ErrorContext(ctx, "webhook failed", "error", err)
			writeProblem(c, http.StatusInternalServerError, "")
			return
		case res.Duplicate:
			log.InfoContext(ctx, "webhook duplicate")
		case res.Status == webhooks.StatusFlagged:
			log.ErrorContext(ctx, "webhook flagged for review", "detail", res.Detail)
		default:
			log.InfoContext(ctx, "webhook handled", "status", res.Status)
		}
		c.JSON(http.StatusOK, gin.H{"received": true})
	})
}
