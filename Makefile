GO ?= go
BIN ?= bin/llm-wiki
GOFLAGS ?= -buildvcs=false

.PHONY: build test test-race vet run clean docker-build docker-up docker-down

build:
	$(GO) build $(GOFLAGS) -o $(BIN) ./cmd/llm-wiki

test:
	$(GO) test ./...

test-race:
	$(GO) test -race ./internal/wiki ./internal/integration ./internal/ops

vet:
	$(GO) vet ./...

run: build
	./$(BIN) serve

clean:
	rm -rf bin

docker-build:
	docker compose build

docker-up:
	docker compose up -d

docker-down:
	docker compose down
