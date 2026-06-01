# Finecore Embedded Wallet — Fund & Payout

A small, production-minded Go service implementing the two-sided money flow at the
core of Finecore's embedded finance: **funding** a merchant wallet when a payment
settles, and **paying out** when a merchant withdraws. Backed by PostgreSQL with
direct SQL (no ORM), double-entry bookkeeping, atomic transactions, and
DB-enforced idempotency.

- `POST /v1/wallets/{wallet_id}/fund` — credit a wallet
- `POST /v1/wallets/{wallet_id}/payout` — debit a wallet and queue a disbursement
- `GET  /healthz` — liveness/readiness

## Quick start

```bash
docker compose up --build
```

This starts Postgres (running the migrations automatically), then the service on
**http://localhost:8080**. Three demo wallets are seeded so you can call the API
immediately:

| wallet_id          | currency | starting balance |
| ------------------ | -------- | ---------------- |
| `wlt_demo_empty`   | NGN      | 0                |
| `wlt_demo_funded`  | NGN      | 100000           |
| `wlt_demo_brl`     | BRL      | 50000            |

> **Port already in use?** If host `5432` is taken, start with a different host
> port: `DB_PORT=5433 docker compose up --build`. (The app talks to Postgres over
> the internal Docker network, so only your local `psql` access is affected.)

> Migrations run via Postgres' `docker-entrypoint-initdb.d` on first init. After
> editing a migration, reset the volume with `docker compose down -v` before the
> next `up`.

### Try it

```bash
# Fund a wallet (money arriving for a merchant)
curl -s -X POST http://localhost:8080/v1/wallets/wlt_demo_empty/fund \
  -H 'Content-Type: application/json' \
  -d '{"idempotency_key":"evt_bank_20240501_abc123","amount":50000,"currency":"NGN","description":"Customer payment - Order #4821"}'
# => {"wallet_id":"wlt_demo_empty","currency":"NGN","amount":50000,"balance":50000,"transaction_id":"...","status":"completed"}

# Replay the same key — returns the original result, does NOT double-credit
curl -s -X POST http://localhost:8080/v1/wallets/wlt_demo_empty/fund \
  -H 'Content-Type: application/json' \
  -d '{"idempotency_key":"evt_bank_20240501_abc123","amount":50000,"currency":"NGN"}'
# => same body, same balance (response header: Idempotent-Replayed: true)

# Initiate a payout (merchant withdrawal)
curl -s -X POST http://localhost:8080/v1/wallets/wlt_demo_funded/payout \
  -H 'Content-Type: application/json' \
  -d '{"idempotency_key":"merch_payout_20240501_xyz789","amount":25000,"currency":"NGN","destination_bank":"044","account_number":"0123456789","description":"Weekly settlement"}'
# => 201 {"disbursement_id":"dsb_...","wallet_id":"wlt_demo_funded","currency":"NGN","amount":25000,"balance":75000,"status":"pending","transaction_id":"..."}
```

## Data model

Schema lives in [`migrations/0001_init.sql`](migrations/0001_init.sql). Money is
stored everywhere as `BIGINT` in the smallest currency unit (kobo, centavos).
**There is no `float64` anywhere in the money path.**

| Table              | Purpose                                                                                  |
| ------------------ | ---------------------------------------------------------------------------------------- |
| `wallets`          | Merchant balance, currency, merchant ref. `CHECK (balance >= 0)` enforces the floor.     |
| `ledger_entries`   | Immutable double-entry record. Every event writes a balanced debit + credit pair.        |
| `disbursements`    | Payout instructions in `pending` status for a downstream worker to dispatch.             |
| `idempotency_keys` | `UNIQUE (operation, idempotency_key)` dedup + the stored response for verbatim replay.    |

### Double-entry model

Each financial event creates two `ledger_entries` rows sharing one
`transaction_id`; the debit and credit are equal, so every transaction nets to
zero. Accounts are namespaced strings:

- `wallet:<wallet_id>` — the merchant's liability bucket (what we owe them)
- `system:settlement` — the pooled bank settlement account (asset)
- `system:payout_clearing` — funds earmarked for an outbound disbursement

| Operation | Debit                    | Credit                   | Effect on wallet balance |
| --------- | ------------------------ | ------------------------ | ------------------------ |
| Fund      | `system:settlement`      | `wallet:<id>`            | + amount                 |
| Payout    | `wallet:<id>`            | `system:payout_clearing` | − amount                 |

The `wallets.balance` column is a materialised cache of the wallet's ledger
position, updated **in the same transaction** as the ledger writes — so a read of
the balance is O(1) and never drifts from the ledger.

`ledger_entries` is append-only: a trigger rejects any `UPDATE`/`DELETE`.

## Correctness & concurrency

- **Atomicity** — balance update, ledger writes, disbursement insert and
  idempotency record all happen in one `BEGIN … COMMIT`. Any failure rolls back
  the whole thing; there are no partial writes.
- **Balance floor** — a payout locks the wallet row with `SELECT … FOR UPDATE`,
  checks `balance >= amount` in code, and the DB `CHECK (balance >= 0)` is a
  backstop. The row lock serialises concurrent mutations on the same wallet, so
  two racing payouts can never both overdraw. (Covered by
  `TestConcurrentPayouts_BalanceFloor`.)
