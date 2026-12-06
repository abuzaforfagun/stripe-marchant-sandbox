package http

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/refunds"
)

// Refunds is the refund domain the handlers need.
type Refunds interface {
	Create(ctx context.Context, tx *sql.Tx, in refunds.CreateInput) (refunds.Refund, error)
	ForOrder(ctx context.Context, orderID string) (int64, []refunds.Listed, error)
}

type refundRequest struct {
	Amount *int64  `json:"amount"`
	Reason *string `json:"reason"`
}

// registerRefundRoutes adds POST /orders/{id}/refund. The amount is optional (default: all that
// is left) and in minor units; the currency always comes from the payment. 202 means the refund
// was accepted: its status may still be pending, and GET /orders/{id} shows how it ends.
func registerRefundRoutes(r *gin.Engine, d Deps, log *slog.Logger) {
	r.POST("/orders/:id/refund", func(c *gin.Context) {
		id, err := uuid.Parse(c.Param("id"))
		if err != nil {
			writeProblem(c, http.StatusBadRequest, "order id must be a UUID")
			return
		}
		key, raw, hash, ok := readIdempotentRequest(c)
		if !ok {
			return
		}
		orderID := id.String()
		in, err := parseRefund(raw)
		if err != nil {
			writeProblem(c, http.StatusBadRequest, err.Error())
			return
		}
		in.OrderID = orderID
		in.ID = refunds.NewID(orderID, key)

		res, err := d.Idem.Do(c.Request.Context(), "POST /orders/"+orderID+"/refund", key, hash,
			func(ctx context.Context, tx *sql.Tx) (int, []byte, error) {
				rf, err := d.Refunds.Create(ctx, tx, in)
				var exceeds *refunds.ExceedsError
				switch {
				case errors.Is(err, orders.ErrNotFound):
					return http.StatusNotFound, problemBody(http.StatusNotFound, "order not found"), nil
				case errors.Is(err, refunds.ErrNotRefundable):
					return http.StatusConflict, problemBody(http.StatusConflict, "order cannot be refunded in its current state"), nil
				case errors.Is(err, refunds.ErrDisputed):
					return http.StatusConflict, problemBody(http.StatusConflict, "the payment is disputed; it cannot be refunded"), nil
				case errors.As(err, &exceeds):
					return http.StatusConflict, problemBody(http.StatusConflict,
						fmt.Sprintf("amount exceeds what is left to refund: %d %s", exceeds.Remaining, exceeds.Currency)), nil
				case errors.Is(err, refunds.ErrKeyReused):
					return http.StatusUnprocessableEntity, problemBody(http.StatusUnprocessableEntity, "Idempotency-Key was already used with a different request"), nil
				case err != nil:
					return 0, nil, err
				case rf.Status == "failed":
					return http.StatusConflict, problemBody(http.StatusConflict, "the payment provider refused the refund: "+rf.FailureReason), nil
				}
				body, err := json.Marshal(rf)
				return http.StatusAccepted, body, err
			})
		if err != nil {
			if !writeIdempotencyError(c, err) {
				serverError(c, log, err)
			}
			return
		}
		writeSaved(c, res)
	})
}

func parseRefund(raw []byte) (refunds.CreateInput, error) {
	var req refundRequest
	if len(bytes.TrimSpace(raw)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			return refunds.CreateInput{}, errors.New("request body must be valid JSON with only amount (integer, minor units) and reason")
		}
		if dec.More() {
			return refunds.CreateInput{}, errors.New("request body must contain a single JSON object")
		}
	}
	var in refunds.CreateInput
	if req.Amount != nil {
		if *req.Amount <= 0 {
			return refunds.CreateInput{}, errors.New("amount must be more than 0 (minor units)")
		}
		in.Amount = *req.Amount
	}
	in.Reason = refunds.Reasons[0]
	if req.Reason != nil {
		if !refunds.ValidReason(*req.Reason) {
			return refunds.CreateInput{}, errors.New("reason must be one of " + strings.Join(refunds.Reasons, ", "))
		}
		in.Reason = *req.Reason
	}
	return in, nil
}
