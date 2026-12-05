# 07 - Ledger and Fulfilment

## Ledger
Double-entry, append-only, written in the webhook tx when a payment succeeds:
- DR `stripe_receivable` / CR `revenue` for the amount.
- Refund: reverse entries. Dispute: DR `disputes` / CR `stripe_receivable`.
- Invariant check: per payment, debits == credits; a test and a reconciliation query assert it.
(Stripe fees come from the balance transaction; optional extra entries.)

## Fulfilment (exactly once)
- The same tx that sets order `paid` (via `UPDATE orders SET status='paid' WHERE id=$1 AND status='awaiting_payment'`) inserts an `outbox` row `order.paid`.
- A worker goroutine polls `outbox` using `SELECT ... FOR UPDATE SKIP LOCKED`, performs the fulfilment (simulated: log + email stub), marks `processed_at`.
- Fulfilment is idempotent keyed by `order_id` (unique constraint on a `fulfilments` table) since outbox is at-least-once.
- If the `UPDATE` affects 0 rows, the order was already paid: skip ledger and outbox. This is the core double-processing guard.

## Done when
Two concurrent deliveries of the same success produce 1 ledger pair, 1 outbox row, 1 fulfilment.
