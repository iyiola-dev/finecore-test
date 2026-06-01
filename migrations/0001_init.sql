-- 0001_init.sql
-- Core schema for Finecore's embedded-wallet slice.
--
-- Money is stored everywhere as BIGINT in the smallest currency unit
-- (e.g. kobo for NGN, centavos for BRL). There is no floating point in the
-- money path.
--
-- Design notes:
--   * wallets            cache a materialised `balance` that is mutated
--                        atomically alongside the ledger writes inside one
--                        transaction. A CHECK constraint enforces the balance
--                        floor at the database level (defence in depth).
--   * ledger_entries     are the immutable source of truth. Every financial
--                        event groups >= 2 rows that share a transaction_id;
--                        the debits and credits of a transaction net to zero.
--   * disbursements      are payout instructions a downstream worker dispatches.
--   * idempotency_keys   dedupe writes per (operation, key) using a UNIQUE
--                        constraint and replay the original stored response.

BEGIN;

-- ---------------------------------------------------------------------------
-- Wallets
-- ---------------------------------------------------------------------------
CREATE TABLE wallets (
    id          TEXT        PRIMARY KEY,                 -- e.g. wlt_abc123
    merchant_id TEXT        NOT NULL,
    currency    CHAR(3)     NOT NULL,                    -- ISO 4217
    balance     BIGINT      NOT NULL DEFAULT 0,          -- smallest unit (kobo)
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT wallets_balance_nonneg CHECK (balance >= 0),
    CONSTRAINT wallets_currency_iso   CHECK (currency ~ '^[A-Z]{3}$')
);

CREATE INDEX idx_wallets_merchant ON wallets (merchant_id);

-- ---------------------------------------------------------------------------
-- Ledger entries (immutable, double-entry)
-- ---------------------------------------------------------------------------
-- account encodes the bucket the entry hits:
--   wallet:<wallet_id>        merchant liability we owe the merchant
--   system:settlement         pooled bank settlement account (asset)
--   system:payout_clearing    funds earmarked for an outbound disbursement
CREATE TABLE ledger_entries (
    id             BIGSERIAL   PRIMARY KEY,
    transaction_id UUID        NOT NULL,                 -- groups one event's entries
    entry_type     TEXT        NOT NULL,                 -- fund | payout
    account        TEXT        NOT NULL,
    direction      TEXT        NOT NULL,                 -- debit | credit
    amount         BIGINT      NOT NULL,                 -- always positive
    currency       CHAR(3)     NOT NULL,
    wallet_id      TEXT        REFERENCES wallets (id),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT ledger_amount_positive CHECK (amount > 0),
    CONSTRAINT ledger_direction       CHECK (direction IN ('debit', 'credit')),
    CONSTRAINT ledger_entry_type      CHECK (entry_type IN ('fund', 'payout'))
);

CREATE INDEX idx_ledger_txn    ON ledger_entries (transaction_id);
CREATE INDEX idx_ledger_wallet ON ledger_entries (wallet_id, created_at);

-- Ledger rows are append-only. Block any UPDATE/DELETE so history is durable.
CREATE OR REPLACE FUNCTION ledger_entries_immutable() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'ledger_entries are immutable (attempted % )', TG_OP;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER ledger_entries_no_mutate
    BEFORE UPDATE OR DELETE ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION ledger_entries_immutable();

-- ---------------------------------------------------------------------------
-- Disbursements (payout instructions awaiting dispatch)
-- ---------------------------------------------------------------------------
CREATE TABLE disbursements (
    id               TEXT        PRIMARY KEY,            -- e.g. dsb_abc123
    wallet_id        TEXT        NOT NULL REFERENCES wallets (id),
    transaction_id   UUID        NOT NULL,               -- ties back to the ledger
    amount           BIGINT      NOT NULL,
    currency         CHAR(3)     NOT NULL,
    destination_bank TEXT        NOT NULL,               -- bank code, e.g. 044
    account_number   TEXT        NOT NULL,
    description      TEXT,
    status           TEXT        NOT NULL DEFAULT 'pending',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT disb_amount_positive CHECK (amount > 0),
    CONSTRAINT disb_status          CHECK (status IN ('pending', 'processing', 'completed', 'failed'))
);

CREATE INDEX idx_disb_status ON disbursements (status, created_at);
CREATE INDEX idx_disb_wallet ON disbursements (wallet_id);

-- ---------------------------------------------------------------------------
-- Idempotency store
-- ---------------------------------------------------------------------------
-- Keys are scoped per operation type: a fund key and a payout key with the
-- same string are independent. The UNIQUE constraint is what actually enforces
-- dedup under concurrency; the stored response is replayed verbatim.
CREATE TABLE idempotency_keys (
    id              BIGSERIAL   PRIMARY KEY,
    operation       TEXT        NOT NULL,                -- fund | payout
    idempotency_key TEXT        NOT NULL,
    wallet_id       TEXT        NOT NULL,
    transaction_id  UUID,
    response_status INT,
    response_body   JSONB,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT idem_operation CHECK (operation IN ('fund', 'payout')),
    CONSTRAINT idem_unique    UNIQUE (operation, idempotency_key)
);

COMMIT;
