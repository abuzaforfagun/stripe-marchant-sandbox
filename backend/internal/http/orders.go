package http

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/disputes"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/refunds"
)

// Orders is the order domain the handlers need.
type Orders interface {
	Get(ctx context.Context, id string) (orders.Order, error)
	Create(ctx context.Context, q db.DBTX, in orders.NewOrder) (orders.Order, error)
}

// Disputes is the dispute domain as GET /orders/{id} needs it.
type Disputes interface {
	ForOrder(ctx context.Context, orderID string) (*disputes.Dispute, error)
}

// orderView is an order with its refunds and its latest dispute (plans/08). A dispute does not
// change the order's status; it is shown here instead. dispute is null when there is none.
type orderView struct {
	orders.Order
	RefundedAmount int64             `json:"refunded_amount"`
	Refunds        []refunds.Listed  `json:"refunds"`
	Dispute        *disputes.Dispute `json:"dispute"`
}

type createOrderRequest struct {
	CustomerID string `json:"customer_id"`
	Items      []struct {
		ProductID string `json:"product_id"`
		Quantity  int    `json:"quantity"`
	} `json:"items"`
}

func registerOrderRoutes(r *gin.Engine, d Deps, log *slog.Logger) {
	r.GET("/orders/:id", func(c *gin.Context) {
		id, err := uuid.Parse(c.Param("id"))
		if err != nil {
			writeProblem(c, http.StatusBadRequest, "order id must be a UUID")
			return
		}
		o, err := d.Orders.Get(c.Request.Context(), id.String())
		if errors.Is(err, orders.ErrNotFound) {
			writeProblem(c, http.StatusNotFound, "order not found")
			return
		}
		if err != nil {
			serverError(c, log, err)
			return
		}
		v := orderView{Order: o}
		if v.RefundedAmount, v.Refunds, err = d.Refunds.ForOrder(c.Request.Context(), o.ID); err != nil {
			serverError(c, log, err)
			return
		}
		if v.Dispute, err = d.Disputes.ForOrder(c.Request.Context(), o.ID); err != nil {
			serverError(c, log, err)
			return
		}
		c.JSON(http.StatusOK, v)
	})

	r.POST("/orders", func(c *gin.Context) {
		key, raw, hash, ok := readIdempotentRequest(c)
		if !ok {
			return
		}
		in, err := parseCreateOrder(raw)
		if err != nil {
			writeProblem(c, http.StatusBadRequest, err.Error())
			return
		}

		scope := "POST /orders:" + in.CustomerID
		res, err := d.Idem.Do(c.Request.Context(), scope, key, hash,
			func(ctx context.Context, tx *sql.Tx) (int, []byte, error) {
				o, err := d.Orders.Create(ctx, tx, in)
				var ve *orders.ValidationError
				if errors.As(err, &ve) {
					// Deterministic: saved and replayed like a success.
					return http.StatusBadRequest, problemBody(http.StatusBadRequest, ve.Detail), nil
				}
				if err != nil {
					return 0, nil, err
				}
				body, err := json.Marshal(o)
				return http.StatusCreated, body, err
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

func parseCreateOrder(raw []byte) (orders.NewOrder, error) {
	var req createOrderRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return orders.NewOrder{}, errors.New("request body must be valid JSON with only customer_id and items[{product_id, quantity}]")
	}
	if dec.More() {
		return orders.NewOrder{}, errors.New("request body must contain a single JSON object")
	}
	in := orders.NewOrder{CustomerID: req.CustomerID}
	for _, it := range req.Items {
		id, err := uuid.Parse(it.ProductID)
		if err != nil {
			return orders.NewOrder{}, errors.New("product_id " + strconv.Quote(it.ProductID) + " is not a valid UUID")
		}
		in.Items = append(in.Items, orders.NewItem{ProductID: id.String(), Quantity: it.Quantity})
	}
	if err := in.Validate(); err != nil {
		return orders.NewOrder{}, err
	}
	return in, nil
}
