# 09 - Reconciliation

## Why
Webhooks are the source of truth, but they can be lost:
- the `stripe-cli` forwarder was down,
- our server returned `500` until Stripe stopped retrying (test mode retries for only a few hours, live mode for 3 days),
- or someone deleted a `stripe_events` row to rerun it and never resent the event.

When that happens, our database drifts away from Stripe. An order stays `awaiting_payment` although the customer paid, or a refund stays `pending` forever. A periodic job finds this drift and heals it.

The job adds **no new way to change state**. It calls the same `Sync` functions the webhooks call, with the same locks and the same conditional updates. So a job run racing a webhook, or two job runs racing each other, can't pay, book or fulfil anything twice. The unique keys from 07 and 08 back this up.

The rules from 05-08 still apply:
- Every Stripe write uses an idempotency key built from our own ids.
- We always fetch the object again from Stripe. We never trust event data.
- Locks are always taken order, then payment, then refund or dispute.
- Never log a raw `*stripe.Error`, and never put personal data in the report.

> Before coding, use the `stripe-docs` skill to check, for the API version stripe-go v87 uses:
> - `GET /v1/events`: the `types[]` filter (at most 20 types), `created[gte]`, and how long events are kept (30 days).
> - `POST /v1/payment_intents/{id}/cancel`: which statuses can be cancelled, and the error returned for `processing` and `succeeded`.
> - `GET /v1/payment_intents` with `created[gte]`.

## How it runs
- **In the server.** `cmd/server` starts `reconcile.RunLoop` next to the outbox worker and the refund sweeper. It runs every `RECONCILE_INTERVAL` (default `10m`; `0` turns it off).
- **By hand.** `make reconcile` runs one pass and prints the report. A new binary, `cmd/reconcile`, is built into the same image, and the target is `docker compose exec backend /reconcile`. Exit code: `0` = clean, `1` = the run failed, `2` = the report found problems.
- **One run at a time.** A run first takes `pg_try_advisory_xact_lock(<constant>)` in a transaction it holds for the whole run (see Implementation notes). If another run holds it, this run logs "already running" and stops. This lock only avoids duplicate Stripe calls; correctness comes from the row locks.
- **Each item has its own transaction**, with `SET LOCAL lock_timeout = '5s'`, like the webhooks. One bad item is logged and counted, and the run goes on with the next. A failed item is tried again on the next run.
- **Paged work.** Each step reads its candidates 100 at a time, oldest first, and goes through all of them (see Implementation notes). Calls are made one at a time, which keeps us well under Stripe's test-mode rate limit.

Config (in `internal/config`, all optional):

| Env var | Default | Meaning |
|---|---|---|
| `RECONCILE_INTERVAL` | `10m` | How often the server runs the job. `0` turns it off. |
| `RECONCILE_STUCK_AFTER` | `15m` | How old a non-final row must be before step 1 syncs it. |
| `RECONCILE_EVENT_LOOKBACK` | `72h` | How far back step 3 lists events. Stripe keeps them 30 days. |
| `ORDER_EXPIRY` | `24h` | How old an unpaid order must be before step 4 expires it. |

## The job

### 1. Sync rows stuck in a non-final state
If a row's webhook was lost, the row stays in a non-final status. For each such row, last changed more than `RECONCILE_STUCK_AFTER` ago, call the same `Sync` the webhook calls:

| Rows | Call |
|---|---|
| `payments` in `requires_payment_method`, `requires_confirmation`, `requires_action` or `processing` | `payments.Sync(tx, pi_id)` |
| `refunds` in `pending` or `requires_action` **that have** a `stripe_refund_id` | `refunds.Sync(tx, stripe_refund_id)` |
| `disputes` not in a final status (`won`, `lost`, `warning_closed`, `prevented`) | `disputes.Sync(tx, stripe_dispute_id)` |

- Pending refunds with no Stripe id are left to 08's sweeper. It already handles them, and it checks the list before creating again.
- Select by `updated_at`, not `created_at`. A row that just changed probably has its webhook still on the way.
- A payment the customer simply never paid stays `requires_payment_method` and gets synced on every run until step 4 expires it. That is harmless: Stripe returns the same status, and the conditional update changes nothing.
- `Sync` returns `flagged` when a safety check fails (for example, the amount at Stripe differs from ours). There is no event row to store that on, so the flag goes into the report (step 5) and the log.
- `Sync` re-fetches the object under the order lock. So if the webhook arrives during the job, one of them waits for the other, and the second one is a no-op.

