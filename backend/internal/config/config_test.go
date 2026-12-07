package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/config"
)

func TestLoadStripeKeysTestModeOnly(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("ALLOWED_ORIGIN", "http://localhost:5173")
	t.Setenv("STRIPE_WEBHOOK_SECRET", "whsec_abc")
	for _, tc := range []struct {
		name, secret, publishable, wantErr string
	}{
		{"ok secret key", "sk_test_abc", "pk_test_abc", ""},
		{"ok restricted key", "rk_test_abc", "pk_test_abc", ""},
		{"missing secret", "", "pk_test_abc", "STRIPE_SECRET_KEY"},
		{"live secret", "sk_live_abc", "pk_test_abc", "STRIPE_SECRET_KEY"},
		{"missing publishable", "sk_test_abc", "", "STRIPE_PUBLISHABLE_KEY"},
		{"live publishable", "sk_test_abc", "pk_live_abc", "STRIPE_PUBLISHABLE_KEY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STRIPE_SECRET_KEY", tc.secret)
			t.Setenv("STRIPE_PUBLISHABLE_KEY", tc.publishable)
			cfg, err := config.Load()
			if tc.wantErr == "" {
				if err != nil || cfg.StripeSecretKey != tc.secret || cfg.StripePublishableKey != tc.publishable {
					t.Fatalf("want keys loaded, got %+v, %v", cfg, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error about %s, got %v", tc.wantErr, err)
			}
			if strings.Contains(err.Error(), tc.secret) && tc.secret != "" {
				t.Fatal("error message must not echo the key")
			}
		})
	}
}

func TestLoadRequiresWebhookSecret(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("ALLOWED_ORIGIN", "http://localhost:5173")
	t.Setenv("STRIPE_SECRET_KEY", "sk_test_abc")
	t.Setenv("STRIPE_PUBLISHABLE_KEY", "pk_test_abc")
	for _, tc := range []struct{ name, secret, wantErr string }{
		{"ok", "whsec_abc", ""},
		{"missing", "", "STRIPE_WEBHOOK_SECRET"},
		{"wrong kind", "sk_test_abc", "STRIPE_WEBHOOK_SECRET"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STRIPE_WEBHOOK_SECRET", tc.secret)
			cfg, err := config.Load()
			if tc.wantErr == "" {
				if err != nil || cfg.StripeWebhookSecret != tc.secret {
					t.Fatalf("want secret loaded, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error about %s, got %v", tc.wantErr, err)
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Fatal("error message must not echo the secret")
			}
		})
	}
}

func TestLoadReconcileSettings(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("ALLOWED_ORIGIN", "http://localhost:5173")
	t.Setenv("STRIPE_SECRET_KEY", "sk_test_abc")
	t.Setenv("STRIPE_PUBLISHABLE_KEY", "pk_test_abc")
	t.Setenv("STRIPE_WEBHOOK_SECRET", "whsec_abc")

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ReconcileInterval != 10*time.Minute || cfg.ReconcileStuckAfter != 15*time.Minute ||
		cfg.ReconcileEventLookback != 72*time.Hour || cfg.OrderExpiry != 24*time.Hour {
		t.Fatalf("defaults: %+v", cfg)
	}

	t.Setenv("RECONCILE_INTERVAL", "0")
	if cfg, err := config.Load(); err != nil || cfg.ReconcileInterval != 0 {
		t.Fatalf("RECONCILE_INTERVAL=0 should turn the job off: %v %v", cfg.ReconcileInterval, err)
	}
	for key, bad := range map[string]string{
		"RECONCILE_INTERVAL":       "-1m",
		"RECONCILE_STUCK_AFTER":    "0",
		"RECONCILE_EVENT_LOOKBACK": "800h",
		"ORDER_EXPIRY":             "soon",
	} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, bad)
			if _, err := config.Load(); err == nil {
				t.Fatalf("%s=%s accepted", key, bad)
			}
		})
	}
}
