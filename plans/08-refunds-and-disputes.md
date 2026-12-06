# 08 - Refunds and Disputes

## Goal
There are two ways money goes back to a customer. We must record both correctly.
1. **Refunds.** We start these through our API. A refund can be for the full amount or part of it. The total refunded must never be more than the payment, even if many requests come in at the same time.
2. **Disputes** (also called chargebacks). The customer's bank starts these, not us. We save them, add them to the ledger, and show them on the order. Evidence is sent from the Stripe Dashboard. Doing that from code is optional.

The rules from 05-07 still apply:
- Every Stripe write uses an idempotency key built from our own ids.
- Webhooks fetch the object again from Stripe. We never trust the data inside the webhook.
- State changes are conditional, so a repeated event changes nothing.
- Each ledger journal is written only once. A unique key in the database makes sure of this.

> Before coding, use the `stripe-docs` skill to check two things: the event names for refunds and disputes in the API version that stripe-go v87 uses (older versions used `charge.refund.updated` instead of `refund.updated`), and the test cards in "Testing in Stripe test mode" below.

## How it fits with the existing code
- **Always lock rows in the same order: order, then payment, then refund or dispute.** `/pay` and `payments.Sync` already lock the order first and the payment second. Refunds and disputes lock their own row last. If two pieces of code locked rows in a different order, they could wait for each other forever (a deadlock).
- **Only one function changes a refund.** `refunds.Apply(tx, row, stripeRefund)` is the only code that changes a refund's status, writes refund journals, or updates the order's refund status. The API, the webhooks, the sweeper and 09's reconciliation all call it. `disputes.Sync` does the same job for disputes.
- **We don't call Stripe while the order is locked when creating a refund.** This is different from `/pay`. First we save a `pending` refund row, which holds back (reserves) the amount. Then we call Stripe. So the lock is held for only a few milliseconds.
- **Webhooks do call Stripe while holding the lock,** like `payments.Sync`. This way, the last event to finish always has Stripe's newest data.

## Refunds

### Refund statuses
A refund has the same status as at Stripe: `pending`, `requires_action`, `succeeded`, `failed` or `canceled`.

| From | Can change to | Why |
|---|---|---|
| `pending`, `requires_action` | any status | We follow Stripe. |
| `succeeded` | `failed` only | Stripe can fail a refund *after* it succeeded, for example if the card account was closed. So, unlike a payment, `succeeded` is not the end. |
| `failed`, `canceled` | nothing | These are final. |

If Stripe reports any other change (for example `succeeded` back to `pending`), we flag it and change nothing.

**Amount left to refund** = `payment.amount` minus the refunds that are `pending`, `requires_action` or `succeeded`.
- A `pending` refund counts, so it holds back its amount.
- A `failed` or `canceled` refund doesn't count, so its amount can be refunded again.

### `POST /orders/{id}/refund`
Body: `{"amount": 1500, "reason": "requested_by_customer"}`.
- `amount` is optional. It is in minor units (cents) and must be more than 0. If it's missing, we refund everything that is left. The client never sends a currency; we take it from the payment row.
- `reason` is optional. It must be one of Stripe's values: `duplicate`, `fraudulent` or `requested_by_customer` (the default).
- The `Idempotency-Key` header is required. The existing middleware handles it, the same as for `/pay`. The same key with the same body returns the saved response. The same key with a different body returns `422`.

Steps:
1. **Transaction 1: reserve the amount.**
   - Lock the order with `SELECT ... FROM orders WHERE id = $1 FOR UPDATE`. If it doesn't exist, return `404`. If its status isn't `paid` or `partially_refunded`, return `409`.
   - Lock the order's `succeeded` payment with `FOR UPDATE`. There can only be one, because of the one-live-payment index.
   - If the payment has an open dispute (any status except `won`, `warning_closed` or `prevented`), return `409`. Stripe refuses refunds on a disputed charge anyway. And if the dispute was lost, the customer already got the money back, so a refund would pay them twice.
   - Work out the amount left to refund. If `amount` is more than that, or nothing is left, return `409`. Put the amount left in the error message.
   - Insert a `refunds` row with `status = 'pending'`, `source = 'api'` and our own `id`. Commit.
