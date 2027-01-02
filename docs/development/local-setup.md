# Local development setup

## Prerequisites

- Go 1.26.12 as declared by `go.mod`.
- Node.js 20+ and npm.
- Docker Engine with Docker Compose v2.
- Make and Bash. `make dev` runs Bash and starts all three processes.

The Go module dependency and frontend packages must be downloaded once. Network or pre-populated caches are needed for that first install.

## Start infrastructure

```sh
cp .env.example .env
make db-up
make migrate-up
```

Compose exposes PostgreSQL on `localhost:5432`, MinIO S3 API on `localhost:9000`, and MinIO console on `localhost:9001`. Its credentials are local development values only. `make db-up` also runs the one-shot `minio-init` service, which creates the bucket named by `S3_BUCKET` (default `accordrail-evidence`) if it does not exist; the bucket is private and re-running `make db-up` is idempotent. Compose persists data in named volumes; `make db-down` stops containers and preserves those volumes. Removing volumes is destructive and should be done explicitly with `docker compose down -v` only when local data can be discarded.

## Install and run applications

```sh
make frontend-install
make dev
```

The API serves `http://localhost:8080/healthz` and `/readyz`. The worker currently starts and waits without processing jobs. The web shell is at `http://localhost:3000`.

For isolated processes, use `go run ./services/api`, `go run ./services/worker`, and `(cd apps/web && npm run dev)`. `make dev` runs `scripts/dev.sh`, which automatically loads `.env` when present. When starting Go executables directly, export `DATABASE_URL` in your shell or source `.env` first (`set -a && source .env && set +a`), because the Go binaries do not implicitly parse `.env` files.

## Useful commands

Run `make help`. `make check` runs backend format, test, and vet checks. `make build` compiles API, worker, and migration binaries into `bin/`. `make frontend-check` runs ESLint, TypeScript, and a production build (`make frontend-format-check` runs Prettier). `make compose-config` validates Compose syntax. `make migrate-down` rolls back only the latest migration and requires its down file.

## Production container images

The repository provides a shared multi-stage [Dockerfile](../../Dockerfile) using Go `1.26.12` (matching `go.mod`) and `gcr.io/distroless/static-debian12:nonroot` runtime images with three targets: `api`, `worker`, and `migrate`.

Build all three images from the repository root:

```sh
docker build --target api -t accordrail-api:local .
docker build --target worker -t accordrail-worker:local .
docker build --target migrate -t accordrail-migrate:local .
```

Run against the local Compose PostgreSQL instance (replace credentials with your `.env` values):

```sh
# Apply migrations (the migrate binary embeds SQL files from migrations/).
docker run --rm --network host --read-only \
  -e DATABASE_URL="postgres://accordrail:accordrail-local-only@localhost:5432/accordrail?sslmode=disable" \
  accordrail-migrate:local up

# Start the API server.
docker run --rm --network host --read-only \
  -e DATABASE_URL="postgres://accordrail:accordrail-local-only@localhost:5432/accordrail?sslmode=disable" \
  -e HTTP_ADDR=":8080" \
  -e LOG_LEVEL="info" \
  accordrail-api:local

# Start the worker.
docker run --rm --network host --read-only \
  -e DATABASE_URL="postgres://accordrail:accordrail-local-only@localhost:5432/accordrail?sslmode=disable" \
  -e LOG_LEVEL="info" \
  accordrail-worker:local
```

Runtime expectations:
- **Non-root:** Images run as `nonroot:nonroot` (UID/GID `65532`).
- **TLS:** Distroless includes system CA certificates for outbound TLS.
- **Read-only root filesystem:** All three Go binaries run cleanly with `--read-only` (no local scratch files are required). If a future processor needs temporary files, mount `--tmpfs /tmp` explicitly.
- **No `.env` loading:** Pass required environment variables (`DATABASE_URL`, optional `HTTP_ADDR`, `LOG_LEVEL`, `ACCORDRAIL_ENV`, `DB_*`, `WORKER_*`) explicitly; `.env` files are excluded from the build context via `.dockerignore`.
- **Optional runtime tuning:** `.env.example` documents optional PostgreSQL pool/timeout (`DB_MAX_CONNS`, `DB_MIN_CONNS`, `DB_MAX_CONN_LIFETIME`, `DB_MAX_CONN_IDLE_TIME`, `DB_CONNECT_TIMEOUT`, `DB_STATEMENT_TIMEOUT`, `DB_LOCK_TIMEOUT`, `DB_IDLE_IN_TRANSACTION_SESSION_TIMEOUT`) and outbox worker (`WORKER_ID`, `WORKER_BATCH_SIZE`, `WORKER_MAX_CONCURRENCY`, `WORKER_POLL_INTERVAL`, `WORKER_LEASE_DURATION`, `WORKER_HANDLER_TIMEOUT`, `WORKER_SHUTDOWN_GRACE`, `WORKER_RETRY_BASE_DELAY`, `WORKER_RETRY_MAX_DELAY`) variables. Leaving them unset preserves existing defaults. Explicit timeout parameters inside `DATABASE_URL` take precedence over `DB_*` runtime timeout settings.
- **Keep local dev unchanged:** Continue using `make dev` for hot-loop local development.

## Malware scanning (local default)

No malware scanner provider is configured in local development by default. The evidence scanning lifecycle in `internal/evidence` and `internal/evidence/postgres` **fails closed**:

- Newly registered evidence starts in `quarantined` status.
- When no scanner is configured (or a `nil` scanner is passed to `evidence.NewWorker`), `evidence.UnconfiguredScanner` returns `indeterminate` with diagnostic code `scanner_not_configured` and parks the scan job as `dead_letter` (avoiding endless local retry loops).
- Unscanned, unconfigured, `infected`, `unsupported`, `timeout`, `error`, and `indeterminate` evidence is **never** automatically marked `clean` and never bypasses quarantine.
- `AuthorizeDownload` denies access to `quarantined` and `rejected` evidence until a configured scanner records an explicit `clean` outcome.

## Current boundaries

The repository has no authentication, commercial API routes, object upload flow, or production malware scanner wiring yet. Evidence metadata validation, the quarantine/scanning lifecycle state machine, the provider-neutral `Scanner` boundary, and the PostgreSQL persistence layer (`migrations/0006_evidence_quarantine_scan.*`) are implemented; MinIO is available for later evidence upload integration. The first migration records only the migration foundation marker.
