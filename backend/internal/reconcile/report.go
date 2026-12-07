package reconcile

import (
	"context"
	"database/sql"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/outbox"
)

// Step 5: the report.

// Report is the result of one run. It holds ids, amounts and counts only, never personal data.
// Each list of ids holds at most pageSize entries.
type Report struct {
	Did     Activity      `json:"did"`
	Money   MoneyProblems `json:"money_problems"`
	Waiting Waiting       `json:"waiting_for_a_person"`
}

// Activity is what the run did.
type Activity struct {
	// Synced counts rows synced from Stripe by kind (payment, refund, dispute); Changed counts
	// those whose status changed.
	Synced  map[string]int `json:"synced"`
	Changed map[string]int `json:"changed"`
	// EventsReplayed counts replayed events by the status they were stored with.
	EventsReplayed   map[string]int `json:"events_replayed"`
	OrdersExpired    int            `json:"orders_expired"`
	IntentsCancelled int            `json:"payment_intents_cancelled"`
	// Errors counts items that failed. Each is logged and tried again on the next run.
	Errors int `json:"errors"`
}

// MoneyProblems are places where money and our records may disagree. Each list holds ids.
type MoneyProblems struct {
	Ledger ledger.Imbalances `json:"ledger"`
	// PaidOrdersAmountMismatch are paid orders whose succeeded payment's amount or currency
	// differs from the order total.
	PaidOrdersAmountMismatch []string `json:"paid_orders_amount_mismatch"`
	// Flagged are this run's Sync calls and replayed events that failed a safety check.
	Flagged []Flag `json:"flagged"`
	// PaidButOrderNotPaid are succeeded payments whose order is cancelled or expired. They need a
	// refund by hand.
	PaidButOrderNotPaid []string `json:"succeeded_payments_on_unpaid_orders"`
	// PaidOrdersWithoutPayment are paid orders with no succeeded payment.
	PaidOrdersWithoutPayment []string `json:"paid_orders_without_payment"`
	// IntentsWithoutPayment are succeeded or processing PaymentIntents at Stripe that have no
	// payments row (e.g. /pay's commit failed and the customer paid anyway).
	IntentsWithoutPayment []OrphanIntent `json:"payment_intents_without_payment"`
}

// Flag is one failed safety check. Detail holds ids, amounts and statuses only.
type Flag struct {
	Kind   string `json:"kind"` // payment, refund, dispute or event
	ID     string `json:"id"`   // the Stripe id
	Detail string `json:"detail"`
}

// OrphanIntent is a PaymentIntent at Stripe we have no record of. OrderID is its
// metadata.order_id, so a person can match it (empty unless it is a UUID).
type OrphanIntent struct {
	ID       string `json:"id"`
	OrderID  string `json:"order_id"`
	Status   string `json:"status"`
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}

// Waiting are things a person must look at.
type Waiting struct {
	FlaggedEvents      int        `json:"flagged_events"`
	OldestFlaggedEvent *time.Time `json:"oldest_flagged_event,omitempty"`
	// DeadOutboxMessages reached the outbox worker's maximum attempts.
	DeadOutboxMessages []string `json:"dead_outbox_messages"`
	// StuckRefunds have been pending for more than an hour.
	StuckRefunds []string `json:"refunds_pending_over_1h"`
	// UnfulfilledOrders were paid more than an hour ago and have no fulfilment.
	UnfulfilledOrders []string `json:"paid_orders_unfulfilled_over_1h"`
	// LivemodeEvents were listed by step 3 and skipped: our keys are test-mode only.
	LivemodeEvents []string `json:"livemode_events"`
}

// addFlag records a failed safety check once, even if two steps hit it (a stuck payment of an
// old order is synced by step 1 and again by step 4).
func (r *Report) addFlag(f Flag) {
	for _, g := range r.Money.Flagged {
		if g.Kind == f.Kind && g.ID == f.ID {
			return
		}
	}
	r.Money.Flagged = append(r.Money.Flagged, f)
}

func newReport() Report {
	return Report{Did: Activity{Synced: map[string]int{}, Changed: map[string]int{}, EventsReplayed: map[string]int{}}}
}

// HasProblems reports whether anything needs a person: a money problem, something waiting, or
// an item that failed.
func (r Report) HasProblems() bool {
	l, m, w := r.Money.Ledger, r.Money, r.Waiting
	lists := [][]string{
		l.UnbalancedJournals, l.PaymentsWithoutJournal, l.OverRefundedPayments,
		l.RefundsWithWrongJournals, l.OrdersWithWrongRefundStatus,
		m.PaidOrdersAmountMismatch, m.PaidButOrderNotPaid, m.PaidOrdersWithoutPayment,
		w.DeadOutboxMessages, w.StuckRefunds, w.UnfulfilledOrders, w.LivemodeEvents,
	}
	for _, list := range lists {
		if len(list) > 0 {
			return true
		}
	}
	return len(m.Flagged) > 0 || len(m.IntentsWithoutPayment) > 0 || w.FlaggedEvents > 0 || r.Did.Errors > 0
}

