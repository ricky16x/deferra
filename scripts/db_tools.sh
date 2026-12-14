#!/usr/bin/env bash
# Deferra — Database Snapshot, Restore and Reset Tools (Phase 9)
set -euo pipefail

DATABASES=("identity_db" "decision_db" "lending_db" "ledger_db" "bureau_db")
SNAPSHOT_DIR="./snapshots"
PGHOST="${PGHOST:-localhost}"
PGPORT="${PGPORT:-5432}"
PGUSER="${PGUSER:-postgres}"
export PGPASSWORD="${PGPASSWORD:-postgres}"

has_docker() {
    docker compose ps --services --filter "status=running" 2>/dev/null | grep -q "postgres"
}

case "${1:-}" in
    snapshot)
        echo "Creating snapshot directory: ${SNAPSHOT_DIR}..."
        mkdir -p "${SNAPSHOT_DIR}"
        
        for db in "${DATABASES[@]}"; do
            echo "Dumping ${db} to ${SNAPSHOT_DIR}/${db}.sql..."
            if has_docker; then
                docker compose exec -T postgres pg_dump -U "${PGUSER}" --clean --if-exists "${db}" > "${SNAPSHOT_DIR}/${db}.sql"
            else
                pg_dump -h "${PGHOST}" -p "${PGPORT}" -U "${PGUSER}" --clean --if-exists "${db}" > "${SNAPSHOT_DIR}/${db}.sql"
            fi
            
            if [ -s "${SNAPSHOT_DIR}/${db}.sql" ]; then
                echo "  ${db}.sql saved ($(wc -c < "${SNAPSHOT_DIR}/${db}.sql") bytes)"
            else
                echo "  WARNING: ${db}.sql is empty"
            fi
        done
        echo "Snapshot completed successfully in ${SNAPSHOT_DIR}/"
        ;;

    restore)
        echo "Restoring databases from ${SNAPSHOT_DIR}..."
        if [ ! -d "${SNAPSHOT_DIR}" ]; then
            echo "ERROR: ${SNAPSHOT_DIR} directory does not exist. Run 'make snapshot' first." >&2
            exit 1
        fi

        failed=0
        for db in "${DATABASES[@]}"; do
            file="${SNAPSHOT_DIR}/${db}.sql"
            if [ ! -f "${file}" ]; then
                echo "WARNING: ${file} not found, skipping."
                continue
            fi
            echo "Restoring ${db} from ${file}..."
            if has_docker; then
                restore_cmd=(docker compose exec -T postgres psql -U "${PGUSER}" -d "${db}")
            else
                restore_cmd=(psql -h "${PGHOST}" -p "${PGPORT}" -U "${PGUSER}" -d "${db}")
            fi
            # All or nothing per database: a half-applied dump is worse than the old data
            if "${restore_cmd[@]}" -q --single-transaction -v ON_ERROR_STOP=1 -f - < "${file}" >/dev/null; then
                echo "  ${db} restored."
            else
                echo "  ERROR: restoring ${db} failed, its data was left unchanged." >&2
                failed=1
            fi
        done
        if [ "${failed}" -ne 0 ]; then
            exit 1
        fi
        echo "Restore completed successfully."
        ;;

    reset-run)
        echo "Resetting run data while preserving seed baseline..."
        if has_docker || nc -z "${PGHOST}" "${PGPORT}" 2>/dev/null; then
            go run ./cmd/seed --reset-run
        else
            echo "PostgreSQL not reachable; reset-run skipped."
        fi
        ;;

    *)
        echo "Usage: $0 {snapshot|restore|reset-run}" >&2
        exit 1
        ;;
esac

