package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/idempotency"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
)

const maxBodyBytes = 64 << 10

// Orders is the order domain the handlers need.
type Orders interface {
	Get(ctx context.Context, id string) (orders.Order, error)
	Create(ctx context.Context, q db.DBTX, in orders.NewOrder) (orders.Order, error)
}

// Idempotent runs a handler once per (scope, key).
type Idempotent interface {
	Do(ctx context.Context, scope, key, hash string, h idempotency.Handler) (idempotency.Result, error)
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
		c.JSON(http.StatusOK, o)
	})

	r.POST("/orders", func(c *gin.Context) {
		key := c.GetHeader("Idempotency-Key")
		if _, err := uuid.Parse(key); err != nil || len(key) > 64 {
			writeProblem(c, http.StatusBadRequest, "Idempotency-Key header is required and must be a UUID")
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxBodyBytes))
		if err != nil {
			writeProblem(c, http.StatusBadRequest, "request body is unreadable or too large")
			return
		}
		in, err := parseCreateOrder(raw)
		if err != nil {
			writeProblem(c, http.StatusBadRequest, err.Error())
			return
		}

		sum := sha256.Sum256(append([]byte(c.Request.Method+"\n"+c.Request.URL.Path+"\n"), raw...))
		scope := "POST /orders:" + in.CustomerID
		res, err := d.Idem.Do(c.Request.Context(), scope, key, hex.EncodeToString(sum[:]),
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
		switch {
		case errors.Is(err, idempotency.ErrInProgress), errors.Is(err, idempotency.ErrLockLost):
			c.Header("Retry-After", "1")
			writeProblem(c, http.StatusConflict, "a request with this Idempotency-Key is still in progress; retry shortly")
		case errors.Is(err, idempotency.ErrMismatch):
			writeProblem(c, http.StatusUnprocessableEntity, "Idempotency-Key was already used with a different request")
		case err != nil:
			serverError(c, log, err)
		default:
			if res.Replayed {
				c.Header("Idempotent-Replayed", "true")
			}
			ct := "application/json"
			if res.Code >= 400 {
				ct = problemType
			}
			c.Data(res.Code, ct, res.Body)
		}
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

func serverError(c *gin.Context, log *slog.Logger, err error) {
	log.Error("request failed", "request_id", c.GetString("request_id"), "error", err)
	writeProblem(c, http.StatusInternalServerError, "")
}
