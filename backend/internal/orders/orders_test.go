package orders_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/products"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/testdb"
)

func TestValidate(t *testing.T) {
	p := uuid.NewString()
	cases := map[string]orders.NewOrder{
		"blank customer": {CustomerID: " ", Items: []orders.NewItem{{ProductID: p, Quantity: 1}}},
		"long customer":  {CustomerID: strings.Repeat("x", 65), Items: []orders.NewItem{{ProductID: p, Quantity: 1}}},
		"no items":       {CustomerID: "c"},
		"zero quantity":  {CustomerID: "c", Items: []orders.NewItem{{ProductID: p, Quantity: 0}}},
		"huge quantity":  {CustomerID: "c", Items: []orders.NewItem{{ProductID: p, Quantity: orders.MaxQuantity + 1}}},
		"bad product id": {CustomerID: "c", Items: []orders.NewItem{{ProductID: "nope", Quantity: 1}}},
		"duplicate line": {CustomerID: "c", Items: []orders.NewItem{{ProductID: p, Quantity: 1}, {ProductID: p, Quantity: 1}}},
	}
	big := orders.NewOrder{CustomerID: "c"}
	for range orders.MaxItems + 1 {
		big.Items = append(big.Items, orders.NewItem{ProductID: uuid.NewString(), Quantity: 1})
	}
	cases["too many items"] = big
	for name, in := range cases {
		var ve *orders.ValidationError
		if err := in.Validate(); !errors.As(err, &ve) {
			t.Errorf("%s: want ValidationError, got %v", name, err)
		}
	}
	ok := orders.NewOrder{CustomerID: "c", Items: []orders.NewItem{{ProductID: p, Quantity: orders.MaxQuantity}}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid order rejected: %v", err)
	}
}

func TestCreateTotalsComeFromDatabase(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := context.Background()
	mk := func(price int64, cur string) string {
		var id string
		if err := pool.QueryRowContext(ctx, `INSERT INTO products (name, price_amount, currency) VALUES ('t', $1, $2) RETURNING id::text`, price, cur).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pool.ExecContext(ctx, `DELETE FROM products WHERE id = $1::uuid`, id) })
		return id
	}
	a, b, eur := mk(1000, "USD"), mk(250, "USD"), mk(100, "EUR")
	repo := orders.NewRepo(pool, products.NewRepo(pool))

	o, err := repo.Create(ctx, pool, orders.NewOrder{CustomerID: "c1", Items: []orders.NewItem{{ProductID: a, Quantity: 2}, {ProductID: b, Quantity: 3}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.ExecContext(ctx, `DELETE FROM orders WHERE id = $1::uuid`, o.ID) })
	if o.TotalAmount != 2*1000+3*250 || o.Currency != "USD" || o.Status != "pending" {
		t.Fatalf("unexpected order %+v", o)
	}
	got, err := repo.Get(ctx, o.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sum int64
	for _, it := range got.Items {
		sum += int64(it.Quantity) * it.UnitAmount
	}
	if got.TotalAmount != sum || len(got.Items) != 2 || got.PaymentStatus != "unpaid" {
		t.Fatalf("stored order inconsistent: %+v", got)
	}

	var ve *orders.ValidationError
	if _, err := repo.Create(ctx, pool, orders.NewOrder{CustomerID: "c1", Items: []orders.NewItem{{ProductID: a, Quantity: 1}, {ProductID: eur, Quantity: 1}}}); !errors.As(err, &ve) {
		t.Fatalf("mixed currency: want ValidationError, got %v", err)
	}
	if _, err := repo.Create(ctx, pool, orders.NewOrder{CustomerID: "c1", Items: []orders.NewItem{{ProductID: uuid.NewString(), Quantity: 1}}}); !errors.As(err, &ve) {
		t.Fatalf("unknown product: want ValidationError, got %v", err)
	}
	if _, err := repo.Get(ctx, uuid.NewString()); !errors.Is(err, orders.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}
