# 07 - Ledger and Fulfilment

## Goal
When a payment succeeds, the transaction that marks the order `paid` should also do two more things:
1. Record the money in a double-entry ledger (Stripe now owes us the amount).
2. Leave a note that the order needs to be fulfilled (an outbox row).

A background worker picks up that note and fulfils the order. The ledger entries and the outbox row are written exactly once. The worker might run more than once for the same order, but a unique key makes sure the order is only fulfilled once. This feature adds no new Stripe calls.

## Where it fits in
In feature 06, `payments.Service.Sync` already decides, while holding the order lock, whether a success should pay the order (`payOrder`). The new writes go **inside `if payOrder`, straight after `orders.MarkPaid`**, in the same transaction:

```go
if payOrder {
    MarkPaid(...)                                  // only updates if status = 'awaiting_payment'
    ledger.RecordPaymentSucceeded(ctx, tx, ...)    // new
    outbox.Enqueue(ctx, tx, "order.paid", orderID) // new
}
```

They must never run anywhere else: not when the order was already paid, not for a replayed event, and not when the event was flagged.

Several things stop the same payment from being processed twice. Each one backs up the one before it:
- **Event dedupe.** The `stripe_events` primary key rejects an event we've already seen.
- **The order lock.** `LockForPayment` makes two different events for the same PaymentIntent wait for each other. The second one finds the payment already `succeeded` and stops there.
- **The conditional update.** `MarkPaid` only updates an order that is `awaiting_payment`, and returns an error if nothing changed. With the lock held that should never happen, so if it does, we roll back everything (no ledger, no outbox) and let Stripe retry. We don't skip it quietly, because it means one of our assumptions is wrong.
- **Unique keys in the database.** The ledger allows one journal per payment, and the outbox allows one row per order. Even if the code had a bug, the database would refuse a second copy and the transaction would fail.

`Sync` doesn't know which Stripe event triggered it, and the reconciliation job in 09 will call it with no event at all. So the ledger and the outbox are keyed by our own ids (`payment_id`, `order_id`), not by Stripe event ids.

## Ledger

### How it works
The ledger is double-entry and append-only. Each business event is a **journal**, and each journal has two or more **entries**. An entry debits or credits one account with a positive amount. In every journal, the debits add up to the credits.

07 needs only two accounts. They are a fixed list in a `CHECK` constraint, and 08 will add more in its own migration.

| Account | Type | What it means |
|---|---|---|
| `stripe_receivable` | asset | Money Stripe is holding for us and will pay out |
| `revenue` | income | What we earned from sales |

07 writes one kind of journal, when a payment succeeds:

| Account | Debit | Credit |
|---|---|---|
| `stripe_receivable` | amount | |
| `revenue` | | amount |

The amount and currency come from our `payments` row. By this point `Sync` has already checked them against Stripe's PaymentIntent and the order total.

### Schema (new migration `000005_ledger`)
- `ledger_journals`: `id uuid`, `kind text` (`CHECK kind IN ('payment_succeeded')`), `order_id uuid`, `payment_id uuid` (FK to payments), `currency char(3)`, `created_at`.
  - `UNIQUE (id, currency)`, so entries can reference the journal together with its currency (see below).
  - `UNIQUE (kind, payment_id)`: a payment can have only one `payment_succeeded` journal, and the database enforces it. Refunds and disputes in 08 will be keyed by their own ids (`refund_id`, `dispute_id`), so 08 adds nullable columns and partial unique indexes for them.
- `ledger_entries`: `id uuid`, `journal_id uuid`, `account text` (`CHECK`), `direction text` (`CHECK IN ('debit','credit')`), `amount bigint` (`CHECK amount > 0`), `currency char(3)`, `created_at`.
  - A composite FK on `(journal_id, currency)` to `ledger_journals (id, currency)` keeps an entry's currency the same as its journal's. `payments` uses the same trick.
  - Indexes on `(account)` for balance queries and on `(journal_id)`.
- **Append-only:** a `BEFORE UPDATE OR DELETE` trigger on both tables raises an error. Mistakes are fixed by adding a reversing journal (08), never by editing rows.
- **Balanced at commit:** a constraint trigger on `ledger_entries`, `DEFERRABLE INITIALLY DEFERRED`, checks at commit time that each journal has at least two entries and that its debits equal its credits. If a journal doesn't balance, the whole transaction fails and the order isn't paid either. The code already builds balanced entries; the trigger is there in case it doesn't.
- Every table, the unique key and both triggers get a `COMMENT ON` explaining the rule they protect.
- The down migration drops everything in reverse order: triggers, functions, entries, then journals.

