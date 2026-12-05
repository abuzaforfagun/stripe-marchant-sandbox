package products_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/products"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/testdb"
)

func TestPricesComeFromTheCatalog(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := context.Background()
	mk := func(price int64, cur string) string {
		var id string
		if err := pool.QueryRowContext(ctx,
			`INSERT INTO products (name, price_amount, currency) VALUES ('products-test', $1, $2) RETURNING id::text`, price, cur).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pool.ExecContext(ctx, `DELETE FROM products WHERE id = $1::uuid`, id) })
		return id
	}
	usd, eur := mk(1000, "USD"), mk(250, "EUR")
	unknown := uuid.NewString()
	repo := products.NewRepo(pool)

	got, err := repo.Prices(ctx, pool, []string{usd, eur, unknown})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[usd] != (products.Price{Amount: 1000, Currency: "USD"}) || got[eur] != (products.Price{Amount: 250, Currency: "EUR"}) {
		t.Fatalf("unexpected prices: %+v", got)
	}
	if _, ok := got[unknown]; ok {
		t.Fatal("unknown product must be absent")
	}

	// It also works inside a caller's transaction, which is how orders use it.
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if got, err := repo.Prices(ctx, tx, []string{usd}); err != nil || got[usd].Amount != 1000 {
		t.Fatalf("in tx: %+v %v", got, err)
	}
}

func TestListPages(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := context.Background()
	repo := products.NewRepo(pool)
	for _, name := range []string{"products-list-a", "products-list-b", "products-list-c"} {
		var id string
		if err := pool.QueryRowContext(ctx,
			`INSERT INTO products (name, price_amount, currency) VALUES ($1, 100, 'USD') RETURNING id::text`, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pool.ExecContext(ctx, `DELETE FROM products WHERE id = $1::uuid`, id) })
	}
	all, err := repo.List(ctx, 100, 0)
	if err != nil || len(all) < 3 {
		t.Fatalf("list: %d %v", len(all), err)
	}
	page, err := repo.List(ctx, 2, 1)
	if err != nil || len(page) != 2 || page[0].ID != all[1].ID || page[1].ID != all[2].ID {
		t.Fatalf("page mismatch: %+v %v", page, err)
	}
}
