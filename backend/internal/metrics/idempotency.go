package metrics

import (
	"context"
	"errors"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/idempotency"
)

// Idempotent is the idempotency store as the HTTP layer calls it (idempotency.Store).
type Idempotent interface {
	Do(ctx context.Context, scope, key, hash string, h idempotency.Handler) (idempotency.Result, error)
}

// Idempotency counts Idempotency-Key results: new, replayed, conflict (same key, different
// request), in_progress (same key still running) and error.
type Idempotency struct {
	inner Idempotent
	m     *Metrics
}

// WrapIdempotency returns s with metrics.
func (m *Metrics) WrapIdempotency(s Idempotent) *Idempotency { return &Idempotency{inner: s, m: m} }

func (i *Idempotency) Do(ctx context.Context, scope, key, hash string, h idempotency.Handler) (idempotency.Result, error) {
	res, err := i.inner.Do(ctx, scope, key, hash, h)
	result := "new"
	switch {
	case errors.Is(err, idempotency.ErrMismatch):
		result = "conflict"
	case errors.Is(err, idempotency.ErrInProgress), errors.Is(err, idempotency.ErrLockLost):
		result = "in_progress"
	case err != nil:
		result = "error"
	case res.Replayed:
		result = "replayed"
	}
	i.m.idempotency.WithLabelValues(result).Inc()
	return res, err
}
