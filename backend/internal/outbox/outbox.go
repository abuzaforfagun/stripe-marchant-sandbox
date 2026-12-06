// Package outbox is a transactional outbox (plans/07). Enqueue writes a message in the caller's
// transaction, so the message exists exactly when the state change it follows committed. A
// Worker (worker.go) then hands each message to its topic's handler, at least once. Handlers
// must therefore be idempotent.
package outbox

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
)

// TopicOrderPaid asks for an order to be fulfilled. It is enqueued in the transaction that marks
// the order paid. Topics must match ck_outbox_topic.
const TopicOrderPaid = "order.paid"

// Message is one outbox row as a handler sees it.
type Message struct {
	ID       string
	Topic    string
	OrderID  string
	Payload  json.RawMessage
	Attempts int // failed attempts before this one
}

// Handler does the work for one topic. It runs inside the worker's transaction q, which also
// marks the message processed: if the handler returns an error, its database writes are rolled
// back and the message is retried later. Work outside the database (email, shipping) can still
// run twice, so it should carry its own idempotency key. The returned error is stored in
// outbox.last_error, so it must not contain secrets or personal data (such as an email address
// from a provider's error).
type Handler interface {
	Handle(ctx context.Context, q db.DBTX, m Message) error
}

// HandlerFunc adapts a function to Handler.
type HandlerFunc func(ctx context.Context, q db.DBTX, m Message) error

func (f HandlerFunc) Handle(ctx context.Context, q db.DBTX, m Message) error { return f(ctx, q, m) }

// Store writes outbox messages.
type Store struct{}

func NewStore() *Store { return &Store{} }

// Enqueue adds a message for orderID in the caller's transaction q. payload holds ids only
// (never secrets or personal data) and may be nil. It is a plain insert: an order gets one
// message per topic, and a second one is a bug, so it fails on uq_outbox_topic_order and the
// caller's transaction rolls back.
func (s *Store) Enqueue(ctx context.Context, q db.DBTX, topic, orderID string, payload any) error {
	body := []byte("{}")
	if payload != nil {
		var err error
		if body, err = json.Marshal(payload); err != nil {
			return fmt.Errorf("outbox: encode %s payload: %w", topic, err)
		}
	}
	if _, err := q.ExecContext(ctx,
		`INSERT INTO outbox (topic, order_id, payload) VALUES ($1, $2::uuid, $3::jsonb)`,
		topic, orderID, string(body)); err != nil {
		return fmt.Errorf("outbox: enqueue %s for order %s: %w", topic, orderID, err)
	}
	return nil
}
