# Stripe Merchant Sandbox

A learning project for the Stripe payment lifecycle, built as a Go API (a React app comes later). Correctness comes first: money is stored safely, and a double charge or double fulfilment must be impossible.

> **Status:** milestone M1 is done (features 01-04), and feature 05 adds Stripe PaymentIntents: `POST /orders/:id/pay`. Webhooks (06) are next; until then, payment state in our database is not updated after the PaymentIntent is created.

## What it will do

Customers pick products, pay with Stripe (PaymentIntents + Payment Element), and the order is fulfilled exactly once. Webhooks, not browser redirects, decide whether an order is paid.

Out of scope: subscriptions, Connect, tax, multi-currency pricing and authentication (a static `customer_id` stands in).

## Quick start

You need Docker with Compose, `make`, and a Stripe account in test mode.

```sh
cp .env.example .env     # first time only; .env is git-ignored
                         # then set STRIPE_SECRET_KEY (sk_test_...) and STRIPE_PUBLISHABLE_KEY (pk_test_...)
make up                  # builds and starts db, migrate, backend
make seed                # loads 100 sample products (safe to rerun)
curl localhost:8081/readyz
```

The API listens on **http://localhost:8081** (set `BACKEND_PORT` to change it). Inside Compose it uses port 8080.

| Endpoint | Purpose |
|---|---|
| `GET /healthz` | Liveness: the process is up |
| `GET /readyz` | Readiness: the database is reachable |
| `GET /products` | List products (`limit` 1-100, default 50; `offset`) |
| `POST /orders` | Create an order; needs an `Idempotency-Key` header (a UUID) |
| `GET /orders/:id` | Get one order with its items |
| `POST /orders/:id/pay` | Start or resume payment; needs an `Idempotency-Key` header. Returns `{client_secret, publishable_key}` |

`POST /orders` takes product IDs and quantities; prices and totals come from the database. Sending the same `Idempotency-Key` again returns the first response unchanged; reusing it with a different body is a `422`, and a retry while the first request is still running is a `409`. Errors are RFC 7807 problem JSON.

`POST /orders/:id/pay` creates a Stripe PaymentIntent for the order's total, or returns the one it already has: an order never gets a second live PaymentIntent. Only `pending` and `awaiting_payment` orders can be paid (`409` otherwise). If Stripe is unreachable it returns `502`; retry with the same key. The client secret is never stored; a replayed request fetches it from Stripe again. The browser confirms the payment with Stripe's Payment Element (feature 11). Until then you can confirm from the Stripe CLI:

```sh
stripe payment_intents confirm pi_... --payment-method pm_card_visa --return-url http://localhost:5173/return
```

Stripe keys must be test-mode keys; the API refuses to start with live keys or without them.

## Payment flow

```
Client                         API                                   Stripe
  | POST /orders  (key K1)       |                                     |
  |----------------------------->| price from DB, insert order pending |
  |<---- 201 {id, total} --------|                                     |
  | POST /orders/:id/pay (K2)    |                                     |
  |----------------------------->| lock order row                      |
  |                              | live PaymentIntent? reuse it        |
  |                              | else create ----------------------->| key pi-create:{order}:{attempt}
  |                              | insert payment, order awaiting      |
  |                              | save {payment_intent_id} for K2     |
  |                              | fetch client secret --------------->|
  |<-- 200 {client_secret, ...} -|                                     |
  | confirmPayment (card goes straight to Stripe) -------------------->|
  |                              |<---- webhook: succeeded (06) -------|  order -> paid
```

Why it cannot charge twice:

- **One request at a time per order:** `/pay` locks the order row, so concurrent calls queue and the first one creates the PaymentIntent.
- **One live PaymentIntent per order:** a partial unique index in the database backs this up.
- **Retries get the same PaymentIntent:** the Stripe idempotency key is built from our own IDs, so a retry after a lost response gets the same object back.
- **The client secret is never stored:** the idempotency record keeps only the PaymentIntent id, and every response fetches the secret from Stripe.
- **Webhooks decide payment state,** not the client or its return page.

