# Architecture & Design Decisions

## ADR 001: Operations Dashboard Architecture & Direct Multi-Database Pool Connections

### Status
Accepted

### Context
The Ops API previously relied on in-memory maps populated via Kafka event streams. This led to multiple critical shortcomings:
1. When `ops-api` restarted, all past historical records were invisible in the dashboard.
2. The seeded database records (e.g. 500 loans, 719 orders, 1,141 customers, 100 merchants, 881 payments, 1,381 ledger postings) could not be browsed or searched.
3. Querying individual order journeys returned 404 for any order created prior to process start or seeded directly in the database.
4. Serial health scrapes of 10 microservices every 1 second created latency spikes and caused the UI to feel sluggish and unresponsive.

### Decision
1. **Multi-Database Connection Pools:** `ops-api` derives database URLs for all 5 PostgreSQL databases (`lending_db`, `ledger_db`, `decision_db`, `identity_db`, and `bureau_db`) from the primary database connection string and initializes read-optimized connection pools (`pgxpool.Pool`).
2. **Server-Side Pagination & Filtering:** Added paginated, indexed queries with SQL filters (`search`, `status`, `merchant_id`, `state`) across all domain models:
   - `GET /api/orders`
   - `GET /api/orders/{order_id}`
   - `GET /api/loans`
   - `GET /api/loans/{id}`
   - `GET /api/customers`
   - `GET /api/customers/{id}`
   - `GET /api/merchants`
   - `GET /api/merchants/{id}`
   - `GET /api/repayments`
   - `GET /api/returns`
   - `GET /api/ledger/accounts`
   - `GET /api/ledger/postings`
   - `GET /api/diagnostics`
3. **Concurrent Microservice Health Scraping:** Microservice health probing was converted from sequential blocking calls to concurrent goroutines with a 300ms timeout per target, reducing health scrape cycle latency from ~2,600ms to ~10ms.
4. **Decoupled Database Aggregations:** Database metric refreshes (`RefreshFromDB`) are decoupled from the 1-second health scrape loop, running every 6 seconds in the background to minimize PostgreSQL connection pool contention.

---

## ADR 002: Operations Security & Authentication Boundary

### Status
Accepted

### Context
Earlier dashboard iterations required an unclear admin token for read operations or displayed generic browser authentication prompts that blocked data inspection without clear instructions on how tokens were configured.

### Decision
1. **Unauthenticated Read-Only Exploration:** All exploratory endpoints (`/api/stats`, `/api/orders`, `/api/loans`, `/api/customers`, `/api/merchants`, `/api/repayments`, `/api/returns`, `/api/ledger/*`, `/api/diagnostics`) require **no authentication**. Operators and auditors can immediately inspect the state of the BNPL platform without credentials.
2. **Protected Operational Mutations:** Administrative actions that mutate system state, trigger traffic, pause workloads, or inject faults are protected by `ADMIN_TOKEN` authentication:
   - Shop controls (`/api/controls/shops`)
   - Intake maintenance switch (`/api/controls/intake`)
   - Simulated clock controls (`/api/controls/clock`)
   - Fault injection (`/api/controls/fault`)
   - Test runner job submission (`/api/jobs/verifier`, `/api/jobs/loadtest`, `/api/jobs/{id}/cancel`)
3. **Explicit UI Token Management:** Added an interactive authentication modal explaining the purpose of the token, allowing operators to view/update the key and test connectivity via `/api/auth/verify`. Default local key: `deferra_admin_secret_token`.

---

## ADR 003: Guided Incremental Scale Testing Safeguards (Phase 13)

### Status
Accepted

### Context
Phase 13 requires scale testing at 100, 300, and 1,000 shops. Running heavy load generator workloads on local development hardware can cause CPU starvation, memory thrashing, or unresponsive environments if jumped directly to 1,000 concurrent shop simulators.

### Decision
1. **Incremental Test Presets in Ops Dashboard:**
   - Step 1: 16-Point Financial Invariant Verifier
   - Step 2: 5-Shop Smoke Test (fast sanity check)
   - Step 3: 100-Shop Constant Total Rate Scenario
   - Step 4: 100-Shop Increasing Rate Scenario
   - Step 5: 300-Shop Scale Scenario
   - Step 6: 1,000-Shop Benchmark (hard-locked in UI until explicit human confirmation)
2. **Asynchronous Job Execution & Real-Time Log Streaming:** All test jobs run in dedicated goroutines with cancellable contexts (`/api/jobs/{id}/cancel`), streaming real-time stdout/stderr lines to the terminal console and exposing structured summary metrics (throughput, latencies, approval/acceptance rates, errors).

