# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

A learning sandbox for the Stripe payment lifecycle: a Go API and a React app where correctness comes first. Money must be stored safely and **double charges or double fulfilment must be impossible**. The work is planned feature by feature in `plans/`; `plans/00-master-plan.md` is the source of truth for scope, order, and invariants. Read the relevant feature plan before implementing, and update its "Implementation notes" when the build differs from the plan.

Features are built in order (01 → 11, then the draft read-only MCP server and chatbot in 12–13; `01b` is the CI step, `02b` the dev seed: `make seed` loads 100 products; `10b` metrics, logs and alerts; see `plans/`). **No Stripe code or dependency before feature 05** — features 01–04 (setup, schema, orders API, idempotency) run without a Stripe account. Out of scope: subscriptions, Connect, tax, multi-currency pricing, auth (a static `customer_id` stands in).

## Commands

Run from the repo root (Makefile delegates into `backend/`):

```sh
cp .env.example .env     # first time; .env is git-ignored
make up                  # docker compose up --build -d  (db → migrate → backend)
make down
make logs                # follow backend logs
make test                # go test ./...
make vet
make lint                # gofmt + vet + golangci-lint (.golangci.yml)
make test-stripe         # contract tests against real Stripe test mode (needs STRIPE_SECRET_KEY)
make tidy
make reconcile          # one reconciliation pass in the running backend; prints the report
make fe-install         # npm ci in frontend/
make fe-test            # frontend tests (Vitest + Testing Library + MSW)
make fe-lint            # ESLint, tsc and a production build
make fe-dev             # Vite dev server outside Docker (`make up` also runs it on :5173)
make e2e                # Playwright e2e tests against the running stack + Stripe test mode (needs make up, make seed, stripe-cli)
make obs-up             # Prometheus :9090, Alertmanager :9093, Grafana :3001 (profile obs)
make alerts-test        # promtool check + unit tests of observability/prometheus/alerts.yml
```

CI (`.github/workflows/ci.yml`) runs gofmt, vet, `golangci-lint`, migrations up/down/up, the promtool alert tests, `go test -race` against a Postgres service, and the concurrency tests again with `-count=10`; a separate `frontend` job runs ESLint, `tsc`, Vitest and `vite build`; `e2e.yml` runs the Playwright tests (`frontend/e2e/`) on every PR against real Stripe test mode, so a Stripe outage can block a merge, and posts GIFs of the runs as a PR comment (GIFs live on the orphan `e2e-media` branch, which only `.github/scripts/e2e-media.sh` may push to). The contract tests in `internal/stripetest` (build tag `stripe`) call real Stripe test mode, so they are not in CI; `stripe-contract.yml` runs them by hand or weekly. `plans/10-testing.md` maps each invariant to the test that guards it: keep that table current when you add or move a test. DB constraint tests need `TEST_DATABASE_URL` and skip without it. Locally, point it at a separate database (e.g. `marchent_test`, created once with `CREATE DATABASE marchent_test` in the Compose db), never the one a running backend uses: the backend's outbox worker would take the tests' messages.

Single test: `cd backend && go test ./internal/http -run TestName -v`. Concurrency tests should run with `-race`.

The API is published on host port **8081** (override with `BACKEND_PORT`); inside Compose it listens on 8080. Health: `GET /healthz` (liveness), `GET /readyz` (pings the DB).

## Architecture

Monorepo: `backend/` (Go module `github.com/abuzaforfagun/stripe-marchant-sandbox`, Go 1.26) and `frontend/` (React + Vite + TypeScript, Node 24) are independent projects with their own tooling.