2. **Call Stripe, with no lock held.** Call `Refunds.Create` with `payment_intent`, `amount`, `reason`, `metadata.refund_id` and `metadata.order_id`. Use the idempotency key `refund:{refund_id}`.
3. **Transaction 2: save Stripe's answer.** Lock the order, the payment and the refund. Save `stripe_refund_id`, then call `refunds.Apply` with the refund Stripe returned. In test mode, card refunds usually come back `succeeded` straight away. So the ledger journal and the new order status are often written here, before any webhook arrives.
4. Return `202` with `{id, status, amount, currency}`. The client can see the final state with `GET /orders/{id}`.

If the Stripe call fails:
- **Stripe clearly says no** (a 4xx `invalid_request_error`, such as `charge_already_refunded` or `charge_disputed`). Transaction 2 marks the refund `failed`, saves a safe `failure_reason`, and returns `409`. The amount can be refunded again.
- **We don't know what happened** (timeout, network error or 5xx). Stripe may or may not have made the refund. Keep the row `pending`, log a warning, and still return `202` with `status: pending`. The sweeper (below) will finish it. Never mark it `failed`, because the refund might exist at Stripe.
- As in 05, never log or wrap a raw `*stripe.Error`. Use `safeError`.

### The sweeper: finishing stuck refunds
If the server crashes or times out between step 2 and step 3, we are left with a `pending` row with no `stripe_refund_id`. It still holds back its amount, so it can't cause too much to be refunded. But someone has to finish it.

`refunds.RetryStuck(ctx)` runs every minute. `cmd/server` starts it next to the outbox worker. It looks at every `pending` row with no `stripe_refund_id` that is more than 2 minutes old:
1. Ask Stripe for all refunds on the payment (`Refunds.List` with `payment_intent`). Look for one with `metadata.refund_id` equal to our row's id.
2. If found: save its id and call `Apply`.
3. If not found: create it again with the same key, `refund:{refund_id}`, then call `Apply`.

**Always check the list first.** Stripe forgets idempotency keys after 24 hours. If a row has been stuck longer than that and we just created the refund again, the customer would get a second, real refund. The list check protects us after the key has expired.

Each row gets its own transaction and is locked with `FOR UPDATE SKIP LOCKED`. So if two copies of the server are running, they never work on the same row.

### `refunds.Apply(tx, row, r)`
When this is called, the order, payment and refund are already locked. `r` was fetched from Stripe, never taken from a webhook.
1. **Safety checks.** If any fail, return `flagged` and change nothing:
   - `r.payment_intent` isn't our row's payment, or
   - `r.amount` or `r.currency` doesn't match our row, or
   - the status change isn't allowed (see the table above).
2. **Update the refund:** `UPDATE refunds SET status = $new, failure_reason = $r ... WHERE id = $1 AND status = $old`. If no row changed, this is a repeat, so stop.
3. **Write to the ledger:**
   - Changed to `succeeded`: write a `refund_succeeded` journal (debit `revenue`, credit `stripe_receivable`).
   - Changed from `succeeded` to `failed`: write a `refund_reversed` journal (debit `stripe_receivable`, credit `revenue`), because the money came back to us.
   - Changed from `pending` to `failed` or `canceled`: no journal, because nothing was ever written.
4. **Update the order status.** Add up the `succeeded` refunds:
   - total is 0: `paid`
   - total is less than the payment: `partially_refunded`
   - total equals the payment: `refunded`

   Run `UPDATE orders SET status = $target, version = version + 1 WHERE id = $1 AND status IN ('paid','partially_refunded','refunded') AND status <> $target`.

   The status is worked out from the refunds every time, not moved one step at a time. So events can arrive in any order and the order still ends up correct. If a refund fails after it succeeded, the order can go back from `refunded` to `partially_refunded` or `paid`. `paid_at` stays set; the existing check constraint allows that.

