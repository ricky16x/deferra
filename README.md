# Deferra

A Buy Now, Pay Later (BNPL) lending backend in Go. Simulated environment — all money and data are synthetic.

> **⚠️ Simulation only.** This project uses synthetic data, fake PANs, and simulated payments. There is no real money, no real bureau data, no OTP verification, and no regulatory compliance. The mobile number is trusted from the signed shop request.

## Architecture

```
Shops + customer simulator (loadgen) ──signed JSON──▶ checkout-api (identity_db, Redis)
                                              │  gathers: bureau report, loan history, merchant signals
              ┌───────────────────────────────┼──────────────────────────┐
              ▼                               ▼                          ▼
       bureau-service                 decision-engine            loan-service (lending_db)
       (bureau_db)                    (decision_db)                      │
                                      scorecard + pricing                ▼
                                                                 ledger-service (ledger_db)
collector (lending_db) ──claims due items──▶ ledger-service ──▶ marks paid
events: outbox rows ──▶ Kafka ──▶ bureau furnisher ──▶ bureau-service
ops-api: Kafka events + /metrics ──WebSocket──▶ ops dashboard
```

### Services

| Service | Database | Role |
|---------|----------|------|
| checkout-api | identity_db | Request validation, orchestration |
| decision-engine | decision_db | Scorecard, pricing, explanations |
| bureau-service | bureau_db | Mock credit bureau |
| loan-service | lending_db | Loans, installments, payments, returns |
| ledger-service | ledger_db | Double-entry append-only ledger |
| collector | lending_db | Simulated clock, EMI collection |
| events | — | Outbox relay, bureau furnisher |
| ops-api | — | Dashboard, metrics, controls |

### Design Decisions

- **Database per service:** each service owns exactly one database. Cross-service data flows through APIs or Kafka.
- **Outbox pattern:** state changes and events are written in the same Postgres transaction, then relayed to Kafka.
- **Idempotency:** every money-moving call is idempotent via Postgres unique constraints. Redis is a fast path only.
- **Funding saga:** ledger posting + loan activation in a crash-safe pattern with reconciliation.
- **Deterministic decisions:** the scorecard is a pure function of its inputs. Same inputs + same config version = same decision.
- **Simulated debits:** some bank debits fail on purpose so loans convert, go late and default. Set `DEBIT_FAILURES=off` to make every debit succeed.

### Money

- All amounts are `int64` in **paise** (1 INR = 100 paise).
- All rates are `int64` in **basis points** (24% = 2400 bps).
- No floating-point arithmetic for money or rates.

## Linux Environment & Prerequisites

Deferra runs natively on Linux with standard Docker Engine and Docker Compose (Docker Desktop is not required).

### Required Packages (Ubuntu/Debian)

```bash
# Install Docker Engine and Compose plugin
sudo apt-get update
sudo apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin

# Optional: Add user to docker group to run compose without sudo
sudo usermod -aG docker $USER
newgrp docker # or log out and log back in
```

### Lifecycle Commands

```bash
# Start infrastructure containers in detached mode
make up
# or: docker compose up -d

# Check health and status of containers
docker compose ps

# View live container logs
docker compose logs -f
docker compose logs -f kafka
docker compose logs -f postgres
docker compose logs -f redis

# Run test suite with race detector
make test
# or: go test -race ./...

# Stop all containers
make down
# or: docker compose down

# Stop containers and destroy volumes (clean slate)
make clean
# or: docker compose down -v
```

### Troubleshooting Linux Permissions & Services

- **Permission denied on docker.sock**:
  If `docker compose up -d` fails with `permission denied while trying to connect to the Docker daemon socket`:
  Run `sudo usermod -aG docker $USER`, log out and back in, or run commands with `sudo docker compose ...`.
- **Port conflicts**:
  Ensure ports `5432` (Postgres), `6379` (Redis), and `9092`/`9093` (Kafka) are not occupied by local system daemons (`systemctl stop postgresql redis-server`).
- **Kafka initialization**:
  The `kafka-init` one-shot container waits for `kafka` to be healthy before creating the four standard topics (`loan.events`, `installment.events`, `decision.audit`, `bureau.furnish`). Verify topics with:
  ```bash
  docker compose exec kafka /opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --list
  ```

## Tech Stack

| Layer | Choice |
|-------|--------|
| Language | Go 1.23 |
| Database | PostgreSQL 16 (`postgres:16-bookworm`) |
| Cache | Redis 7.4 (`redis:7.4-bookworm`) |
| Events | Apache Kafka 3.9 (`apache/kafka:3.9.0`, KRaft) |
| Migrations | goose or golang-migrate |
| Container | Distroless static runtime (`gcr.io/distroless/static-debian12:nonroot`) |
| Infra | Docker Compose (native Linux) |
| CI | GitHub Actions |

## Operations Dashboard & Inspection Platform

