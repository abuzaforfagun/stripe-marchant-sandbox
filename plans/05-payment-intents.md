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
