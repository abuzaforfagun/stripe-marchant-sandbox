# 05 - PaymentIntents and Checkout Page

## Stripe setup (first use of Stripe in this project)
- Create a Stripe account in test mode; install the Stripe CLI and `stripe login`.
- `go get github.com/stripe/stripe-go/v<latest>` in `backend/`.
- Add `STRIPE_SECRET_KEY`, `STRIPE_PUBLISHABLE_KEY` (and later `STRIPE_WEBHOOK_SECRET`, feature 06) to config and `.env.example`; add the `stripe-cli` compose service (profile `dev`) used by 06.
- Migration: create the `payments` table with the partial unique index (see 02).

## Idempotency for Stripe calls (moved from 04)
- Pass `Idempotency-Key` on every create via `params.SetIdempotencyKey(...)`.
- Key is deterministic: `pi-create:{order_id}:{attempt}` (refunds later: `refund:{refund_row_id}`).
- If the network drops after Stripe created the PI, a retry returns the same PI, never a second one.
- Stripe keys expire after 24h, so the DB unique constraint is the lasting guard.
## Server
`POST /orders/{id}/pay`
1. Begin tx, `SELECT ... FROM orders WHERE id=$1 FOR UPDATE`.
2. Reject unless order status is `pending`/`awaiting_payment`.
3. If a live payment exists, return its existing `client_secret` (fetch the PI from Stripe) - no new PI.
4. Else create PI with amount/currency **from the DB**, `metadata.order_id`, `automatic_payment_methods.enabled=true`, and the deterministic idempotency key.
5. Insert `payments` row, set order `awaiting_payment`, commit.
6. Return `{client_secret, publishable_key}`.

Ordering caution: calling Stripe inside a row lock is acceptable here because the lock prevents concurrent double creation; keep a short timeout on the Stripe client. Alternative to explore: insert a `payments` row first (status `creating`), call Stripe outside the tx, then update.

## Client
Implemented in the React app, see [11-frontend-react.md](11-frontend-react.md). The contract with the backend:
- The frontend calls `POST /orders/{id}/pay` and receives `{client_secret, publishable_key}`.
- It mounts the Payment Element and calls `stripe.confirmPayment` with a `return_url`.
- The return page only *displays* status by polling `GET /orders/{id}`. **It never marks anything paid.**
- Disabling the pay button after click is UX only, not the safety mechanism.
## Learn / try
Test cards: `4242 4242 4242 4242` success, `4000 0025 0000 3155` 3DS, `4000 0000 0000 9995` decline.

## Done when
A test card moves the PI to `succeeded`; calling `/pay` repeatedly never creates a second PI.

## Implementation notes
- **Stripe SDK:** `github.com/stripe/stripe-go/v87` (v87.2.0), as an injected client (`payments.NewStripeGateway`), never the global key. Config requires `STRIPE_SECRET_KEY` (`sk_test_`/`rk_test_`) and `STRIPE_PUBLISHABLE_KEY` (`pk_test_`) and refuses live keys.
- **Code:** `internal/payments` holds the `Gateway` interface (Stripe in `stripe.go`), the `Service` (`Start`, `ClientSecret`) and `paymentstest`, a fake gateway that mimics Stripe idempotency and can lose a response. Orders gained `LockForPayment` (`FOR UPDATE`) and `MarkAwaitingPayment` (conditional on `pending`). HTTP: `internal/http/payments.go`; shared Idempotency-Key helpers moved to `internal/http/idempotency.go`.
- **Migration `000003_payments`:** adds an `attempt` column with `UNIQUE (order_id, attempt)`, so `pi-create:{order_id}:{attempt}` maps to one row. Attempt is `max+1`, computed under the order lock. A retry after a lost response or failed commit recomputes the same attempt and gets the same PI back from Stripe. `requires_confirmation` counts as live (02 omitted it). `payments.amount` = order total is checked in code, not by a constraint.
- **Deviation, no `failed` status:** a declined PI goes back to `requires_payment_method` and is still payable with the same client secret. Marking it `failed` would allow a second PI and a double charge. A declined PI stays live and is reused. Only `canceled` (final at Stripe) ends a payment. Feature 06 sets `canceled` from the webhook; the next `/pay` then creates attempt 2. **Feature 06 must store Stripe's PI status as-is** and must not move the order back to `pending` on `payment_intent.payment_failed`; it can record `last_error` instead.
- **Idempotency-Key on `/pay` (decided with the user):** the key is required. The scope is `POST /orders/{id}/pay`. The saved response is only `{"payment_intent_id"}`, so the client secret is never written to our DB. A replay fetches the secret from Stripe again, and returns `409` if that PI is no longer the order's live payment.
- **Responses:** `200 {client_secret, publishable_key}`; `404` unknown order; `409` order not payable (saved) or superseded replay; `502` any Stripe error (claim released, retry with the same key). Every `200`, first or replayed, fetches the secret from Stripe (one extra GET per call, in exchange for a single response path).
- **Timeouts:** each Stripe call has a 10s overall deadline (stripe-go's default 2 retries fit inside it), which bounds how long `/pay` holds the order lock. No separate `lock_timeout`: waiters queue behind one bounded call.
- **Logging:** never log a raw `*stripe.Error`. Its `Error()` is JSON that can embed the whole PaymentIntent, client secret included. We saw this live with a `payment_intent_unexpected_state` error. `safeError` keeps only type/code/request_id/message.
- **Compose:** a `stripe-cli` service (profile `dev`) forwards to `backend:8080/webhooks/stripe`, ready for 06.
- **Verified:**
  - Unit/integration tests cover one PI per order: repeats, 20 concurrent calls, a lost response, a new attempt only after cancel, unpayable orders, a superseded replay, and the secret not stored.
  - Live in test mode: three `/pay` calls gave one PI. Confirming it with `pm_card_visa` via the Stripe CLI moved it to `succeeded` for the DB amount. A second confirm was rejected by Stripe, and `/pay` afterwards returned the same PI.
  - Our `payments` row stays `requires_payment_method` until webhooks (06).
  - Without a frontend, confirm with `stripe payment_intents confirm <pi> --payment-method pm_card_visa --return-url http://localhost:5173/return`.
- **Known limits, accepted for simplicity (follow-ups):**
  - A PI canceled in the Stripe Dashboard keeps being returned. Its secret can't take money, but the order is stuck until 06 marks the row `canceled`.
  - An order under Stripe's minimum charge (`amount_too_small`) gets a `502` on every retry.
  - Concurrent `/pay` calls for one order wait on the row lock with no `lock_timeout`. The wait is short in practice: the holder's Stripe call is capped at 10s, and reuse makes no Stripe call.
