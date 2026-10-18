#!/usr/bin/env bash
# Deferra — Hard Kill & Crash Recovery Verification (Phase 12)
# Tests that mid-journey service crashes (hard kills) recover cleanly
# and that all 16 verifier checks pass after restart.
set -euo pipefail

SHOPS="${SHOPS:-20}"
DURATION="${DURATION:-10s}"
ADMIN_TOKEN="${ADMIN_TOKEN:-deferra-admin-token}"
OPS_URL="${OPS_URL:-http://localhost:8080}"
CHECKOUT_URL="${CHECKOUT_URL:-http://localhost:8081}"
COLLECTOR_URL="${COLLECTOR_URL:-http://localhost:8086}"

echo "=========================================================="
echo "    Deferra Phase 12: Crash Recovery & Resilience Test    "
echo "=========================================================="

# Check if services are running
echo "Checking service availability..."
if ! curl -sf "${CHECKOUT_URL}/health" >/dev/null 2>&1; then
    echo "Warning: Checkout API is not reachable at ${CHECKOUT_URL}."
    echo "Attempting to verify database connectivity for verifier..."
fi

# 1. Initiate traffic (via loadgen or Ops API shop resume)
echo "1. Generating active customer traffic across ${SHOPS} shops..."
if curl -sf "${OPS_URL}/health" >/dev/null 2>&1; then
    echo "   Resuming all shops via Ops API..."
    curl -sf -X POST "${OPS_URL}/api/controls/shops" \
        -H "Content-Type: application/json" \
        -H "X-Admin-Token: ${ADMIN_TOKEN}" \
        -d '{"action":"resume_all"}' >/dev/null 2>&1 || true
fi

# 2. Mid-journey fault injection & hard kill
echo "2. Injecting faults and hard kills mid-journey..."

# Flush Redis cache mid-journey
echo "   -> Flushing Redis cache..."
if curl -sf "${OPS_URL}/health" >/dev/null 2>&1; then
    curl -sf -X POST "${OPS_URL}/api/controls/fault" \
        -H "Content-Type: application/json" \
        -H "X-Admin-Token: ${ADMIN_TOKEN}" \
        -d '{"action":"flush_redis"}' >/dev/null 2>&1 || true
fi

sleep 1

# Hard kill collector process mid-journey
echo "   -> Triggering hard kill on collector process (/admin/kill)..."
curl -sf -X POST "${COLLECTOR_URL}/admin/kill" \
    -H "Content-Type: application/json" \
    -H "X-Admin-Token: ${ADMIN_TOKEN}" >/dev/null 2>&1 || true

# If running under docker compose, restart collector container to simulate orchestrator recovery
if docker compose ps --services --filter "status=running" 2>/dev/null | grep -q "collector"; then
    echo "   -> Docker detected: restarting collector container..."
    sleep 2
    docker compose restart collector >/dev/null 2>&1 || true
fi

# 3. Allow system to reconcile
echo "3. Waiting for services to recover, saga retries, and outbox reconciliation..."
sleep 3

# 4. Run the verifier
echo "4. Running full verifier suite (all 16 checks)..."
echo "----------------------------------------------------------"
set +e
go run ./cmd/verifier
VERIFY_EXIT=$?
set -e

echo "----------------------------------------------------------"
if [ ${VERIFY_EXIT} -eq 0 ]; then
    echo "✓ Crash recovery verified successfully: all verifier checks passed!"
    exit 0
else
    echo "✗ Verifier reported failures after crash test."
    exit ${VERIFY_EXIT}
fi