### Refunds made outside our API
Someone might make a refund in the Stripe Dashboard or with the `stripe` CLI. Such a refund has no `metadata.refund_id`. When a webhook tells us about one for a PaymentIntent we know, we insert a row with `source = 'dashboard'` (`ON CONFLICT (stripe_refund_id) DO NOTHING`) and call `Apply`. If we didn't, our ledger and order status would be wrong without anyone noticing. A refund for a PaymentIntent we don't know is saved as `ignored`.

## Disputes

### How disputes work
The customer's bank opens a dispute. Stripe then takes the disputed amount, plus a dispute fee, from our balance straight away (`charge.dispute.funds_withdrawn`). If we win, the money comes back (`charge.dispute.funds_reinstated`). An inquiry (a `warning_*` status) moves no money.

Dispute statuses: `warning_needs_response`, `warning_under_review`, `warning_closed`, `needs_response`, `under_review`, `won`, `lost`, `prevented`.

The final ones are `won`, `lost`, `warning_closed` and `prevented`. A dispute never leaves a final status. If Stripe says it did, we flag it.

### `disputes.Sync(tx, disputeID)`
This works like `payments.Sync`:
1. Fetch the dispute from Stripe and find our payment by its PaymentIntent. If the payment isn't ours, return `ignored`.
2. Lock the order, then the payment. Then fetch the dispute from Stripe with `expand: ["balance_transactions"]`.
3. Insert or update the `disputes` row (`ON CONFLICT (stripe_dispute_id)`). The status update never moves a dispute out of a final status.
4. For each balance transaction on the dispute, write a ledger journal, keyed by the balance transaction's id (see below). If it's already written, skip it. This one rule handles both money taken and money returned, whichever event arrives and in whatever order.

"Flag the order" means we work it out when reading; we don't store it on the order. `GET /orders/{id}` gets a `dispute` field (`status`, `amount`, `reason`, `evidence_due_by`), read from `disputes`. The order's own status doesn't change, which keeps the order states simple.

### Evidence
Evidence is sent from the Dashboard. In test mode, typing `winning_evidence` or `losing_evidence` in the "additional information" field decides whether we win or lose. Sending evidence from code (`Disputes.Update` with `evidence` and `submit: true`) is optional and not needed to finish this feature.

## Ledger changes
New accounts (added to the account `CHECK`):

| Account | Type | Meaning |
|---|---|---|
| `dispute_losses` | expense | Money taken back by a dispute |
| `stripe_fees` | expense | Dispute fees (and later, normal payment fees) |

New journal kinds:

| Kind | Unique per | Entries |
|---|---|---|
| `refund_succeeded` | `refund_id` | debit `revenue`, credit `stripe_receivable` |
| `refund_reversed` | `refund_id` | debit `stripe_receivable`, credit `revenue` |
| `dispute_funds_withdrawn` | `stripe_balance_transaction_id` | debit `dispute_losses` (amount), debit `stripe_fees` (fee), credit `stripe_receivable` (amount + fee) |
| `dispute_funds_reinstated` | `stripe_balance_transaction_id` | the opposite, using this balance transaction's own amount and fee |

We copy dispute amounts and fees from Stripe's balance transaction. We never calculate them ourselves, because the fee is different in each country and may be given back when we win. If the fee is 0, we skip the fee entry; the journal still balances.

**Be careful with 07's unique key.** 07 has `UNIQUE (kind, payment_id)` on journals. Refund journals also have a `payment_id`, so a second partial refund on the same payment would break that rule.
- If 07 isn't merged yet: make it a partial unique index `WHERE kind = 'payment_succeeded'` in `000005`.
- If 07 is already merged: replace it in 08's migration. Never edit a committed migration.

