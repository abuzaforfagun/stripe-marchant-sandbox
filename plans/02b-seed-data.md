# 02b - Seed Data

## Objective
A repeatable set of sample products for local development, so the orders API (03), the React product list (11) and the manual test-card walkthrough have something to buy. Numbered 02b so existing feature numbers stay stable.

## Design
- `backend/seed/seed.sql`: 100 products, all USD, prices 0.99 to 499.99 (stored as cents). Names are 10 adjectives x 10 nouns, so each is unique.
- Not a migration: migrations are the schema and run everywhere; seed data is for the local database only.
- Repeatable: ids come from `md5('sandbox-product-' || n)::uuid` and the insert uses `ON CONFLICT (id) DO NOTHING`, so a second run changes nothing and product ids stay stable for the frontend and README.
- Products only. Orders, payments and refunds are created through the API so the invariants are never bypassed.
- `make seed` runs it against the Compose `db` service.

## Done when
`make seed` loads 100 products, running it again adds no rows, and `TestSeedIsRepeatable` passes.

## Implementation notes
- The seed test reads `../../seed/seed.sql` and needs `TEST_DATABASE_URL`, like the other schema tests.