### 2. Shared code path
No reconciliation-only state logic. In the code, this means:
- `payments.Sync`, `refunds.Sync` and `disputes.Sync` are used unchanged.
- `internal/webhooks` is split in two:
  - `Handle(ctx, payload, signature)` verifies the signature, then calls
  - `Process(ctx, ev stripe.Event) (Result, error)`. This does the dedupe insert into `stripe_events` (with the same payload stripping), dispatches the event, and stores its status in one transaction. It is the body `Handle` has today.

  Step 3 calls `Process` directly. No signature is needed there: the event came from Stripe's API over TLS, using our secret key.

### 3. Replay events we never stored
Stripe keeps every event for 30 days, delivered or not. So we can ask Stripe for the events we missed.
1. `Events.List` with `created[gte] = now - RECONCILE_EVENT_LOOKBACK` and `types[]` = **every type the webhook handles**: the 5 `payment_intent.*`, the 4 refund types, `charge.refunded` and the 5 `charge.dispute.*` (15 types, under Stripe's limit of 20). The original plan listed only `payment_intent.succeeded`. But every handled type can be lost the same way, and `Process` already handles them all.
2. Drop ids that are already stored: `SELECT id FROM stripe_events WHERE id = ANY($1)`.
3. Process the rest, oldest first, each with `webhooks.Process`. Skip any event with `livemode = true`. Our keys are test-mode only, so one would mean something is badly wrong; put it in the report.
4. If a webhook delivers the same event at the same moment, the `stripe_events` primary key makes one of them a duplicate. Nothing runs twice.

Order of processing doesn't matter. `Sync` always applies Stripe's *current* state, so an old `payment_intent.processing` processed after step 1 already marked the payment `succeeded` changes nothing.

**Why both step 1 and step 3?**
- Step 3 heals within the lookback, and also stores the event, so the audit trail is complete.
- Step 1 heals rows whose events are older than the lookback, or that Stripe never sent at all (for example, a `stripe trigger` mix-up).

### 4. Expire unpaid orders
Orders in `pending` or `awaiting_payment` created more than `ORDER_EXPIRY` ago are moved to `expired`. Their live PaymentIntent is cancelled, so it can't be paid later. Each order gets its own transaction:

1. Lock the order (`LockForPayment`) and check its status again. If it is no longer `pending` or `awaiting_payment`, stop.
2. Lock its live payment `FOR UPDATE`, if there is one. There is at most one, because of `uq_payments_one_live_per_order`.
3. **No live payment:** `UPDATE orders SET status = 'expired', version = version + 1 WHERE id = $1 AND status IN ('pending','awaiting_payment')`. Done.
4. **Live payment:** call `CancelPaymentIntent` with `cancellation_reason = abandoned` and the idempotency key `pi-cancel:{payment_id}`.
   - If the call succeeded or Stripe refused it (`*payments.RejectedError`, for example because the PI is `processing` or `succeeded`), call `payments.Sync(tx, pi_id)`. Then:
     - If the payment is now `canceled`, expire the order as in step 3.
     - If it is now `succeeded`, the customer paid in time. `Sync` has already marked the order paid, booked it and queued fulfilment. Don't expire it.
     - If it is still `processing`, leave it. The order stays `awaiting_payment` and the next run tries again.
   - If the outcome is unknown (timeout, network error, 5xx), roll back. The order stays as it was, and the next run sends the same key.

**Why this is safe against a customer paying at the same moment:** Stripe decides atomically. Either our cancel wins, and the customer's confirm fails, or the confirm wins and our cancel is refused. It can never be both. We expire the order only after `Sync` has seen `canceled` at Stripe.
- While we hold the order lock, `/pay` can't create a new PaymentIntent.
- After the order is `expired`, `CanPay()` refuses `/pay`.
- If a payment somehow succeeds for an expired order, 06's rule flags it: money taken for an order that can't be paid.

`payments.Sync` already locks the order with `FOR NO KEY UPDATE`. Calling it inside this transaction locks it again, which is fine, because it is the same transaction. The `payment_intent.canceled` webhook that follows is a no-op.

Add `orders.Repo.MarkExpired(tx, id)` (a conditional update that fails if no row changed, like `MarkPaid`).

### 5. Report
At the end, build one `Report` (ids, amounts and counts only, never personal data). Log it as a single JSON line: `warn` if it has problems, `info` if clean. `make reconcile` prints it.

**What the run did:** counts of rows synced and changed (per kind), events replayed (per stored status), orders expired, PaymentIntents cancelled, and items that errored.

**Money problems** (each a list of ids):
- *Ledger checks:* the five lists from `ledger.Imbalances` (unbalanced journals, succeeded payments without exactly one journal, over-refunded payments, refunds with wrong journals, orders with the wrong refund status).
- *Amount mismatches:*
  - Paid orders whose succeeded payment's amount or currency differs from the order total.
  - Every `flagged` result from this run's step 1, 3 and 4 calls, with its detail.
- *Money taken for an order that isn't paid:* `succeeded` payments whose order is `cancelled` or `expired`. These need a refund by hand (see "Left for later").
- *Paid orders with no succeeded payment.*
- *PaymentIntents with no payment row.* The original plan said "payments with no order", but `fk_payments_order` makes that impossible in our DB. The real gap is the other way round: `PaymentIntents.List` with `created[gte] = now - lookback`, keeping those with `status = succeeded` or `processing` whose id isn't in `payments`.
  - Example: `/pay`'s commit failed after Stripe created the PI, and the customer paid it anyway.
  - The PI's `metadata.order_id` is included in the report, so a person can match it.

**Things waiting for a person:**
- `stripe_events` with `status = 'flagged'`: count and oldest.
- `outbox` rows that hit the worker's max attempts.
- Refunds `pending` for more than 1 hour.
- Orders `paid` for more than 1 hour with no fulfilment.
- `livemode` events seen in step 3.

## Code
- **`internal/reconcile`** (new package):
  - `Service.Run(ctx) (Report, error)`, `RunLoop(ctx, every)`, and the `Report` type.
  - One file per step: `stuck.go`, `events.go`, `expire.go`, `report.go`.
  - It depends on small interfaces (`PaymentSyncer`, `RefundSyncer`, `DisputeSyncer`, `EventProcessor`, `Gateway`, `Ledger`), not on the concrete services.
- **`internal/payments`:**
  - The Gateway gets `CancelPaymentIntent(ctx, piID, paymentID)`, which must send `PICancelIdempotencyKey(paymentID)` = `pi-cancel:{payment_id}`, and `ListPaymentIntents(ctx, since)`. `Intent` gets an `OrderID` field, read from metadata.
  - `StripeGateway` also gets `ListEvents(ctx, since, types) ([]stripe.Event, error)`. It is used only by reconcile, through reconcile's own interface.
  - The `paymentstest` fake gets all three. It can be set to refuse a cancel (PI already `succeeded`), or to time out on a cancel.
- **`internal/webhooks`:** split `Handle` into `Handle` + `Process`, as described in step 2. Export the list of handled event types, so step 3 and the `stripe-cli` `--events` list can't drift apart. (The Compose file can't import it, so add a test that compares the two.)
- **`internal/orders`:** `MarkExpired`.
- **`cmd/reconcile`:** loads config, opens the pool, wires the same services as `cmd/server`, runs one pass, prints the report, and sets the exit code. The Dockerfile builds it next to `server` and copies it to `/reconcile`.
- **`cmd/server`:** starts `RunLoop` and waits for it on shutdown, like the sweeper.
- **Makefile:** `reconcile: docker compose exec backend /reconcile`.

