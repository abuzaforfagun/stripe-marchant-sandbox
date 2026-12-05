.PHONY: up down logs migrate test test-race vet lint tidy hooks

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
