// Command migrate applies all pending schema migrations and exits.
// It runs as a one-shot container before the API starts.
package main

import (
	"log/slog"
	"os"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	url := os.Getenv("MIGRATE_DATABASE_URL")
	if url == "" {
		log.Error("MIGRATE_DATABASE_URL is required")
		os.Exit(1)
	}
	if err := db.Migrate(url); err != nil {
		log.Error("migration failed", "error", err)
		os.Exit(1)
	}
	log.Info("migrations applied")
}
