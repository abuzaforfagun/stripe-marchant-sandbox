# Stripe Merchant Sandbox

A learning project for the Stripe payment lifecycle, built as a Go API (a React app comes later). Correctness comes first: money is stored safely, and a double charge or double fulfilment must be impossible.

> **Status:** milestone M1 is done: setup, CI, schema, seed data, the orders API and idempotency keys (features 01-04). Payments and webhooks are next. Stripe is not used until feature 05.

## What it will do

Customers pick products, pay with Stripe (PaymentIntents + Payment Element), and the order is fulfilled exactly once. Webhooks, not browser redirects, decide whether an order is paid.

Out of scope: subscriptions, Connect, tax, multi-currency pricing and authentication (a static `customer_id` stands in).

## Quick start

You need Docker with Compose, and `make`.

```sh
cp .env.example .env     # first time only; .env is git-ignored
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

`POST /orders` takes product IDs and quantities; prices and totals come from the database. Sending the same `Idempotency-Key` again returns the first response unchanged; reusing it with a different body is a `422`, and a retry while the first request is still running is a `409`. Errors are RFC 7807 problem JSON.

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

A single test: `cd backend && go test ./internal/http -run TestName -v`.

### Pre-commit hook

`make hooks` turns on `.githooks/pre-commit`. When backend files are staged it runs `make lint` and the tests, with `-race` if `gcc` is installed. Commits that only change docs or plans skip the checks.

## How it is built

```
backend/     Go API (module github.com/abuzaforfagun/stripe-marchant-sandbox)
  cmd/server   the API: gin, JSON logs, graceful shutdown
  cmd/migrate  applies migrations, then exits
  internal/    config, db, http, products, orders, idempotency
  migrations/  SQL migrations (the schema documentation)
  seed/        sample products for local development
frontend/    React + Vite app (arrives in feature 11)
plans/       the feature plans; start with 00-master-plan.md
```

- **Two binaries, one module.** The `migrate` container runs once and the API starts only if it succeeds. The API never migrates on startup and needs no schema-change rights.
- **Migrations** are embedded in the binary and run with golang-migrate. A committed migration is never edited; changes go in a new one.
- **Config** comes from environment variables and fails fast when a required one is missing.
- **One package per domain concept** under `internal/`; in `internal/http`, one file per resource.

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
| 05 | [PaymentIntents](plans/05-payment-intents.md) (Stripe starts here) |
| 06 | [Webhooks](plans/06-webhooks.md) |
| 07 | [Ledger and fulfilment](plans/07-ledger-and-fulfilment.md) |
| 08 | [Refunds and disputes](plans/08-refunds-and-disputes.md) |
| 09 | [Reconciliation](plans/09-reconciliation.md) |
| 10 | [Testing](plans/10-testing.md) |
| 11 | [React frontend](plans/11-frontend-react.md) |
| 12 | [Read-only MCP server](plans/12-mcp-server.md) (draft) |
| 13 | [Support chatbot](plans/13-support-chatbot.md) (draft) |
