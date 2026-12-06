package paymentstest

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

// refundBehaviour controls the next refund creates. See SetRefundCreate.
type refundBehaviour struct {
	status       string
	rejectCode   string
	loseResponse bool
	unknownErr   bool
}

// RefundCreate configures CreateRefund.
type RefundCreate struct {
	// Status is the status a new refund starts in. Default succeeded, as card refunds in test mode.
	Status string
	// RejectCode makes every create fail with a *payments.RejectedError carrying this code,
	// creating nothing (e.g. charge_already_refunded).
	RejectCode string
	// LoseResponse makes the next create succeed at "Stripe" but return a timeout to us. One-shot.
	LoseResponse bool
	// Unknown makes every create fail with a timeout, creating nothing.
	Unknown bool
}

// SetRefundCreate changes how CreateRefund behaves from now on.
func (g *Gateway) SetRefundCreate(c RefundCreate) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refundCreate = refundBehaviour{status: c.Status, rejectCode: c.RejectCode, loseResponse: c.LoseResponse, unknownErr: c.Unknown}
}

func (g *Gateway) CreateRefund(_ context.Context, in payments.CreateRefund) (payments.Refund, error) {
	key := payments.RefundIdempotencyKey(in.RefundID)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refundKeys = append(g.refundKeys, key)
	b := &g.refundCreate
	if b.unknownErr {
		return payments.Refund{}, fmt.Errorf("%w: create refund: request timed out", payments.ErrGateway)
	}
	if b.rejectCode != "" {
		return payments.Refund{}, &payments.RejectedError{Op: "create refund", Code: b.rejectCode, Msg: "rejected by fake"}
	}
	if id, ok := g.refundByKey[key]; ok {
		r := g.refunds[id]
		if r.Amount != in.Amount || r.PaymentIntentID != in.PaymentIntentID {
			return payments.Refund{}, fmt.Errorf("%w: idempotency key reused with different parameters", payments.ErrGateway)
		}
		return g.respond(r)
	}
	pi, ok := g.byID[in.PaymentIntentID]
	if !ok {
		return payments.Refund{}, &payments.RejectedError{Op: "create refund", Code: "resource_missing", Msg: "no such payment intent"}
	}
	if pi.Status != "succeeded" {
		return payments.Refund{}, &payments.RejectedError{Op: "create refund", Code: "charge_not_refundable", Msg: "payment not succeeded"}
	}
	if g.activeRefunded(pi.ID)+in.Amount > pi.Amount {
		return payments.Refund{}, &payments.RejectedError{Op: "create refund", Code: "charge_already_refunded", Msg: "amount exceeds what is left"}
	}
	status := b.status
	if status == "" {
		status = "succeeded"
	}
	r := payments.Refund{
		ID: newID("re_"), PaymentIntentID: pi.ID, Amount: in.Amount, Currency: pi.Currency,
		Status: status, Reason: in.Reason, RefundID: in.RefundID,
	}
	g.storeRefund(r)
	g.refundByKey[key] = r.ID
	return g.respond(r)
}

// respond returns r, or loses the response if asked to. The caller holds g.mu.
func (g *Gateway) respond(r payments.Refund) (payments.Refund, error) {
	if g.refundCreate.loseResponse {
		g.refundCreate.loseResponse = false
		return payments.Refund{}, fmt.Errorf("%w: create refund: timeout after request was sent", payments.ErrGateway)
	}
	return r, nil
}

func (g *Gateway) activeRefunded(piID string) int64 {
	var sum int64
	for _, r := range g.refunds {
		if r.PaymentIntentID == piID && r.Status != "failed" && r.Status != "canceled" {
			sum += r.Amount
		}
	}
	return sum
}

func (g *Gateway) storeRefund(r payments.Refund) {
	if _, ok := g.refunds[r.ID]; !ok {
		g.refundOrder = append(g.refundOrder, r.ID)
	}
	g.refunds[r.ID] = r
}

func (g *Gateway) GetRefund(_ context.Context, id string) (payments.Refund, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failGet != nil {
		return payments.Refund{}, g.failGet
	}
	r, ok := g.refunds[id]
	if !ok {
		return payments.Refund{}, &payments.RejectedError{Op: "retrieve refund", Code: "resource_missing", Msg: "no such refund " + id}
	}
	return r, nil
}

func (g *Gateway) ListRefunds(_ context.Context, piID string) ([]payments.Refund, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failGet != nil {
		return nil, g.failGet
	}
	var out []payments.Refund
	for _, id := range g.refundOrder {
		if r := g.refunds[id]; r.PaymentIntentID == piID {
			out = append(out, r)
		}
	}
	return out, nil
}

// AddRefund makes a refund at "Stripe" without our API, as the Dashboard would (no metadata).
func (g *Gateway) AddRefund(piID string, amount int64, status string) payments.Refund {
	g.mu.Lock()
	defer g.mu.Unlock()
	pi, ok := g.byID[piID]
	if !ok {
		panic("paymentstest: no such payment intent " + piID)
	}
	r := payments.Refund{ID: newID("re_"), PaymentIntentID: piID, Amount: amount, Currency: pi.Currency, Status: status, Reason: "requested_by_customer"}
	g.storeRefund(r)
	return r
}

// SetRefundStatus changes a refund at "Stripe", e.g. a succeeded refund failing later.
func (g *Gateway) SetRefundStatus(id, status, failureReason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.refunds[id]
	if !ok {
		panic("paymentstest: no such refund " + id)
	}
	r.Status, r.FailureReason = status, failureReason
	g.refunds[id] = r
}

// ExpireRefundKeys forgets every refund idempotency key, as Stripe does after 24 hours.
func (g *Gateway) ExpireRefundKeys() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refundByKey = map[string]string{}
}

// Refunds returns every refund of a PaymentIntent at "Stripe", in creation order.
func (g *Gateway) Refunds(piID string) []payments.Refund {
	out, _ := g.ListRefunds(context.Background(), piID)
	return out
}

// RefundKeys returns the idempotency key of every refund create call, in order.
func (g *Gateway) RefundKeys() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.refundKeys...)
}

// SetDispute creates or replaces a dispute at "Stripe".
func (g *Gateway) SetDispute(d payments.Dispute) {
	g.mu.Lock()
	defer g.mu.Unlock()
	d.BalanceTransactions = append([]payments.BalanceTransaction(nil), d.BalanceTransactions...)
	g.disputes[d.ID] = d
}

func (g *Gateway) GetDispute(_ context.Context, id string) (payments.Dispute, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failGet != nil {
		return payments.Dispute{}, g.failGet
	}
	d, ok := g.disputes[id]
	if !ok {
		return payments.Dispute{}, &payments.RejectedError{Op: "retrieve dispute", Code: "resource_missing", Msg: "no such dispute " + id}
	}
	d.BalanceTransactions = append([]payments.BalanceTransaction(nil), d.BalanceTransactions...)
	return d, nil
}

// NewID returns a fresh Stripe-style id with the given prefix (e.g. "du_", "txn_").
func NewID(prefix string) string { return newID(prefix) }

func newID(prefix string) string { return prefix + strings.ReplaceAll(uuid.NewString(), "-", "") }
