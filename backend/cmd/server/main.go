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
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/disputes"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/fulfilment"
	apihttp "github.com/abuzaforfagun/stripe-marchant-sandbox/internal/http"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/idempotency"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/logctx"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/metrics"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/outbox"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/products"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/reconcile"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/refunds"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/webhooks"
)

func main() {
	// logctx adds the request, order and event ids carried in a context to every ...Context line.
	log := slog.New(logctx.NewHandler(slog.NewJSONHandler(os.Stdout, nil)))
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

	// Metrics only watch (plans/10b): the decorators below return their inner results unchanged.
	m := metrics.New(pool)

	idem := idempotency.NewStore(pool, cfg.IdempotencyLockTimeout)
	go idem.RunCleanup(ctx, time.Hour, 24*time.Hour, func(err error) { log.Error("idempotency cleanup", "error", err) })

	productsRepo := products.NewRepo(pool)
	ordersRepo := orders.NewRepo(pool, productsRepo)
	// Short Stripe timeout: /pay holds the order row lock while it calls Stripe.
	// The webhook handler also holds the order lock while it fetches the PaymentIntent.
	gateway := m.WrapGateway(payments.NewStripeGateway(cfg.StripeSecretKey, 10*time.Second))
	ledgerRepo := ledger.NewRepo(pool)
	paymentsSvc := payments.NewService(pool, ordersRepo, gateway, ledgerRepo, outbox.NewStore())
	refundsSvc := refunds.NewService(pool, ordersRepo, gateway, ledgerRepo, log)
	disputesSvc := disputes.NewService(pool, ordersRepo, gateway, ledgerRepo)

	// The outbox worker fulfils paid orders after their transaction commits. On shutdown it
	// stops with ctx; a message in progress rolls back and stays pending.
	worker := outbox.NewWorker(pool, map[string]outbox.Handler{
		outbox.TopicOrderPaid: fulfilment.NewHandler(fulfilment.LogEmailSender{Log: log}, log),
	}, outbox.Config{OnTick: func() { m.Tick(metrics.WorkerOutbox) }}, log)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		log.Info("outbox worker started")
		worker.Run(ctx)
	}()
	// The refund sweeper finishes refunds whose Stripe answer was lost (plans/08).
	sweeperDone := make(chan struct{})
	go func() {
		defer close(sweeperDone)
		log.Info("refund sweeper started")
		refundsSvc.RunSweeper(ctx, time.Minute, func() { m.Tick(metrics.WorkerRefundSweeper) })
	}()
	processor := webhooks.NewProcessor(pool, cfg.StripeWebhookSecret, paymentsSvc, refundsSvc, disputesSvc)
	// Reconciliation heals drift from lost webhooks (plans/09). RECONCILE_INTERVAL=0 turns it off.
	reconcileDone := make(chan struct{})
	go func() {
		defer close(reconcileDone)
		if cfg.ReconcileInterval == 0 {
			log.Info("reconciliation off")
			return
		}
		rec := reconcile.NewService(pool, reconcile.Deps{
			Orders: ordersRepo, Payments: paymentsSvc, Refunds: refundsSvc, Disputes: disputesSvc,
			Events: processor, Gateway: gateway, Ledger: ledgerRepo,
		}, reconcile.Config{
			StuckAfter: cfg.ReconcileStuckAfter, EventLookback: cfg.ReconcileEventLookback, OrderExpiry: cfg.OrderExpiry,
			OnRun: m.ObserveReconcile,
		}, log)
		log.Info("reconciliation started", "every", cfg.ReconcileInterval.String())
		rec.RunLoop(ctx, cfg.ReconcileInterval)
	}()
	defer func() {
		stop()
		<-workerDone
		<-sweeperDone
		<-reconcileDone
	}()
	deps := apihttp.Deps{
		Products:             productsRepo,
		Orders:               ordersRepo,
		Payments:             paymentsSvc,
		Refunds:              refundsSvc,
		Disputes:             disputesSvc,
		Webhooks:             m.WrapWebhooks(processor),
		Idem:                 m.WrapIdempotency(idem),
		StripePublishableKey: cfg.StripePublishableKey,
		Requests:             m,
	}

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           apihttp.NewRouter(pool, cfg.AllowedOrigin, log, deps),
		ReadHeaderTimeout: 5 * time.Second,
	}
	errCh := make(chan error, 2)
	go func() {
		log.Info("listening", "addr", srv.Addr)
		errCh <- srv.ListenAndServe()
	}()
	// /metrics has its own listener, outside the API router and its CORS, and is not published
	// to the host by default. METRICS_ADDR empty turns it off.
	metricsSrv := &http.Server{Addr: cfg.MetricsAddr, Handler: metricsMux(m), ReadHeaderTimeout: 5 * time.Second}
	if cfg.MetricsAddr != "" {
		go func() {
			log.Info("metrics listening", "addr", metricsSrv.Addr)
			errCh <- metricsSrv.ListenAndServe()
		}()
	}

	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		log.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = metricsSrv.Shutdown(shutdownCtx) // never started when METRICS_ADDR is empty: a no-op
		return srv.Shutdown(shutdownCtx)
	}
	return nil
}

func metricsMux(m *metrics.Metrics) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", m.Handler())
	return mux
}
