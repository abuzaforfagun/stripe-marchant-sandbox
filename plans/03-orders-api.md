# 03 - Orders API

## Endpoints
- `GET /products`
- `POST /orders` body `{customer_id, items:[{product_id, quantity}]}` -> creates order `pending`
- `GET /orders/{id}` -> order, items, payment status

## Rules
- Server computes totals from the DB prices (snapshot into `order_items.unit_amount`).
- All items must share one currency.
- Order creation requires an `Idempotency-Key` (see 04).
- Validate quantities, cap order size, return RFC 7807-style JSON errors.
- Seed 3 products via a migration for demos.
- Code lives in `internal/orders` (domain + repo), with handlers in `internal/http`.

## Done when
Creating an order twice with the same key returns the same order; totals match DB prices regardless of client input.
