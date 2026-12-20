# Stocky — Indian Stock Rewards & Double-Entry Ledger Backend

Stocky is a Golang REST API service (built with **Gin**, **Logrus**, **shopspring/decimal**, and **PostgreSQL**) that rewards users with full or fractional shares of Indian stocks (NSE/BSE), tracks company-incurred brokerage/taxes/regulatory fees in a strict double-entry ledger, and refreshes stock valuations hourly.

---

## Quick Start

### 1. Prerequisites
- Go `1.24+`
- PostgreSQL `16+` (database name: **`assignment`**) or Docker / Docker Compose

### 2. Start PostgreSQL (`assignment` database)
```bash
docker compose up -d
```
*(Or create a local PostgreSQL database named `assignment` matching `.env`; SQL migrations in `migrations/` run automatically on server startup.)*

### 3. Run the Server
```bash
go run ./cmd/server
```
The API listens on `http://localhost:8080` by default (configured via `.env`).

### 4. Run Tests
```bash
go test -v ./...
```

---

## Project Structure

```
Stocky/
├── cmd/server/main.go                  # Entrypoint, DB migration runner, hourly price worker, Gin server
├── internal/
│   ├── config/config.go                # Loads .env & typed configuration (DB, fees, timezone, price updater)
│   ├── domain/models.go                # Domain entities, DTOs, precision scales, domain errors
│   ├── service/
│   │   ├── fees.go                     # Exact decimal valuation & NSE/BSE fee engine (banker's rounding)
│   │   ├── price_provider.go           # Mock NSE/BSE hourly random-walk price feed (supports downtime simulation)
│   │   ├── price_updater.go            # Hourly ticker with exponential backoff & stale price handling
│   │   └── reward_service.go           # Validation, SHA-256 idempotency hashing, orchestration
│   ├── repository/
│   │   ├── repository.go               # Persistence interface
│   │   └── postgres_repo.go            # Transactional PostgreSQL + double-entry ledger implementation
│   └── handler/
│       ├── handlers.go                 # Gin HTTP handlers
│       └── router.go                   # Gin router + Logrus structured request middleware
├── migrations/
│   ├── 001_init.sql                    # Tables, precision types, deferred double-entry balance trigger
│   └── 002_seed.sql                    # Initial NSE stocks & core chart of accounts
├── postman/
│   └── Stocky.postman_collection.json  # Ready-to-import Postman collection
├── docker-compose.yml                  # Spins up Postgres with DB_NAME=assignment
├── .env / .env.example                 # Environment configuration
└── go.mod
```

---

## Database Schema & Double-Entry Ledger

### Precision Rules
- **Stock quantities**: `NUMERIC(18, 6)` — supports fractional shares down to `0.000001` units.
- **INR amounts**: `NUMERIC(18, 4)` — sub-paisa precision to eliminate cumulative rounding drift.

### Core Tables & Relationships
- `users` (`id`) — platform users receiving stock rewards.
- `stocks` (`symbol` PK, `status`, `latest_price_inr`, `latest_price_at`, `is_price_stale`, `merged_into_symbol`) — NSE/BSE stock master.
- `stock_prices` (`symbol` -> `stocks.symbol`, `price_inr`, `recorded_at`, `price_date`) — hourly & historical price time-series.
- `reward_events` (`id` PK, `idempotency_key` UNIQUE, `request_hash`, `user_id` -> `users.id`, `symbol` -> `stocks.symbol`, `parent_reward_id` -> `reward_events.id`, `quantity`, `unit_price_inr`, `gross_value_inr`, `rewarded_at`, `reward_date`) — immutable log of rewards, reversals, and adjustments.
- `reward_fee_breakdowns` (`reward_event_id` UNIQUE -> `reward_events.id`, `brokerage_inr`, `stt_inr`, `gst_inr`, `stamp_duty_inr`, `exchange_fee_inr`, `sebi_fee_inr`, `total_fees_inr`, `total_cash_outflow_inr`) — internal company fee breakdown (never exposed in user endpoints).
- `user_holdings` (`PRIMARY KEY (user_id, symbol)`, `quantity CHECK (quantity >= 0)`) — atomic materialized balances.
- `ledger_accounts` (`id`, `code` UNIQUE, `account_type`, `unit_type` in `INR|STOCK`, `symbol`, `user_id`) — chart of accounts.
- `ledger_transactions` (`id`, `reference_type`, `reference_id`, `posted_at`) — journal headers.
- `ledger_entries` (`transaction_id` -> `ledger_transactions.id`, `account_id` -> `ledger_accounts.id`, `debit_inr`, `credit_inr`, `debit_units`, `credit_units`) — double-entry journal lines.
- `corporate_actions` (`id`, `idempotency_key`, `action_type` in `SPLIT|MERGER|DELISTING`, `source_symbol`, `target_symbol`, `ratio_numerator`, `ratio_denominator`).

