-- Phase 3: Schema for bureau_db
-- Mock credit bureau storing individuals, tradelines, enquiries, and report pull audits.
-- Every table carries source ('seed' or 'run') so `make reset-run` can clean run data.

CREATE TABLE IF NOT EXISTS individuals (
    id BIGSERIAL PRIMARY KEY,
    pan_hash VARCHAR(64) NOT NULL UNIQUE,
    pan VARCHAR(16) NOT NULL DEFAULT '',
    name VARCHAR(128) NOT NULL,
    dob DATE NOT NULL,
    mobile VARCHAR(16) NOT NULL,
    score INT NOT NULL,
    archetype VARCHAR(32) NOT NULL DEFAULT 'prime',
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS tradelines (
    id BIGSERIAL PRIMARY KEY,
    individual_id BIGINT NOT NULL REFERENCES individuals(id) ON DELETE CASCADE,
    pan_hash VARCHAR(64) NOT NULL,
    lender VARCHAR(128) NOT NULL,
    type VARCHAR(32) NOT NULL,
    sanctioned BIGINT NOT NULL CHECK (sanctioned >= 0),
    outstanding BIGINT NOT NULL CHECK (outstanding >= 0),
    emi BIGINT NOT NULL DEFAULT 0 CHECK (emi >= 0),
    opened DATE NOT NULL,
    status VARCHAR(32) NOT NULL DEFAULT 'active',
    dpd_24m VARCHAR(72) NOT NULL DEFAULT '',
    worst_dpd_12m INT NOT NULL DEFAULT 0,
    missed_payments_24m INT NOT NULL DEFAULT 0,
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS enquiries (
    id BIGSERIAL PRIMARY KEY,
    pan_hash VARCHAR(64) NOT NULL,
    requester VARCHAR(64) NOT NULL,
    purpose VARCHAR(64) NOT NULL,
    ts TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    source VARCHAR(16) NOT NULL DEFAULT 'run'
);

CREATE TABLE IF NOT EXISTS reports_pulled (
    id BIGSERIAL PRIMARY KEY,
    pan_hash VARCHAR(64) NOT NULL,
    consent_token VARCHAR(128) NOT NULL,
    pulled_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    source VARCHAR(16) NOT NULL DEFAULT 'run'
);

CREATE INDEX IF NOT EXISTS idx_tradelines_pan_hash ON tradelines(pan_hash);
CREATE INDEX IF NOT EXISTS idx_enquiries_pan_hash ON enquiries(pan_hash);
CREATE INDEX IF NOT EXISTS idx_enquiries_ts ON enquiries(ts);
CREATE INDEX IF NOT EXISTS idx_reports_pulled_pan_hash ON reports_pulled(pan_hash);
CREATE INDEX IF NOT EXISTS idx_individuals_mobile ON individuals(mobile);

-- Grant privileges to the bureau runtime role
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO bureau_svc;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO bureau_svc;

