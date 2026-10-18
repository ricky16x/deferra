-- Phase 5: Schema for lending_db
-- Orders, offers, loans, exposure tracking, installments, payments, returns, outbox, and sim_clock.
-- Every table carries source ('seed' or 'run') so `make reset-run` can clean run data.

CREATE TABLE IF NOT EXISTS merchants (
    id VARCHAR(64) PRIMARY KEY,
    name VARCHAR(255) NOT NULL,
    category VARCHAR(64) NOT NULL DEFAULT 'general',
    rating NUMERIC(3, 2) NOT NULL DEFAULT 4.0,
    secret VARCHAR(128) NOT NULL,
    return_rate NUMERIC(5, 4) NOT NULL DEFAULT 0.05,
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS orders (
    id BIGSERIAL PRIMARY KEY,
    order_id VARCHAR(64) NOT NULL UNIQUE,
    merchant_id VARCHAR(64) NOT NULL REFERENCES merchants(id),
    customer_id VARCHAR(64) NOT NULL,
    amount BIGINT NOT NULL, -- in paise
    status VARCHAR(32) NOT NULL DEFAULT 'CREATED', -- CREATED, FUNDING, FUNDED, CANCELLED, REJECTED
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS offers (
    id VARCHAR(64) PRIMARY KEY, -- e.g. off_...
    order_id VARCHAR(64) NOT NULL REFERENCES orders(order_id) ON DELETE CASCADE,
    decision_id BIGINT NOT NULL,
    terms_json JSONB NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    status VARCHAR(32) NOT NULL DEFAULT 'PENDING', -- PENDING, ACCEPTED, EXPIRED, REJECTED
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS loans (
    id BIGSERIAL PRIMARY KEY,
    order_id VARCHAR(64) NOT NULL UNIQUE REFERENCES orders(order_id),
    customer_id VARCHAR(64) NOT NULL,
    merchant_id VARCHAR(64) NOT NULL,
    principal BIGINT NOT NULL, -- financed amount in paise
    down_payment BIGINT NOT NULL DEFAULT 0,
    mdr BIGINT NOT NULL DEFAULT 0, -- paise
    tier INT NOT NULL,
    free_days INT NOT NULL,
    free_end_date TIMESTAMPTZ NOT NULL,
    annual_rate_bps INT NOT NULL,
    tenor_months INT NOT NULL,
    state VARCHAR(32) NOT NULL, -- PENDING_FUNDING, ACTIVE_INTEREST_FREE, CONVERTED, ACTIVE_EMI, CLOSED, CANCELLED, DELINQUENT, DEFAULTED
    disbursed_at TIMESTAMPTZ,
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS customer_exposure (
    customer_id VARCHAR(64) PRIMARY KEY,
    outstanding_principal BIGINT NOT NULL DEFAULT 0, -- in paise
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS installments (
    id BIGSERIAL PRIMARY KEY,
    loan_id BIGINT NOT NULL REFERENCES loans(id) ON DELETE CASCADE,
    seq INT NOT NULL,
    due_date TIMESTAMPTZ NOT NULL,
    principal_due BIGINT NOT NULL,
    interest_due BIGINT NOT NULL,
    status VARCHAR(32) NOT NULL DEFAULT 'SCHEDULED', -- SCHEDULED, DUE, PAID, RETRYING, LATE, DEFAULTED
    late_fee_charged BOOLEAN NOT NULL DEFAULT false,
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    UNIQUE (loan_id, seq)
);

CREATE TABLE IF NOT EXISTS payments (
    id BIGSERIAL PRIMARY KEY,
    installment_id BIGINT NOT NULL REFERENCES installments(id) ON DELETE CASCADE,
    attempt INT NOT NULL,
    amount BIGINT NOT NULL,
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (installment_id, attempt)
);

CREATE TABLE IF NOT EXISTS returns (
    id BIGSERIAL PRIMARY KEY,
    return_id VARCHAR(64) NOT NULL UNIQUE,
    loan_id BIGINT NOT NULL REFERENCES loans(id) ON DELETE CASCADE,
    amount BIGINT NOT NULL,
    principal_reduced BIGINT NOT NULL DEFAULT 0,
    excess_refund BIGINT NOT NULL DEFAULT 0,
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS outbox (
    id BIGSERIAL PRIMARY KEY,
    topic VARCHAR(64) NOT NULL,
    event_key VARCHAR(128) NOT NULL,
    payload JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    published_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS sim_clock (
    id INT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    base_real_ts TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    base_sim_ts TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    speed INT NOT NULL DEFAULT 1,
    paused BOOLEAN NOT NULL DEFAULT false,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Seed default sim_clock row if absent
INSERT INTO sim_clock (id, base_real_ts, base_sim_ts, speed, paused)
VALUES (1, NOW(), NOW(), 1, false)
ON CONFLICT (id) DO NOTHING;

CREATE INDEX IF NOT EXISTS idx_orders_customer_id ON orders(customer_id);
CREATE INDEX IF NOT EXISTS idx_offers_order_id ON offers(order_id);
CREATE INDEX IF NOT EXISTS idx_loans_customer_id ON loans(customer_id);
CREATE INDEX IF NOT EXISTS idx_loans_state ON loans(state);
CREATE INDEX IF NOT EXISTS idx_outbox_published_at ON outbox(published_at);

-- Privileges for lending_svc runtime role
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO lending_svc;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO lending_svc;