### Code: `internal/ledger`
- `Repo.RecordPaymentSucceeded(ctx, tx db.DBTX, p PaymentPosted)` inserts the journal and its two entries. `PaymentPosted` holds `OrderID`, `PaymentID`, `Amount` and `Currency`.
- `Repo.Imbalances(ctx)` runs the check queries below. The tests use it now, and 09's report will use it later.
- There is no HTTP endpoint in 07. Balances can be read with SQL, and an endpoint can come later.

### Check queries
Both should always return no rows.

```sql
-- 1. Every journal balances
SELECT journal_id
FROM ledger_entries
GROUP BY journal_id
HAVING sum(amount) FILTER (WHERE direction = 'debit')
    <> sum(amount) FILTER (WHERE direction = 'credit');

-- 2. Every succeeded payment on a paid order has exactly one journal, for the right amount
SELECT p.id
FROM payments p
JOIN orders o ON o.id = p.order_id
LEFT JOIN ledger_journals j ON j.payment_id = p.id AND j.kind = 'payment_succeeded'
LEFT JOIN ledger_entries e ON e.journal_id = j.id AND e.account = 'stripe_receivable' AND e.direction = 'debit'
WHERE p.status = 'succeeded' AND o.status IN ('paid','partially_refunded','refunded')
GROUP BY p.id, p.amount
HAVING count(DISTINCT j.id) <> 1 OR coalesce(sum(e.amount), 0) <> p.amount;
```

### Left for later
- **Refunds and disputes (08).** A refund is a reversing journal (debit `revenue`, credit `stripe_receivable`) keyed by `refund_id`. A dispute debits `disputes` and credits `stripe_receivable`, plus the dispute fee. 08 adds these accounts and journal kinds.
- **Stripe fees.** The fee is on the charge's balance transaction (`latest_charge.balance_transaction.fee`), which needs an extra Stripe call or an expand. This is optional and can come later, either as a `stripe_fees` expense journal or as part of 09. Until then, revenue is recorded gross.
- **Payouts** (moving money from Stripe to the bank) are out of scope.

## Fulfilment

### What "exactly once" means here
"Fulfilled exactly once" is really three separate promises:
- **The decision is recorded exactly once.** There is one outbox row per paid order, written in the same transaction that marks it paid. Either both are saved or neither is.
- **The worker may run more than once.** It can crash after doing the work but before marking the row as done, and then it will pick the row up again.
- **The order is still fulfilled once.** The worker inserts a `fulfilments` row, unique per order, in the same transaction as the work. If it runs again, the row is already there and it does nothing.

### Schema (new migration `000006_outbox_fulfilments`)
- `outbox`: `id uuid`, `topic text` (`CHECK topic IN ('order.paid')`), `order_id uuid` (FK), `payload jsonb` (ids only, never secrets or personal data), `attempts integer NOT NULL DEFAULT 0`, `last_error text`, `available_at timestamptz NOT NULL DEFAULT now()`, `created_at`, `processed_at timestamptz`.
  - `UNIQUE (topic, order_id)`: an order can only ever get one `order.paid` message. This is what makes "one outbox row" something the database guarantees.
  - A partial index `ix_outbox_pending ON outbox (available_at) WHERE processed_at IS NULL` keeps the worker's query fast.
- `fulfilments`: `id uuid`, `order_id uuid` (FK, `UNIQUE`), `created_at`. If a row exists, the order has been fulfilled.

### Code
- `internal/outbox`
  - `Enqueue(ctx, tx, topic, orderID, payload)` is a plain `INSERT`, with no `ON CONFLICT`. A duplicate would be a bug, so it should fail the transaction.
  - `Worker{Pool, Handlers map[topic]Handler, Interval, MaxAttempts}` has a `Run(ctx)` method. `cmd/server` starts it as a goroutine, next to `idem.RunCleanup`. When the server shuts down, the worker finishes the message it's on and then stops.
  - Each message gets its own transaction:
    ```sql
    SELECT id, topic, order_id, payload, attempts FROM outbox
    WHERE processed_at IS NULL AND available_at <= now() AND attempts < $max
    ORDER BY available_at
    LIMIT 1
    FOR UPDATE SKIP LOCKED;
    ```
    The worker then calls `handler(ctx, tx, msg)`, runs `UPDATE outbox SET processed_at = now() WHERE id = $1`, and commits. Because of `SKIP LOCKED`, two workers (or two copies of the server) never pick up the same row at the same time.
  - If the handler fails, the worker rolls back. Then, in a separate statement, it adds 1 to `attempts`, saves a safe error message in `last_error`, and pushes `available_at` back (1s, 2s, 4s and so on, up to 5 minutes). When `attempts` reaches `MaxAttempts` (10 by default), it logs an error and stops retrying that row. Those rows stay in the table for a person to look at, and 09's report will list them.
  - If the worker just handled a message, it looks for the next one straight away. If there was nothing to do, it waits `Interval` (1s by default) before checking again.
