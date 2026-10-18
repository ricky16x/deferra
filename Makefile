# Deferra — Makefile
# Phase 0: Infrastructure and development targets.

.PHONY: up down migrate seed snapshot restore reset-run \
        loadtest verify test fmt lint clean help

COMPOSE := docker compose

# Default clock speed for the collector (Phase 7+)
CLOCK_SPEED ?= 1
SHOPS ?= 100

## ---- Infrastructure ----

up: ## Start all services
	$(COMPOSE) up -d
	@echo "Waiting for services to become healthy..."
	@$(COMPOSE) ps

down: ## Stop all services
	$(COMPOSE) down

clean: ## Stop all services and remove volumes
	$(COMPOSE) down -v

## ---- Database ----

migrate: ## Run database migrations
	@if [ -f migrations/ledger/001_init.sql ]; then \
		echo "Applying ledger migrations..."; \
		docker compose exec -T postgres psql -U postgres -d ledger_db -f - < migrations/ledger/001_init.sql 2>/dev/null || \
		PGPASSWORD=postgres psql -h localhost -U postgres -d ledger_db -f migrations/ledger/001_init.sql 2>/dev/null || \
		echo "ledger_db not currently reachable; migration file prepared at migrations/ledger/001_init.sql"; \
	fi
	@if [ -f migrations/bureau/001_init.sql ]; then \
		echo "Applying bureau migrations..."; \
		docker compose exec -T postgres psql -U postgres -d bureau_db -f - < migrations/bureau/001_init.sql 2>/dev/null || \
		PGPASSWORD=postgres psql -h localhost -U postgres -d bureau_db -f migrations/bureau/001_init.sql 2>/dev/null || \
		echo "bureau_db not currently reachable; migration file prepared at migrations/bureau/001_init.sql"; \
	fi
	@if [ -f migrations/decision/001_init.sql ]; then \
		echo "Applying decision migrations..."; \
		docker compose exec -T postgres psql -U postgres -d decision_db -f - < migrations/decision/001_init.sql 2>/dev/null || \
		PGPASSWORD=postgres psql -h localhost -U postgres -d decision_db -f migrations/decision/001_init.sql 2>/dev/null || \
		echo "decision_db not currently reachable; migration file prepared at migrations/decision/001_init.sql"; \
	fi
	@if [ -f migrations/lending/001_init.sql ]; then \
		echo "Applying lending migrations..."; \
		docker compose exec -T postgres psql -U postgres -d lending_db -f - < migrations/lending/001_init.sql 2>/dev/null || \
		PGPASSWORD=postgres psql -h localhost -U postgres -d lending_db -f migrations/lending/001_init.sql 2>/dev/null || \
		echo "lending_db not currently reachable; migration file prepared at migrations/lending/001_init.sql"; \
	fi
	@if [ -f migrations/identity/001_init.sql ]; then \
		echo "Applying identity migrations..."; \
		docker compose exec -T postgres psql -U postgres -d identity_db -f - < migrations/identity/001_init.sql 2>/dev/null || \
		PGPASSWORD=postgres psql -h localhost -U postgres -d identity_db -f migrations/identity/001_init.sql 2>/dev/null || \
		echo "identity_db not currently reachable; migration file prepared at migrations/identity/001_init.sql"; \
	fi

SEED ?= 42
PEOPLE ?= 50000
RETURNING ?= 20000
DATA_DIR ?= data

seed: ## Seed all databases and generate customer profiles & shop behavior
	@mkdir -p $(DATA_DIR)
	go run ./cmd/seed --seed $(SEED) --shops $(SHOPS) --people $(PEOPLE) --returning-customers $(RETURNING) --data-dir $(DATA_DIR)

snapshot: ## Dump all five databases to ./snapshots
	@./scripts/db_tools.sh snapshot

restore: ## Restore the seeded baseline
	@./scripts/db_tools.sh restore

reset-run: ## Delete rows with source='run', keep seed data
	@./scripts/db_tools.sh reset-run

## ---- Testing and verification ----

test: ## Run all Go tests with race detector
	go test -race ./...

fmt: ## Run gofmt on all Go files
	gofmt -w .

lint: ## Run go vet
	go vet ./...

DURATION ?= 10s
RATE ?= 50

verify: ## Run the verifier
	go run ./cmd/verifier

crashtest: ## Run crash recovery verification test (Phase 12)
	@./scripts/crash_test.sh

## ---- Load testing and Operations ----

loadtest: ## Run the load generator
	go run ./cmd/loadgen --shops $(SHOPS) --duration $(DURATION) --rate $(RATE) --seed $(SEED)

dashboard: ## Run the ops-api dashboard server locally
	go run ./cmd/ops-api --port 8080 --static-dir web/ops --report-dir reports


## ---- Simulated clock (Phase 7+) ----

clock: ## Control the simulated clock (e.g. make clock SPEED=3600, ADVANCE=30d, PAUSE=1)
	@if [ -n "$(SPEED)" ]; then \
		curl -s -X POST http://localhost:8086/v1/clock/speed -H "Content-Type: application/json" -d '{"speed": $(SPEED)}'; echo ""; \
	elif [ -n "$(ADVANCE)" ]; then \
		curl -s -X POST http://localhost:8086/v1/clock/advance -H "Content-Type: application/json" -d '{"duration": "$(ADVANCE)"}'; echo ""; \
	elif [ -n "$(PAUSE)" ]; then \
		if [ "$(PAUSE)" = "1" ] || [ "$(PAUSE)" = "true" ]; then \
			curl -s -X POST http://localhost:8086/v1/clock/pause -H "Content-Type: application/json" -d '{"paused": true}'; echo ""; \
		else \
			curl -s -X POST http://localhost:8086/v1/clock/pause -H "Content-Type: application/json" -d '{"paused": false}'; echo ""; \
		fi; \
	else \
		curl -s http://localhost:8086/v1/clock; echo ""; \
	fi

## ---- Kafka topics ----

topics: ## Create Kafka topics (run after kafka is healthy)
	$(COMPOSE) run --rm kafka-init

## ---- Help ----

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-15s\033[0m %s\n", $$1, $$2}'

.DEFAULT_GOAL := help

