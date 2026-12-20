-- Stocky Database Schema (Database: assignment)
-- Precision rules:
--   - Stock quantities: NUMERIC(18, 6) (supports fractional shares)
--   - INR amounts:      NUMERIC(18, 4) (sub-paisa precision to avoid rounding drift)

CREATE EXTENSION IF NOT EXISTS "pgcrypto";

-- 1. Users table
CREATE TABLE IF NOT EXISTS users (
    id          VARCHAR(64) PRIMARY KEY,
    full_name   VARCHAR(255) NOT NULL DEFAULT '',
    email       VARCHAR(255),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 2. Stocks master table (NSE/BSE listed equities)
CREATE TABLE IF NOT EXISTS stocks (
    symbol              VARCHAR(20) PRIMARY KEY,
    company_name        VARCHAR(255) NOT NULL,
    exchange            VARCHAR(10) NOT NULL DEFAULT 'NSE' CHECK (exchange IN ('NSE', 'BSE')),
    isin                VARCHAR(20),
    status              VARCHAR(20) NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE', 'SUSPENDED', 'DELISTED', 'MERGED')),
    merged_into_symbol  VARCHAR(20) REFERENCES stocks(symbol),
    delisted_at         TIMESTAMPTZ,
    latest_price_inr    NUMERIC(18, 4) CHECK (latest_price_inr IS NULL OR latest_price_inr > 0),
    latest_price_at     TIMESTAMPTZ,
    is_price_stale      BOOLEAN NOT NULL DEFAULT FALSE,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 3. Historical & hourly stock price snapshots
CREATE TABLE IF NOT EXISTS stock_prices (
    id          BIGSERIAL PRIMARY KEY,
    symbol      VARCHAR(20) NOT NULL REFERENCES stocks(symbol),
    price_inr   NUMERIC(18, 4) NOT NULL CHECK (price_inr > 0),
    source      VARCHAR(50) NOT NULL DEFAULT 'MOCK_NSE_FEED',
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    price_date  DATE NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_stock_prices_symbol_recorded_at
    ON stock_prices (symbol, recorded_at DESC);

CREATE INDEX IF NOT EXISTS idx_stock_prices_symbol_date
    ON stock_prices (symbol, price_date, recorded_at DESC);

-- 4. Reward events (immutable append-only log of rewards, reversals, adjustments, corporate actions)
CREATE TABLE IF NOT EXISTS reward_events (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    idempotency_key  VARCHAR(128) NOT NULL UNIQUE,
    request_hash     VARCHAR(64) NOT NULL,
    user_id          VARCHAR(64) NOT NULL REFERENCES users(id),
    symbol           VARCHAR(20) NOT NULL REFERENCES stocks(symbol),
    event_type       VARCHAR(24) NOT NULL DEFAULT 'REWARD' CHECK (event_type IN ('REWARD', 'REVERSAL', 'ADJUSTMENT', 'CORPORATE_ACTION')),
    parent_reward_id UUID REFERENCES reward_events(id),
    quantity         NUMERIC(18, 6) NOT NULL CHECK (quantity <> 0),
    unit_price_inr   NUMERIC(18, 4) NOT NULL CHECK (unit_price_inr >= 0),
    gross_value_inr  NUMERIC(18, 4) NOT NULL,
    reason           VARCHAR(100) NOT NULL DEFAULT 'MILESTONE',
    rewarded_at      TIMESTAMPTZ NOT NULL,
    reward_date      DATE NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_reward_events_user_date
    ON reward_events (user_id, reward_date, rewarded_at DESC);

CREATE INDEX IF NOT EXISTS idx_reward_events_user_symbol
    ON reward_events (user_id, symbol);

-- 5. Company-incurred brokerage, taxes & regulatory fee breakdown (internal only)
CREATE TABLE IF NOT EXISTS reward_fee_breakdowns (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    reward_event_id        UUID NOT NULL UNIQUE REFERENCES reward_events(id),
    brokerage_inr          NUMERIC(18, 4) NOT NULL DEFAULT 0,
    stt_inr                NUMERIC(18, 4) NOT NULL DEFAULT 0,
    gst_inr                NUMERIC(18, 4) NOT NULL DEFAULT 0,
    stamp_duty_inr         NUMERIC(18, 4) NOT NULL DEFAULT 0,
    exchange_fee_inr       NUMERIC(18, 4) NOT NULL DEFAULT 0,
    sebi_fee_inr           NUMERIC(18, 4) NOT NULL DEFAULT 0,
    total_fees_inr         NUMERIC(18, 4) NOT NULL,
    total_cash_outflow_inr NUMERIC(18, 4) NOT NULL,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 6. Materialized user holdings (updated atomically within reward/adjustment transactions)
CREATE TABLE IF NOT EXISTS user_holdings (
    user_id     VARCHAR(64) NOT NULL REFERENCES users(id),
    symbol      VARCHAR(20) NOT NULL REFERENCES stocks(symbol),
    quantity    NUMERIC(18, 6) NOT NULL CHECK (quantity >= 0),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_id, symbol)
);

-- 7. Double-entry ledger chart of accounts
CREATE TABLE IF NOT EXISTS ledger_accounts (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    code          VARCHAR(120) NOT NULL UNIQUE,
    name          VARCHAR(255) NOT NULL,
    account_type  VARCHAR(20) NOT NULL CHECK (account_type IN ('ASSET', 'LIABILITY', 'EXPENSE', 'EQUITY', 'REVENUE')),
    unit_type     VARCHAR(10) NOT NULL CHECK (unit_type IN ('INR', 'STOCK')),
    symbol        VARCHAR(20) REFERENCES stocks(symbol),
    user_id       VARCHAR(64) REFERENCES users(id),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_ledger_account_unit CHECK (
        (unit_type = 'INR' AND symbol IS NULL) OR
        (unit_type = 'STOCK' AND symbol IS NOT NULL)
    )
);

-- 8. Double-entry ledger transaction header
CREATE TABLE IF NOT EXISTS ledger_transactions (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    reference_type  VARCHAR(30) NOT NULL CHECK (reference_type IN ('REWARD', 'REVERSAL', 'ADJUSTMENT', 'CORPORATE_ACTION')),
    reference_id    UUID NOT NULL,
    description     TEXT NOT NULL,
    posted_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_ledger_transactions_ref
    ON ledger_transactions (reference_type, reference_id);

-- 9. Double-entry ledger journal lines
CREATE TABLE IF NOT EXISTS ledger_entries (
    id              BIGSERIAL PRIMARY KEY,
    transaction_id  UUID NOT NULL REFERENCES ledger_transactions(id),
    account_id      UUID NOT NULL REFERENCES ledger_accounts(id),
    unit_type       VARCHAR(10) NOT NULL CHECK (unit_type IN ('INR', 'STOCK')),
    symbol          VARCHAR(20) REFERENCES stocks(symbol),
    debit_inr       NUMERIC(18, 4) NOT NULL DEFAULT 0 CHECK (debit_inr >= 0),
    credit_inr      NUMERIC(18, 4) NOT NULL DEFAULT 0 CHECK (credit_inr >= 0),
    debit_units     NUMERIC(18, 6) NOT NULL DEFAULT 0 CHECK (debit_units >= 0),
    credit_units    NUMERIC(18, 6) NOT NULL DEFAULT 0 CHECK (credit_units >= 0),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_ledger_entry_amounts CHECK (
        (
            unit_type = 'INR' AND symbol IS NULL AND debit_units = 0 AND credit_units = 0 AND
            ((debit_inr > 0 AND credit_inr = 0) OR (credit_inr > 0 AND debit_inr = 0))
        ) OR (
            unit_type = 'STOCK' AND symbol IS NOT NULL AND debit_inr = 0 AND credit_inr = 0 AND
            ((debit_units > 0 AND credit_units = 0) OR (credit_units > 0 AND debit_units = 0))
        )
    )
);

CREATE INDEX IF NOT EXISTS idx_ledger_entries_tx_id
    ON ledger_entries (transaction_id);

CREATE INDEX IF NOT EXISTS idx_ledger_entries_account_id
    ON ledger_entries (account_id);

-- 10. Database-enforced double-entry balance check (deferred until transaction COMMIT)
CREATE OR REPLACE FUNCTION check_ledger_transaction_balanced()
RETURNS TRIGGER AS $$
DECLARE
    v_tx_id UUID;
    v_inr_diff NUMERIC(18, 4);
    v_unbalanced_symbol VARCHAR(20);
BEGIN
    v_tx_id := COALESCE(NEW.transaction_id, OLD.transaction_id);

    SELECT COALESCE(SUM(debit_inr) - SUM(credit_inr), 0)
      INTO v_inr_diff
      FROM ledger_entries
     WHERE transaction_id = v_tx_id
       AND unit_type = 'INR';

    IF v_inr_diff <> 0 THEN
        RAISE EXCEPTION 'Unbalanced INR ledger transaction %: debit - credit = %', v_tx_id, v_inr_diff;
    END IF;

    SELECT symbol
      INTO v_unbalanced_symbol
      FROM ledger_entries
     WHERE transaction_id = v_tx_id
       AND unit_type = 'STOCK'
     GROUP BY symbol
    HAVING COALESCE(SUM(debit_units) - SUM(credit_units), 0) <> 0
     LIMIT 1;

    IF v_unbalanced_symbol IS NOT NULL THEN
        RAISE EXCEPTION 'Unbalanced STOCK ledger transaction % for symbol %', v_tx_id, v_unbalanced_symbol;
    END IF;

    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_enforce_balanced_ledger ON ledger_entries;
CREATE CONSTRAINT TRIGGER trg_enforce_balanced_ledger
AFTER INSERT OR UPDATE OR DELETE ON ledger_entries
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION check_ledger_transaction_balanced();

-- 11. Corporate actions (splits, mergers, delistings)
CREATE TABLE IF NOT EXISTS corporate_actions (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    idempotency_key    VARCHAR(128) NOT NULL UNIQUE,
    action_type        VARCHAR(20) NOT NULL CHECK (action_type IN ('SPLIT', 'MERGER', 'DELISTING')),
    source_symbol      VARCHAR(20) NOT NULL REFERENCES stocks(symbol),
    target_symbol      VARCHAR(20) REFERENCES stocks(symbol),
    ratio_numerator    NUMERIC(18, 6) NOT NULL DEFAULT 1 CHECK (ratio_numerator > 0),
    ratio_denominator  NUMERIC(18, 6) NOT NULL DEFAULT 1 CHECK (ratio_denominator > 0),
    effective_at       TIMESTAMPTZ NOT NULL,
    notes              TEXT NOT NULL DEFAULT '',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
