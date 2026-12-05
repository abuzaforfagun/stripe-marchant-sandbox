// Package paymentstest provides a fake Stripe gateway for tests. Like Stripe, it returns the
// same PaymentIntent for a repeated idempotency key, and it can simulate a lost response.
package paymentstest

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

type Gateway struct {
	mu    sync.Mutex
	byKey map[string]payments.Intent
	byID  map[string]payments.Intent
	keys  []string

	// LoseNextResponse makes the next create succeed at "Stripe" but return an error to us,
	// as if the connection dropped after Stripe answered.
	LoseNextResponse bool
	// FailCreate, when set, makes every create fail without creating anything.
	FailCreate error
	// Delay is added to every create, to widen race windows in concurrency tests.
	Delay time.Duration
}

func New() *Gateway {
	return &Gateway{byKey: map[string]payments.Intent{}, byID: map[string]payments.Intent{}}
}

func (g *Gateway) CreatePaymentIntent(_ context.Context, in payments.CreateIntent) (payments.Intent, error) {
	time.Sleep(g.Delay)
	key := payments.IdempotencyKey(in.OrderID, in.Attempt)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.keys = append(g.keys, key)
	if g.FailCreate != nil {
		return payments.Intent{}, g.FailCreate
	}
	it, ok := g.byKey[key]
	if ok && (it.Amount != in.Amount || it.Currency != in.Currency) {
		// Stripe rejects a reused idempotency key with different parameters.
		return payments.Intent{}, fmt.Errorf("%w: idempotency key reused with different parameters", payments.ErrGateway)
	}
	if !ok {
		id := "pi_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		it = payments.Intent{
			ID:           id,
			ClientSecret: id + "_secret_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
			Status:       "requires_payment_method",
			Amount:       in.Amount,
			Currency:     in.Currency,
		}
		g.byKey[key] = it
		g.byID[id] = it
	}
	if g.LoseNextResponse {
		g.LoseNextResponse = false
		return payments.Intent{}, fmt.Errorf("%w: connection reset after request was sent", payments.ErrGateway)
	}
	return it, nil
}

func (g *Gateway) GetPaymentIntent(_ context.Context, id string) (payments.Intent, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	it, ok := g.byID[id]
	if !ok {
		return payments.Intent{}, fmt.Errorf("%w: no such payment intent %s", payments.ErrGateway, id)
	}
	return it, nil
}

// Created is the number of distinct PaymentIntents that exist at "Stripe".
func (g *Gateway) Created() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.byID)
}

// Keys returns the idempotency key of every create call, in order.
func (g *Gateway) Keys() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.keys...)
}
