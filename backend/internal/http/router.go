// Package http wires the gin router, middleware and handlers.
package http

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/logctx"
)

// Pinger is satisfied by *sql.DB.
type Pinger interface {
	PingContext(ctx context.Context) error
}

// RequestObserver records one finished request (metrics.Metrics). route is the route template,
// such as /orders/:id/pay, never the raw path.
type RequestObserver interface {
	ObserveRequest(route, method string, status int, d time.Duration)
}

type Deps struct {
	Products Products
	Orders   Orders
	Payments Payments
	Refunds  Refunds
	Disputes Disputes
	Webhooks Webhooks
	Idem     Idempotent
	// StripePublishableKey is returned by /pay so the browser can load Stripe.js.
	StripePublishableKey string
	// Requests, if set, is told about every request (plans/10b).
	Requests RequestObserver
}

func NewRouter(db Pinger, allowedOrigin string, log *slog.Logger, deps Deps) *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(logContext(), accessLog(log), observeRequests(deps.Requests), recoverer(log))
	r.Use(cors.New(cors.Config{
		AllowOrigins: []string{allowedOrigin},
		AllowMethods: []string{"GET", "POST", "OPTIONS"},
		AllowHeaders: []string{"Content-Type", "Idempotency-Key", "X-Request-ID"},
		MaxAge:       12 * time.Hour,
	}))

	// Liveness: the process is up.
	r.GET("/healthz", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"status": "ok"}) })
	// Readiness: dependencies (the database) are reachable.
	r.GET("/readyz", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()
		if err := db.PingContext(ctx); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unavailable"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ready"})
	})
	registerProductRoutes(r, deps, log)
	registerOrderRoutes(r, deps, log)
	registerPaymentRoutes(r, deps, log)
	registerRefundRoutes(r, deps, log)
	registerWebhookRoutes(r, deps, log)
	return r
}

// logContext sets the request id (X-Request-ID, generated if absent) and, on /orders/:id routes,
// the order id in the request's context, so every line logged with that context carries them,
// down to the domain packages (internal/logctx).
func logContext() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.GetHeader("X-Request-ID")
		if id == "" || len(id) > 64 {
			id = uuid.NewString()
		}
		c.Set("request_id", id)
		c.Header("X-Request-ID", id)
		ctx := logctx.With(c.Request.Context(), "request_id", id)
		if orderID, err := uuid.Parse(c.Param("id")); err == nil && strings.HasPrefix(c.FullPath(), "/orders/") {
			ctx = logctx.With(ctx, "order_id", orderID.String())
		}
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

func accessLog(log *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		log.InfoContext(c.Request.Context(), "request",
			"method", c.Request.Method,
			"path", c.Request.URL.Path,
			"status", c.Writer.Status(),
			"duration_ms", time.Since(start).Milliseconds())
	}
}

// observeRequests reports each request to obs, labelled by its route template. A nil obs
// records nothing.
func observeRequests(obs RequestObserver) gin.HandlerFunc {
	return func(c *gin.Context) {
		if obs == nil {
			c.Next()
			return
		}
		start := time.Now()
		c.Next()
		obs.ObserveRequest(c.FullPath(), c.Request.Method, c.Writer.Status(), time.Since(start))
	}
}

func recoverer(log *slog.Logger) gin.HandlerFunc {
	return gin.CustomRecovery(func(c *gin.Context, err any) {
		log.ErrorContext(c.Request.Context(), "panic", "error", err)
		writeProblem(c, http.StatusInternalServerError, "")
	})
}