## Schema (a new migration, after 07's)
- **`payments`:** add `UNIQUE (id, currency)`, so refunds and disputes can point to a payment and its currency together.
- **`refunds`:**
  - Columns: `id uuid`, `order_id uuid`, `payment_id uuid`, `stripe_refund_id text` (empty until Stripe answers, `UNIQUE`, `CHECK ~ '^re_'`), `amount bigint` (`CHECK > 0`), `currency char(3)`, `reason text` (`CHECK`: Stripe's three values), `status text` (`CHECK`: the five statuses), `source text` (`CHECK IN ('api','dashboard')`), `failure_reason text`, `created_at`, `updated_at` (set by a trigger).
  - Foreign key `(payment_id, currency)` to `payments (id, currency)`, and `order_id` to orders.
  - Partial index on `(created_at) WHERE status = 'pending' AND stripe_refund_id IS NULL`, so the sweeper is fast.
  - **Safety trigger:** a `BEFORE INSERT OR UPDATE` trigger locks the payment row (`FOR UPDATE`) and raises an error if the active refunds would add up to more than `payment.amount`. The code already checks this under the lock. The trigger means even a bug can't refund too much.
  - One edge case: a Dashboard refund might arrive while one of our `pending` refunds is holding back the rest of the amount. Its webhook will fail with `500` until our refund fails at Stripe and frees the amount. Stripe keeps retrying, so it sorts itself out.
- **`disputes`:** `id uuid`, `stripe_dispute_id text UNIQUE` (`CHECK ~ '^(du|dp)_'`), `order_id`, `payment_id`, `amount bigint` (`CHECK > 0`), `currency char(3)`, `reason text`, `status text` (`CHECK`: the eight statuses), `evidence_due_by timestamptz`, `created_at`, `updated_at`, `closed_at`. Same foreign key to payments as `refunds`.
- **`ledger_journals`:** add the new kinds to the `kind` `CHECK`. Add two optional columns, `refund_id uuid` (foreign key) and `stripe_balance_transaction_id text`. Add a partial unique index on `(kind, refund_id) WHERE refund_id IS NOT NULL` and `UNIQUE (stripe_balance_transaction_id)`. Fix 07's unique key as described above.
- **`ledger_entries`:** add the new accounts to the account `CHECK`.
- Every new table, unique key and trigger gets a `COMMENT ON` saying what rule it protects. The down migration removes everything in reverse order and puts 07's constraints back.
- Use the `database` skill and the `migration-reviewer` agent.

## Code
- **`internal/payments`:** the Gateway (and the `paymentstest` fake) gets `CreateRefund`, `GetRefund`, `ListRefunds(piID)` and `GetDispute` (with balance transactions expanded). The fake can be set to fail, to time out *after* creating the refund, or to fail a refund later.
- **`internal/refunds`:** `Service.Create` (transaction 1, Stripe call, transaction 2), `Apply`, `Sync(tx, stripeRefundID)` for webhooks, and `RetryStuck`.
- **`internal/disputes`:** `Sync`.
- **`internal/ledger`:** `RecordRefund`, `RecordRefundReversed` and `RecordDisputeBalanceTransaction`. Add the check queries below to `Imbalances`.
- **`internal/http/refunds.go`:** the new endpoint. In `orders.go`, `GET /orders/{id}` gets `refunded_amount`, `refunds[]` and `dispute`.
- **`internal/webhooks`:** send each event to the right place:
  - `refund.created`, `refund.updated`, `refund.failed` go to `refunds.Sync(object id)`.
  - `charge.refunded`: get all refunds for the charge's PaymentIntent and `Sync` each one. This catches Dashboard refunds if a `refund.*` event was missed.
  - `charge.dispute.created`, `.updated`, `.closed`, `.funds_withdrawn` and `.funds_reinstated` go to `disputes.Sync(object id)`.
  - As in 06: a failed safety check is saved as `flagged` and returns `200`; an error rolls back and returns `500`. Events saved as `ignored` before 08 was built can be run again by deleting their row and resending them.
- Add the new event types to the `--events` list of the `stripe-cli` service, and to the `stripe listen` command in the docs and the `stripe-integration` skill.

### Check queries (each should return no rows)
```sql
-- 1. No payment has been refunded too much
SELECT p.id FROM payments p JOIN refunds r ON r.payment_id = p.id
WHERE r.status IN ('pending','requires_action','succeeded')
GROUP BY p.id, p.amount HAVING sum(r.amount) > p.amount;

-- 2. Every succeeded refund has exactly one refund_succeeded journal for its amount,
--    and every refund that failed after succeeding also has one refund_reversed journal
-- 3. Each order's status matches the total of its succeeded refunds
```

## Tests
Run these against real Postgres with the fake gateway, using `-race`.
- **Main test (Done when):** on a 100.00 payment, send two refunds of 60.00 at the same time. One gets `202`, the other `409`. Then send many requests with different amounts: the active refunds never add up to more than the payment.
- **Safety trigger:** insert refund rows directly, skipping the service, so they add up to more than the payment. The trigger refuses.
- **Partial, then full:** refund 30, then 70. The order goes to `partially_refunded`, then `refunded`. There are two `refund_succeeded` journals and the ledger balances. A third refund gets `409`.
- **Idempotency:** send the same `Idempotency-Key` twice. There is one refund row, one Stripe call (or calls with the same `refund:{id}` key), and the same response.
- **Stripe says no:** Stripe returns `charge_already_refunded`. The refund becomes `failed`, the API returns `409`, and the amount can be refunded again.
- **Timeout after creating:** the fake creates the refund, then times out. The API returns `202 pending`. `RetryStuck` finds the refund in the list and doesn't create a second one. Do the same with a row older than 24 hours (the key has "expired" in the fake): still only one refund.
- **Webhooks:**
  - Sending `refund.updated` 10 times at once changes the state only once.
  - `refund.failed` arriving before `refund.created` still ends in the right state.
  - Succeeded, then failed, writes `refund_reversed` and moves the order status back.
  - A Dashboard refund (no metadata) is saved with `source = 'dashboard'`.
- **Disputes:**
  - `created` saves a row and shows the flag on the order, with no ledger entry.
  - `funds_withdrawn` writes one journal with the amount and the fee. Repeated or out of order, there is still only one.
  - `funds_reinstated` writes the opposite journal.
  - A refund request during an open dispute gets `409`.
- **Lock order:** a refund request, a `refund.updated` and a repeated `payment_intent.succeeded` for the same order, all at the same time, finish without a deadlock.
- **Check queries:** all return no rows after the concurrency tests.

## Testing in Stripe test mode
- **Refund:** pay with `pm_card_visa` and call the endpoint. You should see a `refund_succeeded` journal and the order `partially_refunded` or `refunded`.
- **Refund that fails later:** pay with `pm_card_refundFail` (4000 0000 0000 5126). The refund succeeds first, then a `refund.failed` event arrives.
- **Dispute:** pay with `pm_card_createDispute` (4000 0000 0000 0259) for a fraud dispute, or `pm_card_createDisputeInquiry` for an inquiry. Win or lose it in the Dashboard using the evidence text above.
- Resend any of these events with `stripe events resend`. Nothing should change.

## Done when
- Two refunds sent at the same time that together are more than the payment: one is rejected. The database trigger also rejects it if the code check is skipped.
- Partial refunds add up correctly. The order goes `paid` -> `partially_refunded` -> `refunded`, and back again if a refund fails after it succeeded.
- If Stripe's answer to a refund is lost, the sweeper finishes the refund without refunding twice, even after 24 hours.
- Disputes are saved and shown on `GET /orders/{id}`. Money taken and money returned each produce exactly one balanced journal.
- Repeated or out-of-order refund and dispute events change nothing. All check queries return no rows.

## Left for later
- **Refund before fulfilment.** If an order is fully refunded before the 07 worker runs, it still gets fulfilled. A real shop would stop the fulfilment. That needs the worker to check the order status first.
- **Refunding a flagged payment** (from 06: money taken for a cancelled order). This needs an admin action, because the order isn't `paid`.
- **Sending evidence from code**, and alerts before a dispute's deadline.
- **Payment fees** (07) and refund fees; payouts.

## Implementation notes
- **Migration `000007_refunds_disputes`.** Built as planned, with these differences:
  - Refunds and disputes point at payments through the existing `uq_payments_id_order_currency (id, order_id, currency)` key from 07, so no new `UNIQUE (id, currency)` was needed. This key is stronger: the refund's order must also be the payment's order.
  - `stripe_refund_id` also allows `pyr_...` (Stripe uses it for some non-card refunds).
  - `refunds.reason` is nullable, because a Dashboard refund may have no reason.
  - `ck_refunds_dashboard_has_stripe_id`: a dashboard refund always has a Stripe id.
  - `ledger_journals` also gets `dispute_id`. FKs `(refund_id, payment_id)` and `(dispute_id, payment_id)` tie a journal to the right payment, and `ck_ledger_journals_kind_refs` makes each kind carry exactly its own references.
  - 07's `uq_ledger_journals_kind_payment` became the partial index `uq_ledger_journals_payment_succeeded`.
  - The down migration refuses to run once a refund or dispute journal exists, because the ledger is append-only.
- **Idempotency and the two transactions.** The idempotency middleware's own transaction is used as transaction 2, so the saved response commits with Stripe's answer. Transaction 1 runs on its own.
  - The refund id is a UUIDv5 of (order id, `Idempotency-Key`) (`refunds.NewID`). A retry whose first attempt already reserved a row finds that row instead of reserving a second one.
  - If that row is still `pending` with no Stripe id, the retry does the sweeper's list-then-create (`findOrCreate`). It never just creates again, which matters once Stripe has forgotten the key (found in the payment-safety review).
- **"Stripe clearly says no"** is `*payments.RejectedError`: any 4xx except 409 and `idempotency_error`. Every other gateway error leaves the refund `pending`.
- **Webhooks.** `charge.refund.updated` (deprecated, but still sent) is handled like `refund.updated`. `charge.refunded` reads only `payment_intent` from the payload and syncs every refund on it from Stripe.
- **Payload stripping.** `receipt_email`, `shipping` and dispute `evidence` are also removed from stored event payloads (personal data).
- **Dispute balance transactions** are always included on the dispute object, which can't be expanded, so `GetDispute` uses no `expand`.
- **Refunds are booked only for orders that are `paid`, `partially_refunded` or `refunded`.**
  - `awaiting_payment` returns an error (500) so Stripe retries after `payment_intent.succeeded` has been processed.
  - Any other status is flagged and nothing is recorded. This covers money taken for a cancelled order (06), whose revenue was never booked.
  - Stripe's refund id is saved only after `Apply`'s checks pass, so a flagged refund changes nothing.
- **`GET /orders/{id}`** adds `refunded_amount`, `refunds[]` and `dispute` (the latest one, or `null`). `payment_status` keeps its 03 meaning (`paid` or `unpaid`).
- **Sweeper.** It runs every minute in `cmd/server`, next to the outbox worker. It takes rows older than `refunds.StuckAfter` (2 minutes).
- **Known limits, left as they are:**
  - Dispute balance transactions are in the account's settlement currency. A charge in another currency gets its dispute flagged and not booked. This is safe, and fine while the shop is single-currency.
  - A refund request holds two DB connections, the idempotency transaction and transaction 1. The pool size is not capped.
  - The sweeper and `charge.refunded` call Stripe while holding the order lock, as webhooks already do. Meanwhile, other requests for that order may hit `lock_timeout` and return 500.
- **Tests.**
  - `internal/http/refunds_test.go` and `disputes_test.go` cover every item in "Tests", plus a retry after both idempotency keys have expired and a refund of a flagged payment.
  - `internal/db/schema_test.go` covers the trigger, including two concurrent writers.
  - `internal/ledger/refunds_test.go` shows the check queries catch real problems.
  - `-race` could not run on the dev machine (no gcc). CI runs it.
