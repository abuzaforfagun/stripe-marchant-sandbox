package logctx_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/logctx"
)

func TestHandlerAddsContextAttributes(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(logctx.NewHandler(slog.NewJSONHandler(&buf, nil)))

	ctx := logctx.With(context.Background(), "request_id", "r1")
	ctx = logctx.With(ctx, "order_id", "o1", "request_id", "r2") // a key given again shadows the first
	log.InfoContext(ctx, "hello", "extra", 1)

	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	if line["request_id"] != "r2" || line["order_id"] != "o1" || line["msg"] != "hello" || line["extra"] != 1.0 {
		t.Fatalf("got %v", line)
	}
	if logctx.Value(ctx, "order_id") != "o1" || logctx.Value(ctx, "missing") != "" {
		t.Fatal("Value")
	}
}

func TestHandlerWithoutContextAttributes(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(logctx.NewHandler(slog.NewJSONHandler(&buf, nil))).With("svc", "x")
	log.Info("plain") // no context: nothing added, nothing breaks

	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	if line["svc"] != "x" || line["request_id"] != nil {
		t.Fatalf("got %v", line)
	}
}

func TestWithDoesNotChangeParentContext(t *testing.T) {
	parent := logctx.With(context.Background(), "a", "1")
	_ = logctx.With(parent, "b", "2")
	if logctx.Value(parent, "b") != "" {
		t.Fatal("parent context changed")
	}
}
