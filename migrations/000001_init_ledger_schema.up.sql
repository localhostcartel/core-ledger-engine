-- 000001_init_ledger_schema.up.sql
-- Multi-Currency Double-Entry Ledger Engine Schema
-- Enforces ACID double-entry invariants, currency isolation, and append-only immutability.

BEGIN;

CREATE TABLE accounts (
    id             UUID PRIMARY KEY,
    name           TEXT NOT NULL CHECK (char_length(trim(name)) > 0),
    account_type   TEXT NOT NULL CHECK (account_type IN ('ASSET', 'LIABILITY', 'EQUITY', 'REVENUE', 'EXPENSE')),
    currency       CHAR(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    allow_negative BOOLEAN NOT NULL DEFAULT FALSE,
    balance_minor  BIGINT NOT NULL DEFAULT 0,
    version        BIGINT NOT NULL DEFAULT 1,
    status         TEXT NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE', 'FROZEN', 'CLOSED')),
    metadata       JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT chk_accounts_non_negative_balance CHECK (allow_negative OR balance_minor >= 0),
    CONSTRAINT uq_accounts_id_currency UNIQUE (id, currency)
);

CREATE INDEX idx_accounts_type_currency ON accounts (account_type, currency);
CREATE INDEX idx_accounts_status ON accounts (status);

CREATE TABLE journal_transactions (
    id              UUID PRIMARY KEY,
    idempotency_key TEXT NOT NULL UNIQUE CHECK (char_length(trim(idempotency_key)) > 0),
    reference       TEXT NOT NULL DEFAULT '',
    description     TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL DEFAULT 'POSTED' CHECK (status IN ('POSTED')),
    metadata        JSONB NOT NULL DEFAULT '{}'::jsonb,
    posted_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_journal_transactions_posted_at ON journal_transactions (posted_at DESC);

-- Single-row anchor for serializing the global SHA-256 ledger audit chain.
CREATE TABLE audit_chain_head (
    singleton_id SMALLINT PRIMARY KEY DEFAULT 1 CHECK (singleton_id = 1),
    last_seq     BIGINT NOT NULL DEFAULT 0,
    last_hash    CHAR(64) NOT NULL CHECK (last_hash ~ '^[0-9a-f]{64}$'),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

INSERT INTO audit_chain_head (singleton_id, last_seq, last_hash)
VALUES (1, 0, '0000000000000000000000000000000000000000000000000000000000000000');

CREATE TABLE ledger_entries (
    id                    UUID PRIMARY KEY,
    transaction_id        UUID NOT NULL REFERENCES journal_transactions(id),
    account_id            UUID NOT NULL,
    currency              CHAR(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    direction             TEXT NOT NULL CHECK (direction IN ('DEBIT', 'CREDIT')),
    amount_minor          BIGINT NOT NULL CHECK (amount_minor > 0),
    account_balance_after BIGINT NOT NULL,
    seq_num               BIGINT NOT NULL UNIQUE CHECK (seq_num > 0),
    prev_hash             CHAR(64) NOT NULL CHECK (prev_hash ~ '^[0-9a-f]{64}$'),
    entry_hash            CHAR(64) NOT NULL UNIQUE CHECK (entry_hash ~ '^[0-9a-f]{64}$'),
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT fk_ledger_entries_account_currency
        FOREIGN KEY (account_id, currency) REFERENCES accounts(id, currency)
);

CREATE INDEX idx_ledger_entries_account_created ON ledger_entries (account_id, created_at DESC, seq_num DESC);
CREATE INDEX idx_ledger_entries_transaction_id ON ledger_entries (transaction_id);
CREATE INDEX idx_ledger_entries_seq_num ON ledger_entries (seq_num);

CREATE TABLE idempotency_keys (
    key             TEXT PRIMARY KEY CHECK (char_length(trim(key)) > 0),
    request_hash    CHAR(64) NOT NULL CHECK (request_hash ~ '^[0-9a-f]{64}$'),
    status          TEXT NOT NULL CHECK (status IN ('IN_PROGRESS', 'COMPLETED', 'FAILED')),
    transaction_id  UUID REFERENCES journal_transactions(id),
    response_status INTEGER,
    response_body   JSONB,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at      TIMESTAMPTZ NOT NULL
);

CREATE INDEX idx_idempotency_keys_expires_at ON idempotency_keys (expires_at);

-- Immutability guard: prohibit UPDATE or DELETE on posted ledger tables.
CREATE OR REPLACE FUNCTION prevent_ledger_mutation()
RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION 'append-only violation: % on % is prohibited', TG_OP, TG_TABLE_NAME
        USING ERRCODE = 'restrict_violation';
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_journal_transactions_immutable
    BEFORE UPDATE OR DELETE ON journal_transactions
    FOR EACH ROW EXECUTE FUNCTION prevent_ledger_mutation();

CREATE TRIGGER trg_ledger_entries_immutable
    BEFORE UPDATE OR DELETE ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION prevent_ledger_mutation();

-- Deferred double-entry balance guard: runs at COMMIT to guarantee SUM(DEBIT) - SUM(CREDIT) = 0 per currency.
CREATE OR REPLACE FUNCTION enforce_balanced_transaction()
RETURNS TRIGGER AS $$
DECLARE
    net_balance BIGINT;
    leg_count   BIGINT;
BEGIN
    SELECT COUNT(*)
    INTO leg_count
    FROM ledger_entries
    WHERE transaction_id = NEW.transaction_id;

    IF leg_count < 2 THEN
        RAISE EXCEPTION 'double-entry violation: transaction % has fewer than 2 entries (%)',
            NEW.transaction_id, leg_count
            USING ERRCODE = 'check_violation';
    END IF;

    SELECT COALESCE(SUM(
        CASE
            WHEN direction = 'DEBIT' THEN amount_minor
            ELSE -amount_minor
        END
    ), 0)
    INTO net_balance
    FROM ledger_entries
    WHERE transaction_id = NEW.transaction_id
      AND currency = NEW.currency;

    IF net_balance <> 0 THEN
        RAISE EXCEPTION 'double-entry violation: transaction % unbalanced for currency % (net=%)',
            NEW.transaction_id, NEW.currency, net_balance
            USING ERRCODE = 'check_violation';
    END IF;

    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE CONSTRAINT TRIGGER trg_ledger_entries_balanced
    AFTER INSERT ON ledger_entries
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION enforce_balanced_transaction();

-- Deferred guard ensuring no journal_transaction commits without ledger_entries.
CREATE OR REPLACE FUNCTION enforce_transaction_has_entries()
RETURNS TRIGGER AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM ledger_entries WHERE transaction_id = NEW.id
    ) THEN
        RAISE EXCEPTION 'double-entry violation: transaction % has no ledger entries', NEW.id
            USING ERRCODE = 'check_violation';
    END IF;

    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE CONSTRAINT TRIGGER trg_journal_transactions_has_entries
    AFTER INSERT ON journal_transactions
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION enforce_transaction_has_entries();

COMMIT;
