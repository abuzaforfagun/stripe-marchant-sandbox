package refunds

import (
	"context"
	"time"
)

// Listed is a refund as GET /orders/{id} shows it.
type Listed struct {
	ID            string    `json:"id"`
	Status        string    `json:"status"`
	Amount        int64     `json:"amount"`
	Currency      string    `json:"currency"`
	Reason        *string   `json:"reason"`
	Source        string    `json:"source"`
	FailureReason *string   `json:"failure_reason"`
	CreatedAt     time.Time `json:"created_at"`
}

// ForOrder returns the order's refunds, oldest first, and the total of the succeeded ones.
func (s *Service) ForOrder(ctx context.Context, orderID string) (refunded int64, list []Listed, err error) {
	rows, err := s.pool.QueryContext(ctx,
		`SELECT id::text, status, amount, currency, reason, source, failure_reason, created_at
		 FROM refunds WHERE order_id = $1::uuid ORDER BY created_at, id`, orderID)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	list = []Listed{}
	for rows.Next() {
		var l Listed
		if err := rows.Scan(&l.ID, &l.Status, &l.Amount, &l.Currency, &l.Reason, &l.Source, &l.FailureReason, &l.CreatedAt); err != nil {
			return 0, nil, err
		}
		if l.Status == "succeeded" {
			refunded += l.Amount
		}
		list = append(list, l)
	}
	return refunded, list, rows.Err()
}