## Schema (migration `000008`, small)
Partial indexes so each step's scan stays cheap:
- `payments (updated_at) WHERE status IN ('requires_payment_method','requires_confirmation','requires_action','processing')`
- `refunds (updated_at) WHERE status IN ('pending','requires_action') AND stripe_refund_id IS NOT NULL`
- `orders (created_at) WHERE status IN ('pending','awaiting_payment')`

No new tables; the report is logged, not stored. Each index gets a `COMMENT ON`. Use the `database` skill and the `migration-reviewer` agent.

## Tests
Run these against real Postgres with the fake gateway, using `-race`.
- **Main test (Done when):**
  - An order is `awaiting_payment` with a `processing` payment. The fake says the PI is `succeeded`, and there is no `stripe_events` row for its `payment_intent.succeeded` event. `Run` marks the order `paid`, writes one `payment_succeeded` journal and one `order.paid` outbox row, and stores the event as `processed`.
  - A second `Run` changes nothing.
- **Deleted event:** process a `payment_intent.succeeded` webhook, delete its `stripe_events` row, then `Run`. The event is stored again as `processed`, and there is still exactly one journal and one outbox row.
- **Race with the webhook:** run `Run` and the same event's webhook at the same time, many times over. There is always one journal, one outbox row, and one `stripe_events` row.
- **Two runs at once:** the second one sees the advisory lock and does nothing.
- **Stuck refund and dispute:**
  - A `pending` refund with a Stripe id whose `refund.updated` was lost becomes `succeeded`, with one journal.
  - A dispute whose `funds_withdrawn` was lost gets its journal.
