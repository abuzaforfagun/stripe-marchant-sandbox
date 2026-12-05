package http

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

// Payments is the payment domain the handlers need.
type Payments interface {
	Start(ctx context.Context, tx db.DBTX, orderID string) (string, error)
	ClientSecret(ctx context.Context, orderID, piID string) (string, error)
}

// savedPayment is what the idempotency store keeps for /pay: the PaymentIntent id only.
// The client secret is never stored; every response fetches it from Stripe.
type savedPayment struct {
	PaymentIntentID string `json:"payment_intent_id"`
}

type payResponse struct {
	ClientSecret   string `json:"client_secret"`
	PublishableKey string `json:"publishable_key"`
}

func registerPaymentRoutes(r *gin.Engine, d Deps, log *slog.Logger) {
	r.POST("/orders/:id/pay", func(c *gin.Context) {
		id, err := uuid.Parse(c.Param("id"))
		if err != nil {
			writeProblem(c, http.StatusBadRequest, "order id must be a UUID")
			return
		}
		key, _, hash, ok := readIdempotentRequest(c)
		if !ok {
			return
		}
		orderID := id.String()

		res, err := d.Idem.Do(c.Request.Context(), "POST /orders/"+orderID+"/pay", key, hash,
			func(ctx context.Context, tx *sql.Tx) (int, []byte, error) {
				piID, err := d.Payments.Start(ctx, tx, orderID)
				switch {
				case errors.Is(err, orders.ErrNotFound):
					return http.StatusNotFound, problemBody(http.StatusNotFound, "order not found"), nil
				case errors.Is(err, payments.ErrNotPayable):
					return http.StatusConflict, problemBody(http.StatusConflict, "order cannot be paid in its current state"), nil
				case err != nil:
					return 0, nil, err
				}
				body, err := json.Marshal(savedPayment{PaymentIntentID: piID})
				return http.StatusOK, body, err
			})
		if err != nil {
			if errors.Is(err, payments.ErrGateway) {
				gatewayError(c, log, err)
			} else if !writeIdempotencyError(c, err) {
				serverError(c, log, err)
			}
			return
		}
		if res.Code != http.StatusOK {
			writeSaved(c, res)
			return
		}

		var saved savedPayment
		if err := json.Unmarshal(res.Body, &saved); err != nil {
			serverError(c, log, err)
			return
		}
		secret, err := d.Payments.ClientSecret(c.Request.Context(), orderID, saved.PaymentIntentID)
		switch {
		case errors.Is(err, payments.ErrSuperseded):
			writeProblem(c, http.StatusConflict, "this payment was replaced; call /pay again with a new Idempotency-Key")
			return
		case err != nil:
			gatewayError(c, log, err)
			return
		}
		if res.Replayed {
			c.Header("Idempotent-Replayed", "true")
		}
		c.JSON(http.StatusOK, payResponse{ClientSecret: secret, PublishableKey: d.StripePublishableKey})
	})
}

func gatewayError(c *gin.Context, log *slog.Logger, err error) {
	log.Error("payment provider error", "request_id", c.GetString("request_id"), "error", err)
	c.Header("Retry-After", "1")
	writeProblem(c, http.StatusBadGateway, "the payment provider could not be reached; retry with the same Idempotency-Key")
}