```
users 1───* reward_events *───1 stocks
  │               │ 1              │
  │               │                │ 1
  │               ▼ 1              ▼ *
  │      reward_fee_breakdowns  stock_prices
  │
  └───* user_holdings *───1 stocks

ledger_transactions 1───* ledger_entries *───1 ledger_accounts
```

### Double-Entry Posting Per Reward
For rewarding `Q` shares of `RELIANCE` at market price `P` (`V = Q * P`) with internal fees `F = Brokerage + STT + GST + Regulatory`:
1. **Stock Unit Entries (`STOCK:RELIANCE`)**:
   - `DEBIT` `ASSET:CUSTODY_POOL:RELIANCE` = `Q`
   - `CREDIT` `LIABILITY:USER_HOLDINGS:<userId>:RELIANCE` = `Q`
2. **INR Entries (`INR`)**:
   - `DEBIT` `EXPENSE:USER_REWARD_COST` = `V`
   - `DEBIT` `EXPENSE:BROKERAGE_FEE` = `Brokerage`
   - `DEBIT` `EXPENSE:STT_TAX` = `STT`
   - `DEBIT` `EXPENSE:GST_TAX` = `GST`
   - `DEBIT` `EXPENSE:REGULATORY_FEES` = `StampDuty + ExchangeFee + SEBIFee`
   - `CREDIT` `ASSET:COMPANY_CASH_INR` = `V + F`

A **PostgreSQL `DEFERRABLE INITIALLY DEFERRED` constraint trigger** (`trg_enforce_balanced_ledger`) enforces at commit time that `SUM(debit_inr) = SUM(credit_inr)` and `SUM(debit_units) = SUM(credit_units)` per symbol for every transaction.

---

## API Specifications

### 1. `POST /reward`
Records that a user has been rewarded stock shares. User always receives full `quantity` with zero deductions.

**Request:**
```json
{
  "idempotency_key": "reward-reliance-001",
  "user_id": "user_101",
  "symbol": "RELIANCE",
  "quantity": "1.250000",
  "reason": "ONBOARDING",
  "rewarded_at": "2026-12-19T11:00:00+05:30"
}
```
*(Note: `idempotency_key` can also be passed via `Idempotency-Key` header; `rewarded_at` defaults to now.)*

**Response (`201 Created`, or `200 OK` on idempotent replay):**
```json
{
  "reward_id": "7f9a3e2c-9a67-4d7f-b658-5d5be90d4c21",
  "user_id": "user_101",
  "symbol": "RELIANCE",
  "event_type": "REWARD",
  "quantity": "1.25",
  "unit_price_inr": "2950.5",
  "value_inr": "3688.125",
  "reason": "ONBOARDING",
  "rewarded_at": "2026-12-19T05:30:00Z",
  "idempotent_replay": false
}
```

### 2. `GET /today-stocks/{userId}`
Returns all stock rewards for the user for today (in `TIMEZONE`, default `Asia/Kolkata`).

**Response (`200 OK`):**
```json
{
  "user_id": "user_101",
  "date": "2026-12-19",
  "timezone": "Asia/Kolkata",
  "rewards": [
    {
      "reward_id": "7f9a3e2c-9a67-4d7f-b658-5d5be90d4c21",
      "symbol": "RELIANCE",
      "company_name": "Reliance Industries Limited",
      "event_type": "REWARD",
      "quantity": "1.25",
      "reward_price_inr": "2950.5",
      "current_price_inr": "2962.1",
      "current_value_inr": "3702.625",
      "is_price_stale": false,
      "reason": "ONBOARDING",
      "rewarded_at": "2026-12-19T05:30:00Z"
    }
  ],
  "total_rewards": 1
}
```

### 3. `GET /historical-inr/{userId}`
Returns the INR value of the user's stock rewards for all past days (strictly before today in `Asia/Kolkata`), including both `daily_rewards_inr` (rewards earned on that date valued at that day's EOD price) and `cumulative_portfolio_inr`.

**Response (`200 OK`):**
```json
{
  "user_id": "user_101",
  "timezone": "Asia/Kolkata",
  "up_to_date": "2026-12-18",
  "total_historical_inr": "3090.5625",
  "days": [
    {
      "date": "2026-12-18",
      "daily_rewards_inr": "0.0000",
      "cumulative_portfolio_inr": "3090.5625",
      "reward_count": 0,
      "has_stale_price": false
    }
  ]
}
```

