# Stripe Merchant Sandbox

A learning project for the Stripe payment lifecycle, built as a Go API and a React app. Correctness comes first: money is stored safely, and a double charge or double fulfilment must be impossible.

> **Status:** milestone M1 is done (features 01-04). Feature 05 adds Stripe PaymentIntents (`POST /orders/:id/pay`), feature 06 adds Stripe webhooks (`POST /webhooks/stripe`), which mark orders paid, feature 07 books each payment in a double-entry ledger and fulfils the order exactly once, feature 08 adds refunds (`POST /orders/:id/refund`) and records disputes, and feature 09 adds a reconciliation job that heals lost webhooks and expires unpaid orders. Feature 10 adds `golangci-lint`, repeated concurrency tests in CI, contract tests against Stripe test mode and the walkthrough below. Feature 11 adds the React app: product list, checkout with Stripe's Payment Element, and an order page that waits for the webhook. Feature 11b adds browser tests of that flow that run on every pull request and post recordings as a PR comment.

## What it will do

Customers pick products, pay with Stripe (PaymentIntents + Payment Element), and the order is fulfilled exactly once. Webhooks, not browser redirects, decide whether an order is paid.

Out of scope: subscriptions, Connect, tax, multi-currency pricing and authentication (a static `customer_id` stands in).

## Quick start

You need Docker with Compose, `make`, and a Stripe account in test mode.

```sh
cp .env.example .env     # first time only; .env is git-ignored
                         # then set STRIPE_SECRET_KEY (sk_test_...) and STRIPE_PUBLISHABLE_KEY (pk_test_...)
docker compose --profile dev run --rm --no-deps stripe-cli listen --print-secret
                         # copy the whsec_... into .env as STRIPE_WEBHOOK_SECRET
make up                  # builds and starts db, migrate, backend, frontend
make seed                # loads 100 sample products (safe to rerun)
curl localhost:8081/readyz
docker compose --profile dev up -d stripe-cli   # forwards webhooks, so orders turn paid
```

Open **http://localhost:5173**, add products to the cart, check out and pay with `4242 4242 4242 4242` (any future date, any CVC). The order page shows `paid` once the webhook has arrived.

The API listens on **http://localhost:8081** (set `BACKEND_PORT` to change it). Inside Compose it uses port 8080.

| Endpoint | Purpose |
|---|---|
| `GET /healthz` | Liveness: the process is up |
| `GET /readyz` | Readiness: the database is reachable |
| `GET /products` | List products (`limit` 1-100, default 50; `offset`) |
| `POST /orders` | Create an order; needs an `Idempotency-Key` header (a UUID) |
| `GET /orders/:id` | Get one order with its items; `fulfilled_at` is set once the order has been fulfilled. Also `refunded_amount`, `refunds[]` and `dispute` (null when none) |
| `POST /orders/:id/pay` | Start or resume payment; needs an `Idempotency-Key` header. Returns `{client_secret, publishable_key}` |
| `POST /orders/:id/refund` | Refund part or all of a paid order; needs an `Idempotency-Key` header. Body `{"amount": 1500, "reason": "requested_by_customer"}`, both optional. Returns `202 {id, status, amount, currency}` |
| `POST /webhooks/stripe` | Stripe events; called by Stripe, needs a valid `Stripe-Signature` header |

`POST /orders` takes product IDs and quantities; prices and totals come from the database. Sending the same `Idempotency-Key` again returns the first response unchanged; reusing it with a different body is a `422`, and a retry while the first request is still running is a `409`. Errors are RFC 7807 problem JSON.

`POST /orders/:id/pay` creates a Stripe PaymentIntent for the order's total, or returns the one it already has: an order never gets a second live PaymentIntent. Only `pending` and `awaiting_payment` orders can be paid (`409` otherwise). If Stripe is unreachable it returns `502`; retry with the same key. The client secret is never stored; a replayed request fetches it from Stripe again. The React app confirms the payment in the browser with Stripe's Payment Element. Without the app you can confirm from the Stripe CLI:

