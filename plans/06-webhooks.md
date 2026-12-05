# 06 - Webhooks

## Setup
Add STRIPE_WEBHOOK_SECRET to config and a migration for stripe_events.

## Endpoint
`POST /webhooks/stripe`

## Flow
1. Read raw body (`http.MaxBytesReader`, ~64KB+), verify `Stripe-Signature` with `webhook.ConstructEvent` (also checks timestamp tolerance). Bad signature -> 400.
2. In one tx: `INSERT INTO stripe_events (id, type, payload) ON CONFLICT (id) DO NOTHING`.
   - 0 rows inserted -> duplicate delivery, return 200 immediately.
3. Dispatch by type, in the same tx:
   - `payment_intent.succeeded` -> payment `succeeded`, order `paid`, ledger rows, outbox row (feature 07).
   - `payment_intent.payment_failed` -> store `last_error`; the payment keeps Stripe's status (`requires_payment_method`, still live and retryable) and the order stays `awaiting_payment`. There is no `failed` status (see 05 implementation notes: marking a payable PI dead would allow a second one).
   - `payment_intent.processing`, `payment_intent.requires_action`, `payment_intent.canceled`.
   - `charge.refunded`, `charge.dispute.created` (feature 08).
4. Mark event `processed_at`, commit, return 200. On handler error: roll back, return 500 so Stripe retries.

## Handling quirks
- Events can arrive out of order or twice: use conditional updates (`WHERE status IN (...)`) so a late `processing` never overwrites `succeeded`.
- Re-fetch the PaymentIntent from Stripe for critical transitions rather than trusting stale payload data.
- Verify the event's amount/currency match our payment row; mismatch -> flag for review, do not mark paid.
- Respond fast; heavy work goes to the outbox.
- Unknown event types: store, return 200.

## Local dev
`stripe listen --forward-to localhost:8080/webhooks/stripe` (or the compose `stripe-cli` service); copy the printed `whsec_...` to `.env`. `stripe trigger payment_intent.succeeded` to experiment, `stripe events resend` to test dedupe.

## Done when
Replaying the same event 10x changes state once; out-of-order delivery ends in the right final state.
