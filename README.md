# pglocksim

Catch PostgreSQL migration lock queues, table rewrites, and missing timeouts in CI before production.

Static SQL linters guess from syntax. `pglocksim` runs your `.sql` migrations against a real PostgreSQL instance while driving live concurrent reader and writer sessions, proving which locks actually block traffic, which statements rewrite relations (`pg_class.relfilenode`), and when lock queues cascade behind a long-running query.

Pairs with [`pgseam`](https://github.com/glacerous/pgseam) (transaction-pooling & RDS Proxy wire checks in CI).

## Install

```bash
go install github.com/glacerous/pglocksim@latest
```

Pure Go (`CGO_ENABLED=0`). Single runtime dependency: `github.com/jackc/pgx/v5`.

## Usage

```bash
# CI gate (exits 1 on active error findings)
pglocksim check --schema schema.sql --seed seed.sql migrations/

# Full simulation trace (exits 0 unless --fail is passed)
pglocksim run --schema schema.sql --seed seed.sql migrations/001_demo.sql

# Against an existing PostgreSQL instance with CREATEDB privilege
pglocksim check --dsn "$DATABASE_URL" --schema schema.sql migrations/

# SARIF annotations for GitHub Code Scanning / PR diffs
pglocksim check --schema schema.sql --format sarif --report-out pglocksim.sarif migrations/
```

Adopt incrementally on an existing repo:

```bash
# Save deduplicated baseline of existing findings
pglocksim check --schema schema.sql --write-baseline .pglocksim-baseline.json --no-fail migrations/

# Fail only on new findings (or ignore specific rules)
pglocksim check --schema schema.sql --baseline .pglocksim-baseline.json --ignore-rule missing-statement-timeout migrations/
```

List built-in rules:

```bash
pglocksim rules
```

Exit codes:
- `0`: clean (or `pglocksim run` without `--fail`, or `check --no-fail`)
- `1`: active findings meeting `--fail-on` threshold (default `error`)
- `2`: usage or database error

## Example output (PostgreSQL 18.4)

Running `pglocksim run` against a migration with a `STABLE` default (`now()`), a `VOLATILE` default (`clock_timestamp()`), a non-concurrent index, and a foreign key:

```text
pglocksim pg=18.4 tx_mode=auto files=1 stmts=4 errors=18 warns=5 suppressed=0 duration=14881ms

trace:
  001_demo.sql:1 [autocommit] lock_timeout=0 statement_timeout=0 (40ms)
    sql: ALTER TABLE items ADD COLUMN created_at timestamptz NOT NULL DEFAULT now()
    locks: AccessExclusiveLock(public.items)
    cascade[public.items]: long_reader -> migration -> [SELECT, WRITE, FOR UPDATE] (149ms)
  001_demo.sql:2 [autocommit] lock_timeout=0 statement_timeout=0 (21ms)
    sql: ALTER TABLE items ADD COLUMN stamped_at timestamptz NOT NULL DEFAULT clock_timestamp()
    locks: AccessExclusiveLock(public.items), AccessExclusiveLock(public.items_pkey), ShareLock(public.items)
    rewrite: table public.items relfilenode 16394 -> 16410
    rewrite: toast public.items (TOAST) relfilenode 16401 -> 16413
    rewrite: index public.items_pkey relfilenode 16403 -> 16415
    cascade[public.items]: long_reader -> migration -> [SELECT, WRITE, FOR UPDATE] (127ms)
  001_demo.sql:3 [autocommit] lock_timeout=0 statement_timeout=0 (8ms)
    sql: CREATE INDEX idx_items_name ON items (name)
    locks: AccessExclusiveLock(public.idx_items_name), ShareLock(public.items)
    cascade[public.items]: long_writer -> migration -> [WRITE] (286ms)
  001_demo.sql:4 [autocommit] lock_timeout=0 statement_timeout=0 (16ms)
    sql: ALTER TABLE items ADD CONSTRAINT fk_items_parent FOREIGN KEY (parent_id) REFERENCES parents(id)
    locks: ShareRowExclusiveLock(public.items), ShareRowExclusiveLock(public.parents), RowShareLock(public.parents), ...
    cascade[public.items]: long_writer -> migration -> [WRITE] (153ms)
    cascade[public.parents]: long_writer -> migration -> [WRITE] (346ms)
```

- `now()` is `STABLE` in PostgreSQL 11+, so no rewrite happened.
- `clock_timestamp()` is `VOLATILE`, so the heap, TOAST, and primary-key index all changed `relfilenode`.
- `CREATE INDEX` without `CONCURRENTLY` blocked writes behind `long_writer` while reads stayed open.
- `FOREIGN KEY` acquired `ShareRowExclusiveLock` and cascaded writes on both `public.items` and the referenced parent `public.parents`.

## Rules

| Rule ID | Severity | What it proves |
| :--- | :--- | :--- |
| `lock-blocks-reads` | `error` | Live `SELECT` probe queued behind the migration lock |
| `lock-blocks-writes` | `error` | Live write (`DELETE ... WHERE false`) or `SELECT ... FOR UPDATE` probe queued behind the migration lock |
| `lock-queue-cascade` | `error` | Long-running session blocked the migration and concurrent queries piled up behind it |
| `table-rewrite` | `error` | Existing table or TOAST `relfilenode` changed |
| `index-rewrite` | `warn` | Existing index `relfilenode` changed |
| `full-table-validation-scan` | `warn` | Constraint added/validated or `SET NOT NULL` scanned under a heavy lock |
| `missing-lock-timeout` | `error`/`warn` | `SHOW lock_timeout` is `0` before DDL taking a heavy lock |
| `lock-timeout-too-high` | `warn` | `lock_timeout` exceeds `--max-lock-timeout` (default `5s`) |
| `missing-statement-timeout` | `warn` | `SHOW statement_timeout` is `0` before a rewrite, validation scan, or DML |
| `concurrent-in-tx` | `error` | Non-transactional statement (e.g. `CONCURRENTLY`) ran inside a transaction block (`25001`) |
| `lock-held-across-tx` | `warn` | Strong lock from an earlier statement stayed held and blocked probes on a later statement in the same tx |
| `fk-target-lock` | `warn` | `FOREIGN KEY` acquired `ShareRowExclusiveLock` on the referenced parent table |

## How it works

`pglocksim` loads your `--schema` and optional `--seed` once into a template database, then runs two isolated passes via `CREATE DATABASE ... TEMPLATE`:

1. **Pass 1 (lock, rewrite, and target discovery):** executes statements in order (honoring `--tx-mode=auto|single` and explicit `BEGIN`/`COMMIT`), snapshots `pg_class.relfilenode` (heap, index, TOAST), `pg_constraint`, `pg_attribute`, and `pg_stat_user_tables` (`pg_stat_force_next_flush()`), checks `SHOW lock_timeout` / `SHOW statement_timeout`, and polls `pg_locks` every `2ms` from an observer connection during `CONCURRENTLY` / non-transactional DDL. Objects created within the same migration are excluded from blocking findings.
2. **Pass 2 (deterministic lock-queue cascade):** for each pre-existing table locked at `>= ShareLock` (or `>= ShareUpdateExclusiveLock` with `--simulate-all`), holds a matching blocker transaction (`long_reader`, `row_locker`, or `long_writer`), waits until `pg_blocking_pids()` confirms the migration is queued, then launches concurrent read, write, and `FOR UPDATE` probes to prove which operations pile up behind the migration. Short `lock_timeout` settings (`<= --verify-lock-timeout`) are kept blocked long enough to verify clean `SQLSTATE 55P03` aborts.

Write probes use `DELETE FROM <table> WHERE false` and `SELECT 1 FROM <table> WHERE false FOR UPDATE` so they acquire `RowExclusiveLock` and `RowShareLock` on any table without guessing column types or mutating rows.

## Output formats

- `--format text` (default): human-readable report (`run` adds the full per-statement trace)
- `--format json`: deterministic indented JSON
- `--format sarif`: OASIS SARIF 2.1.0 with real `.sql` file paths and 1-based `startLine`
- When `GITHUB_STEP_SUMMARY` is set, appends a Markdown summary table automatically (disable with `--no-step-summary`).

## GitHub Actions

```yaml
- uses: glacerous/pglocksim@v0.1.0
  with:
    schema: db/schema.sql
    seed: db/seed.sql
    migrations: db/migrations/
    format: sarif
    report-out: pglocksim.sarif
```

If `--dsn` / `DATABASE_URL` is omitted, `pglocksim` starts an ephemeral loopback PostgreSQL cluster using `initdb` / `pg_ctl` (from `--pg-bin` or `PATH`) and cleans it up on exit.

## License

MIT