- **Expiry:**
  - An old `pending` order with no payment becomes `expired`, with no Stripe call.
  - An old `awaiting_payment` order with a `requires_payment_method` PI: the cancel is sent with key `pi-cancel:{payment_id}`, the payment becomes `canceled`, and the order `expired`. `/pay` then returns `409`.
  - Cancel refused because the PI is `succeeded`: the order becomes `paid` (via `Sync`), not `expired`, and the ledger balances.
  - Cancel refused because the PI is `processing`: the order stays `awaiting_payment`.
  - Cancel times out: nothing changes, and the next run sends the same key.
  - A young order is not touched.
- **Flagged:** a stuck payment whose amount differs at Stripe is listed in the report, and nothing changes.
- **Report:** build each problem on purpose (an orphan PI in the fake, money on an expired order, a flagged event, a dead outbox message) and check that each one appears in the right list. A clean database gives an empty report and exit code `0`.
- **Events filter:** a test that the exported handled-types list matches the `stripe-cli` `--events` list in `docker-compose.yml`.
- **Check queries:** all of `ledger.Imbalances` is empty after the race tests.

## Testing in Stripe test mode
- **Lost webhook:** `docker compose stop stripe-cli`, then pay an order with `4242 4242 4242 4242`. The order stays `awaiting_payment`. Run `make reconcile`: the order is `paid`, with one journal, and the report lists one replayed event. `docker compose start stripe-cli`.
- **Deleted event:** delete a processed `payment_intent.succeeded` row from `stripe_events` and run `make reconcile`. The row comes back and nothing else changes. `stripe events resend <evt>` is then a duplicate.
- **Expiry:** set `ORDER_EXPIRY=1m`, create an order, call `/pay` but don't confirm. Wait, then run `make reconcile`. The order is `expired` and the PI shows as cancelled (`abandoned`) in the Dashboard.
- **Orphan PI:** `stripe payment_intents create --amount 500 --currency usd --confirm --payment-method pm_card_visa`, then run `make reconcile`. It is listed under PaymentIntents with no payment row.

## Done when
- Deleting a stored event and running the job restores the correct paid state **exactly once**: one `paid` transition, one `payment_succeeded` journal, one `order.paid` outbox row. This holds even if the webhook arrives at the same time, or the job runs twice.
- A lost refund or dispute event is healed the same way.
- Old unpaid orders are expired and their PaymentIntents cancelled, and an order the customer paid at the last moment is never expired.
- `make reconcile` prints a report that is empty on a healthy database and lists every kind of problem above when one is created.

## Left for later
- **Alerting** on a non-empty report: planned in [10b](10b-observability.md). Storing reports in a table to see trends.
- **Automatic refunds** of money taken for cancelled or expired orders. For now these are reported, and refunded by hand, because the order isn't `paid` (see 08 "Left for later").
- **Reconciling balance transactions and payouts** (fees, settlement amounts) against the ledger.
- **Healing beyond 30 days.** Events older than that are gone from Stripe. Step 1 still heals the rows, but the events are never stored.

