# 02 - Database Schema

## Objective
Model payments so the database itself rejects invalid or duplicate states.

## Migrations are the database documentation
The schema is defined and documented only by the versioned SQL files in `backend/migrations/`. There is no separate hand-written schema doc to drift out of date.
- One golang-migrate migration per change, as a pair of files `NNNNNN_description.up.sql` and `NNNNNN_description.down.sql`. Each feature adds its own tables in its own migration (see the list above).
- Applied migrations are never edited. Fixes go in a new migration.
- Every table and non-obvious column gets `COMMENT ON TABLE/COLUMN` explaining its purpose, units (e.g. "minor units, cents") and the invariant it protects. Constraints and indexes get descriptive names (`uq_payments_one_live_per_order`, `ck_orders_total_nonneg`).
- Write each migration so it runs atomically: golang-migrate does not wrap a file in a transaction for you, so put `BEGIN;`/`COMMIT;` in each file (a failed half-applied file leaves the DB marked "dirty"). against the database. Compose runs migrations on startup, so a fresh `docker compose up` always rebuilds the exact schema.
- CI check (built in [01b-ci.md](01b-ci.md)): apply all migrations to an empty Postgres, run `down` then `up` again, and fail if either breaks.
- Optional: generate a browsable schema doc from the migrated DB (e.g. `tbls`) into `docs/`, but the migrations remain the source of truth.
## Tables (this feature, no Stripe involved)
- `products(id uuid pk, name, price_amount bigint check >0, currency char(3), created_at)`
- `orders(id uuid pk, customer_id, status, total_amount bigint check >=0, currency char(3), version int, created_at, updated_at, paid_at)`
- `order_items(id, order_id fk, product_id fk, quantity int check >0, unit_amount bigint)`  (price snapshot)
- `idempotency_keys(key text, scope text, request_hash text, response_code int, response_body jsonb, locked_at, created_at, pk(scope,key))`

## Tables added by later features (their own migrations)
- 05: `payments(id uuid pk, order_id fk, stripe_payment_intent_id text unique, status, amount bigint, currency, last_error, created_at, updated_at)`
- 06: `stripe_events(id text pk /*evt_...*/, type, payload jsonb, received_at, processed_at, status, error)`
- 07: `ledger_entries(id, payment_id fk, account, direction, amount bigint check >0, currency, created_at)` append-only; `outbox`; `fulfilments`
- 08: `refunds(id, payment_id fk, stripe_refund_id unique, amount, status, created_at)`; `disputes`
## Best practices applied
- UUID primary keys, `timestamptz` everywhere, `NOT NULL` by default.
- Money = `BIGINT` minor units + ISO currency; currency checked equal across order/payment.
- Status columns use `CHECK (status IN (...))` or Postgres enums; transitions enforced in code with conditional updates.
- **Partial unique index**: `UNIQUE (order_id) WHERE status IN ('requires_payment_method','requires_action','processing','succeeded')` -> only one live payment per order.
- `UNIQUE(stripe_payment_intent_id)` and `stripe_events.id` PK give DB-level dedupe.
- Ledger is append-only: revoke UPDATE/DELETE from the app role, or add a trigger that raises.
- Constraint: sum of refunds <= payment amount, enforced in a transaction with `SELECT ... FOR UPDATE`.
- Store the raw Stripe payload (jsonb) for audit/replay; never store card data (only Stripe IDs).
- App connects with a least-privilege role, not the superuser.

## State machines
- Order (`awaiting_payment`/`paid` transitions are wired up in 05-07): `pending -> awaiting_payment -> paid -> (partially_refunded|refunded)`, plus `pending|awaiting_payment -> cancelled|expired`.
- Payment (introduced in 05): mirrors the PI: `requires_payment_method -> requires_action -> processing -> succeeded | failed | canceled`.

## Done when
Migrations apply up/down; constraint tests prove invalid money, quantities and duplicate idempotency keys are rejected. Payment/event uniqueness tests come with 05 and 06.

## Implementation notes
- Migration `000002_products_orders_idempotency` adds `products`, `orders`, `order_items`, `idempotency_keys`; every constraint is named and every table/non-obvious column has a `COMMENT ON`.
- Deviation: `order_items` has an extra `currency` column with composite FKs to `orders(id, currency)` and `products(id, currency)`, so the database rejects an item whose currency differs from its order or product. It also has `UNIQUE (order_id, product_id)` (one line per product).
- Added `ck_orders_paid_at_matches_status` (`paid_at` is set exactly for paid/partially_refunded/refunded) and `ck_idempotency_response_complete` (`response_code` and `response_body` are saved together; both NULL while the request is in flight).
- `orders.total_amount` vs the sum of items is not enforced in SQL; feature 03 computes it in one transaction.
- Constraint tests live in `backend/internal/db/schema_test.go`. They need `TEST_DATABASE_URL` (e.g. `postgres://app:app@localhost:5432/marchent?sslmode=disable` with `docker compose up -d db`) and skip when it is unset.
- Up → down → up verified locally with the `migrate/migrate` image. On Windows Git Bash set `MSYS_NO_PATHCONV=1` before the `docker run -v` command. The CI check is in `.github/workflows/ci.yml` (see 01b).