- **Idempotency** — handled in the database, not just application logic. We
  `INSERT … ON CONFLICT (operation, idempotency_key) DO NOTHING RETURNING id`:
  - If a row is returned, this request won the claim and does the work, then
    stores its response.
  - If no row is returned, the key already committed; we read and replay the
    stored response verbatim.
  Under a same-key race, the second INSERT blocks on the first transaction's
  uncommitted row and resolves correctly once it commits — so the wallet is
  credited/debited exactly once. (Covered by `TestConcurrentSameKeyFund_CreditsOnce`.)
  Keys are **scoped per operation**, so a `fund` key and a `payout` key with the
  same string are independent.
- **Failures are retriable** — a business-rule failure (e.g. insufficient funds)
  rolls back the idempotency claim too, so the caller can retry the same key once
  the underlying condition changes.

## Error handling

Business-rule violations return structured JSON, never a `500`:

```json
{
  "error": "insufficient_funds",
  "message": "wallet balance 15000 is less than requested 25000",
  "wallet_id": "wlt_demo_funded",
  "balance": 15000
}
```

| Case                              | HTTP | `error`              |
| --------------------------------- | ---- | -------------------- |
| Malformed / missing fields        | 400  | `validation_error`   |
| Wallet not found                  | 404  | `wallet_not_found`   |
| Currency mismatch                 | 422  | `currency_mismatch`  |
| Insufficient funds (payout)       | 422  | `insufficient_funds` |
| Unexpected server error           | 500  | `internal_error`     |

Amounts must be **positive integers**; a fractional `amount` (e.g. `100.5`) is
rejected as a `validation_error`.

## Project layout

```
cmd/server/            entrypoint: config, pool, graceful shutdown
internal/config/       env-based configuration
internal/ledger/       domain types, errors, and the transactional Store (Fund/Payout)
internal/httpapi/      chi router, handlers, validation, error mapping
migrations/            0001_init.sql (schema), 0002_seed.sql (demo wallets)
```

The HTTP layer depends on a small `Service` interface that `ledger.Store`
satisfies, which keeps handlers testable without a database. The transactional
logic lives directly in `Store` rather than behind an extra service layer —
deliberately avoiding abstraction that would only forward calls.

## Tests

```bash
# Unit tests only (HTTP validation + error mapping); no database needed:
go test ./internal/httpapi/...

# Full suite incl. DB integration & concurrency tests:
docker compose up -d db                 # or: make db-up   (add DB_PORT=5433 if needed)
make test                               # honours TEST_DATABASE_URL
```

Integration tests skip automatically when `TEST_DATABASE_URL` is unset, so
`go test ./...` stays green anywhere. What's covered:

- Fund credits the wallet and writes a balanced debit/credit pair.
- Payout debits atomically and writes a `pending` disbursement.
- Idempotent replay for both operations (no double credit/debit, identical result).
- Insufficient funds: no writes, key not persisted (retriable).
- Currency mismatch and wallet-not-found.
- Concurrency: N racing payouts → exactly one succeeds, balance never < 0.
- Concurrency: N racing same-key funds → credited exactly once.

`Makefile` targets: `up`, `down`, `db-up`, `run`, `test`, `test-unit`, `fmt`, `vet`, `tidy`.

## Configuration

| Env var             | Default        | Notes                                            |
| ------------------- | -------------- | ------------------------------------------------ |
| `DATABASE_URL`      | _(required)_   | pgx connection string                            |
| `HTTP_ADDR`         | `:8080`        | listen address                                   |
| `TEST_DATABASE_URL` | _(unset)_      | enables DB integration tests when set            |
| `DB_PORT`           | `5432`         | host port for Postgres in `docker-compose.yml`   |

## Trade-offs & assumptions

- **Materialised balance** on `wallets`, kept in lockstep with the ledger inside
  the transaction. The alternative (summing the ledger on every read) is purer but
  needlessly slow; the row lock + single-transaction writes keep the cache exact.
- **System accounts as string conventions** (`system:settlement`, etc.) rather
  than a separate `accounts` table. For this scope it keeps the schema lean and
  the SQL readable; a fuller system would promote accounts to a first-class table.
- **Migrations run via `initdb`** for zero-dependency local setup. A real
  deployment would use a versioned migration tool (golang-migrate, goose) with
  up/down files; the SQL here is written to drop into one unchanged.
- **No wallet-creation endpoint** (out of scope) — wallets are seeded; tests
  create their own.
- **Double-entry balance is enforced in code** (always-balanced pairs) plus the
  append-only trigger. A deferred constraint trigger asserting
  `sum(debit) = sum(credit)` per `transaction_id` could enforce it at the DB level
  too — noted below.
- **`description` is optional**; stored as `NULL` when empty.
- Per the brief: no auth, no disbursement worker, no real bank API calls.

## What I'd add next

- Deferred per-transaction constraint trigger asserting debits == credits.
- A `GET /v1/wallets/{id}` (balance + recent ledger) and disbursement status endpoint.
- Idempotency-key request-fingerprinting (reject reuse of a key with a different payload).
- Versioned migration tooling and a disbursement worker that moves `pending → processing → completed/failed`.
- Structured request logging/metrics and per-wallet rate limiting.
```