## Implementation notes
- **Stripe docs checked** (`stripe docs api`): cancel works from `requires_payment_method`, `requires_capture`, `requires_confirmation`, `requires_action` and, rarely, `processing`; a `succeeded` PI gets a 400 (`payment_intent_unexpected_state`), which `safeError` turns into a `*payments.RejectedError`. `GET /v1/events` goes back 30 days and takes `types[]` (at most 20) and `created[gte]`.
- **Advisory lock:** `pg_try_advisory_xact_lock(reconcile.LockKey)` in a transaction held for the whole run, instead of the session-level `pg_try_advisory_lock`. The lock is released when that transaction ends, so it can never stay behind on a pooled connection. A second run returns `reconcile.ErrAlreadyRunning`; `cmd/reconcile` exits `1` for it.
- **Handled event types:** 15, from `webhooks.HandledTypes()`. The Compose `--events` list had only 14 (it was missing `charge.refund.updated`); it now matches, and `internal/webhooks/webhooks_test.go` checks this.
- **`Process` payload:** a webhook stores its raw body. A replayed event stores `json.Marshal(stripe.Event)`, stripped the same way.
- **"Changed" counts:** `Sync` returns `ok` whether or not anything changed, so step 1 reads the row's status before and after `Sync` in the same transaction. The payments `Sync` always rewrites the row, so `updated_at` moves on every sync of an unpaid PI. Because of that, an abandoned PI is synced at most once per `RECONCILE_STUCK_AFTER`, not on every run.
- **Paging instead of "at most 100 per run":** each step walks every candidate with keyset paging (`(updated_at, id) > last seen`, 100 per query). With a fixed `LIMIT 100`, 100 rows that never heal (flagged, a refund still pending at Stripe, a PI stuck in `processing`) would hold the first slots forever, and nothing behind them would ever be synced or expired. Step 3 processes every missing event, oldest first. Report lists are still capped at 100 ids.
- **Step failures vs item failures:** a failed item (a Sync error, a cancel timeout) is logged, counted in `did.errors` and retried next run. A step that cannot run at all (database down, a Stripe list call failed) does not stop the others: `Run` returns the report plus the steps' errors joined, and `make reconcile` prints the report and exits `1`. `did.errors > 0` also counts as a problem (exit `2`).
- **Payload stripping:** `Process` (webhooks and replays) now also removes `last_payment_error.payment_method` (billing details) from stored payloads, under `data.object` and `data.previous_attributes`.
- **Orphan PIs:** `metadata.order_id` goes into the report only if it is a UUID; a PaymentIntent made in the Dashboard can carry any text there.
- **Report limits:** The waiting checks use `outbox.DefaultMaxAttempts` (now exported; the server uses the worker's defaults). `ledger.Imbalances` got JSON tags.
- **Fake gateway:** a cancel is refused by the PI's status (`processing`/`succeeded`), as Stripe does, and `SetFailCancel` simulates a timeout. Its list calls ignore `since`.
- **Tests** (`internal/reconcile`, real Postgres): besides the plan's list, `TestExpireRacesCustomerPaying` races expiry against the customer paying (the fake's `Confirm` and `CancelPaymentIntent` are atomic, like Stripe) and checks that the order is either expired with nothing booked or paid once. The run scans the whole shared test database, so tests make their own rows old with triggers off (`session_replication_role = replica`) and check report lists for their own ids, never for being empty. "`/pay` then returns 409" is checked as `payments.Start` returning `ErrNotPayable`, which the handler maps to `409`.
- **stripe-go logging turned off:** stripe-go's default logger printed every Stripe error response body (a whole PaymentIntent) to stderr, which breaks the "never log a raw `*stripe.Error`" rule. `NewStripeGateway` now builds its client with a `LevelNull` logger; our `safeError` summaries are still logged. This affected every refused call (refunds too), not only reconcile.
- **Flags are recorded once per run,** even when step 1 and step 4 both sync the same flagged payment.
- **Postman:** `postman/` holds a collection for the whole flow (features 03-09) plus a local environment, in Postman's v3 YAML format (one `*.request.yaml` per request; Postman's Local Mode no longer opens v2.1 JSON). The reconciliation folders need a `make reconcile` step in a terminal.
