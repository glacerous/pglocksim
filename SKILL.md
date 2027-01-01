---
name: pglocksim
description: >-
  Run SQL migrations through pglocksim against a real PostgreSQL instance to
  verify lock modes, relfilenode rewrites, validation scans, and lock-queue
  cascading before production.
---

# pglocksim

`pglocksim` runs candidate PostgreSQL migrations against a real PostgreSQL server while driving live concurrent reader and writer probes, proving which locks block production traffic, which statements rewrite tables, and when lock queues cascade behind a long-running transaction.

## When to use

- After writing or editing `.sql` migrations that touch existing tables.
- Before deploying DDL changes to hot tables where lock queues or table rewrites can stall connections.

## Run

```bash
# CI gate (exits 1 on active error findings)
pglocksim check --schema schema.sql --seed seed.sql migrations/

# Full simulation trace (exits 0 unless --fail is passed)
pglocksim run --schema schema.sql migrations/001_add_column.sql

# Machine-readable outputs for PRs
pglocksim check --schema schema.sql --format sarif --report-out pglocksim.sarif migrations/
pglocksim check --schema schema.sql --format json --redact migrations/
```

Useful flags:
- `--dsn <dsn>` to target an existing PostgreSQL instance with `CREATEDB` privilege (defaults to `$DATABASE_URL`; omit to spin up an ephemeral local cluster).
- `--pg-bin <dir>` if `initdb`/`pg_ctl` are not in `PATH`.
- `--tx-mode auto|single` (`auto` respects `BEGIN`/`COMMIT` and allows `CONCURRENTLY`; `single` wraps each file in a transaction).
- `--baseline <path>` / `--write-baseline <path>` / `--ignore-rule <id>` for incremental adoption.
- `--fail-on error|warn` to fail on warnings too.

## Common fixes

| Rule ID | Fix |
| :--- | :--- |
| `lock-blocks-reads` | Avoid `ACCESS EXCLUSIVE` on hot tables or split into non-blocking steps with a short `lock_timeout`. |
| `lock-blocks-writes` | Use `CREATE INDEX CONCURRENTLY` or `NOT VALID` + `VALIDATE CONSTRAINT`. |
| `lock-queue-cascade` | Set a bounded `lock_timeout` (e.g. `2s`) and retry so DDL cannot pile up queries behind a long transaction. |
| `table-rewrite` | Use expand/contract (add nullable column, backfill in batches, swap). |
| `index-rewrite` | Use `REINDEX CONCURRENTLY` or build a new index `CONCURRENTLY` and swap. |
| `full-table-validation-scan` | Add `CHECK`/`FOREIGN KEY` with `NOT VALID`, then run `VALIDATE CONSTRAINT`. For `SET NOT NULL`, add `CHECK (col IS NOT NULL) NOT VALID`, validate, then `SET NOT NULL`. |
| `missing-lock-timeout` | Add `SET lock_timeout = '2s';` before DDL. |
| `lock-timeout-too-high` | Lower `lock_timeout` to `<= 5s`. |
| `missing-statement-timeout` | Add `SET statement_timeout = '30s';` before rewrites, scans, or DML. |
| `concurrent-in-tx` | Move `CONCURRENTLY` / `VACUUM` statements outside `BEGIN...COMMIT`. |
| `lock-held-across-tx` | Commit DDL before running follow-up DML or backfills. |
| `fk-target-lock` | Add the foreign key `NOT VALID` first, keep `lock_timeout` short, then `VALIDATE CONSTRAINT`. |
