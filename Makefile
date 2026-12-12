.PHONY: build run test test-race up down demo fmt vet

build:
	go build -o bin/payflow .

run: build
	./bin/payflow

# Integration tests need Postgres (default postgres://payflow:payflow@localhost:5432).
# Override with TEST_DATABASE_URL=postgres://user:pass@host:5432/postgres?sslmode=disable
test:
	go test ./... -count=1

test-race:
	go test -race ./... -count=1

up:
	docker compose up --build -d

down:
	docker compose down -v

demo:
	./scripts/demo.sh

fmt:
	gofmt -w .

vet:
	go vet ./...