### 4. `GET /stats/{userId}`
Returns total shares rewarded today grouped by stock symbol and current total INR portfolio value.

**Response (`200 OK`):**
```json
{
  "user_id": "user_101",
  "date": "2026-12-19",
  "timezone": "Asia/Kolkata",
  "today_shares_by_symbol": [
    {
      "symbol": "RELIANCE",
      "company_name": "Reliance Industries Limited",
      "total_shares": "1.25"
    }
  ],
  "current_portfolio_value_inr": "6793.1875",
  "has_stale_prices": false,
  "last_price_updated_at": "2026-12-19T18:00:00Z"
}
```

### 5. `GET /portfolio/{userId}` *(Bonus)*
Shows holdings per stock symbol with live price, valuation, status, and staleness flag.

### 6. Bonus Operational & Edge-Case Endpoints
- `POST /reward/adjust` — Compensating reversal/adjustment of a previously granted reward (`delta_quantity` negative or positive).
- `POST /corporate-actions` — Applies `SPLIT`, `MERGER`, or `DELISTING` across all user holdings inside a serializable ledger transaction.
- `POST /prices/refresh` — Manually triggers the hourly stock price updater.
- `GET /internal/ledger/balance` — Verifies INR & stock double-entry ledger balance and returns total company cash outflow & fees.
- `GET /health` — PostgreSQL readiness probe.

---

## Edge Cases & Scaling Strategy

1. **Duplicate Reward Events & Replay Attacks**:
   - Every `POST /reward` requires/generates an `idempotency_key` enforced by a `UNIQUE` index in `reward_events`, paired with a SHA-256 `request_hash` of the canonical payload.
   - Exact retries (including concurrent races caught via SQLSTATE `23505`) return the original response (`200 OK`, `idempotent_replay: true`) without double-crediting.
   - Reusing an `idempotency_key` with a modified payload (e.g., altered quantity or user) returns `409 Conflict`.

2. **Stock Splits, Mergers, & Delistings**:
   - **Splits**: Executed in a `SERIALIZABLE` transaction; scales all `user_holdings` by `numerator/denominator`, posts compensating double-entry `STOCK` ledger entries, and inversely adjusts `latest_price_inr` so portfolio valuation stays continuous.
   - **Mergers**: Atomically transfers holdings from `source_symbol` to `target_symbol` via balanced ledger entries and marks the old stock `MERGED`.
   - **Delisting**: Marks the stock `DELISTED`, blocks new rewards (`422 Unprocessable Entity`), and retains historical valuation & holdings for auditability.

3. **Rounding Errors in INR Valuation**:
   - All financial math uses `shopspring/decimal` (arbitrary-precision fixed-point decimal, never `float64`) with banker's rounding (`RoundBank(4)`) and PostgreSQL `NUMERIC(18, 4)` / `NUMERIC(18, 6)` columns.
   - Double-entry debits and credits are verified at DB commit time via `trg_enforce_balanced_ledger`.

4. **Price API Downtime or Stale Data**:
   - The hourly `PriceUpdater` retries with exponential backoff (`PRICE_API_MAX_RETRIES`, `PRICE_API_TIMEOUT`).
   - If the external price API fails, last known good prices are preserved (never zeroed out), and stocks exceeding `PRICE_STALE_THRESHOLD` (default `2h`) are flagged `is_price_stale = true` in API responses.

5. **Adjustments / Refunds of Previously Given Rewards**:
   - `reward_events` and `ledger_entries` are append-only/immutable. Refunds/clawbacks create a linked `REVERSAL` or `ADJUSTMENT` event, lock `user_holdings FOR UPDATE` to prevent negative balances (`CHECK (quantity >= 0)`), prevent over-reversing past the original reward quantity, and post reversing double-entry ledger lines.

6. **Scaling**:
   - **Read/Write Separation & Materialized Holdings**: `user_holdings` keeps `/stats` and `/portfolio` queries `O(number_of_symbols)` instead of scanning `reward_events`.
   - **Time-Series Partitioning**: `stock_prices` and `reward_events` can be range-partitioned monthly by `price_date` / `reward_date` as volume grows.
   - **Horizontal Price Ingestion & Caching**: Redis can cache `stocks.latest_price_inr` for ultra-low-latency reads while a distributed leader lock (e.g., PostgreSQL advisory lock) ensures only one worker runs the hourly feed in multi-replica deployments.