The Deferra Operations Dashboard is hosted at `http://localhost:8080` and provides deep, real-time observability and database-backed inspection across all 5 PostgreSQL databases, Redis, Kafka, and platform microservices.

### Features & Tabs

1. **Overview & Metrics:** Real-time checkout funnel (Applications ➔ Decisions ➔ Approvals ➔ Accepted ➔ Funded), loan state portfolio, pricing tier distribution, platform revenue breakdown (4% MDR, catch-up & EMI interest, late fees, credit losses), and 4 core financial invariants.
2. **Checkout Requests:** Searchable, paginated record of every checkout application from `lending_db.orders` enriched with decision scorecard score, approval outcome, failure reasons, and loan references.
3. **Loans Portfolio:** Complete catalog of all loans (`lending_db.loans`) with principal, outstanding balance, tier, free days, annual rate, and comprehensive loan detail modals (installment schedule, payment attempts, merchandise returns, double-entry postings, and lifecycle timeline).
4. **Customers Directory:** Profiles from `identity_db.customers` including mobile, monthly income, employment type, active exposure, and loans list.
5. **Merchant Network:** Shop metrics from `lending_db.merchants` (100–1,000 shops), categories, ratings, observed acceptance rates vs target ranges, financed amounts, and live platform MDR income.
6. **Repayments & Returns:** Complete logs of installment payment collections (`lending_db.payments`) and merchandise returns with principal reductions and refunds (`lending_db.returns`).
7. **Double-Entry Ledger:** Append-only ledger summaries (`ledger_db.accounts`) verifying zero-sum global debits and credits, plus paginated double-entry transaction postings (`ledger_db.postings` & `entries`).
8. **Diagnostics:** Live health checks and p50/p95/p99 latencies for all microservices, connection pool diagnostics for all 5 PostgreSQL databases, Kafka lag, Redis status, and outbox backlogs.
9. **Test Runner:** Guided incremental scale workflow (16-point verifier, 5-shop smoke test, 100-shop constant/increasing rate presets, 300-shop scale, and human-gated 1,000-shop benchmark) with live terminal output streaming and metrics summaries.
10. **Order Inspector:** End-to-end journey transcript for any order ID, tracing decisioning, funding, disbursement, repayment, and ledger entries.
11. **Controls & Fault Injection:** Shop controls (pause, resume, graceful stop, hard kill, scale), intake mode switch (HTTP 503 maintenance mode), simulated clock controls (speed multiplier, pause/resume, advance by days), and fault injection (slow bureau, delay Kafka, flush Redis, kill collector).

### Authentication Model

- **Read-Only Exploration:** Browsing database records, orders, loans, customer profiles, merchants, repayments, ledger postings, and diagnostics requires **no authentication**.
- **Operational Controls & Job Runner:** Administrative mutations (pausing/killing shops, intake maintenance mode, clock adjustments, fault injection, and test runner executions) require a valid `ADMIN_TOKEN`.
- **Default Local Key:** `deferra_admin_secret_token` (configurable via `ADMIN_TOKEN` environment variable or the dashboard UI key modal).

## Project Status

- [x] Phase 0: Scaffold, Docker Compose, infra health checks
- [x] Phase 1: Money library and EMI maths (`internal/money`)
- [x] Phase 2: ledger-service and ledger_db (`internal/ledger`, `cmd/ledger-service`)
- [x] Phase 3: bureau-service and bureau_db (`internal/bureau`, `cmd/bureau-service`)
- [x] Phase 4: decision-engine, scorecard, pricing, and decision_db (`internal/scorecard`, `internal/pricing`, `cmd/decision-engine`)
- [x] Phase 5: loan-service, lending_db, funding saga, exposure lock, outbox (`internal/lending`, `internal/simclock`, `cmd/loan-service`)
- [x] Phase 6: checkout-api, signed requests, JSON validation, consent, NEEDS_MORE_INFO flow, Redis orchestration (`cmd/checkout-api`, `internal/hmacauth`, `internal/redisx`)
- [x] Phase 7: collector, simulated clock, conversions, retries, late fees, delinquency, defaults (`cmd/collector`, `internal/simclock`, `internal/lending`)
- [x] Phase 8: events service, transactional outbox relay, Kafka integration, bureau furnisher (`cmd/events`)
- [x] Phase 9: load generator (`cmd/loadgen`), 100–1,000 concurrent shop simulators, customer behavior, network profiles
- [x] Phase 10: 16-point financial invariant verifier (`cmd/verifier`), cross-database reconciliation, double-entry audit
- [x] Phase 11: ops-api and dashboard (`cmd/ops-api`, `web/ops`), live WebSocket/SSE streaming, metrics aggregation
- [x] Phase 12: operational controls, shop pause/kill, intake switch, clock fast-forward, fault injection
- [x] Phase 13: scale testing, full audit, incremental runner, and documentation
- [ ] Phase 14: ML credit scoring (explicitly out of scope per specification)


