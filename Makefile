SHELL := /bin/bash
.DEFAULT_GOAL := help

GO_FILES := $(shell find services internal migrations -type f -name '*.go' -print)
DATABASE_URL ?= postgres://accordrail:accordrail-local-only@localhost:5432/accordrail?sslmode=disable
export DATABASE_URL
# A count such as 20000x, or a duration such as 2m, for each fuzz target.
FUZZTIME ?= 20000x
FUZZ_PACKAGES := ./internal/platform/money ./internal/reconciliation

.PHONY: help dev build test fuzz gofmt gofmt-check vet lint check frontend-install frontend-dev frontend-lint frontend-typecheck frontend-format-check frontend-build frontend-check db-up db-down migrate-up migrate-down compose-config shellcheck

help: ## Show available developer commands
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "\033[36m%-20s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

dev: ## Start API, worker, and web development servers together
	./scripts/dev.sh

build: ## Build API, worker, and migration binaries into bin/
	@mkdir -p bin
	go build -o bin/accordrail-api ./services/api
	go build -o bin/accordrail-worker ./services/worker
	go build -o bin/accordrail-migrate ./services/migrate

test: ## Run Go tests
	go test ./...

fuzz: ## Fuzz money and reconciliation for FUZZTIME per target
	@set -euo pipefail; for package in $(FUZZ_PACKAGES); do \
		targets="$$(go test -list '^Fuzz' $$package | grep '^Fuzz')"; \
		for target in $$targets; do \
			echo "$$package $$target"; \
			go test $$package -run '^$$' -fuzz "^$$target\$$" -fuzztime $(FUZZTIME); \
		done; \
	done

gofmt: ## Format all Go source files
	gofmt -w $(GO_FILES)

gofmt-check: ## Check Go formatting without changing files
	@test -z "$$(gofmt -l $(GO_FILES))" || { gofmt -l $(GO_FILES); exit 1; }

vet: ## Run go vet
	go vet ./...

lint: gofmt-check vet ## Run available Go lint checks

check: gofmt-check test vet ## Run backend formatting, test, and vet checks

frontend-install: ## Install frontend dependencies from package.json
	cd apps/web && npm install

frontend-dev: ## Run the Next.js development server
	cd apps/web && npm run dev

frontend-lint: ## Run ESLint for the web app
	cd apps/web && npm run lint

frontend-typecheck: ## Run the TypeScript compiler without emitting files
	cd apps/web && npm run typecheck

frontend-format-check: ## Check frontend formatting with Prettier
	cd apps/web && npm run format:check

frontend-build: ## Build the web app for production
	cd apps/web && npm run build

frontend-check: frontend-lint frontend-typecheck frontend-build ## Run frontend lint, type, and production build checks

db-up: ## Start local PostgreSQL and MinIO (creates the evidence bucket)
	docker compose up -d postgres minio minio-init

db-down: ## Stop local PostgreSQL and MinIO (keeps volumes)
	docker compose stop postgres minio minio-init

migrate-up: ## Apply pending SQL migrations to DATABASE_URL
	go run ./services/migrate up

migrate-down: ## Roll back the latest SQL migration
	go run ./services/migrate down

compose-config: ## Validate and print the resolved Compose configuration
	docker compose config -q

shellcheck: ## Lint shell scripts (requires ShellCheck)
	shellcheck scripts/dev.sh
