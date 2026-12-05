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
`stripe listen --forward-to localhost:8081/webhooks/stripe --events ...` (or the compose `stripe-cli` service); copy the printed `whsec_...` to `.env`. `stripe trigger payment_intent.succeeded` to experiment, `stripe events resend` to test dedupe.

## Done when
Replaying the same event 10x changes state once; out-of-order delivery ends in the right final state.

## Implementation notes
- **Code:** `internal/webhooks` (`Processor.Handle`: verify, dedupe, dispatch, record), `internal/payments/sync.go` (`Service.Sync`: the state change), `orders.MarkPaid` (conditional on `awaiting_payment`), HTTP in `internal/http/webhooks.go`. Migration `000004_stripe_events`.
- **Config:** `STRIPE_WEBHOOK_SECRET` (`whsec_...`) is **required**; the API refuses to start without it. Get it with `docker compose --profile dev run --rm --no-deps stripe-cli listen --print-secret` (or `stripe listen --print-secret`).
- **Every handled `payment_intent.*` event re-fetches the PI** (not only "critical" ones). The event only says "this PI changed"; `Sync` locks the order, then the payment (the same order as `/pay`, so no deadlock), fetches the PI from Stripe and applies its *current* status. Because the fetch happens under the lock, the last event to commit has seen the newest state, so delivery order does not matter. Cost: one Stripe GET per event, with the order lock held for up to 10s. The webhook tx sets `lock_timeout = 5s`, so a queued delivery fails fast with a 500 and Stripe retries it.
- **Transitions:** one rule: a payment never leaves `succeeded` or `canceled` (`UPDATE ... WHERE status NOT IN ('succeeded','canceled')`). Between the other statuses it follows Stripe in any direction (including `processing` → `requires_payment_method` on a decline). The payload's status is never used. `last_error` mirrors Stripe's `last_payment_error.message` only.
- **Safety checks → `flagged`** (stored, `200`, logged at error, nothing changed): PI amount/currency ≠ payment row, payment ≠ order total, success for an order that is not `awaiting_payment`/paid (e.g. a future cancelled order: needs a refund), unexpected status (`requires_capture`), or Stripe reporting a change out of a final status.
- **Retry vs. drop:** a handler or Stripe error rolls back the whole tx (no event row) and returns `500`. A PI we have no row for (e.g. from `stripe trigger`) is stored as `ignored`. A success can't arrive before our row exists: `/pay` returns the client secret only after the row is committed. Live-mode events fail the signature check (different secret).
- **Processed once, ever** (`ON CONFLICT DO NOTHING`), whatever the stored status. To rerun a flagged event after fixing the data: `DELETE FROM stripe_events WHERE id = 'evt_...'`, then `stripe events resend evt_...`. Feature 09 (reconciliation) is the general backstop for missed state.
- **Stored payload** drops `data.object.client_secret`, `billing_details` and `payment_method_details`.
- **API version:** the signature and 5-minute tolerance are checked, but not the event's API version (`IgnoreAPIVersionMismatch`): we read only id, type, object id and `metadata.order_id`, and fetch the object from Stripe.
- **Compose:** the current `stripe/stripe-cli` image requires `--events` on `listen`; the `stripe-cli` service now lists the types we handle. Host-side: `stripe listen --forward-to localhost:8081/webhooks/stripe --events ...` (host port is 8081).
- **For 07:** write the ledger pair and outbox row inside `if payOrder` in `Sync`, right after `MarkPaid`, never in the "already paid" branch.
- **For 08:** `charge.refunded` / `charge.dispute.created` are stored as `ignored` until then; to backfill, delete those rows and resend.
- **Verified:**
  - Tests (real Postgres, fake Stripe): bad/stale/tampered signatures (400, nothing stored); the same success 10× concurrently + 5× sequentially changes the order once; out-of-order and late events leave `succeeded`/`paid`; a decline keeps the PI live and `/pay` reuses it; cancel allows attempt 2; amount mismatch is flagged and changes nothing, a resend is a duplicate, and it runs again only after its row is deleted; a Stripe error returns 500 and the retry succeeds; mixed events with concurrent `/pay` pay the order once; no secrets or PII stored; schema constraints. `-race` was not run locally (no gcc); CI runs it.
  - Live in test mode: 3× `/pay` gave one PI; `pm_card_chargeDeclined` → payment `requires_payment_method` with "Your card was declined.", order `awaiting_payment`; `pm_card_visa` → payment `succeeded`, order `paid`; 3× `stripe events resend` of the success were duplicates, and the order version did not change.
