// Package paymentstest provides a fake Stripe gateway for tests. Like Stripe, it returns the
// same PaymentIntent or refund for a repeated idempotency key, and it can simulate a lost
// response. Refunds and disputes live in refunds.go.
package paymentstest

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/stripe/stripe-go/v87"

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
	Delay   time.Duration
	failGet error

	refunds      map[string]payments.Refund // by id
	refundOrder  []string                   // ids in creation order
	refundByKey  map[string]string          // idempotency key -> refund id
	refundKeys   []string
	refundCreate refundBehaviour
	disputes     map[string]payments.Dispute

	intentOrder []string // PaymentIntent ids in creation order
	cancelKeys  []string
	failCancel  error
	events      []stripe.Event
}

func New() *Gateway {
	return &Gateway{
		byKey: map[string]payments.Intent{}, byID: map[string]payments.Intent{},
		refunds: map[string]payments.Refund{}, refundByKey: map[string]string{},
		disputes: map[string]payments.Dispute{},
	}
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
			OrderID:      in.OrderID,
		}
		g.byKey[key] = it
		g.byID[id] = it
		g.intentOrder = append(g.intentOrder, id)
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
	if g.failGet != nil {
		return payments.Intent{}, g.failGet
	}
	it, ok := g.byID[id]
	if !ok {
		return payments.Intent{}, fmt.Errorf("%w: no such payment intent %s", payments.ErrGateway, id)
	}
	return it, nil
}

// SetStatus changes a PaymentIntent at "Stripe", as a customer confirming or Stripe declining
// would. lastError is the last_payment_error message ("" for none).
func (g *Gateway) SetStatus(id, status, lastError string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.setStatusLocked(id, status, lastError)
}

// setStatusLocked is SetStatus for a caller that holds g.mu.
func (g *Gateway) setStatusLocked(id, status, lastError string) {
	it, ok := g.byID[id]
	if !ok {
		panic("paymentstest: no such payment intent " + id)
	}
	it.Status, it.LastError = status, lastError
	g.byID[id] = it
	for k, v := range g.byKey {
		if v.ID == id {
			g.byKey[k] = it
		}
	}
}

// SetAmount changes a PaymentIntent's amount at "Stripe", so it no longer matches our payment row.
func (g *Gateway) SetAmount(id string, amount int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	it := g.byID[id]
	it.Amount = amount
	g.byID[id] = it
}

// SetFailGet makes every retrieve fail with err until it is called with nil.
func (g *Gateway) SetFailGet(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failGet = err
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
