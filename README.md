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

## Project Status

- [x] Phase 0: Scaffold, Docker Compose, infra health checks
- [x] Phase 1: Money library and EMI maths (`internal/money`)
- [x] Phase 2: ledger-service and ledger_db (`internal/ledger`, `cmd/ledger-service`)
- [x] Phase 3: bureau-service and bureau_db (`internal/bureau`, `cmd/bureau-service`)
- [x] Phase 4: decision-engine, scorecard, pricing, and decision_db (`internal/scorecard`, `internal/pricing`, `cmd/decision-engine`)
- [x] Phase 5: loan-service, lending_db, funding saga, exposure lock, outbox (`internal/lending`, `internal/simclock`, `cmd/loan-service`)
- [x] Phase 6: checkout-api, signed requests, JSON validation, consent, NEEDS_MORE_INFO flow, Redis orchestration (`cmd/checkout-api`, `internal/hmacauth`, `internal/redisx`)
- [x] Phase 7: collector, simulated clock, conversions, retries, late fees, delinquency, defaults (`cmd/collector`, `internal/simclock`, `internal/lending`)
- [ ] Phase 8–14: See `docs/DEFERRA_SPEC.md` Section 17