```sh
stripe payment_intents confirm pi_... --payment-method pm_card_visa --return-url http://localhost:5173/orders/<order id>
```

Stripe keys must be test-mode keys; the API refuses to start with live keys or without them (or without `STRIPE_WEBHOOK_SECRET`).

`POST /webhooks/stripe` is how payment state changes. It checks the signature on the raw body (`400` if bad), stores each event once by its Stripe event id, and processes it in one transaction. For PaymentIntent events it fetches the PaymentIntent from Stripe and applies its current status, so replays and out-of-order events change nothing. On success the order becomes `paid`, and the same transaction books the payment in the ledger and queues the order for fulfilment (see below). A declined card leaves the PaymentIntent payable (the decline message is kept as `last_error`); only a canceled one lets `/pay` start a new attempt. Events that fail a safety check (for example an amount mismatch) are stored as `flagged` and change nothing. Locally, `docker compose --profile dev up -d stripe-cli` forwards Stripe's test webhooks to the API; after confirming a payment as above, `GET /orders/:id` shows it `paid`.

`POST /orders/:id/refund` refunds a `paid` or `partially_refunded` order. `amount` is in minor units (default: everything left); the currency always comes from the payment, and `reason` is one of `requested_by_customer` (default), `duplicate` or `fraudulent`. The total refunded can never exceed the payment, even under concurrent requests: a `409` says how much is left. A refund is also refused (`409`) while the payment has an open or lost dispute, or if Stripe rejects it (the response names Stripe's code, and the amount is free again). If Stripe's answer is lost, the API still returns `202` with `status: pending`, and a background sweeper finishes the refund within a few minutes without refunding twice. The order moves `paid` -> `partially_refunded` -> `refunded`, and back if a refund fails later. Refunds made in the Stripe Dashboard are picked up from webhooks too.

Disputes are opened by the customer's bank, not by us. Webhooks save them and book the money they move; `GET /orders/:id` shows the latest one under `dispute`. Respond to a dispute in the Stripe Dashboard (in test mode, the evidence text `winning_evidence` or `losing_evidence` decides it).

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
  |                              |<---- webhook: succeeded ------------|
  |                              | verify signature, store event once  |
  |                              | lock order, fetch PaymentIntent --->|
  |                              | payment succeeded, order -> paid,   |
  |                              | ledger journal, outbox row (one tx) |
  |                              |                                     |
  |                              | outbox worker, in the background:   |
  |                              | fulfil the order once               |
  | GET /orders/:id              |                                     |
  |----------------------------->|                                     |
  |<-- 200 {status: paid,        |                                     |
  |    fulfilled_at, ...} -------|                                     |
```

Why it cannot charge twice:

- **One request at a time per order:** `/pay` locks the order row, so concurrent calls queue and the first one creates the PaymentIntent.
- **One live PaymentIntent per order:** a partial unique index in the database backs this up.
- **Retries get the same PaymentIntent:** the Stripe idempotency key is built from our own IDs, so a retry after a lost response gets the same object back.
- **The client secret is never stored:** the idempotency record keeps only the PaymentIntent id, and every response fetches the secret from Stripe.
- **Webhooks decide payment state,** not the client or its return page.
- **Each webhook event is processed once:** the Stripe event id is a primary key, and the order is marked paid with a conditional update, so a replayed success cannot pay twice.
- **Booked and fulfilled once:** the ledger journal and the outbox row are written in the same transaction that marks the order paid, and unique keys allow one of each per payment or order. The `fulfilments` table allows one row per order, however often the worker runs.

The React app's side of this (one `Idempotency-Key` per POST, kept for the cart so a retry or reload replays the same order and PaymentIntent) is in [plans/11-frontend-react.md](plans/11-frontend-react.md). The edge cases are listed in [plans/05-payment-intents.md](plans/05-payment-intents.md#implementation-notes), [plans/06-webhooks.md](plans/06-webhooks.md#implementation-notes), [plans/07-ledger-and-fulfilment.md](plans/07-ledger-and-fulfilment.md#implementation-notes) and [plans/08-refunds-and-disputes.md](plans/08-refunds-and-disputes.md#implementation-notes).

## Webhook flow

What `POST /webhooks/stripe` does with one event. Everything between `BEGIN` and `COMMIT` is one transaction.

```
Stripe                         API                                   Postgres
  | POST /webhooks/stripe        |                                     |
  | (Stripe-Signature header)    |                                     |
  |----------------------------->| read raw body (max 512 KiB)         |
  |                              | verify signature + timestamp        |
  |<---- 400 if bad -------------|   (nothing stored)                  |
  |                              | BEGIN, lock_timeout 5s ------------>|
  |                              | INSERT stripe_events (status        |
  |                              |   received) ON CONFLICT DO NOTHING >| event id is the primary key
  |<---- 200 if 0 rows ----------|   duplicate: done                   |
  |                              |                                     |
  |                              | payment_intent.* event?             |
  |                              |   find payment by PI id ----------->| none: ignored
  |                              |   lock order, then payment -------->| same lock order as /pay
  |<---- GET PaymentIntent ------|   fetch current state from Stripe   |
  |----- current status -------->|   (payload status is never used)    |
  |                              |   amount/currency match payment     |
  |                              |   and order? else: flagged          |
  |                              |   payment already final? no-op      |
  |                              |   UPDATE payment status ----------->| WHERE status NOT IN
  |                              |                                     |   ('succeeded','canceled')
  |                              |   succeeded? order -> paid -------->| WHERE status = 'awaiting_payment'
  |                              |     + ledger journal -------------->| one per payment (unique)
  |                              |     + outbox row order.paid ------->| one per order (unique)
  |                              | refund.* / charge.refunded /        |
  |                              | charge.dispute.*: same pattern, see |
  |                              |   "Refunds and disputes" below      |
  |                              | other types: ignored                |
  |                              | UPDATE stripe_events status,        |
  |                              |   processed_at -------------------->|
  |                              | COMMIT ---------------------------->|
  |<---- 200 --------------------|                                     |
  |                              |                                     |
  |   any error (DB, Stripe, lock timeout): ROLLBACK, no event row     |
  |<---- 500: Stripe retries later, and the retry is not a duplicate --|
```

Each stored event ends in one status:

| Status | Meaning |
|---|---|
| `processed` | Our payment, refund or dispute now matches Stripe (also for replays and late events, which change nothing) |
| `ignored` | Not ours (e.g. a PaymentIntent from `stripe trigger`) or a type we don't handle |
| `flagged` | A safety check failed, such as an amount mismatch. Nothing changed; `error` says why |

Why replays and out-of-order events are harmless:

- **Each event id is processed once:** a second delivery hits the primary key and stops. Concurrent deliveries of the same event wait for the first transaction.
- **Stripe's current state, not the payload:** the PaymentIntent is fetched while the order is locked, so the last event to commit has seen the newest state, and delivery order doesn't matter.
- **Final means final:** a payment never leaves `succeeded` or `canceled`, so a late `processing` event cannot undo a success.
- **The order is paid once:** `UPDATE orders ... WHERE status = 'awaiting_payment'` cannot match twice.
- **A failure leaves no trace:** the event row is rolled back with everything else, so Stripe's retry runs it from the start.

To rerun a flagged event after fixing the data, delete its row and resend it: `DELETE FROM stripe_events WHERE id = 'evt_...'`, then `stripe events resend evt_...`.

## Ledger and fulfilment

When a success pays an order, the webhook transaction also writes:

- **A ledger journal:** debit `stripe_receivable`, credit `revenue`, for the payment amount. The ledger is double-entry and append-only: the database rejects updates and deletes, refuses to commit a journal whose debits and credits differ, and allows one `payment_succeeded` journal per payment.
- **An outbox row** (`order.paid`), at most one per order.

Both commit with the `paid` status or not at all. Then a background worker in the API process fulfils the order. Fulfilment is simulated: a log line and a stub confirmation email.

What the worker does with one outbox row. Everything between `BEGIN` and `COMMIT` is one transaction; it polls every second when there is nothing to do.

```
Outbox worker                                                  Postgres
  | BEGIN, lock_timeout 5s ------------------------------------->|
  | claim the next pending row: processed_at IS NULL,            |
  |   available_at <= now(), attempts < 10                       |
  |   FOR UPDATE SKIP LOCKED ----------------------------------->| a row another worker holds
  |                                                              |   is skipped, not waited on
  | none? wait 1s and look again                                 |
  |                                                              |
  | SAVEPOINT                                                    |
  | INSERT fulfilments (order_id) ON CONFLICT DO NOTHING ------->| one row per order (unique)
  |   0 rows: already fulfilled, nothing to do                   |
  |   1 row: log "order fulfilled", send the stub email          |
  | UPDATE outbox SET processed_at = now() --------------------->|
  | COMMIT ----------------------------------------------------->|
  |                                                              |
  | the work failed (error or panic)?                            |
  |   ROLLBACK TO SAVEPOINT: the fulfilments row is undone       |
  |   attempts + 1, last_error, available_at = now() + backoff ->| 1s, 2s, 4s, ... up to 5 min
  |   COMMIT; after 10 failures the row waits for a person       |
```

Why an order is fulfilled once:

- **One message per order:** the outbox row is written with the order's `paid` status, and a unique key allows one `order.paid` row per order.
- **One worker per message at a time:** `FOR UPDATE SKIP LOCKED` hands a row to one worker; others move on to the next row.
- **Reruns do nothing:** the worker may run a message again (for example after a crash between the work and the commit), but the `fulfilments` row is already there, so it stops.
- **A failure leaves no half state:** the `fulfilments` row is rolled back with the failed work, so the retry does the work from the start.
- **Shutdown finishes the message in progress** (up to 30 seconds), so a deploy doesn't redo work that already happened.

Work outside the database, like a real email, can't join the transaction. A real integration would pass the order id to its provider as an idempotency key.

## Refunds and disputes

A refund request runs in three short steps, so no lock is held while Stripe is called:

```
Client                         API                                   Stripe
  | POST /orders/:id/refund (K)  |                                     |
  |----------------------------->| tx 1: lock order, then payment      |
  |                              |   paid? no open dispute? amount     |
  |                              |   <= what is left? else 409         |
  |                              |   insert refund pending, commit     | (holds back its amount)
  |                              | create refund --------------------->| key refund:{refund_id}
  |                              | tx 2: lock order, payment, refund   |
  |                              |   save Stripe id, apply its status: |
  |                              |   succeeded -> ledger journal,      |
  |                              |   order partially_refunded/refunded |
  |                              |   save the response for K, commit   |
  |<-- 202 {id, status, ...} ----|                                     |
```

Why a payment cannot be refunded twice or too much:

- **A pending refund holds back its amount,** and the check runs under the order and payment locks, so concurrent requests queue and the second sees what the first reserved.
- **A database trigger backs this up:** the active refunds of a payment can never add up to more than the payment, even if the code check were skipped.
- **Retries reuse the same refund:** the refund id is derived from the order and the `Idempotency-Key`, and the Stripe key from the refund id.
- **A lost Stripe answer is never marked failed:** the refund stays `pending` (still holding its amount). Every minute the sweeper looks for it at Stripe by `metadata.refund_id` before creating it again, which stays safe after Stripe forgets idempotency keys (24 hours).
- **One function changes refunds** (`refunds.Apply`, used by the API, webhooks and the sweeper). Each refund is booked once (`refund_succeeded`) and, if it fails after succeeding, reversed once (`refund_reversed`). The order status is worked out from all succeeded refunds every time, so event order doesn't matter.

A refund's status can change after the request, for example when Stripe finishes it, it fails later, or someone refunds in the Stripe Dashboard. Four paths can update a refund, and all of them end in `refunds.Apply`:

```
POST /orders/:id/refund ...... refunds.Create ...............+
  reserve pending, call Stripe, then apply its answer         |
                                                              |
refund.* webhook ............. refunds.Sync .................+
  fetch the refund from Stripe; find our row by Stripe id     |
  or metadata.refund_id, else insert it (source dashboard)    |
                                                              |
charge.refunded webhook ...... refunds.SyncPaymentIntent ....+
  list the payment's refunds at Stripe, Sync each one         |
  (catches refunds whose refund.* events were missed)         |
                                                              |
sweeper, every minute ........ refunds.RetryStuck ...........+
  refunds pending > 2 min: look for them at Stripe by         |
  metadata.refund_id, create only if not found                |
                                                              v
                       lock order -> payment -> refund (always this order)
                                                              |
                                                              v
refunds.Apply
  checks: same PaymentIntent, amount, currency, Stripe id, refund_id,
    and an allowed move (pending/requires_action -> anything,
    succeeded -> failed only, failed/canceled are final)
  a check fails? flagged, nothing changes
  UPDATE refunds SET status WHERE status = <old>   (replays: no-op)
  -> succeeded: journal refund_succeeded  (one per refund, unique)
  succeeded -> failed: journal refund_reversed (one per refund, unique)
  order -> paid / partially_refunded / refunded, from the sum of
    all succeeded refunds
```

Disputes go through the same webhook pattern: the dispute is fetched from Stripe under the order and payment locks and saved, and each of its Stripe balance transactions is booked once, keyed by its id: money taken (`dispute_funds_withdrawn`: debit `dispute_losses` and `stripe_fees`, credit `stripe_receivable`) and money returned after a win (`dispute_funds_reinstated`, the opposite). Amounts and fees are copied from Stripe, never computed. A dispute never leaves `won`, `lost`, `warning_closed` or `prevented`. While a dispute is open, the payment cannot be refunded.

```
Stripe                         API                                   Postgres
  | charge.dispute.* event       |                                     |
  |----------------------------->| verify, store event once (as above) |
  |                              | find payment by PI id ------------->| none: ignored
  |                              | lock order, then payment ---------->|
  |<---- GET dispute ------------|   fetch current state from Stripe   |
  |----- dispute + balance txns->|   (payload is never used)           |
  |                              | lock dispute row ------------------>|
  |                              | payment, amount, currency match?    |
  |                              |   final status changing? flagged    |
  |                              | insert or update dispute ---------->| update only WHERE status
  |                              |                                     |   is not final
  |                              | for each balance transaction:       |
  |                              |   insert journal ------------------>| ON CONFLICT (txn id)
  |                              |   withdrawn: debit dispute_losses   |   DO NOTHING: once each
  |                              |     + stripe_fees, credit receivable|
  |                              |   reinstated: the opposite          |
  |                              | COMMIT ---------------------------->|
  |<---- 200 --------------------|                                     |
```

Try it in test mode: pay with `pm_card_visa` and refund; pay with `pm_card_refundFail` to see a refund succeed and then fail; pay with `pm_card_createDispute` (or `pm_card_createDisputeInquiry`) to get a dispute.

## Reconciliation

Webhooks can be lost: stripe-cli was down, or the API kept failing until Stripe stopped retrying. A reconciliation job finds where our database has drifted from Stripe and heals it. The API runs it every `RECONCILE_INTERVAL` (default 10 minutes, `0` turns it off), and `make reconcile` runs one pass by hand and prints the report.

One run:

1. **Syncs stuck rows.** Payments, refunds (with a Stripe id) and disputes that are not final and haven't changed for `RECONCILE_STUCK_AFTER` (15m) are synced with the same `Sync` the webhook calls.
2. **Replays missed events.** It lists Stripe's events of every handled type from the last `RECONCILE_EVENT_LOOKBACK` (72h; Stripe keeps 30 days), and runs the ones missing from `stripe_events` through the webhook's own code. A webhook arriving at the same moment is a duplicate.
3. **Expires unpaid orders.** Orders still unpaid `ORDER_EXPIRY` (24h) after they were created become `expired`, and their PaymentIntent is cancelled at Stripe (key `pi-cancel:{payment_id}`). If Stripe refuses because the customer just paid, the order is paid instead. An order is expired only after Stripe confirms the cancel.
4. **Reports** (ids and counts only): ledger imbalances, amount mismatches, flagged results, money taken on cancelled or expired orders, paid orders without a payment, PaymentIntents at Stripe with no payment row, flagged events, dead outbox messages, refunds pending over an hour, and paid orders unfulfilled over an hour.

It adds no new way to change state, so a run racing a webhook, or another run, can't pay, book or fulfil anything twice. Only one run happens at a time (a Postgres advisory lock), each item has its own transaction, and each step reads its work 100 rows at a time, so rows that never heal can't hold up the rest. `make reconcile` exits `0` when the report is clean, `1` when the run failed, and `2` when it found problems.

## Observability and alerts

The API serves Prometheus metrics on its own port (`METRICS_ADDR`, default `:2112`, reachable only inside Compose; empty turns it off). `make obs-up` starts Prometheus, Alertmanager and Grafana next to the stack:

| Service | URL |
|---|---|
| Prometheus | http://localhost:9090 (alert rules under Alerts) |
| Alertmanager | http://localhost:9093 (firing alerts) |
| Grafana | http://localhost:3001 (the "Payments sandbox" dashboard; anonymous view, `admin`/`admin` to edit) |

The alerts watch what fails quietly: reconciliation finding money problems, flagged webhooks, webhooks being lost or rejected, fulfilment or refunds stuck, Stripe calls with unknown outcomes, and the background workers or the reconciliation job not running. Each alert has a runbook section in [plans/10b-observability.md](plans/10b-observability.md#runbook). By default alerts only show in Alertmanager; to post them to Slack, put an incoming-webhook URL in `observability/alertmanager/slack_url` (git-ignored) and set `ALERTMANAGER_CONFIG=alertmanager.slack.yml` in `.env`.

Metric labels never hold ids or personal data; ids are in the logs. Every log line of a request carries its `request_id`, and its `order_id` when there is one, down to the domain code, so `docker compose logs backend | grep <order_id>` follows one order from `/pay` through the webhook to fulfilment.

## Postman collection

[postman/](postman/) holds a collection that walks the whole flow against the local API: health, order, pay, confirm at Stripe, webhook, fulfilment, refunds, a declined card, a dispute, the reconciliation scenarios and the guard rails (missing or reused `Idempotency-Key`, bad webhook signature). It is in Postman's v3 YAML format: open the `postman/` folder in Postman (Local Mode), select the "Stripe merchant sandbox (local)" environment, put your `sk_test_...` key in its `stripe_secret_key` (the collection plays the customer by confirming PaymentIntents at Stripe), and run it with stripe-cli started. Local Mode writes that value into `postman/Stripe merchant sandbox (local).environment.yaml`, so empty it again before committing. The reconciliation folders need a `make reconcile` step in a terminal; each folder says when.

## Try it

With the stack running (`make up`), stripe-cli started and your `sk_test_...` key in `.env`, pay each one in the React app at http://localhost:5173, or let the [Postman collection](#postman-collection) walk them in order. Each row is one order paid with one card; check `orders.status`, `payments.status` and `ledger_entries` in the database.

| Card | Behaviour | Expected |
|---|---|---|
| `4242 4242 4242 4242` | success | order `paid`, one ledger pair, fulfilment ran once |
| `4000 0025 0000 3155` | 3D Secure | payment `requires_action`, then order `paid` after authentication |
| `4000 0000 0000 9995` | insufficient funds | declined; the payment stays live and a retry with another card works |
| `4000 0000 0000 0002` | generic decline | same as above |
| `4000 0000 0000 0259` | dispute after payment | dispute row and ledger entries (withdrawn, then reinstated if won) |
| a success card, then `POST /orders/{id}/refund` | partial then full refund | `partially_refunded`, then `refunded`; a refund above what is left is refused |

Then try to break it. Each of these must leave one payment, one ledger pair and one fulfilment:

1. **Double click:** send `POST /orders/{id}/pay` twice at once, with different keys. One PaymentIntent.
2. **Replayed webhook:** `stripe events resend <evt_id>` for an event already processed. `200`, no change.
3. **Lost webhook:** `docker compose stop stripe-cli`, pay, then `make reconcile`. The order is paid.
4. **Client amount:** send `amount` or `total_amount` in an order or pay request. It is refused or ignored.
5. **Tampered webhook:** send the same body with one changed byte to `/webhooks/stripe`. `400`.

## Testing

| Layer | What it proves | Run |
|---|---|---|
| Unit and integration | State transitions, constraints, triggers, idempotency, against real Postgres (`TEST_DATABASE_URL`, skipped without it) | `make test` |
| Concurrency | N goroutines on `/pay`, one webhook event, refunds, expiry vs paying: one winner | `make test-race` |
| Stripe contract | The fake gateway behaves like Stripe test mode | `make test-stripe` |
| Frontend | Idempotency keys and retries, double-click on Pay, declines, polling until the webhook (Vitest + Testing Library, API faked with MSW) | `make fe-test` |
| End to end | The real app in Chromium against the real stack and Stripe test mode: pay, decline then pay, 3D Secure, double-click, reload, totals (Playwright) | `make e2e` |
| Alert rules | Each alert fires when it should and stays quiet when it should not (`promtool test rules`) | `make alerts-test` |

CI runs everything but the contract tests: for the frontend ESLint, TypeScript, the tests and a build; the `e2e` job on every pull request (see below); for the backend gofmt, vet, `golangci-lint`, migrations up/down/up, the alert rule tests, `go test -race`, and the concurrency tests again ten times (`-count=10`), because a race that fails one run in twenty passes a single run. The contract tests need `STRIPE_SECRET_KEY` (a test key; a live key is refused). They run by hand from the Actions tab or weekly (`stripe-contract.yml`, repository secret `STRIPE_TEST_SECRET_KEY`), never for pull requests. [plans/10-testing.md](plans/10-testing.md) maps each safety invariant to the test that guards it.

### End-to-end tests

`.github/workflows/e2e.yml` runs the six Playwright tests in `frontend/e2e/` on every pull request, against the whole stack and Stripe test mode (repository secrets `STRIPE_TEST_SECRET_KEY` and `STRIPE_TEST_PUBLISHABLE_KEY`). It is meant to be a required check, so a Stripe test-mode outage can block a merge: rerun the job. Forks get no secrets, so the job is skipped for them.

Each run records a video of every test. The workflow turns them into GIFs, keeps them on the `e2e-media` branch and posts one comment on the pull request that plays them inline; the same comment is updated on every push, and the GIFs are deleted when the PR closes. Full-quality videos and the HTML report are in the run's artifacts for 14 days. No traces are kept, because they would contain the PaymentIntent client secret. Everything that knows Stripe's markup is in `frontend/e2e/stripe.ts`: if a test fails at the card form after a Stripe change, fix it there.

## Commands

Run from the repo root.

| Command | What it does |
|---|---|
| `make up` / `make down` | Start or stop the stack |
| `make logs` | Follow backend logs |
| `make migrate` | Apply pending database migrations |
| `make seed` | Load the 100 sample products (needs the stack running) |
| `make reconcile` | Run one reconciliation pass and print its report (needs the stack running) |
| `make obs-up` / `make obs-down` | Start or stop Prometheus, Alertmanager and Grafana (needs the stack running) |
| `make alerts-test` | Check the alert rules and run their tests with `promtool` (in Docker) |
| `make test` | Run the Go tests |
| `make test-race` | Run the Go tests with the race detector (needs a C compiler such as gcc) |
| `make test-stripe` | Run the contract tests against Stripe test mode (needs `STRIPE_SECRET_KEY`) |
| `make lint` | Check `gofmt`, run `go vet`, then `golangci-lint` (install: `go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0`) |
| `make hooks` | Enable the pre-commit hook (once per clone) |
| `make fe-install` | Install the frontend's packages (`npm ci`; needs Node 24) |
| `make fe-dev` | Run the frontend outside Docker on http://localhost:5173 |
| `make fe-test` | Run the frontend tests |
| `make fe-lint` | ESLint, TypeScript check and a production build of the frontend |
| `make e2e` / `make e2e-ui` | Run the browser tests, or open Playwright's UI mode (needs the stack, `make seed` and stripe-cli running; first time `cd frontend && npx playwright install chromium`) |
| `docker compose --profile dev up -d stripe-cli` | Forward Stripe test webhooks to the API |

A single test: `cd backend && go test ./internal/http -run TestName -v`.

### Pre-commit hook

`make hooks` turns on `.githooks/pre-commit`. When backend files are staged it runs `make lint` and the tests, with `-race` if `gcc` is installed. Commits that only change docs or plans skip the checks.

## How it is built

```
backend/     Go API (module github.com/abuzaforfagun/stripe-marchant-sandbox)
  cmd/server   the API: gin, JSON logs, graceful shutdown
  cmd/migrate  applies migrations, then exits
  cmd/reconcile  one reconciliation pass (make reconcile)
  internal/    config, db, http, products, orders, idempotency, payments, webhooks,
               ledger, outbox, fulfilment, refunds, disputes, reconcile,
               metrics (Prometheus), logctx (ids in log lines),
               stripetest (contract tests against real Stripe, build tag `stripe`)
  migrations/  SQL migrations (the schema documentation)
  seed/        sample products for local development
frontend/    React + Vite + TypeScript app (talks to the API at VITE_API_URL)
  src/api       typed API client, RFC 7807 errors
  src/checkout  checkout page, Idempotency-Keys per cart, Payment Element form
  src/orders    order page and the polling hook
observability/ Prometheus rules and their tests, Alertmanager and Grafana config
postman/     Postman collection for the whole flow
plans/       the feature plans; start with 00-master-plan.md
```

- **Three binaries, one module.** `reconcile` ships in the API image as `/reconcile`. The `migrate` container runs once and the API starts only if it succeeds. The API never migrates on startup and needs no schema-change rights.
- **Migrations** are embedded in the binary and run with golang-migrate. A committed migration is never edited; changes go in a new one.
- **Config** comes from environment variables and fails fast when a required one is missing.
- **One package per domain concept** under `internal/`; in `internal/http`, one file per resource.
- **Stripe** is reached only through `internal/payments` (official `stripe-go` client behind a small interface, faked in tests). Every PaymentIntent create carries a deterministic idempotency key, `pi-create:{order_id}:{attempt}`, every refund create `refund:{refund_id}`, and every PaymentIntent cancel `pi-cancel:{payment_id}`.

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
| 06 | [Webhooks](plans/06-webhooks.md) (done) |
| 07 | [Ledger and fulfilment](plans/07-ledger-and-fulfilment.md) (done) |
| 08 | [Refunds and disputes](plans/08-refunds-and-disputes.md) (done) |
| 09 | [Reconciliation](plans/09-reconciliation.md) (done) |
| 10 | [Testing](plans/10-testing.md) (done) |
| 10b | [Observability and alerts](plans/10b-observability.md) (done) |
| 11 | [React frontend](plans/11-frontend-react.md) (done) |
| 11b | [Browser end-to-end tests](plans/11b-e2e-tests.md) (done) |
| 12 | [Read-only MCP server](plans/12-mcp-server.md) (draft) |
| 13 | [Support chatbot](plans/13-support-chatbot.md) (draft) |
