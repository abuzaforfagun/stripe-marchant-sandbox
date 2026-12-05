# 04 - Idempotency

Two layers; only layer A is built here.

## A. Our API (client -> us)
Middleware for mutating endpoints. Design goal: never hold a database connection while waiting, and make a crash at any point safe to retry. Every step below is its own short statement or transaction.

1. Require `Idempotency-Key` header (UUID, <=64 chars). Missing or invalid -> `400`.
2. Compute `request_hash = sha256(method + path + body)`. Scope = endpoint + customer id.
3. **Claim:** `INSERT INTO idempotency_keys (scope, key, request_hash, locked_at) VALUES (..., now()) ON CONFLICT DO NOTHING`, as its own statement (commits at once, connection returns to the pool).
   - 1 row inserted -> this request owns the key, go to step 4.
   - 0 rows -> read the existing row:
     - response saved, same hash -> replay the saved code and body (add `Idempotent-Replayed: true`).
     - response saved, different hash -> `422`.
     - no response yet, lock fresh -> `409` with `Retry-After`. Never wait.
     - no response yet, lock stale (older than the lock timeout, default 60s) -> take over with a compare-and-swap: `UPDATE ... SET locked_at = now() WHERE scope = $1 AND key = $2 AND locked_at = <old value> AND response_code IS NULL`. Exactly one request wins; the winner goes to step 4, the others get `409`.
4. **Handle:** run the handler in one short transaction that does the business writes (e.g. order + items) and, in the same transaction, saves `response_code` and `response_body` on the key row, then commits. The order and the saved response become visible together, so a crash can never leave an order without its response (which would let a retry create a second order). The transaction holds a connection only for these DB writes: no waiting, no external calls inside.
5. **Which responses are saved:** `2xx` and deterministic `4xx` are saved and replayed. On `5xx` or any unexpected error, delete the claim (`DELETE ... WHERE response_code IS NULL`) so the client's retry can start immediately. If the server crashed, the stale-lock timeout covers it.
6. Expire keys after 24h with a cleanup job.

Rejected alternative: doing the claim inside the handler's transaction. A duplicate would block on the first request's uncommitted insert and hold a connection while waiting, and it cannot be extended to Stripe calls (feature 05), which cannot be rolled back with the database.

## B. Stripe calls (us -> Stripe)
Deferred to [05-payment-intents.md](05-payment-intents.md), the first feature that calls Stripe. It reuses this flow: the Stripe call sits between steps 3 and 4, outside any transaction, with a deterministic Stripe `Idempotency-Key` derived from our ids. A crash there is recovered through the stale lock and a retry that reaches the same PaymentIntent.

## Done when
Tests:
- same key twice -> one business row, identical response, second marked as a replay;
- parallel same key -> one succeeds, the others replay or get `409`;
- changed body with the same key -> `422`;
- handler fails with `5xx` -> claim released, retry succeeds;
- crash after claim (simulated stale lock) -> retry takes over and succeeds, with one business row;
- two requests racing to take over a stale lock -> exactly one wins;
- the saved response is a non-null JSON value (`ck_idempotency_response_complete` requires code and body together).

## Implementation notes
Decided before building (see the design discussion in the feature 02 PR): the lock timeout is configurable and defaults to 60s; the handler receives its transaction from the middleware so the response save is atomic with the business writes.
- Built with feature 03. `idempotency.Store.Do(ctx, scope, key, hash, handler)` runs the claim, handler and save. The handler gets a `*sql.Tx`; the saved response commits with the business writes.
- A request whose lock was taken over cannot commit: the response save is conditional on the lock time it holds, and it returns `ErrLockLost` (mapped to `409`).
- Reusing a key with a different request hash is `422` in every state, including while the first request is still running.
- Replays return the stored `jsonb` text, so the first response and every replay are byte-identical (key order follows `jsonb`, not the handler's output).
- Scope is `POST /orders:<customer_id>`. The cleanup loop runs hourly in `cmd/server` and deletes keys older than 24h. `IDEMPOTENCY_LOCK_TIMEOUT` (default `60s`) is in config and `.env.example`.
- Tests: `internal/idempotency` covers every "Done when" item; `internal/http` covers the endpoint.
