//go:build stripe

package stripetest

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

func (e *env) refund(pi payments.Intent, amount int64) (payments.Refund, error) {
	return e.gw.CreateRefund(e.ctx, payments.CreateRefund{
		RefundID:        uuid.NewString(),
		OrderID:         uuid.NewString(),
		PaymentIntentID: pi.ID,
		Amount:          amount,
		Reason:          "requested_by_customer",
	})
}

// Our own cap should stop an over-refund first; this pins down that Stripe refuses it too, with
// a 4xx that becomes a *RejectedError (the only error that may mark a refund failed).
func TestRefundOverTheAmountIsRejected(t *testing.T) {
	e := newEnv(t)
	pi := e.paidIntent(t, 1000)

	var rej *payments.RejectedError
	if _, err := e.refund(pi, 1500); !errors.As(err, &rej) {
		t.Fatalf("refund above the paid amount: want a rejection, got %v", err)
	}

	if r, err := e.refund(pi, 400); err != nil || r.Amount != 400 {
		t.Fatalf("partial refund: %+v (%v)", r, err)
	}
	if r, err := e.refund(pi, 600); err != nil || r.Amount != 600 {
		t.Fatalf("refund of the rest: %+v (%v)", r, err)
	}
	if _, err := e.refund(pi, 1); !errors.As(err, &rej) {
		t.Fatalf("refund of an already refunded payment: want a rejection, got %v", err)
	}
}

// Stripe keeps idempotency keys for 24 hours. After that, a retried refund must first look for
// the refund at Stripe by metadata.refund_id; this proves the lookup works.
func TestRefundIsFoundAgainByMetadata(t *testing.T) {
	e := newEnv(t)
	pi := e.paidIntent(t, 3000)
	refundID := uuid.NewString()

	req := payments.CreateRefund{
		RefundID: refundID, OrderID: uuid.NewString(), PaymentIntentID: pi.ID, Amount: 1000, Reason: "requested_by_customer",
	}
	created, err := e.gw.CreateRefund(e.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if created.RefundID != refundID {
		t.Fatalf("created refund must carry metadata.refund_id, got %+v", created)
	}

	list, err := e.gw.ListRefunds(e.ctx, pi.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, r := range list {
		if r.RefundID == refundID && r.ID == created.ID {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("want the refund found once by metadata.refund_id, found %d in %+v", found, list)
	}

	// The identical request again (same key): the same refund, not a second one.
	again, err := e.gw.CreateRefund(e.ctx, req)
	if err != nil || again.ID != created.ID {
		t.Fatalf("same refund key: want %s, got %+v (%v)", created.ID, again, err)
	}
}
