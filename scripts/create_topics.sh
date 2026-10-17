#!/usr/bin/env bash
# Phase 0: Create Kafka topics for the Deferra BNPL engine.
# Called by docker-compose after the broker is healthy.
# Four topics, 3 partitions each, replication factor 1 (single broker).

set -euo pipefail

KAFKA_BIN="/opt/kafka/bin"
BOOTSTRAP="kafka:9092"
MAX_WAIT=60
INTERVAL=2

echo "Waiting for Kafka broker at ${BOOTSTRAP}..."
elapsed=0
until "${KAFKA_BIN}/kafka-metadata.sh" --snapshot /tmp/kraft-combined-logs/__cluster_metadata-0/00000000000000000000.log --cluster-id 2>/dev/null || \
      "${KAFKA_BIN}/kafka-topics.sh" --bootstrap-server "${BOOTSTRAP}" --list >/dev/null 2>&1; do
  sleep "${INTERVAL}"
  elapsed=$((elapsed + INTERVAL))
  if [ "${elapsed}" -ge "${MAX_WAIT}" ]; then
    echo "ERROR: Kafka not ready after ${MAX_WAIT}s"
    exit 1
  fi
done
echo "Kafka is ready."

TOPICS=(
  "loan.events"
  "installment.events"
  "decision.audit"
  "bureau.furnish"
)

for topic in "${TOPICS[@]}"; do
  echo "Creating topic: ${topic}"
  "${KAFKA_BIN}/kafka-topics.sh" \
    --bootstrap-server "${BOOTSTRAP}" \
    --create \
    --topic "${topic}" \
    --partitions 3 \
    --replication-factor 1 \
    --if-not-exists
done

echo "All topics created."
"${KAFKA_BIN}/kafka-topics.sh" --bootstrap-server "${BOOTSTRAP}" --list

