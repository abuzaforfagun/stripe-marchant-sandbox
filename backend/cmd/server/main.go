package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/config"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	apihttp "github.com/abuzaforfagun/stripe-marchant-sandbox/internal/http"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/idempotency"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/products"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/webhooks"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("fatal", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	idem := idempotency.NewStore(pool, cfg.IdempotencyLockTimeout)
	go idem.RunCleanup(ctx, time.Hour, 24*time.Hour, func(err error) { log.Error("idempotency cleanup", "error", err) })

	productsRepo := products.NewRepo(pool)
	ordersRepo := orders.NewRepo(pool, productsRepo)
	// Short Stripe timeout: /pay holds the order row lock while it calls Stripe.
	// The webhook handler also holds the order lock while it fetches the PaymentIntent.
	gateway := payments.NewStripeGateway(cfg.StripeSecretKey, 10*time.Second)
	paymentsSvc := payments.NewService(pool, ordersRepo, gateway)
	deps := apihttp.Deps{
		Products:             productsRepo,
		Orders:               ordersRepo,
		Payments:             paymentsSvc,
		Webhooks:             webhooks.NewProcessor(pool, cfg.StripeWebhookSecret, paymentsSvc),
		Idem:                 idem,
		StripePublishableKey: cfg.StripePublishableKey,
	}

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           apihttp.NewRouter(pool, cfg.AllowedOrigin, log, deps),
		ReadHeaderTimeout: 5 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", srv.Addr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		log.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
	return nil
}
