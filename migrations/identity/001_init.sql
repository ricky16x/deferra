-- Phase 6: Schema for identity_db
-- Customers, PAN hashes, income, employment, and customer consents per Spec Section 5.1.
-- Every table carries source ('seed' or 'run') so `make reset-run` can clean run data.

CREATE TABLE IF NOT EXISTS customers (
    id VARCHAR(64) PRIMARY KEY,
    mobile VARCHAR(32) NOT NULL,
    pan_hash VARCHAR(64) NOT NULL UNIQUE,
    pan_enc TEXT,
    monthly_income BIGINT NOT NULL DEFAULT 0, -- in paise
    employment_type VARCHAR(32) NOT NULL DEFAULT 'salaried',
    date_of_birth DATE,
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS consents (
    id BIGSERIAL PRIMARY KEY,
    customer_id VARCHAR(64) NOT NULL REFERENCES customers(id) ON DELETE CASCADE,
    purpose VARCHAR(64) NOT NULL,
    text_version VARCHAR(32) NOT NULL DEFAULT 'v1',
    ts BIGINT NOT NULL,
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_customers_mobile ON customers(mobile);
CREATE INDEX IF NOT EXISTS idx_customers_pan_hash ON customers(pan_hash);
CREATE INDEX IF NOT EXISTS idx_consents_customer_id ON consents(customer_id);

-- Privileges for checkout_svc runtime role
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO checkout_svc;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO checkout_svc;

