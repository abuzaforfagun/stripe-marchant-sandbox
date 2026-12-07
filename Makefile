.PHONY: up down logs migrate seed db-reset reconcile test test-race vet lint tidy hooks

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

test:
	cd backend && go test ./...

# Race detector needs CGO and a C compiler (gcc) on PATH.
test-race:
	cd backend && CGO_ENABLED=1 go test -race ./...

vet:
	cd backend && go vet ./...

# Fails if any file needs gofmt, then runs go vet.
lint:
	cd backend && test -z "$$(gofmt -l .)"
	cd backend && go vet ./...

tidy:
	cd backend && go mod tidy
