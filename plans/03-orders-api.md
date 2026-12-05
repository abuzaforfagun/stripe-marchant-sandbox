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

## Implementation notes
- Built together with feature 04 (agreed with the user): `POST /orders` needs the idempotency flow to meet its "Done when". The store is in `internal/idempotency`; see the notes in `04-idempotency.md`.
- Limits: at most 20 lines per order, 1-100 units per line, `customer_id` up to 64 chars, request body up to 64 KiB. A product listed twice in one request is rejected (the schema allows one line per product).
- Unknown product, mixed currency and similar business errors are `400` problem responses. They are saved and replayed like a success, because they are deterministic. `422` is reserved for key reuse with a different body.
- Unknown JSON fields (for example a client-sent `unit_amount` or `total_amount`) are rejected with `400`.
- `GET /products` takes `limit` (default 50, max 100) and `offset`. `GET /orders/{id}` returns `payment_status` as `paid` or `unpaid`, derived from the order, because there is no payments table until feature 05.
- Products come from the dev seed (`make seed`, 100 products); there is no demo-product migration.
- `NewRouter` now takes a `Deps` value (products repo + orders repo + idempotency store), built once in `cmd/server` so new dependencies are one more field.
- Products live in their own package, `internal/products` (`List`, and `Prices` which orders use to snapshot prices). `internal/orders` reaches it through a small `Pricer` interface, and the lookup runs on the caller's transaction (`db.DBTX`), so pricing stays inside the idempotency transaction.
