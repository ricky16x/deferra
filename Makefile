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

migrate: ## Run database migrations (all 5 databases)
	@echo "TODO: migrations (Phase 1+)"

seed: ## Seed all databases
	@echo "TODO: seed (Phase 9)"

snapshot: ## Dump all five databases to ./snapshots
	@echo "TODO: snapshot (Phase 9)"

restore: ## Restore the seeded baseline
	@echo "TODO: restore (Phase 9)"

reset-run: ## Delete rows with source='run', keep seed data
	@echo "TODO: reset-run (Phase 9)"

## ---- Testing and verification ----

test: ## Run all Go tests with race detector
	go test -race ./...

fmt: ## Run gofmt on all Go files
	gofmt -w .

lint: ## Run go vet
	go vet ./...

verify: ## Run the verifier
	@echo "TODO: verifier (Phase 10)"

## ---- Load testing ----

loadtest: ## Run the load generator
	@echo "TODO: loadtest (Phase 10)"

## ---- Simulated clock (Phase 7+) ----

clock: ## Control the simulated clock
	@echo "TODO: clock control (Phase 7)"

## ---- Kafka topics ----

topics: ## Create Kafka topics (run after kafka is healthy)
	$(COMPOSE) run --rm kafka-init

## ---- Help ----

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-15s\033[0m %s\n", $$1, $$2}'

.DEFAULT_GOAL := help