- `internal/fulfilment`
  - The `order.paid` handler runs `INSERT INTO fulfilments (order_id) VALUES ($1) ON CONFLICT (order_id) DO NOTHING`.
    - If it inserted a row, it does the actual work. Here that's simulated: an `slog` line saying the order was fulfilled (with its `order_id`), and an `EmailSender` interface whose stub just logs. The insert and the work share the transaction, so if the work fails, the insert is rolled back and the message is retried.
    - If it inserted nothing, the order was already fulfilled. It returns nil so the message is marked as processed.
  - A real email or shipping service can't be part of our transaction. If the worker crashed after calling it but before committing, the call would happen twice. A real integration would therefore send `fulfilments.id` or `order_id` as an idempotency key. Explain this in a code comment; the stub doesn't need it.
  - The worker locks only the outbox row, never the order. It doesn't need the order, and this way it can't deadlock with `/pay` or the webhooks.

### Showing it in the API
`GET /orders/{id}` gets a new `fulfilled_at` field, read from `fulfilments`. It stays null until the worker has run. The React app (11) can use it to show the order going from paid to fulfilled. It's read-only and doesn't change anything.

## Tests
Run these against real Postgres with the fake Stripe gateway, using `-race`.
- **The main test:** deliver the same `payment_intent.succeeded` event many times at once, plus two events with *different* ids for the same PaymentIntent. The result should be 1 journal with 2 entries, 1 outbox row, and, once the worker has run, 1 fulfilment. The order's `version` should go up only once.
- **All or nothing:** make the transaction fail after the ledger insert (for example, by inserting a clashing outbox row first). Everything should roll back: the order is still `awaiting_payment`, there's no journal and no event row, and the response is `500`. A retry then succeeds.
- **No ledger when the order isn't being paid:** declines, `processing`, cancels, replays, flagged amount mismatches and already-paid orders should write no journal and no outbox row.
- **Database rules:**
  - A second `payment_succeeded` journal for the same payment is rejected.
  - A journal that doesn't balance fails at commit.
  - `UPDATE` and `DELETE` on the ledger tables raise an error.
  - A second `order.paid` outbox row for the same order is rejected.
  - An entry with a zero or negative amount is rejected.
- **Worker:**
  - Two workers running at the same time handle each message once.
  - A crash after the work but before `processed_at` is set (simulated by setting `processed_at` back to NULL and running again) still leaves 1 fulfilment, and the work isn't repeated.
  - A failing handler increases `attempts`, sets `last_error` and pushes `available_at` back. Once the problem goes away, the message gets processed.
  - Rows that have reached `MaxAttempts` aren't picked up any more.
  - On shutdown the loop stops without losing a message. If one was in progress, its transaction rolls back and the row stays pending.
- **Check queries:** both return no rows after the concurrency test.

## Done when
- Two (or many) deliveries of the same success at the same time produce 1 ledger journal with 2 balanced entries, 1 outbox row and 1 fulfilment.
- If anything fails in the paying transaction, nothing is left half-done: the order isn't paid, and there's no ledger entry or outbox row.
- Running a processed outbox message again doesn't fulfil the order a second time.
- Both check queries return no rows, and the ledger tables refuse updates, deletes and unbalanced journals.
- In Stripe test mode, paying with `pm_card_visa` marks the order `paid`, creates one journal, and sets `fulfilled_at` within about a second. Resending the success with `stripe events resend` changes nothing.

## Implementation notes
- **Code:** `internal/ledger` (`RecordPaymentSucceeded`, `Imbalances`), `internal/outbox` (`Store.Enqueue`, `Worker` with `Run`, `ProcessNext`, `ProcessNextFor`), `internal/fulfilment` (`order.paid` handler, `EmailSender` with a logging stub). `payments.NewService` now takes a `Ledger` and an `Outbox`; `Sync` calls both inside `if payOrder` after `MarkPaid`. `cmd/server` starts the worker (logs "outbox worker started") and waits for it on shutdown. Migrations `000005_ledger` and `000006_outbox_fulfilments`.
- **Stronger than planned in the schema:**
  - A journal's payment must belong to the journal's order and currency. `fk_ledger_journals_payment` is `(payment_id, order_id, currency)` → `payments`, so 000005 also adds `uq_payments_id_order_currency` on `payments`.
  - TRUNCATE is blocked too, not only UPDATE/DELETE.
  - Known gap: the balance check alone would let a later transaction add a balanced pair of entries to an existing journal. The code never does this (entries are only written with their journal). This is documented on `ledger_entries.journal_id`.
