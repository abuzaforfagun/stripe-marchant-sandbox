---
name: api
description: Conventions for this repo's HTTP API (gin handlers, routing, validation, RFC 7807 errors, Idempotency-Key middleware). Use when adding or changing an endpoint, handler, middleware or request/response shape in backend/internal/http.
---

# API

Endpoint specs live in the feature plans (`plans/03-orders-api.md`, `04-idempotency.md`, `05-payment-intents.md`, `06-webhooks.md`). Read the relevant one first.

> **Status:** written before the first business endpoint exists. When the first handlers are built (features 03–04), make them match, or update this skill to match what was built.

## Structure

- `internal/http` owns the gin router, middleware and handlers. Handlers parse and validate input, call a domain service, and map the result to JSON. Business rules and SQL live in domain packages (`internal/orders`, later `payments`, `webhooks`, `ledger`), not in handlers.
- Handlers depend on small interfaces defined where they are used (like `Pinger` in `router.go`), so they can be tested with fakes or real Postgres.
- **One file per resource.** `orders.go`, `products.go`, later `payments.go`, `webhooks.go`. Each holds that resource's handler interface, its `registerXRoutes` function, its request structs and its handlers. Do not add a new resource's route or interface to an existing resource's file just because it is open.
- **Shared pieces stay out of resource files.** `Deps`, `NewRouter`, middleware and helpers used by more than one resource (`writeProblem`, `serverError`) live in `router.go`, `problem.go` or a similarly named shared file. A helper used by only one resource lives in that resource's file (e.g. `intParam` in `products.go`).
- Each domain concept is its own package under `internal/` (products, orders, later payments). A handler never imports another resource's repo directly; it uses the interface in its own file.
- Register routes in `NewRouter`. Existing middleware order: request ID → access log → panic recovery → CORS. When adding allowed methods or headers, update the CORS config there.
- Use the request context (`c.Request.Context()`) for DB and Stripe calls, with timeouts on outbound calls.

## Requests

- Bind JSON into explicit request structs; reject unknown or malformed input with `400`.
- Validate everything server-side: UUIDs, quantity > 0, an order-size cap, one currency per order.
- **Never trust amounts, prices or currency from the client.** Totals come from DB prices (snapshotted into `order_items.unit_amount`); PaymentIntent amounts come from the order row.
- Path IDs are UUIDs; a malformed ID is `400`, an unknown one `404`.

## Responses and errors

- JSON bodies; money as integer minor units plus currency (`{"total_amount": 1999, "currency": "usd"}`), never floats or formatted strings.
- Errors are RFC 7807 problem details with `Content-Type: application/problem+json`: at least `title` and `status`, plus `detail` when helpful. The panic handler already returns `{"title": "internal server error"}`; use one shared helper for all errors so the shape stays consistent.
- Never leak internal errors, SQL or Stripe secrets in `detail`; log them with the `request_id` instead.
- Status codes: `201` create, `200` read/replay, `400` bad input, `404` not found, `409` conflict or idempotent request still in progress, `422` idempotency key reused with a different body, `500` unexpected.

## Idempotency (feature 04)

Every mutating client-facing endpoint (`POST /orders`, `POST /orders/{id}/pay`) goes through the `Idempotency-Key` middleware:
- Header required (UUID, ≤ 64 chars); missing → `400`.
- `request_hash = sha256(method + path + body)`; key scoped per endpoint.
- New key → run the handler and store status + body, in the same transaction as the business writes where possible.
- Same key, same hash, completed → replay the stored response exactly.
- Same key, different hash → `422`. Same key, still in progress → `409`.

The Stripe webhook endpoint is **not** behind this middleware; it dedupes on the Stripe event ID instead (see the `stripe-integration` skill).

## State changes

Update status with conditional SQL (`UPDATE ... WHERE id = $1 AND status = 'expected'`) and treat "0 rows affected" as "already done / not allowed", never as an error to retry blindly. Use `SELECT ... FOR UPDATE` when a decision depends on current state (e.g. `/pay`).
