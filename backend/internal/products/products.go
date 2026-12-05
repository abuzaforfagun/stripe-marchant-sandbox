// Package products holds the product catalog: listing, and the price lookup that orders use
// to snapshot prices. Amounts and currency always come from this table, never from a client.
package products

import (
	"context"
	"database/sql"

	"github.com/lib/pq"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/db"
)

type Product struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	PriceAmount int64  `json:"price_amount"`
	Currency    string `json:"currency"`
}

// Price is a product's current price in minor units.
type Price struct {
	Amount   int64
	Currency string
}

type Repo struct{ pool *sql.DB }

func NewRepo(pool *sql.DB) *Repo { return &Repo{pool: pool} }

func (r *Repo) List(ctx context.Context, limit, offset int) ([]Product, error) {
	rows, err := r.pool.QueryContext(ctx,
		`SELECT id::text, name, price_amount, currency FROM products ORDER BY name, id LIMIT $1 OFFSET $2`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Product{}
	for rows.Next() {
		var p Product
		if err := rows.Scan(&p.ID, &p.Name, &p.PriceAmount, &p.Currency); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Prices returns the price of each product id that exists, keyed by id; unknown ids are absent.
// It runs on q so an order can read prices inside its own transaction.
func (r *Repo) Prices(ctx context.Context, q db.DBTX, ids []string) (map[string]Price, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id::text, price_amount, currency FROM products WHERE id = ANY($1::uuid[])`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]Price, len(ids))
	for rows.Next() {
		var id string
		var p Price
		if err := rows.Scan(&id, &p.Amount, &p.Currency); err != nil {
			return nil, err
		}
		out[id] = p
	}
	return out, rows.Err()
}
