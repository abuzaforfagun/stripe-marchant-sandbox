# 01 - Project Setup

## Objective
A reproducible dev environment: `docker compose up` starts Postgres, the Go API and the React app.

## Layout (monorepo)
```
backend/                   Go module (own go.mod, Dockerfile)
  cmd/server/main.go       entrypoint, wiring, graceful shutdown
  internal/config/         env parsing
  internal/db/             pgxpool, tx helper, migrations runner
  internal/http/           router, middleware, CORS, handlers
  internal/orders/         domain + repo
  (later: internal/payments, internal/webhooks, internal/ledger)
  migrations/              golang-migrate SQL files (`NNNN_name.up.sql` / `.down.sql`) = the documented source of truth for the schema (see 02)
frontend/                  React + Vite app (own package.json, Dockerfile) - see 11
plans/
docker-compose.yml, .env.example, Makefile   (repo root)
```

## Steps
1. In `backend/`: add deps `gin-gonic/gin`, `pgx/v5`, `golang-migrate/v4` (with the `pgx/v5` database driver and `iofs` source), `google/uuid`.
2. `config`: load `DATABASE_URL`, `PORT`, `ALLOWED_ORIGIN`; fail fast if missing. Stripe config and the SDK are added in feature 05.
3. Embed `migrations/` with `go:embed` and run `migrate.Up()` on startup (also expose `make migrate`). `backend/Dockerfile`: multi-stage (golang build -> distroless/alpine), non-root user.
4. `docker-compose.yml` at the root:
   - `db`: postgres:16, named volume, `pg_isready` healthcheck.
   - `backend`: depends_on `db` healthy, runs migrations on start, port 8080.
   - `frontend`: Vite dev server on 5173 (nginx-served build for a prod profile).
5. CORS middleware allowing only `ALLOWED_ORIGIN` (the frontend origin), or use a Vite dev proxy to `/api`.
6. Middleware: request ID, structured logging, panic recovery.
7. `/healthz` (liveness) and `/readyz` (pings DB).
8. Root `Makefile`: `up`, `down`, `migrate`, `test`, `lint` (delegating into each project).
## Done when
`docker compose up` yields a healthy API and a reachable frontend, `/readyz` returns 200, and migrations apply cleanly on an empty DB.

## Implementation notes (done)
- Go directive is 1.26.10 (required by current gin/pgx/migrate dependencies); the Dockerfile uses `golang:1.26-alpine`.
- The API is published on host port **8081** (`BACKEND_PORT` overrides it) because 8080 is often taken locally. Inside Compose it still listens on 8080.
- The `frontend` and `stripe-cli` Compose services are intentionally not present yet (features 11 and 05/06).
- Migration `000001_baseline` only adds the shared `set_updated_at()` trigger function; real tables arrive in feature 02.

## Migration runs as a separate one-shot container (updated)
- The API no longer migrates on startup and needs no DDL rights.
- `backend/cmd/migrate` (same Go module) applies pending migrations and exits; `backend/Dockerfile.migrate` builds only that binary.
- Compose: the `migrate` service runs once (`restart: "no"`) after `db` is healthy; `backend` has `depends_on: migrate: condition: service_completed_successfully`, so it never starts if a migration fails.
- The migrator uses `MIGRATE_DATABASE_URL`. A least-privilege app role for `DATABASE_URL` is a later hardening step.
