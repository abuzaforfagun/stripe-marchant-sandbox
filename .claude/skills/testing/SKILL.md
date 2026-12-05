---
name: testing
description: How to write and run Go tests in this repo (unit, integration with real Postgres, concurrency, Stripe mocks). Use when adding or changing tests, proving a feature's "Done when", or debugging a failing test.
---

# Testing

Tests are how this project proves the no-double-spend invariants hold. Strategy and must-have cases: `plans/10-testing.md`.

> **Status:** written before the first test exists. The setup below (testcontainers-go, `integration` build tag, `internal/testutil`) is the intended approach. When the first integration test is built (feature 02), make it match, or update this skill to match what was built.

## Which kind of test

| What you are testing | Test type | Database |
|---|---|---|
| Pure logic: state transitions, money math, request hashing, idempotency key derivation | Unit | none |
| Repos, SQL, constraints, transactions, idempotency middleware, webhook handling | Integration | **real Postgres** |
| "Only one winner": double `/pay`, duplicate webhook, refund race, same idempotency key | Concurrency (integration) | **real Postgres** |
| Code that calls Stripe | Unit/integration with the Stripe client **mocked behind an interface** | as needed |

Never mock the database to test something a constraint, lock or transaction protects. A mock cannot prove a unique index or `FOR UPDATE` works.

## Setup

- Integration tests carry `//go:build integration` on the first line so `go test ./...` stays fast and needs no Docker.
- `internal/testutil` provides a helper that starts Postgres 16 with testcontainers-go, applies the real migrations via `db.Migrate`, and returns a `*sql.DB`. Start one container per package (`TestMain`) and isolate tests by truncating tables or using unique IDs, not one container per test.
- Tests live next to the code (`orders_test.go` in `internal/orders`). Use the external test package (`package orders_test`) when testing through the public API.
- **One test file per resource, named after it** (`orders_test.go`, `products_test.go`). A test about one resource goes in that resource's file, not in whichever test file is open.
- **Shared setup goes in `helpers_test.go`** in the same package (for example `newServer`, request helpers, fakes). A test file never relies on a helper defined in a differently named resource's test file.

## Running

```sh
make test                                                  # unit tests
cd backend && go test -tags integration -race ./...        # unit + integration (needs Docker)
cd backend && go test -tags integration -race ./internal/orders -run TestCreateOrder -v   # one test
```

Always use `-race` for concurrency tests. Add a `make test-integration` target when the first integration test lands.

For a full check (vet, all tests with `-race`, `make up` + `/readyz`), use the `test-runner` agent so the logs stay out of the main session. Run single tests directly while iterating.

## Patterns

- **Table-driven** tests with `t.Run(tc.name, ...)` for validation and state-transition rules.
- **Constraints:** insert the invalid row and assert the Postgres error code (`pq.Error.Code`, e.g. `23505` unique, `23514` check; `pq.Error.Constraint` names the constraint), not just "some error".
- **Concurrency:** start N goroutines (e.g. 10–20) behind a shared start signal (`sync.WaitGroup` + a closed channel) so they really race, then assert the end state in the DB: exactly one payment row, one ledger pair, one outbox row. Assert on counts in the database, not on return values alone.
- **HTTP handlers:** build the real router with `httptest.NewRecorder` / `httptest.NewServer`; assert status, the RFC 7807 error body, and the DB state.
- **Stripe:** the fake client records calls and idempotency keys and can inject failures, including "Stripe succeeded but the response was lost", to prove a retry reuses the same PaymentIntent. Real Stripe test mode and `stripe trigger` are for manual and contract checks, not `go test`.
- Use `t.Context()` for contexts and `t.Cleanup` for teardown.

## Must-have cases

Keep `plans/10-testing.md` "Must-have test cases" covered. When a feature's plan has a "Done when" with a measurable claim ("replaying the same event 10x changes state once"), write that as a test.
