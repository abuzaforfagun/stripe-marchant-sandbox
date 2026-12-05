---
name: database
description: Rules and workflow for this project's Postgres schema. Use when adding or changing tables, columns, constraints, indexes, triggers or enums; when writing a golang-migrate migration in backend/migrations; or when answering a question about the schema.
---

# Database

The SQL migrations in `backend/migrations/` are the **only** schema documentation. There is no separate schema doc, so a migration must explain itself.

## Before you write

1. Read the feature plan you are implementing (`plans/NN-*.md`) and `plans/02-database-schema.md` for the planned tables and invariants.
2. List `backend/migrations/` to see the current schema and the highest number.
3. **Never edit a migration that is already committed.** Fix or change things in a new migration.

## Writing a migration

- One change per migration, as a pair: `NNNNNN_description.up.sql` and `NNNNNN_description.down.sql`. Use the next 6-digit number and a short snake_case description (`000002_products_and_orders`). Each feature adds its own tables in its own migration.
- Wrap each file in `BEGIN;` ... `COMMIT;`. golang-migrate does not, and a file that fails halfway leaves the database marked "dirty".
- `down` must exactly reverse `up`, dropping objects in reverse dependency order.
- Files are embedded with `go:embed *.sql`; any new `.sql` file in the folder is picked up automatically.

## Schema conventions

- UUID primary keys, `timestamptz` for every time, `NOT NULL` unless null has a meaning.
- Money is `BIGINT` minor units plus `currency char(3)`. Never floats or `numeric` for amounts. Add `CHECK` constraints for sign (`> 0` or `>= 0`).
- Status columns use `CHECK (status IN (...))` (or a Postgres enum). Transitions are enforced in Go with conditional updates (`UPDATE ... WHERE status = '<expected>'`).
- Tables with `updated_at` attach the shared trigger from `000001_baseline`:
  ```sql
  CREATE TRIGGER trg_<table>_updated_at BEFORE UPDATE ON <table>
      FOR EACH ROW EXECUTE FUNCTION set_updated_at();
  ```
- Name constraints and indexes explicitly by purpose: `pk_`, `fk_`, `uq_`, `ck_`, `ix_` prefixes, e.g. `uq_payments_one_live_per_order`, `ck_orders_total_nonneg`.
- Let the database reject invalid or duplicate states: unique and partial unique indexes for dedupe (one live payment per order, Stripe IDs unique), foreign keys, check constraints.
- Store only Stripe IDs and raw Stripe payloads (`jsonb`), never card data.
- Ledger tables are append-only (trigger that raises on UPDATE/DELETE, or revoked privileges).

## Documenting

Every table and every non-obvious column gets a `COMMENT ON` stating its purpose, units, and the invariant it protects:

```sql
COMMENT ON TABLE orders IS 'A customer order. Total is a snapshot; never recomputed after payment starts.';
COMMENT ON COLUMN orders.total_amount IS 'Order total in minor units (e.g. cents) of currency.';
```

## Verify

Start the database and apply migrations with the project's own migrator:

```sh
docker compose up -d db
docker compose run --rm --build migrate        # applies all pending "up" migrations
docker compose exec db psql -U app -d marchent -c '\d+ <table>'
```

`cmd/migrate` only goes up. To check that `down` works, run the golang-migrate CLI image on the Compose network (the network name is `<project>_default`; check with `docker network ls`):

```sh
docker run --rm --network stripe-marchant-sandbox_default \
  -v "$PWD/backend/migrations:/migrations" migrate/migrate \
  -path=/migrations -database "postgres://app:app@db:5432/marchent?sslmode=disable" down -all
docker compose run --rm migrate                # up again: up → down → up must all succeed
```

If a run fails and leaves the database dirty, fix the SQL, then reset the local DB (`docker compose down -v` drops the volume) rather than hand-editing `schema_migrations`.

Constraint behaviour (rejected negative amounts, duplicate keys, a second live payment) should be covered by integration tests against real Postgres, not only by reading the SQL.

Before committing a new or changed migration, run the `migration-reviewer` agent on it and fix what it flags.
