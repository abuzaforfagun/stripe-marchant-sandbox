# 04 - Idempotency

Two layers; only layer A is built here.

## A. Our API (client -> us)
Middleware for mutating endpoints:
1. Require `Idempotency-Key` header (UUID, <=64 chars).
2. Compute `request_hash = sha256(method + path + body)`.
3. `INSERT INTO idempotency_keys ... ON CONFLICT DO NOTHING`.
   - Inserted -> we own it; run the handler; save response code+body in the same tx as the business writes where possible.
   - Existing, completed, same hash -> replay the stored response.
   - Existing, same key but different hash -> `422`.
   - Existing but still in progress (`locked_at` set, no response) -> `409` and client retries.
4. Expire keys after 24h with a cleanup job.

## B. Stripe calls (us -> Stripe)
Deferred to [05-payment-intents.md](05-payment-intents.md), which is the first feature that calls Stripe.

## Done when
Tests: same key twice -> one row; parallel same key -> one succeeds, others replay/409; changed body -> 422.
