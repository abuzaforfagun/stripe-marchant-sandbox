package http

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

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
		res, err := d.Webhooks.Handle(c.Request.Context(), payload, c.GetHeader("Stripe-Signature"))
		rid := c.GetString("request_id")
		switch {
		case errors.Is(err, webhooks.ErrInvalidSignature):
			log.Warn("webhook rejected", "request_id", rid, "error", err)
			writeProblem(c, http.StatusBadRequest, "invalid Stripe-Signature")
			return
		case err != nil:
			log.Error("webhook failed", "request_id", rid, "event_id", res.EventID, "type", res.Type, "error", err)
			writeProblem(c, http.StatusInternalServerError, "")
			return
		}
		switch {
		case res.Duplicate:
			log.Info("webhook duplicate", "request_id", rid, "event_id", res.EventID, "type", res.Type)
		case res.Status == webhooks.StatusFlagged:
			log.Error("webhook flagged for review", "request_id", rid, "event_id", res.EventID, "type", res.Type, "detail", res.Detail)
		default:
			log.Info("webhook handled", "request_id", rid, "event_id", res.EventID, "type", res.Type, "status", res.Status)
		}
		c.JSON(http.StatusOK, gin.H{"received": true})
	})
}
