# 10 - Testing

## Layers
- **Unit**: state-transition functions, money math, hash/key derivation.
- **Integration** (real Postgres via testcontainers-go or the compose db): repos, constraints, idempotency middleware.
- **Concurrency**: N goroutines hit `/pay`, the same webhook event, or refund with the same inputs; assert single winner (`go test -race`).
- **Stripe contract**: use test-mode keys with the Stripe CLI (`stripe trigger`, `stripe events resend`); mock the Stripe client behind an interface for fast tests, including "timeout after Stripe succeeded" injection.
- **Manual script**: README walkthrough with each test card (success, 3DS, decline, insufficient funds).

## Must-have test cases
1. Double click / double POST `/pay` -> one PI, one payments row.
2. Duplicate webhook -> one state change, one ledger pair, one outbox row.
3. Out-of-order webhooks -> final state `paid`.
4. Tampered body or signature -> 400, nothing stored.
5. Amount tampering from client -> ignored.
6. Over-refund race -> rejected.
7. Crash between Stripe call and DB commit -> retry reuses the same PI via idempotency key.

## CI
The base workflow (gofmt, vet, migrations up/down/up, `go test -race` against Postgres) is built in [01b-ci.md](01b-ci.md). This feature adds `golangci-lint` and the concurrency and Stripe CLI tests to it.
