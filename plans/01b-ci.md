# 01b - Continuous Integration

## Objective
Every push and pull request proves the build is sound before later features pile on money logic: formatting, vet, migrations (up, down, up) and the tests, including the database constraint tests that need a real Postgres.

Numbered 01b so the existing feature numbers (referenced from CLAUDE.md, the skills and the other plans) stay stable. It is infrastructure, built after 01 and before 02 is committed.

## Workflow (`.github/workflows/ci.yml`)
Runs on push to `main` and on pull requests, with one `backend` job on `ubuntu-latest` and a `postgres:16` service container:
1. `gofmt -l` must print nothing, then `go vet ./...`.
2. Migrations: apply all (`cmd/migrate`), `down -all` with the `migrate/migrate` image, apply again. Fails if either direction breaks.
3. `go test -race -count=1 ./...` with `TEST_DATABASE_URL` set, so the constraint tests run instead of skipping.

Go version comes from `backend/go.mod`. Permissions are read-only.

## Later additions
- Feature 10: `golangci-lint`, concurrency tests under `-race`, Stripe CLI/contract tests.
- Feature 11: a `frontend` job (typecheck, build).
- Feature 05+: secrets stay out of CI; Stripe is mocked behind an interface.

## Done when
A pull request shows a green `backend` check, and breaking a constraint test or the `down` migration turns it red.

## Implementation notes
- Not yet run on GitHub; the first push is the real test of the workflow.
- Schema tests skip without `TEST_DATABASE_URL`, so CI must keep setting it.