- **Frontend rules from 11:** it holds no secrets and no business rules. It sends only product ids and quantities, shows the server's prices, totals and order status, and takes the Stripe publishable key from the `/pay` response. Each POST gets its own `Idempotency-Key`. The keys and the order id are kept in `localStorage` per cart content (`src/checkout/attempt.ts`), so retries, reloads and other tabs replay rather than create, and a changed cart gets new keys. The order body is built by `orderItems` (sorted), because the server hashes the raw body: the same cart must give the same bytes. The API's 409s are told apart by their `detail` text (`src/api/payments.ts`): if you change those messages in `internal/http`, update that file and its tests. The browser calls the API directly (`VITE_API_URL`, CORS via `ALLOWED_ORIGIN`), with no Vite proxy. **E2E rules from 11b:** Stripe's iframes and the 3DS page are touched only in `frontend/e2e/stripe.ts`; e2e tests read the database only for counts and statuses (`e2e/db.ts`); never enable Playwright traces or HAR in CI (they capture the client secret); never use `pull_request_target` for the e2e workflow.

- **Three binaries, one module.** `cmd/server` is the API (gin, `log/slog` JSON, graceful shutdown). `cmd/migrate` applies migrations and exits. `cmd/reconcile` runs one reconciliation pass (shipped in the API image as `/reconcile`). Compose runs `migrate` as a one-shot service; `backend` depends on it with `service_completed_successfully`, so the API never starts on a failed migration. The API does **not** migrate on startup and should not need DDL rights. The migrator reads `MIGRATE_DATABASE_URL`; the API reads `DATABASE_URL`.
- **Migrations** live in `backend/migrations/`, are embedded via `go:embed` (`migrations/embed.go`), and run through golang-migrate's `iofs` source with its `postgres` driver. The app talks to Postgres through `database/sql` with the `lib/pq` driver (`internal/db.Open`); there is no pgx dependency.
- **HTTP layer** (`internal/http/router.go`): middleware order is request ID (`X-Request-ID`, generated if absent) → access log → panic recovery → CORS restricted to `ALLOWED_ORIGIN`. CORS already allows the `Idempotency-Key` header. The router depends on small interfaces (e.g. `Pinger`), not on `*sql.DB` directly.
- **Config** (`internal/config`) loads env vars and fails fast on missing required values. `STRIPE_SECRET_KEY` and `STRIPE_PUBLISHABLE_KEY` are required and must be test-mode keys (live keys are refused). `STRIPE_WEBHOOK_SECRET` (`whsec_...`) is required too.
- **Separation of concerns.** One package per domain concept under `internal/`; in `internal/http`, one file per resource (handler interface, routes, handlers), with `Deps`, middleware and shared helpers in `router.go`/`problem.go`. Test files follow the same split, with shared setup in `helpers_test.go`. Decide where code belongs before writing it; do not append to whichever file is open. The `api`, `feature` and `testing` skills hold the details.
- Domain packages: `internal/products` (catalog and price lookup), `internal/orders` (orders; reads prices through products), `internal/payments` (PaymentIntents and `Sync`, which applies Stripe's current PI status; Stripe behind the `Gateway` interface, fake in `payments/paymentstest`), `internal/webhooks` (signature check, dedupe on `stripe_events`, dispatch), `internal/ledger` (double-entry, append-only), `internal/outbox` (transactional outbox and its worker, started by `cmd/server`), `internal/fulfilment` (the `order.paid` handler), `internal/refunds` (refund API, `Apply`, webhook `Sync`, and the stuck-refund sweeper started by `cmd/server`) `internal/disputes` (dispute `Sync`) `internal/reconcile` (the reconciliation job, started by `cmd/server` every `RECONCILE_INTERVAL`), `internal/metrics` (Prometheus, recorded at the edges) and `internal/logctx` (ids carried in the context into log lines).
- **Webhook rules from 06:** every handled `payment_intent.*` event re-fetches the PI under the order lock (order then payment, same as `/pay`) and applies Stripe's current status; the payload's status is never trusted. A payment never leaves `succeeded`/`canceled`. Failed safety checks are stored as `flagged` with `200`; errors roll back and return `500`. An event id is processed once, ever; to rerun one, delete its `stripe_events` row and resend it. Never store `client_secret` or billing/card details from payloads.
- **Ledger and fulfilment rules from 07:** the ledger journal and the `order.paid` outbox row are written only in `Sync`'s paying branch, in the webhook tx, right after `MarkPaid`; unique keys (one journal per payment, one outbox row per order) back this up. Ledger tables are append-only: never UPDATE/DELETE, correct with a reversing journal. Outbox handlers must be idempotent (the worker is at-least-once) and must not return personal data in errors (stored in `last_error`). The order lock is `FOR NO KEY UPDATE`.
- **Refund and dispute rules from 08:**
  - Locks are always taken order, then payment, then refund or dispute.
  - `refunds.Apply` is the only code that changes a refund, books refund journals or sets `partially_refunded`/`refunded`.
  - A pending refund holds back its amount. The trigger `trg_refunds_not_over_payment` caps active refunds at the payment amount.
  - Never mark a refund failed unless Stripe returned a `*payments.RejectedError`. Before re-creating a refund, look for it at Stripe by `metadata.refund_id`, because Stripe keys expire after 24h.
  - Dispute money is booked once per Stripe balance transaction id.
- **Reconciliation rules from 09:**
  - The job adds no state logic of its own: it calls `payments.Sync`, `refunds.Sync`, `disputes.Sync` and `webhooks.Processor.Process` (the webhook body after the signature check). Keep it that way.
  - An order is expired only after `Sync` has seen its PaymentIntent `canceled` at Stripe; a refused cancel means Sync decides (paid or still processing).
  - `webhooks.HandledTypes()` is the list of handled event types; the `stripe-cli --events` list in `docker-compose.yml` must match it (a test checks).
- **Payments rules learned in 05:** there is no `failed` payment status (a declined PaymentIntent is still payable, so it stays live); only `canceled` ends one. Never log a raw `*stripe.Error` (its JSON can embed the client secret). The `/pay` idempotency record stores only the PaymentIntent id, never the client secret.

- **Observability rules from 10b:**
  - Metrics only watch: no state change, no Stripe call. They are recorded at the edges (decorators around the gateway, webhook processor and idempotency store, an HTTP observer, worker `OnTick`/`OnRun` hooks, a read-only DB collector). Only `cmd/server` and `internal/metrics` import Prometheus.
  - **Never put an id (order, payment, refund, event, customer) or personal data in a metric label.** A test scans every label value. Ids go in logs.
  - Log with `...Context(ctx, ...)` so `request_id`, `order_id`, `event_id` and `run_id` from `logctx` are added.
  - Every alert in `observability/prometheus/alerts.yml` needs a promtool test in `alerts_test.yml` and a `#### Name` runbook section in `plans/10b-observability.md` (a Go test checks both). A series an alert reads must exist at 0 from startup (`initSeries`).

## Database

The migrations in `backend/migrations/` are the only schema documentation. **Never edit a committed migration**; change things in a new one. Use the `database` skill for any schema or migration work; it holds the conventions and the verify steps.

## Git

Use the `commit` skill for commits. Commit messages are short and plain-language, and **never include a `Co-Authored-By` or any other Claude attribution line**.

## Core invariants (the no-double-spend contract)

1. Money is `BIGINT` minor units + a 3-letter currency. Never floats. Amount and currency always come from our DB, never from the client.
2. One order has at most one *active* PaymentIntent (partial unique index).
3. Every client-facing POST accepts an `Idempotency-Key` header, stored with a request hash and the saved response.
4. From 05: every Stripe write call carries a deterministic `Idempotency-Key` derived from our own IDs.
5. Webhooks verify the signature on the raw body before parsing, are deduplicated by Stripe event ID (unique), and are processed in one transaction. Webhooks, not client redirects, are the source of truth for payment state.
6. State changes are conditional (`UPDATE ... WHERE status = '<expected>'`) so replays and out-of-order events are no-ops.
7. Fulfilment happens exactly once, in the same transaction that flips the order to `paid`.

The chosen Stripe flow is PaymentIntents + Payment Element, confirmed on the client. Use test-mode keys only and never log client secrets or card data.
