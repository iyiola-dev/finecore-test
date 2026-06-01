.PHONY: run build test test-unit test-integration up down logs db-up fmt vet tidy

# Connection string the integration tests use (override as needed).
TEST_DATABASE_URL ?= postgres://finecore:finecore@localhost:5432/wallets?sslmode=disable

# Run the full stack (db + app) in the foreground.
up:
	docker compose up --build

# Tear everything down, including the database volume.
down:
	docker compose down -v

logs:
	docker compose logs -f app

# Start only Postgres (handy for running tests against a real DB locally).
db-up:
	docker compose up -d db

build:
	go build ./...

# Run the service locally against $DATABASE_URL.
run:
	go run ./cmd/server

# Unit tests only (no database required).
test-unit:
	go test ./internal/httpapi/...

# Full suite including DB integration tests.
test-integration:
	TEST_DATABASE_URL="$(TEST_DATABASE_URL)" go test ./...

# Default test target: runs everything; integration tests skip without a DB.
test:
	TEST_DATABASE_URL="$(TEST_DATABASE_URL)" go test ./... -count=1

fmt:
	gofmt -s -w .

vet:
	go vet ./...

tidy:
	go mod tidy
