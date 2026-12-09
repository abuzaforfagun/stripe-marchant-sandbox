.PHONY: up down logs migrate seed db-reset reconcile obs-up obs-down alerts-test test test-race test-stripe vet lint tidy hooks fe-install fe-dev fe-test fe-lint e2e e2e-ui

# Use the versioned git hooks in .githooks (run once per clone).
hooks:
	git config core.hooksPath .githooks

up:
	docker compose up --build -d

down:
	docker compose down

logs:
	docker compose logs -f backend

# Apply pending migrations (starts db if needed, runs the one-shot migrate service).
migrate:
	docker compose up --build migrate

# Load the 100 dev products (repeatable; needs `make up` or the db service running).
seed:
	docker compose exec -T db psql -U app -d marchent -v ON_ERROR_STOP=1 < backend/seed/seed.sql

# Wipe EVERYTHING in the dev database (all data and the schema), then re-apply migrations.
# Drops the schema instead of TRUNCATE because the ledger tables are append-only.
# Stops the backend first so its workers do not hit a missing schema; restarts it after.
db-reset:
	docker compose stop backend
	docker compose up -d db
	docker compose exec -T db psql -U app -d marchent -v ON_ERROR_STOP=1 -c "DROP SCHEMA public CASCADE; CREATE SCHEMA public;"
	docker compose up --build migrate
	docker compose up -d backend

# One reconciliation pass (plans/09); prints the report. Exit 0 clean, 1 failed, 2 problems found.
reconcile:
	docker compose exec backend /reconcile

# Prometheus, Alertmanager and Grafana (plans/10b). Needs the backend running (`make up`).
# Prometheus :9090, Alertmanager :9093, Grafana :3001.
obs-up:
	docker compose --profile obs up -d prometheus alertmanager grafana

obs-down:
	docker compose --profile obs stop prometheus alertmanager grafana

# Check the alert rules and run their unit tests (observability/prometheus/alerts_test.yml).
PROMTOOL = docker run --rm -v "$(CURDIR)/observability/prometheus:/rules" -w /rules --entrypoint promtool prom/prometheus:v3.5.0
alerts-test:
	$(PROMTOOL) check rules alerts.yml
	$(PROMTOOL) test rules alerts_test.yml

test:
	cd backend && go test ./...

# Race detector needs CGO and a C compiler (gcc) on PATH.
test-race:
	cd backend && CGO_ENABLED=1 go test -race ./...

vet:
	cd backend && go vet ./...

# Contract tests against real Stripe test mode (plans/10). Needs STRIPE_SECRET_KEY (sk_test_...).
# Not a required CI check: see .github/workflows/stripe-contract.yml.
test-stripe:
	cd backend && go test -tags stripe -count=1 -v ./internal/stripetest

# gofmt, go vet and golangci-lint (go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0).
lint:
	cd backend && test -z "$$(gofmt -l .)"
	cd backend && go vet ./...
	cd backend && golangci-lint run ./...

tidy:
	cd backend && go mod tidy

# Frontend (plans/11). `make up` also runs it in Compose on http://localhost:5173.
fe-install:
	cd frontend && npm ci

fe-dev:
	cd frontend && npm run dev

fe-test:
	cd frontend && npm test

# ESLint, TypeScript and a production build.
fe-lint:
	cd frontend && npm run lint && npm run typecheck && npm run build

# Browser e2e tests (plans/11b). Needs the stack up: make up, make seed, and stripe-cli running
# (docker compose --profile dev up -d stripe-cli). First time: cd frontend && npx playwright install chromium.
e2e:
	cd frontend && npx playwright test

e2e-ui:
	cd frontend && npx playwright test --ui
