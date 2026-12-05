# 01 - Project Setup

## Objective
A reproducible dev environment: `docker compose up` starts Postgres, applies migrations and starts the Go API. The React app joins in feature 11 and Stripe tooling in feature 05.

## Layout (monorepo)
```
backend/                   Go module (own go.mod, Dockerfiles)
  cmd/server/main.go       API entrypoint, wiring, graceful shutdown
  cmd/migrate/main.go      one-shot migration runner
  internal/config/         env parsing
  internal/db/             sql.DB pool, migrations runner
  internal/http/           router, middleware, CORS, health endpoints
  migrations/              golang-migrate SQL files (`NNNNNN_name.up.sql` / `.down.sql`) = the documented source of truth for the schema (see 02)
plans/
docker-compose.yml, .env.example, Makefile   (repo root)
```
Added by later features: `internal/orders` (03), `internal/payments` (05), `internal/webhooks` (06), `internal/ledger` (07), `frontend/` (11).

## Steps
1. In `backend/`: add deps `gin-gonic/gin`, `lib/pq`, `golang-migrate/v4` (with the `postgres` database driver and `iofs` source), `google/uuid`.
2. `config`: load `DATABASE_URL`, `PORT`, `ALLOWED_ORIGIN`; fail fast if missing. Stripe config and the SDK are added in feature 05.
3. Embed `migrations/` with `go:embed`. A separate `cmd/migrate` binary applies them and exits; the API does not migrate on startup. Two Dockerfiles (`Dockerfile`, `Dockerfile.migrate`): multi-stage (golang build -> distroless), non-root user.
4. `docker-compose.yml` at the root:
   - `db`: postgres:16, named volume, `pg_isready` healthcheck.
   - `migrate`: one-shot (`restart: "no"`), runs after `db` is healthy, uses `MIGRATE_DATABASE_URL`.
   - `backend`: `depends_on` `migrate` with `service_completed_successfully`; listens on 8080 inside Compose, published on host port 8081 (`BACKEND_PORT` overrides).
5. CORS middleware allowing only `ALLOWED_ORIGIN` (the future frontend origin) and the `Idempotency-Key` header.
6. Middleware: request ID, structured logging, panic recovery.
7. `/healthz` (liveness) and `/readyz` (pings DB).
8. Root `Makefile`: `up`, `down`, `logs`, `migrate`, `test`, `vet`, `lint`, `tidy` (delegating into `backend/`). `lint` runs `gofmt` and `go vet`; a dedicated linter can be added later.

## Done when
`docker compose up` yields a healthy API, `/readyz` returns 200, and migrations apply cleanly on an empty DB.

## Implementation notes (done)
- Go directive is 1.26.10 (required by current gin/migrate dependencies); the Dockerfile uses `golang:1.26-alpine`.
- The API is published on host port **8081** because 8080 is often taken locally.
- Migration `000001_baseline` only adds the shared `set_updated_at()` trigger function; real tables arrive in feature 02.
- The API needs no DDL rights and never starts on a failed migration. A least-privilege app role for `DATABASE_URL` is a later hardening step.
- `make lint` uses `gofmt -l` and `go vet` so no extra tool is required.
