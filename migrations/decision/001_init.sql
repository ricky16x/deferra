-- Phase 4: Schema for decision_db
-- Decision engine: scorecard configs, decisions, rule breakdown, and outbox per Spec Section 5.1.
-- Every table carries source ('seed' or 'run') so `make reset-run` can clean run data.

CREATE TABLE IF NOT EXISTS scorecard_configs (
    version INT PRIMARY KEY,
    config_json JSONB NOT NULL,
    active BOOLEAN NOT NULL DEFAULT true,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS decisions (
    id BIGSERIAL PRIMARY KEY,
    order_id VARCHAR(64) NOT NULL UNIQUE,
    customer_id VARCHAR(64) NOT NULL,
    config_version INT NOT NULL,
    inputs_json JSONB NOT NULL,
    score INT NOT NULL, -- final score * 100 (e.g. 4.45 -> 445)
    outcome VARCHAR(32) NOT NULL, -- APPROVED, DECLINED, NEEDS_MORE_INFO
    financed_amount BIGINT NOT NULL DEFAULT 0, -- in paise
    down_payment BIGINT NOT NULL DEFAULT 0,    -- in paise
    tier INT NOT NULL DEFAULT 0,
    free_days INT NOT NULL DEFAULT 0,
    annual_rate_bps INT NOT NULL DEFAULT 0,
    tenors JSONB NOT NULL DEFAULT '[]',
    reasons_json JSONB NOT NULL DEFAULT '[]',
    source VARCHAR(16) NOT NULL DEFAULT 'run',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS decision_rule_results (
    id BIGSERIAL PRIMARY KEY,
    decision_id BIGINT NOT NULL REFERENCES decisions(id) ON DELETE CASCADE,
    rule_id INT NOT NULL,
    rating INT NOT NULL,
    weight INT NOT NULL,
    evidence INT NOT NULL, -- basis points (0 to 10000)
    reason TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS outbox (
    id BIGSERIAL PRIMARY KEY,
    topic VARCHAR(64) NOT NULL,
    event_key VARCHAR(128) NOT NULL,
    payload JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    published_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_decisions_order_id ON decisions(order_id);
CREATE INDEX IF NOT EXISTS idx_decisions_customer_id ON decisions(customer_id);
CREATE INDEX IF NOT EXISTS idx_decisions_source ON decisions(source);
CREATE INDEX IF NOT EXISTS idx_outbox_published_at ON outbox(published_at);

-- Decisions stored before inputs were redacted contain the applicant's PAN. Replace it with the
-- placeholder that decision-engine now writes (scorecard.RedactedPAN); replay only needs the format.
UPDATE decisions
SET inputs_json = jsonb_set(inputs_json, '{pan}', '"XXXXX0000X"')
WHERE inputs_json->>'pan' ~ '^[A-Z]{5}[0-9]{4}[A-Z]$' AND inputs_json->>'pan' <> 'XXXXX0000X';

-- Privileges for decision_svc runtime role
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO decision_svc;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO decision_svc;