- **Order lock is now `FOR NO KEY UPDATE`** (`orders.LockForPayment`, used by `/pay` and `Sync`). It is still exclusive between them. But it no longer blocks foreign-key checks from other tables: with `FOR UPDATE`, the worker's `INSERT INTO fulfilments` waited behind a webhook holding the order lock during its Stripe call. The worker also sets `lock_timeout = 5s`.
- **Worker details that differ from the plan:**
  - It only claims topics it has a handler for.
  - A failed handler is undone with a savepoint, and the failure is recorded in the same transaction while it still holds the row lock (not "roll back, then a separate statement"). If that transaction is unusable (e.g. the timeout passed), the failure is recorded in a separate statement.
  - A handler panic is recovered and counts as a failed attempt. Otherwise the server would crash, restart, and claim the same message again.
  - After any error, `Run` waits `Interval`, so a persistent error can't become a tight loop.
  - **Shutdown finishes the claimed message.** The message runs on a context detached from `Run`'s, bounded by `MessageTimeout` (default 30s). So a routine deploy doesn't resend an email that already went out. A timeout counts as a failed attempt.
  - Handler errors are stored in `outbox.last_error`, so handlers must not return personal data (documented on `outbox.Handler` and `fulfilment.EmailSender`).
- **`fulfilled_at`:** `orders.Get` LEFT JOINs `fulfilments`. It reads that table but doesn't own it.
- **Tests and a shared database:**
  - Test packages share one database and run in parallel, so tests only process their own orders' messages (`ProcessNextFor`). A worker test with no handlers claims nothing.
  - **Locally, `TEST_DATABASE_URL` must not be the database a running backend uses.** The backend's worker takes the tests' outbox messages: this happened during the build. Use a separate database, e.g. `CREATE DATABASE marchent_test` in the Compose db and `TEST_DATABASE_URL=postgres://app:app@localhost:5432/marchent_test?sslmode=disable`. CI runs no backend, so it is unaffected.
  - The ledger is append-only, so test cleanup uses `testdb.PurgeLedger`. It deletes with `session_replication_role = replica`, which needs a superuser (the Compose and CI `app` user is one).
- **For 08:**
  - Add the refund/dispute journal kinds, accounts and their own dedupe keys in a new migration. This replaces the `kind` and `account` CHECKs and adds partial uniques.
  - The fulfilment handler does not check that the order is still `paid`. If an order can be refunded before the worker runs, decide whether it should still be fulfilled.
- **For 09:** `ledger.Repo.Imbalances` gives the ledger part of the report. Outbox rows with `attempts >= 10` and `processed_at IS NULL` are the "needs a person" list.
- **Not done:** Stripe fees and payouts (as planned). Nothing stops the API's DB role, if it owns the tables, from `ALTER TABLE ... DISABLE TRIGGER`. Revoking DDL rights from the API role is a later hardening step.
- **Verified:**
  - Tests on real Postgres:
    - The "Done when" test: 10 concurrent deliveries of one success plus 2 other event ids for the same PI give 1 journal (2 balanced entries), 1 outbox row and 1 fulfilment, and `fulfilled_at` is set.
    - A failure in the paying tx leaves nothing, and the retry succeeds.
    - Declines, processing, cancels, flagged events and already-paid orders book nothing.
    - Schema guards: duplicate journal, unbalanced/one-line/empty journal, append-only, entry and payment currency or order mismatch, one outbox row and one fulfilment per order.
    - Worker: two workers race on 10 messages (each handled once), retry with backoff and rolled-back writes, max attempts, finish on cancel, timeout, panic, `Run` stops.
    - A redelivered message doesn't fulfil or email twice.
  - Migrations up → down → up.
  - `-race` was not run locally (no gcc); CI runs it.
  - Live in test mode: `/pay` then `pm_card_visa` → order `paid`, journal DR `stripe_receivable` / CR `revenue` 37307 USD, `fulfilled_at` 0.8s after `paid_at`. 3× `stripe events resend` were duplicates: order version, journal, outbox and fulfilment counts unchanged.
