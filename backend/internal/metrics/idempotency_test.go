package metrics_test

import (
	"context"
	"errors"
	"testing"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/idempotency"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/metrics"
)

func TestIdempotencyCountsEachResult(t *testing.T) {
	for _, tc := range []struct {
		name   string
		res    idempotency.Result
		err    error
		result string
	}{
		{"new", idempotency.Result{Code: 201}, nil, "new"},
		{"replayed", idempotency.Result{Code: 201, Replayed: true}, nil, "replayed"},
		{"conflict", idempotency.Result{}, idempotency.ErrMismatch, "conflict"},
		{"in progress", idempotency.Result{}, idempotency.ErrInProgress, "in_progress"},
		{"lock lost", idempotency.Result{}, idempotency.ErrLockLost, "in_progress"},
		{"error", idempotency.Result{}, errors.New("db down"), "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := metrics.New(nil)
			res, err := m.WrapIdempotency(stubIdem{res: tc.res, err: tc.err}).Do(context.Background(), "s", "k", "h", nil)
			if err != tc.err || res.Code != tc.res.Code || res.Replayed != tc.res.Replayed { //nolint:errorlint // same value
				t.Fatalf("result or error changed: %+v, %v", res, err)
			}
			if got := value(t, m, "idempotency_requests_total", "result", tc.result); got != 1 {
				t.Fatalf("idempotency_requests_total = %v", got)
			}
		})
	}
}
