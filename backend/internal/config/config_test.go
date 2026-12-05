package config_test

import (
	"strings"
	"testing"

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
