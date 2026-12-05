// Package config loads application settings from the environment.
package config

import (
	"fmt"
	"os"
	"time"
)

type Config struct {
	DatabaseURL   string
	Port          string
	AllowedOrigin string
	// IdempotencyLockTimeout is how long an unfinished idempotency claim is respected.
	IdempotencyLockTimeout time.Duration
}

// Load reads configuration from environment variables and fails fast
// when a required value is missing.
func Load() (Config, error) {
	cfg := Config{
		DatabaseURL:   os.Getenv("DATABASE_URL"),
		Port:          getenv("PORT", "8080"),
		AllowedOrigin: os.Getenv("ALLOWED_ORIGIN"),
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
	return cfg, nil
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
