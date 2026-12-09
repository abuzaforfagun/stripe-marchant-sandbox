// Package config loads application settings from the environment.
package config

import (
	"fmt"
	"os"
	"strings"
	"time"
)

type Config struct {
	DatabaseURL   string
	Port          string
	AllowedOrigin string
	// IdempotencyLockTimeout is how long an unfinished idempotency claim is respected.
	IdempotencyLockTimeout time.Duration
	// Stripe test-mode keys. Live keys are refused.
	StripeSecretKey      string
	StripePublishableKey string
	// StripeWebhookSecret (whsec_...) verifies the Stripe-Signature header on webhooks.
	StripeWebhookSecret string

	// Reconciliation (plans/09). ReconcileInterval 0 turns the server's job off.
	ReconcileInterval      time.Duration
	ReconcileStuckAfter    time.Duration
	ReconcileEventLookback time.Duration
	OrderExpiry            time.Duration

	// MetricsAddr is where /metrics listens (plans/10b), separate from the API. Empty turns
	// the listener off.
	MetricsAddr string
}

// Load reads configuration from environment variables and fails fast
// when a required value is missing.
func Load() (Config, error) {
	cfg := Config{
		DatabaseURL:   os.Getenv("DATABASE_URL"),
		Port:          getenv("PORT", "8080"),
		AllowedOrigin: os.Getenv("ALLOWED_ORIGIN"),

		StripeSecretKey:      os.Getenv("STRIPE_SECRET_KEY"),
		StripePublishableKey: os.Getenv("STRIPE_PUBLISHABLE_KEY"),
		StripeWebhookSecret:  os.Getenv("STRIPE_WEBHOOK_SECRET"),
	}
	// Unset means the default; set to empty (METRICS_ADDR=) turns metrics off.
	if v, ok := os.LookupEnv("METRICS_ADDR"); ok {
		cfg.MetricsAddr = v
	} else {
		cfg.MetricsAddr = ":2112"
	}
	if cfg.DatabaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL is required")
	}
	if cfg.AllowedOrigin == "" {
		return Config{}, fmt.Errorf("ALLOWED_ORIGIN is required")
	}
	d, err := time.ParseDuration(getenv("IDEMPOTENCY_LOCK_TIMEOUT", "60s"))
	if err != nil || d <= 0 {
		return Config{}, fmt.Errorf("IDEMPOTENCY_LOCK_TIMEOUT must be a positive duration like 60s")
	}
	cfg.IdempotencyLockTimeout = d
	if cfg.ReconcileInterval, err = duration("RECONCILE_INTERVAL", "10m", true); err != nil {
		return Config{}, err
	}
	if cfg.ReconcileStuckAfter, err = duration("RECONCILE_STUCK_AFTER", "15m", false); err != nil {
		return Config{}, err
	}
	if cfg.ReconcileEventLookback, err = duration("RECONCILE_EVENT_LOOKBACK", "72h", false); err != nil {
		return Config{}, err
	}
	if cfg.ReconcileEventLookback > 30*24*time.Hour {
		return Config{}, fmt.Errorf("RECONCILE_EVENT_LOOKBACK must be at most 720h: Stripe keeps events for 30 days")
	}
	if cfg.OrderExpiry, err = duration("ORDER_EXPIRY", "24h", false); err != nil {
		return Config{}, err
	}
	// Test mode only: a secret (sk_) or restricted (rk_) test key, and a test publishable key.
	if !strings.HasPrefix(cfg.StripeSecretKey, "sk_test_") && !strings.HasPrefix(cfg.StripeSecretKey, "rk_test_") {
		return Config{}, fmt.Errorf("STRIPE_SECRET_KEY is required and must be a test-mode key (sk_test_ or rk_test_)")
	}
	if !strings.HasPrefix(cfg.StripePublishableKey, "pk_test_") {
		return Config{}, fmt.Errorf("STRIPE_PUBLISHABLE_KEY is required and must be a test-mode key (pk_test_)")
	}
	if !strings.HasPrefix(cfg.StripeWebhookSecret, "whsec_") {
		return Config{}, fmt.Errorf("STRIPE_WEBHOOK_SECRET is required (whsec_...; printed by `stripe listen`)")
	}
	return cfg, nil
}

// duration reads a duration env var such as 10m. It must be positive, or zero if allowZero.
func duration(key, def string, allowZero bool) (time.Duration, error) {
	d, err := time.ParseDuration(getenv(key, def))
	if err != nil || d < 0 || (d == 0 && !allowZero) {
		return 0, fmt.Errorf("%s must be a positive duration like %s", key, def)
	}
	return d, nil
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
