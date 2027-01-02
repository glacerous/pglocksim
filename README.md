# pglocksim

Catch PostgreSQL migration lock queues, `pg_class.relfilenode` rewrites, and missing `55P03` lock timeouts in CI before production.

Static SQL linters like Squawk and `strong_migrations` inspect syntax fast without a database. `pglocksim` runs your `.sql` migrations against a real PostgreSQL instance while driving live concurrent reader and writer sessions, proving which locks actually block traffic, which statements rewrite relations (`pg_class.relfilenode`), and when lock queues cascade behind a long-running query.

Pairs with [`pgseam`](https://github.com/glacerous/pgseam) (Supavisor `:6543`, Neon `-pooler`, Hyperdrive, PgBouncer, and RDS Proxy wire checks in CI).

## Example output (PostgreSQL 18.4)

Running `pglocksim run` against [`examples/lock-demo/001_lock_demo.sql`](examples/lock-demo/001_lock_demo.sql) (`STABLE` default `now()`, `VOLATILE` default `clock_timestamp()`, non-concurrent index, and foreign key):

```text
pglocksim pg=18.4 tx_mode=auto files=1 stmts=4 errors=18 warns=5 suppressed=0 duration=13837ms

trace:
  examples/lock-demo/001_lock_demo.sql:1 [autocommit] lock_timeout=0 statement_timeout=0 (139ms)
    sql: ALTER TABLE items ADD COLUMN created_at timestamptz NOT NULL DEFAULT now()
    locks: AccessExclusiveLock(public.items)
    cascade[public.items]: long_reader -> migration -> [SELECT, WRITE, FOR UPDATE] (206ms)
  examples/lock-demo/001_lock_demo.sql:2 [autocommit] lock_timeout=0 statement_timeout=0 (75ms)
    sql: ALTER TABLE items ADD COLUMN stamped_at timestamptz NOT NULL DEFAULT clock_timestamp()
    locks: AccessExclusiveLock(public.items), AccessExclusiveLock(public.items_pkey), ShareLock(public.items)
    rewrite: table public.items relfilenode 16386 -> 16413
    rewrite: toast public.items (TOAST) relfilenode 16393 -> 16416
    rewrite: index public.items_pkey relfilenode 16395 -> 16418
    cascade[public.items]: long_reader -> migration -> [SELECT, WRITE, FOR UPDATE] (192ms)
  examples/lock-demo/001_lock_demo.sql:3 [autocommit] lock_timeout=0 statement_timeout=0 (14ms)
    sql: CREATE INDEX idx_items_name ON items (name)
    locks: AccessExclusiveLock(public.idx_items_name), ShareLock(public.items)
    cascade[public.items]: long_writer -> migration -> [WRITE] (283ms)
  examples/lock-demo/001_lock_demo.sql:4 [autocommit] lock_timeout=0 statement_timeout=0 (34ms)
    sql: ALTER TABLE items ADD CONSTRAINT fk_items_parent FOREIGN KEY (parent_id) REFERENCES parents(id)
    locks: ShareRowExclusiveLock(public.items), ShareRowExclusiveLock(public.parents), RowShareLock(public.parents), ...
    cascade[public.items]: long_writer -> migration -> [WRITE] (203ms)
    cascade[public.parents]: long_writer -> migration -> [WRITE] (184ms)
```

With a short `SET lock_timeout = '150ms'` ([`002_lock_timeout_demo.sql`](examples/lock-demo/002_lock_timeout_demo.sql)), `pglocksim` holds the blocker long enough to verify a clean `SQLSTATE 55P03` abort:

```text
pglocksim pg=18.4 tx_mode=auto files=1 stmts=3 errors=0 warns=0 suppressed=0 duration=11076ms

trace:
  examples/lock-demo/002_lock_timeout_demo.sql:1 [autocommit] lock_timeout=0 statement_timeout=0 (0ms)
    sql: SET lock_timeout = '150ms'
  examples/lock-demo/002_lock_timeout_demo.sql:2 [autocommit] lock_timeout=150ms statement_timeout=0 (0ms)
    sql: SET statement_timeout = '5s'
  examples/lock-demo/002_lock_timeout_demo.sql:3 [autocommit] lock_timeout=150ms statement_timeout=5s (33ms)
    sql: ALTER TABLE items ADD COLUMN note text
    locks: AccessExclusiveLock(public.items)
    cascade[public.items]: long_reader -> migration -> [none] (aborted 55P03) (218ms)
```

- `now()` is `STABLE` in PostgreSQL 11+, so no rewrite happened.
- `clock_timestamp()` is `VOLATILE`, so the heap, TOAST, and primary-key index all changed `relfilenode`.
- `CREATE INDEX` without `CONCURRENTLY` blocked writes behind `long_writer` while reads stayed open.
- `FOREIGN KEY` acquired `ShareRowExclusiveLock` and cascaded writes on both `public.items` and the referenced parent `public.parents`.

See [`.github/workflows/demo.yml`](.github/workflows/demo.yml) for the live CI demo.

## Install

### GitHub Action (no Go required)

```yaml
- uses: glacerous/pglocksim@v0.1.1
  with:
    schema: db/schema.sql
    seed: db/seed.sql
    migrations: db/migrations/
    format: sarif
    report-out: pglocksim.sarif
```

The action downloads the matching release archive, verifies SHA256 against `checksums.txt`, and falls back to `go install` only if the asset isn't found. If `--dsn` / `DATABASE_URL` is omitted, `pglocksim` starts an ephemeral loopback PostgreSQL cluster using `initdb` / `pg_ctl` (from `--pg-bin` or `PATH`) and cleans it up on exit.

### npm / npx (Node / TypeScript, no Go required)

```bash
npx pglocksim check --schema db/schema.sql db/migrations/
```

### Homebrew (macOS / Linux)

```bash
brew install glacerous/tap/pglocksim
```

### Docker / GHCR (GitLab CI, CircleCI, Buildkite)

```bash
docker run --rm -v "$PWD:/work" -w /work \
  ghcr.io/glacerous/pglocksim:v0.1.1 check --schema db/schema.sql db/migrations/
```

### Prebuilt binary (Linux / macOS, no Go required)

```bash
VER=v0.1.1
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m); [ "$ARCH" = "x86_64" ] && ARCH=amd64; [ "$ARCH" = "aarch64" ] && ARCH=arm64
curl -fsSL "https://github.com/glacerous/pglocksim/releases/download/${VER}/pglocksim_${VER#v}_${OS}_${ARCH}.tar.gz" \
  | tar -xz -C /usr/local/bin pglocksim
```

Windows `.zip` archives and `checksums.txt` are attached to every [GitHub release](https://github.com/glacerous/pglocksim/releases).

### Go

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

## vs squawk / strong_migrations

| | Squawk / `strong_migrations` | `pglocksim` |
| :--- | :--- | :--- |
| Speed | `<100ms` (AST / ORM checks) | `~11–14s` with ephemeral PG (faster with `--dsn`) |
| Needs Postgres | No | Yes (or auto-starts local `initdb`/`pg_ctl`) |
| Proves `relfilenode` rewrites | No (heuristic on DDL syntax) | Yes (`pg_class.relfilenode` diff on heap, TOAST, indexes) |
| Proves `pg_blocking_pids()` cascades | No | Yes (live `SELECT`, `WRITE`, `FOR UPDATE` probes) |
| Verifies `55P03` lock timeout | No | Yes (holds blocker until abort) |
| Catches `SET` / `DO $$` dynamic DDL | Partial / skipped | Yes (executes the real migration) |

Use static linters for instant editor feedback, and `pglocksim` in CI when you want proof from the exact PostgreSQL version you run in production.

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

## Coding agents

See [SKILL.md](SKILL.md) for a drop-in agent skill that runs `pglocksim` against real Postgres and maps each rule ID to its fix.

## License

MIT