Not built yet: webhooks (06) and the React checkout (11). Until 06, our `payments` row keeps its first status even after Stripe reports success. The full list of edge cases (replays, cancellations, declines, outages) is in [plans/05-payment-intents.md](plans/05-payment-intents.md#implementation-notes).

## Commands

Run from the repo root.

| Command | What it does |
|---|---|
| `make up` / `make down` | Start or stop the stack |
| `make logs` | Follow backend logs |
| `make migrate` | Apply pending database migrations |
| `make seed` | Load the 100 sample products (needs the stack running) |
| `make test` | Run the Go tests |
| `make test-race` | Run the Go tests with the race detector (needs a C compiler such as gcc) |
| `make lint` | Check `gofmt`, then run `go vet` |
| `make hooks` | Enable the pre-commit hook (once per clone) |
| `docker compose --profile dev up -d stripe-cli` | Forward Stripe test webhooks to the API (used from feature 06) |

A single test: `cd backend && go test ./internal/http -run TestName -v`.

### Pre-commit hook

`make hooks` turns on `.githooks/pre-commit`. When backend files are staged it runs `make lint` and the tests, with `-race` if `gcc` is installed. Commits that only change docs or plans skip the checks.

## How it is built

```
backend/     Go API (module github.com/abuzaforfagun/stripe-marchant-sandbox)
  cmd/server   the API: gin, JSON logs, graceful shutdown
  cmd/migrate  applies migrations, then exits
  internal/    config, db, http, products, orders, idempotency, payments
  migrations/  SQL migrations (the schema documentation)
  seed/        sample products for local development
frontend/    React + Vite app (arrives in feature 11)
plans/       the feature plans; start with 00-master-plan.md
```

- **Two binaries, one module.** The `migrate` container runs once and the API starts only if it succeeds. The API never migrates on startup and needs no schema-change rights.
- **Migrations** are embedded in the binary and run with golang-migrate. A committed migration is never edited; changes go in a new one.
- **Config** comes from environment variables and fails fast when a required one is missing.
- **One package per domain concept** under `internal/`; in `internal/http`, one file per resource.
- **Stripe** is reached only through `internal/payments` (official `stripe-go` client behind a small interface, faked in tests). Every PaymentIntent create carries a deterministic idempotency key, `pi-create:{order_id}:{attempt}`.

## Safety rules

These invariants are the contract the code is built around:

1. Money is `BIGINT` minor units plus a currency code, never floats. Amount and currency always come from our database, never the client.
2. One order has at most one active PaymentIntent.
3. Every client-facing POST accepts an `Idempotency-Key`.
4. Every Stripe write call carries a deterministic idempotency key derived from our own IDs.
5. Webhooks verify the signature on the raw body, are deduplicated by Stripe event ID, and are processed in one transaction.
6. State changes are conditional (`UPDATE ... WHERE status = '<expected>'`), so replays and out-of-order events do nothing.
7. Fulfilment happens exactly once, in the same transaction that marks the order paid.

Use Stripe **test-mode keys only**, and never log client secrets or card data.

## Contributing

Plan first, then implement: a change starts as a pull request that adds a plan, and only after it is approved does a second pull request implement it. See [CONTRIBUTING.md](CONTRIBUTING.md).

## Roadmap

Features are built in order. See [plans/00-master-plan.md](plans/00-master-plan.md) for scope and invariants.

| # | Feature |
|---|---|
| 01 | [Project setup](plans/01-project-setup.md) (done) |
| 01b | [CI](plans/01b-ci.md) (done) |
| 02 | [Database schema](plans/02-database-schema.md) (done) |
| 02b | [Seed data](plans/02b-seed-data.md) (done) |
| 03 | [Orders API](plans/03-orders-api.md) (done) |
| 04 | [Idempotency](plans/04-idempotency.md) (done) |
| 05 | [PaymentIntents](plans/05-payment-intents.md) (done) |
| 06 | [Webhooks](plans/06-webhooks.md) |
| 07 | [Ledger and fulfilment](plans/07-ledger-and-fulfilment.md) |
| 08 | [Refunds and disputes](plans/08-refunds-and-disputes.md) |
| 09 | [Reconciliation](plans/09-reconciliation.md) |
| 10 | [Testing](plans/10-testing.md) |
| 11 | [React frontend](plans/11-frontend-react.md) |
| 12 | [Read-only MCP server](plans/12-mcp-server.md) (draft) |
| 13 | [Support chatbot](plans/13-support-chatbot.md) (draft) |
