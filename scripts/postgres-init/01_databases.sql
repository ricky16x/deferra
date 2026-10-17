-- Phase 0: Create five databases and five roles for the Deferra BNPL engine.
-- Each role can connect only to its own database.
-- The ledger runtime role has INSERT and SELECT only; migrations run as
-- the owner role (the default postgres superuser handles migrations).

-- ============================================================
-- Roles (LOGIN, limited privileges)
-- ============================================================
CREATE ROLE checkout_svc  LOGIN PASSWORD 'checkout_pass';
CREATE ROLE decision_svc  LOGIN PASSWORD 'decision_pass';
CREATE ROLE lending_svc   LOGIN PASSWORD 'lending_pass';
CREATE ROLE ledger_svc    LOGIN PASSWORD 'ledger_pass';
CREATE ROLE bureau_svc    LOGIN PASSWORD 'bureau_pass';

-- ============================================================
-- Databases
-- ============================================================
CREATE DATABASE identity_db OWNER postgres;
CREATE DATABASE decision_db OWNER postgres;
CREATE DATABASE lending_db  OWNER postgres;
CREATE DATABASE ledger_db   OWNER postgres;
CREATE DATABASE bureau_db   OWNER postgres;

-- ============================================================
-- Revoke public connect, then grant per-role
-- ============================================================
REVOKE CONNECT ON DATABASE identity_db FROM PUBLIC;
REVOKE CONNECT ON DATABASE decision_db FROM PUBLIC;
REVOKE CONNECT ON DATABASE lending_db  FROM PUBLIC;
REVOKE CONNECT ON DATABASE ledger_db   FROM PUBLIC;
REVOKE CONNECT ON DATABASE bureau_db   FROM PUBLIC;

GRANT CONNECT ON DATABASE identity_db TO checkout_svc;
GRANT CONNECT ON DATABASE decision_db TO decision_svc;
GRANT CONNECT ON DATABASE lending_db  TO lending_svc;
GRANT CONNECT ON DATABASE ledger_db   TO ledger_svc;
GRANT CONNECT ON DATABASE bureau_db   TO bureau_svc;

-- ============================================================
-- Per-database schema privileges
-- ============================================================

-- identity_db: full DML for checkout_svc
\connect identity_db
GRANT USAGE ON SCHEMA public TO checkout_svc;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO checkout_svc;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO checkout_svc;

-- decision_db: full DML for decision_svc
\connect decision_db
GRANT USAGE ON SCHEMA public TO decision_svc;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO decision_svc;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO decision_svc;

-- lending_db: full DML for lending_svc
\connect lending_db
GRANT USAGE ON SCHEMA public TO lending_svc;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO lending_svc;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO lending_svc;

-- ledger_db: INSERT and SELECT only for ledger_svc (append-only ledger)
\connect ledger_db
GRANT USAGE ON SCHEMA public TO ledger_svc;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT ON TABLES TO ledger_svc;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO ledger_svc;

-- bureau_db: full DML for bureau_svc
\connect bureau_db
GRANT USAGE ON SCHEMA public TO bureau_svc;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO bureau_svc;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO bureau_svc;

