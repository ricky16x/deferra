-- Phase 2: Schema for ledger_db
-- Double-entry, append-only ledger per Spec Section 5.1 and Section 8.
-- Every table carries source ('seed' or 'run') so `make reset-run` can clean run data.

CREATE TABLE IF NOT EXISTS accounts (
    id BIGSERIAL PRIMARY KEY,
    account_type VARCHAR(64) NOT NULL,
    owner_id VARCHAR(64) NOT NULL,
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_accounts_type_owner UNIQUE (account_type, owner_id)
);

CREATE TABLE IF NOT EXISTS postings (
    id BIGSERIAL PRIMARY KEY,
    idempotency_key VARCHAR(128) NOT NULL UNIQUE,
    description TEXT NOT NULL DEFAULT '',
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS entries (
    id BIGSERIAL PRIMARY KEY,
    posting_id BIGINT NOT NULL REFERENCES postings(id) ON DELETE RESTRICT,
    account_id BIGINT NOT NULL REFERENCES accounts(id) ON DELETE RESTRICT,
    debit BIGINT NOT NULL DEFAULT 0 CHECK (debit >= 0),
    credit BIGINT NOT NULL DEFAULT 0 CHECK (credit >= 0),
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_debit_or_credit CHECK ((debit > 0 AND credit = 0) OR (credit > 0 AND debit = 0))
);

CREATE INDEX IF NOT EXISTS idx_entries_posting_id ON entries(posting_id);
CREATE INDEX IF NOT EXISTS idx_entries_account_id ON entries(account_id);
CREATE INDEX IF NOT EXISTS idx_postings_source ON postings(source);
CREATE INDEX IF NOT EXISTS idx_entries_source ON entries(source);
CREATE INDEX IF NOT EXISTS idx_accounts_source ON accounts(source);

-- Grant privileges to the ledger runtime role (INSERT and SELECT only; append-only)
GRANT SELECT, INSERT ON accounts, postings, entries TO ledger_svc;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO ledger_svc;

