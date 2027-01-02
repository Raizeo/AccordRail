# Database and migrations

PostgreSQL is the transactional store. Set `DATABASE_URL` in the process environment. Local Compose uses `accordrail` as the database/user and `accordrail-local-only` as the local password, matching `.env.example`.

Add ordered `<sequence>_<description>.up.sql` and matching `.down.sql` files in `migrations/`. Keep migrations narrowly scoped, review existing-data impact, and prefer forward-compatible changes. The embedded runner applies each up file transactionally, unless the file [opts out](#migrations-outside-a-transaction), and records its filename and SHA-256 checksum (computed over LF-normalized UTF-8 bytes) in `accordrail_schema_migrations`. A down command reverses only the latest applied file; it must not be used as an assumed production recovery strategy.

## Checksum verification and CLI commands

Do not modify a `.up.sql` file after it has been applied to an environment. Before applying new migrations, `up` verifies every already-applied migration against the embedded files and aborts immediately if any version has drifted or is missing from the binary.

Available subcommands via `go run ./services/migrate` (or `bin/accordrail-migrate`):

- `up` / `make migrate-up`: ensure the ledger schema includes `checksum`, verify applied checksums, and apply pending migrations atomically.
- `down` / `make migrate-down`: roll back only the latest applied migration.
- `status [--json]` / `make migrate-status`: strictly read-only inspection reporting each migration as `applied`, `pending`, `drifted`, `missing_embedded`, or `unrecorded_checksum`.
- `verify [--require-latest]` / `make migrate-verify`: strictly read-only check that exits non-zero on drift, missing embedded files, or (with `--require-latest`) pending migrations.
- `backfill-checksums` / `make migrate-backfill-checksums`: explicitly populate `NULL` checksums for legacy ledger rows created before checksum tracking was added.

Pre-existing rows with `checksum IS NULL` are surfaced as `unrecorded_checksum` without blocking `up` or `verify`. Run `backfill-checksums` explicitly when upgrading an existing database.

## Migrations outside a transaction

PostgreSQL does not allow `CREATE INDEX CONCURRENTLY`, `DROP INDEX CONCURRENTLY` or `REINDEX CONCURRENTLY` in a transaction. To build an index without blocking writes, put this directive above the first statement:

```sql
-- accordrail:no-transaction
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_outbox_events_example ON outbox_events (created_at);
```

and the same directive in the matching `.down.sql`:

```sql
-- accordrail:no-transaction
DROP INDEX CONCURRENTLY IF EXISTS idx_outbox_events_example;
```

`up` checks the directives of every up file before it runs any SQL. An unknown directive, such as `-- accordrail:no-tx`, or one below the first statement stops the run.

The statements run one at a time on their own connection. If one fails, the statements before it stay applied and the version is not recorded, so the next `up` starts the file again. Write these files with that in mind:

- Keep one concern per file, and do not mix in ordinary schema changes.
- Use `IF NOT EXISTS` and `IF EXISTS`, so that every statement can run twice.
- Give every concurrent index a name. The runner rejects one without.
- Do not use `BEGIN` or `COMMIT`. The runner rejects an open transaction.
- Do not use `BEGIN ATOMIC` function bodies. The runner would split them at their semicolons.

A failed concurrent build leaves an invalid index behind, which slows down writes and which `IF NOT EXISTS` would keep. Before each `CREATE INDEX CONCURRENTLY` the runner drops an invalid index of that name, and afterwards it checks that the new one is valid. So after a failed unique index, remove the duplicate rows and run `up` again. `migrations.FindInvalidIndexes` lists the invalid indexes in the current schema.

Run only one `up` at a time. Two at once could each try to build the same index.

The initial migration is a foundation marker only. Add real schema alongside domain operations, ownership rules, foreign keys, uniqueness, indexes, and integration tests. Production migration rollout needs backups and an explicit operational plan.
