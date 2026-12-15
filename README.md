# Core Ledger Engine (`core-ledger-engine`)

[![CI](https://github.com/localhostcartel/core-ledger-engine/actions/workflows/ci.yml/badge.svg)](https://github.com/localhostcartel/core-ledger-engine/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/Go-1.25-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

A fault-tolerant, multi-currency double-entry accounting ledger and payment orchestrator written in **Go (Chi + `pgx/v5`)** and backed by **PostgreSQL 16**. Built with strict ACID guarantees, deadlock-free row-level locking, deterministic idempotency deduplication, integer minor-unit precision, and a tamper-evident SHA-256 append-only audit chain.

---

## Core Engineering Invariants

1. **Strict Double-Entry Accounting (App + DB Enforced):** Every transaction generates balanced immutable entries where `SUM(debits) - SUM(credits) = 0` per currency. PostgreSQL enforces this both via a deferred `CONSTRAINT TRIGGER` (`trg_ledger_entries_balanced`) at `COMMIT` and `BEFORE UPDATE OR DELETE` immutability triggers (`prevent_ledger_mutation`).
2. **64-Bit Integer Minor-Unit Precision:** All amounts are stored strictly as `int64` / `BIGINT` minor units (cents, paise, etc.) with explicit overflow checks (`CheckedAdd`)—never floating-point numbers.
3. **Currency Isolation:** Accounts are single-currency (`CHAR(3)` ISO-4217). A composite foreign key `(account_id, currency) REFERENCES accounts(id, currency)` prevents cross-currency posting mismatches at the database layer.
4. **Deadlock-Free Concurrency & Overdraft Protection:** Posting locks all involved accounts in **deterministic sorted UUID order** via `SELECT ... FOR UPDATE`, eliminating bidirectional lock-inversion deadlocks (`A -> B` vs `B -> A`) while enforcing `CHECK (allow_negative OR balance_minor >= 0)`.
5. **Atomic Deterministic Idempotency:** Client-supplied `Idempotency-Key` headers/fields are paired with a SHA-256 request payload digest inside the same PostgreSQL transaction—replaying exact retries without double-posting and rejecting payload mismatches with `409 Conflict`.
6. **Cryptographic Audit Hash Chaining:** Every `ledger_entries` row is linked into a serialized SHA-256 hash chain (`seq_num`, `prev_hash`, `entry_hash`) anchored to `audit_chain_head` and verifiable end-to-end via `GET /v1/audit/verify`.

---

## Architecture & Data Model

### Entity-Relationship Diagram

```mermaid
erDiagram
    ACCOUNTS ||--o{ LEDGER_ENTRIES : "has entries (id, currency)"
    JOURNAL_TRANSACTIONS ||--|{ LEDGER_ENTRIES : "contains balanced legs"
    JOURNAL_TRANSACTIONS ||--o| IDEMPOTENCY_KEYS : "deduplicates"
    AUDIT_CHAIN_HEAD ||--o{ LEDGER_ENTRIES : "anchors SHA-256 chain"

    ACCOUNTS {
        uuid id PK
        text name
        text account_type "ASSET|LIABILITY|EQUITY|REVENUE|EXPENSE"
        char(3) currency "ISO-4217"
        boolean allow_negative
        bigint balance_minor
        bigint version
        text status "ACTIVE|FROZEN|CLOSED"
    }

    JOURNAL_TRANSACTIONS {
        uuid id PK
        text idempotency_key UK
        text reference
        text description
        text status "POSTED"
        timestamptz posted_at
    }

    LEDGER_ENTRIES {
        uuid id PK
        uuid transaction_id FK
        uuid account_id FK
        char(3) currency
        text direction "DEBIT|CREDIT"
        bigint amount_minor "> 0"
        bigint account_balance_after
        bigint seq_num UK
        char(64) prev_hash
        char(64) entry_hash UK
    }

    IDEMPOTENCY_KEYS {
        text key PK
        char(64) request_hash
        text status "IN_PROGRESS|COMPLETED|FAILED"
        uuid transaction_id FK
        int response_status
        jsonb response_body
        timestamptz expires_at
    }

    AUDIT_CHAIN_HEAD {
        smallint singleton_id PK
        bigint last_seq
        char(64) last_hash
    }
```

### Transaction Posting Sequence

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant API as Go HTTP API (Chi)
    participant PG as PostgreSQL 16

    C->>API: POST /v1/transactions (Idempotency-Key, legs[])
    API->>API: Validate per-currency SUM(DEBIT) == SUM(CREDIT)
    API->>PG: BEGIN (READ COMMITTED)
    API->>PG: INSERT idempotency_keys ON CONFLICT DO NOTHING
    alt Duplicate Key
        API->>PG: SELECT ... FOR UPDATE (wait for inflight TX)
        alt Payload Hash Mismatch
            API-->>C: 409 Conflict (IDEMPOTENCY_CONFLICT)
        else Matching Replay
            API-->>C: 200 OK + X-Idempotent-Replay: true
        end
    end
    API->>PG: SELECT ... FROM accounts WHERE id = ANY(sorted_ids) ORDER BY id FOR UPDATE
    API->>API: Check status, currency match, and non-negative balance
    API->>PG: UPDATE accounts SET balance_minor, version = version + 1
    API->>PG: SELECT last_seq, last_hash FROM audit_chain_head FOR UPDATE
    API->>PG: INSERT journal_transactions + SHA-256 chained ledger_entries
    API->>PG: UPDATE audit_chain_head & idempotency_keys ('COMPLETED')
    API->>PG: COMMIT (runs deferred balance constraint triggers)
    API-->>C: 201 Created (JournalTransaction + LedgerEntries)
```

---

## REST API Endpoints

| Method | Endpoint | Description |
| --- | --- | --- |
| `GET` | `/healthz` | Liveness & PostgreSQL pool health check |
| `POST` | `/v1/accounts` | Create a single-currency ledger account (`ASSET`, `LIABILITY`, `EQUITY`, `REVENUE`, `EXPENSE`) |
| `GET` | `/v1/accounts/{accountID}` | Fetch account balance, independently derived balance from `ledger_entries`, and `balance_drift_minor` |
| `GET` | `/v1/accounts/{accountID}/statement` | Fetch paginated immutable `ledger_entries` statement (`?limit=50&offset=0`) |
| `POST` | `/v1/transactions` | Atomically post a balanced single- or multi-currency transaction (`Idempotency-Key` header or body) |
| `GET` | `/v1/transactions/{transactionID}` | Retrieve a posted journal transaction and its hash-chained legs |
| `GET` | `/v1/audit/verify` | Verify SHA-256 hash chain contiguity, chain head, and global per-currency trial balance |

---

## Quick Start (Local Docker Compose)

```bash
# 1. Configure local environment (never commit .env)
cp .env.example .env

# 2. Start PostgreSQL 16 and apply schema migrations
make up
make migrate-up

# 3. Run unit, Postgres integration, and concurrency race tests
make test

# 4. Run the API server
set -a && source .env && set +a
go run ./cmd/server
```

---

## Concurrency Tests & Benchmarks

Measured locally on Linux (`go1.25`, `PostgreSQL 16-alpine` in Docker):

### 1. Native Go `-race` Test Suite (`go test -race -v -count=1 ./...`)
- **`TestConcurrent600BidirectionalTransfersZeroDrift`**: 600 concurrent bidirectional transfers (`A -> B` and `B -> A`) across 6 wallets completed in **1.80s (333.0 tx/s)** with **0 deadlocks**, **0 balance drift**, and **1,212 hash-chained entries verified**.
- **`TestConcurrentOverdraftRaceCondition`**: 50 concurrent debit attempts of `100` minor units against a `1,000`-unit balance resulted in **exactly 10 successes**, **40 `ErrInsufficientFunds` rejections**, and final balance `0`.
- **`TestConcurrentIdempotencyDeduplicationRace`**: 50 concurrent racers sharing one `idempotency_key` produced **1 posted transaction** and **49 idempotent replays** returning the identical `transaction_id`.

### 2. Live HTTP Load Benchmark (`go run ./cmd/bench -concurrency 64 -transfers 600`)
| Metric | Measured Result |
| --- | --- |
| Concurrent Workers | 64 |
| Total Transfers | 600 |
| Failed Requests | 0 |
| Total Elapsed | 1.54s |
| Throughput | **389.7 tx/sec** |
| Latency p50 / p95 / p99 | 97.6ms / 451.6ms / 864.7ms |
| Ledger Drift (`SUM` & per-account) | **0 minor units** |
| Audit Hash Chain (`/v1/audit/verify`) | **Valid (1,212 entries verified)** |

A `k6` load script is also provided at [`benchmarks/k6_load_test.js`](benchmarks/k6_load_test.js):
```bash
k6 run -e BASE_URL=http://localhost:8080 benchmarks/k6_load_test.js
```

---

## Free-Tier Deployment (Render / OCI + Neon Postgres)

1. Provision a free-tier PostgreSQL database on **Neon** (`sslmode=require`) and apply [`migrations/000001_init_ledger_schema.up.sql`](migrations/000001_init_ledger_schema.up.sql).
2. Build and deploy the container using [`Dockerfile`](Dockerfile) on **Render Free Web Service** or **OCI Always-Free VM**.
3. Inject environment variables via platform secrets (never in source):
   - `DATABASE_URL`
   - `APP_PORT=8080`
   - `LOG_LEVEL=info`
   - `IDEMPOTENCY_TTL=24h`

---

## Security, Contributing & License

- **Security & Zero-Secret Policy:** See [`SECURITY.md`](SECURITY.md) for responsible disclosure and data-leak controls.
- **Contributing:** See [`CONTRIBUTING.md`](CONTRIBUTING.md) for local setup and accounting invariants.
- **License:** Licensed under the [MIT License](LICENSE).