// findProblems fills in the money problems and the things waiting for a person.
func (s *Service) findProblems(ctx context.Context, r *Report) error {
	var err error
	if r.Money.Ledger, err = s.deps.Ledger.Imbalances(ctx); err != nil {
		return err
	}

	m := &r.Money
	if m.PaidOrdersAmountMismatch, err = s.ids(ctx,
		`SELECT o.id::text FROM orders o
		 JOIN payments p ON p.order_id = o.id AND p.status = 'succeeded'
		 WHERE o.status IN ('paid','partially_refunded','refunded')
		   AND (p.amount <> o.total_amount OR p.currency <> o.currency)
		 ORDER BY 1 LIMIT $1`, pageSize); err != nil {
		return err
	}
	if m.PaidButOrderNotPaid, err = s.ids(ctx,
		`SELECT p.id::text FROM payments p
		 JOIN orders o ON o.id = p.order_id
		 WHERE p.status = 'succeeded' AND o.status IN ('cancelled','expired')
		 ORDER BY 1 LIMIT $1`, pageSize); err != nil {
		return err
	}
	if m.PaidOrdersWithoutPayment, err = s.ids(ctx,
		`SELECT o.id::text FROM orders o
		 WHERE o.status IN ('paid','partially_refunded','refunded')
		   AND NOT EXISTS (SELECT 1 FROM payments p WHERE p.order_id = o.id AND p.status = 'succeeded')
		 ORDER BY 1 LIMIT $1`, pageSize); err != nil {
		return err
	}
	if m.IntentsWithoutPayment, err = s.intentsWithoutPayment(ctx); err != nil {
		return err
	}

	w := &r.Waiting
	var oldest sql.NullTime
	if err := s.pool.QueryRowContext(ctx,
		`SELECT count(*), min(received_at) FROM stripe_events WHERE status = 'flagged'`).
		Scan(&w.FlaggedEvents, &oldest); err != nil {
		return err
	}
	if oldest.Valid {
		w.OldestFlaggedEvent = &oldest.Time
	}
	if w.DeadOutboxMessages, err = s.ids(ctx,
		`SELECT id::text FROM outbox WHERE processed_at IS NULL AND attempts >= $1 ORDER BY created_at LIMIT $2`,
		outbox.DefaultMaxAttempts, pageSize); err != nil {
		return err
	}
	if w.StuckRefunds, err = s.ids(ctx,
		`SELECT id::text FROM refunds WHERE status = 'pending' AND created_at < now() - interval '1 hour'
		 ORDER BY created_at LIMIT $1`, pageSize); err != nil {
		return err
	}
	if w.UnfulfilledOrders, err = s.ids(ctx,
		`SELECT o.id::text FROM orders o
		 WHERE o.paid_at < now() - interval '1 hour'
		   AND NOT EXISTS (SELECT 1 FROM fulfilments f WHERE f.order_id = o.id)
		 ORDER BY o.paid_at LIMIT $1`, pageSize); err != nil {
		return err
	}
	return nil
}

// intentsWithoutPayment lists succeeded or processing PaymentIntents created within the event
// lookback that have no payments row. (A payment with no order cannot exist: fk_payments_order.)
func (s *Service) intentsWithoutPayment(ctx context.Context) ([]OrphanIntent, error) {
	intents, err := s.deps.Gateway.ListPaymentIntents(ctx, time.Now().Add(-s.cfg.EventLookback))
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, in := range intents {
		ids = append(ids, in.ID)
	}
	known, err := s.ids(ctx,
		`SELECT stripe_payment_intent_id FROM payments WHERE stripe_payment_intent_id = ANY($1)`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	isKnown := map[string]bool{}
	for _, id := range known {
		isKnown[id] = true
	}
	var out []OrphanIntent
	for _, in := range intents {
		if (in.Status == "succeeded" || in.Status == "processing") && !isKnown[in.ID] {
			// metadata is free text for a PaymentIntent made outside our API: keep only an order id.
			orderID := in.OrderID
			if _, err := uuid.Parse(orderID); err != nil {
				orderID = ""
			}
			out = append(out, OrphanIntent{ID: in.ID, OrderID: orderID, Status: in.Status, Amount: in.Amount, Currency: in.Currency})
		}
	}
	return out, nil
}
