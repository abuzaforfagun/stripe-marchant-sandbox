---
name: stripe-integration
description: How this repo integrates Stripe (stripe-go client, PaymentIntents, Stripe idempotency keys, webhooks, refunds, local Stripe CLI). Use when writing or changing any code that calls Stripe or handles Stripe webhooks, from feature 05 onward.
---

# Stripe integration

**Stripe starts at feature 05.** Before that, add no Stripe SDK, keys or calls. Specs: `plans/05-payment-intents.md`, `06-webhooks.md`, `07-ledger-and-fulfilment.md`, `08-refunds-and-disputes.md`, `09-reconciliation.md`. For general Stripe guidance use the `stripe-best-practices` skill; for API details use `stripe-docs`.

> **Status:** feature 05 is built to match this (see `plans/05-payment-intents.md` implementation notes): `stripe-go/v87`, `internal/payments` with a `Gateway` interface and `paymentstest` fake. Feature 06 is built too (`internal/webhooks`, `payments.Sync`; see `plans/06-webhooks.md` implementation notes). Feature 08 adds `internal/refunds` (`Create`, `Apply`, `Sync`, sweeper) and `internal/disputes` (`Sync`); a 4xx from Stripe (except idempotency conflicts) is a `*payments.RejectedError` (certainly not done), anything else is an unknown outcome. Two rules added by 05: there is no `failed` payment status (a declined PI stays live; only `canceled` ends it), and never log or wrap a raw `*stripe.Error` (its JSON can embed the client secret).

## Flow

PaymentIntents + Payment Element, confirmed on the client. **Webhooks are the source of truth.** The client's return page only displays status (polling `GET /orders/{id}`) and never marks anything paid.

## Client and config

- Official `stripe-go` SDK (latest major). Create a client instance from config and inject it; do not use the global `stripe.Key`.
- Wrap it behind a small interface in `internal/payments` (create/retrieve PaymentIntent, create refund) so tests use a fake.
- Short timeouts on Stripe calls; pass the request context.
- Keys come from `internal/config` (`STRIPE_SECRET_KEY`, `STRIPE_PUBLISHABLE_KEY`, `STRIPE_WEBHOOK_SECRET`), set in `.env`, listed empty in `.env.example`. Test-mode keys only. Never log secret keys, client secrets or webhook secrets.

## Creating a PaymentIntent (`POST /orders/{id}/pay`)

1. Tx + `SELECT ... FROM orders WHERE id = $1 FOR UPDATE`; reject unless `pending`/`awaiting_payment`.
2. If a live payment exists, retrieve that PI and return its `client_secret`. Never create a second one.
3. Otherwise create the PI with amount and currency **from the DB**, `metadata.order_id`, automatic payment methods enabled, and a deterministic idempotency key.
4. Insert the `payments` row, set the order `awaiting_payment`, commit, return `{client_secret, publishable_key}`.

## Idempotency keys for Stripe

- Every Stripe write sets an idempotency key derived from our IDs, never random: `pi-create:{order_id}:{attempt}`, `refund:{refund_row_id}`.
- A retry after a lost response must get the same object back. Stripe forgets keys after 24h, so DB unique constraints (`payments.stripe_payment_intent_id`, the one-live-payment-per-order index) are the lasting guard.

## Webhooks (`POST /webhooks/stripe`)

1. Read the **raw** body (`http.MaxBytesReader`), verify `Stripe-Signature` with `webhook.ConstructEvent` before parsing anything. Bad signature → `400`, store nothing.
2. In one transaction: `INSERT INTO stripe_events (id, type, payload) ... ON CONFLICT (id) DO NOTHING`. 0 rows → duplicate, return `200`.
3. Dispatch by type in the same transaction, using conditional updates so replays and out-of-order events are no-ops (a late `processing` must never overwrite `succeeded`).
4. On `payment_intent.succeeded`: check amount and currency against our payment row (mismatch → flag, don't mark paid); `UPDATE orders SET status = 'paid' WHERE id = $1 AND status = 'awaiting_payment'`. Only if that affected 1 row, write the ledger pair and the outbox row in the same transaction.
5. Mark `processed_at`, commit, `200`. Handler error → roll back, `500` so Stripe retries. Unknown types → store, `200`.
6. For critical transitions, re-fetch the PI from Stripe rather than trusting a stale payload. Keep the handler fast; slow work goes to the outbox.

## Local development

```sh
stripe login
stripe listen --forward-to localhost:8081/webhooks/stripe --events payment_intent.succeeded,payment_intent.payment_failed,payment_intent.processing,payment_intent.requires_action,payment_intent.canceled,refund.created,refund.updated,refund.failed,charge.refunded,charge.dispute.created,charge.dispute.updated,charge.dispute.closed,charge.dispute.funds_withdrawn,charge.dispute.funds_reinstated   # host port 8081; newer CLIs require --events
# copy the printed whsec_... into .env as STRIPE_WEBHOOK_SECRET, then: make up
stripe trigger payment_intent.succeeded
stripe events resend <evt_id>                                # test dedupe
```

Inside Compose, the `stripe-cli` service (added in feature 05/06) forwards to `backend:8080` instead. Test cards: `/test-cards`. Stripe error codes: `/explain-error`.

## Testing

Mock the Stripe client in Go tests (record idempotency keys, inject "succeeded but response lost"). Build webhook test payloads and sign them with the test secret to exercise the real signature check. See the `testing` skill.

Before committing any change that calls Stripe or handles webhooks, run the `payment-safety-reviewer` agent on it and fix `critical`/`high` findings.
