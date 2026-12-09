# Stripe Payment Flow Sandbox - Master Plan

Goal: learn the Stripe payment lifecycle end to end by building a small Go service. Correctness comes first: money is stored safely and **no double charge or double fulfilment is possible**.

## Stack
- Go (1.26, the version the dependencies require), `gin` (`github.com/gin-gonic/gin`), `log/slog`
- `stripe-go` official SDK (introduced in feature 05; features 01-04 have no Stripe dependency)
- PostgreSQL 16 via `database/sql` + `lib/pq`, migrations with `golang-migrate`
- Docker Compose (repo root): `backend` + `frontend` + `db` (+ `stripe-cli` container for webhook forwarding, added in 05)
- Frontend: separate React + TypeScript project (Vite) using `@stripe/react-stripe-js` and the Payment Element; see feature 11
- Monorepo: `backend/` (Go API) and `frontend/` (React app) are independent projects with their own tooling

## Chosen Stripe flow
**PaymentIntents + Payment Element**, confirmed on the client, with **webhooks as the source of truth**. It exposes the real lifecycle (`requires_payment_method` -> `processing` -> `succeeded`/failed) better than hosted Checkout. Checkout Sessions can be a stretch goal.

```
React app          Go API                    Stripe                 Postgres
  | POST /orders ----->|  insert order(pending)  ---------------------->|
  | POST /orders/:id/pay>| create PaymentIntent (Idempotency-Key=order)->|
  |<-- client_secret ---|                         |  insert payment row   |
  | confirmPayment (Stripe.js) ------------------>|                       |
  |                     |<--- webhook payment_intent.succeeded ---|       |
  |                     | verify signature, dedupe event, tx: payment=succeeded, order=paid, ledger, outbox
```

## Database documentation
The versioned golang-migrate migrations in `backend/migrations/` are the only schema documentation (with `COMMENT ON` for purpose and invariants). See [02-database-schema.md](02-database-schema.md).

## Core invariants (the no-double-spend contract)
1. One order has at most one *active* PaymentIntent (partial unique index).
2. (From 05) Every Stripe write call carries a deterministic `Idempotency-Key` derived from our own IDs.
3. Every client-facing POST accepts an `Idempotency-Key` header, stored with a request hash and the saved response.
4. Webhook events are deduplicated by `stripe_event_id` (unique) and processed in a transaction.
5. State changes are conditional (`UPDATE ... WHERE status = 'expected'`) so replays and out-of-order events are no-ops.
6. Fulfilment happens exactly once, inside the same transaction that flips the order to `paid`.
7. Money is `BIGINT` minor units plus a 3-letter currency. Never floats.

## Feature plans (build in this order)
| # | File | Feature |
|---|------|---------|
| 01 | [01-project-setup.md](01-project-setup.md) | Repo layout, config, Docker Compose, Postgres, migrations |
| 01b | [01b-ci.md](01b-ci.md) | CI: GitHub Actions with Postgres, migrations up/down/up, tests with `-race` |
| 02 | [02-database-schema.md](02-database-schema.md) | Schema, constraints, money, state machines |
| 02b | [02b-seed-data.md](02b-seed-data.md) | Dev seed: 100 repeatable sample products (`make seed`) |
| 03 | [03-orders-api.md](03-orders-api.md) | Orders and products API |
| 04 | [04-idempotency.md](04-idempotency.md) | Idempotency keys for our API |
| 05 | [05-payment-intents.md](05-payment-intents.md) | **Stripe starts here**: SDK, keys, Stripe idempotency, PaymentIntents and the client confirmation page |
| 06 | [06-webhooks.md](06-webhooks.md) | Signature check, dedupe, event handlers |
| 07 | [07-ledger-and-fulfilment.md](07-ledger-and-fulfilment.md) | Ledger entries and exactly-once fulfilment (outbox) |
| 08 | [08-refunds-and-disputes.md](08-refunds-and-disputes.md) | Refunds, partial refunds, disputes |
| 09 | [09-reconciliation.md](09-reconciliation.md) | Reconciliation job against Stripe |
| 10 | [10-testing.md](10-testing.md) | Unit, integration, concurrency and Stripe CLI tests |
| 10b | [10b-observability.md](10b-observability.md) | Metrics, correlated logs, and alerts when money is wrong or work is stuck |
| 11 | [11-frontend-react.md](11-frontend-react.md) | React frontend: product list, checkout, order status |
| 11b | [11b-e2e-tests.md](11b-e2e-tests.md) | Browser end-to-end tests on every PR (real Stripe test mode), required to merge, with recordings posted on the PR |
| 12 | [12-mcp-server.md](12-mcp-server.md) | Draft: read-only MCP server over our DB and Stripe |
| 13 | [13-support-chatbot.md](13-support-chatbot.md) | Draft: support chatbot that answers from the same read-only tools |

## Milestones
- **M1** (01-04): app + DB run in Compose, orders can be created idempotently. No Stripe account needed yet.
- **M2** (05-06 + 11): a test card pays successfully from the React app, webhook marks the order paid, replays are harmless.
- **M3** (07-09): ledger, fulfilment, refunds, reconciliation.
- **M4** (10): concurrency and failure-injection tests green.
- **M5** (12-13, after everything else): a customer can ask about products and their orders; nothing can be changed through it.

## Security and practices
- Secrets (`STRIPE_SECRET_KEY`, `STRIPE_WEBHOOK_SECRET`) only via `.env` (git-ignored); commit `.env.example`.
- Test-mode keys only. Never log full card/PI secrets; never trust amounts sent by the client.
- Amount and currency always come from our DB, not the request.
- Webhook endpoint reads the raw body and verifies the signature before parsing.

## Out of scope
Subscriptions, Connect, tax, multi-currency pricing, auth/user accounts (a static `customer_id` stands in).
