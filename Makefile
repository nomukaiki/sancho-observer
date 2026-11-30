# Sancho developer tasks. Run `make help`.
GOBIN ?= $(shell go env GOPATH)/bin
BUF   := $(GOBIN)/buf

.PHONY: help tools generate lint test build web up down logs loadgen check-generated

help: ## Show targets
	@grep -E '^[a-z-]+:.*##' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-18s %s\n", $$1, $$2}'

tools: ## Install code generators (buf, protoc-gen-go, protoc-gen-connect-go, protoc-gen-es)
	go install github.com/bufbuild/buf/cmd/buf@v1.50.0
	go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.6
	go install connectrpc.com/connect/cmd/protoc-gen-connect-go@v1.18.1
	cd tools && npm ci --no-audit --no-fund

generate: ## Regenerate Go and TypeScript code from proto/
	PATH="$(GOBIN):$$PATH" $(BUF) generate

lint: ## Lint protos, vet Go, type-check the web app
	PATH="$(GOBIN):$$PATH" $(BUF) lint
	go vet ./...
	cd web && npx tsc --noEmit

test: ## Run Go unit tests
	go test ./...

build: ## Build all Go services into ./bin
	CGO_ENABLED=0 go build -o bin/ ./cmd/...

web: ## Build the web UI into web/dist
	cd web && npm ci --no-audit --no-fund && npm run build

check-generated: generate ## Fail if generated code is out of date
	git diff --exit-code -- gen web/src/gen

up: ## Start the full stack with Docker Compose
	@test -f .env || cp .env.example .env
	docker compose up -d --build

down: ## Stop the stack (data volumes are kept)
	docker compose down

logs: ## Follow service logs
	docker compose logs -f collector monitor exporter

loadgen: ## Send synthetic events: make loadgen TOKEN=sancho_...
	go run ./cmd/loadgen -token "$(TOKEN)" -endpoint "$${SANCHO_ENDPOINT:-http://localhost:8081}" -rate 10 -duration 2m -backfill 24h
