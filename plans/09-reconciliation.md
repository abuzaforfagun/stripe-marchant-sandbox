# 09 - Reconciliation

## Why
Webhooks can be lost or failed repeatedly. A periodic job heals drift.

## Job (runs every N minutes + `make reconcile`)
1. Find payments stuck in non-terminal states older than 15 min.
2. Fetch each PaymentIntent from Stripe; apply the same state-transition function the webhook uses (shared code path, same conditional updates).
3. Also list recent `payment_intent.succeeded` events from Stripe (`events.list`) and process any missing from `stripe_events`.
4. Expire unpaid orders older than X hours; cancel their PIs (idempotency key `pi-cancel:{payment_id}`).
5. Report: ledger imbalances, payments with no order, amount mismatches.

## Done when
Deleting a stored event and running the job restores the correct paid state exactly once.
