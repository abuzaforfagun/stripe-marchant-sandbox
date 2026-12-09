// Command reconcile runs one reconciliation pass (plans/09) and prints its report as JSON.
// `make reconcile` runs it inside the backend container. Exit code: 0 = clean, 1 = the run
// failed (or another run is in progress), 2 = the report found problems.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/config"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/disputes"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/logctx"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/outbox"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/products"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/reconcile"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/refunds"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/webhooks"
)

func main() {
	// Logs go to stderr so stdout holds only the report.
	log := slog.New(logctx.NewHandler(slog.NewJSONHandler(os.Stderr, nil)))
	os.Exit(run(log))
}

func run(log *slog.Logger) int {
	cfg, err := config.Load()
	if err != nil {
		log.Error("config", "error", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Error("database", "error", err)
		return 1
	}
	defer pool.Close()

	// The same services cmd/server wires, so a manual run uses exactly the webhook code paths.
	ordersRepo := orders.NewRepo(pool, products.NewRepo(pool))
	gateway := payments.NewStripeGateway(cfg.StripeSecretKey, 10*time.Second)
	ledgerRepo := ledger.NewRepo(pool)
	paymentsSvc := payments.NewService(pool, ordersRepo, gateway, ledgerRepo, outbox.NewStore())
	refundsSvc := refunds.NewService(pool, ordersRepo, gateway, ledgerRepo, log)
	disputesSvc := disputes.NewService(pool, ordersRepo, gateway, ledgerRepo)
	rec := reconcile.NewService(pool, reconcile.Deps{
		Orders:   ordersRepo,
		Payments: paymentsSvc,
		Refunds:  refundsSvc,
		Disputes: disputesSvc,
		Events:   webhooks.NewProcessor(pool, cfg.StripeWebhookSecret, paymentsSvc, refundsSvc, disputesSvc),
		Gateway:  gateway,
		Ledger:   ledgerRepo,
	}, reconcile.Config{
		StuckAfter:    cfg.ReconcileStuckAfter,
		EventLookback: cfg.ReconcileEventLookback,
		OrderExpiry:   cfg.OrderExpiry,
	}, log)

	report, runErr := rec.RunAndLog(ctx)
	if errors.Is(runErr, reconcile.ErrAlreadyRunning) {
		return 1
	}
	// A failed step still leaves the other steps' results, so the report is printed either way.
	out := json.NewEncoder(os.Stdout)
	out.SetIndent("", "  ")
	if err := out.Encode(report); err != nil || runErr != nil {
		return 1
	}
	if report.HasProblems() {
		return 2
	}
	return 0
}
