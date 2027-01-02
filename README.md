# AccordRail

API-first commercial transaction infrastructure connecting signed business agreements to obligations, execution events, evidence, reconciliation, exception resolution, and settlement handoff across independent organizations.

<p>
  <a href="https://accordrael.vercel.app/"><img src="https://img.shields.io/badge/Live_Demo-accordrael.vercel.app-0b7a6f?style=flat" alt="Live Demo" /></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-blue.svg" alt="License: Apache 2.0" /></a>
  <img src="https://img.shields.io/badge/Go-1.26.12-00ADD8?logo=go&logoColor=white" alt="Go 1.26.12" />
  <img src="https://img.shields.io/badge/Next.js-16-000000?logo=nextdotjs&logoColor=white" alt="Next.js 16" />
  <img src="https://img.shields.io/badge/PostgreSQL-17-4169E1?logo=postgresql&logoColor=white" alt="PostgreSQL 17" />
  <a href="https://github.com/Raizeo/AccordRail/labels/SWOC-2027"><img src="https://img.shields.io/badge/SWoC-2027-1d76db" alt="SWoC 2027" /></a>
</p>

**[Live Demo → accordrael.vercel.app](https://accordrael.vercel.app/)** · **[Interactive Console →](https://accordrael.vercel.app/console)** · [Documentation](docs/README.md) · [Architecture](docs/architecture/system-overview.md) · [Contributing](CONTRIBUTING.md) · [Security](SECURITY.md)

> **Prototype & Demo Mode notice:** The live website currently runs in **Demo Mode** using interconnected fictional sample data. Some workflows (agreement creation, event replay, evidence upload metadata, reconciliation resolution, settlement approval/handoff, API key placeholders, and settings) are simulated client-side. Persistent backend integration, real authentication, object-storage uploads, and real settlement execution are **not yet implemented**.

---

## Product Preview

Explore the running application directly at **[https://accordrael.vercel.app/](https://accordrael.vercel.app/)**.

![AccordRail public landing page](docs/assets/screenshots/landing-page.png)

| Operations Dashboard (Light) | Operations Dashboard (Dark) |
| --- | --- |
| ![AccordRail operations dashboard in light mode](docs/assets/screenshots/dashboard.png) | ![AccordRail operations dashboard in dark mode](docs/assets/screenshots/dashboard-dark.png) |

| Transaction Lifecycle Detail | Reconciliation Workspace |
| --- | --- |
| ![AccordRail transaction lifecycle detail showing partial delivery](docs/assets/screenshots/transaction-detail.png) | ![AccordRail reconciliation workspace and discrepancy table](docs/assets/screenshots/reconciliation.png) |

<p align="center">
  <img src="docs/assets/screenshots/mobile-dashboard.png" alt="AccordRail responsive mobile dashboard" width="280" />
</p>

---

## Product Overview

Commercial transactions span multiple independent organizations and disconnected tools — signed agreements, purchase orders, deliveries, inspection records, invoices, dispute threads, and payment systems. AccordRail provides a shared, API-first execution layer that complements existing ERP, accounting, banking, logistics, and contract systems rather than replacing them.

### Seven-stage commercial lifecycle

```text
Agreement -> Obligation -> Execution -> Events -> Evidence -> Reconciliation -> Settlement
```

### Core capabilities (product scope)

- **Commercial agreement management:** structured, versioned agreements and immutable amendments pinned per transaction.
- **Obligation tracking:** responsible organizations, expected quantities, deadlines, completion progress, and overdue/disputed states.
- **Transaction lifecycle management:** end-to-end execution tracking across completed, active, pending, and blocked stages.
- **Execution event monitoring:** ingested ERP, WMS, and logistics events with sanitized payloads and retry history.
- **Evidence management:** delivery receipts, BOLs, QA reports, and invoices with provenance, hashes, and verification trails.
- **Reconciliation and exception resolution:** deterministic exact-arithmetic comparisons (zero floating-point money) surfacing explicit discrepancies.
- **Settlement workflows:** approved financial basis and idempotent handoff instructions (AccordRail does not custody funds or execute payments).
- **Counterparty management:** participating buyer, supplier, logistics, and distribution organization profiles.
- **API and integration workspace:** versioned endpoint catalog, webhook contracts, delivery logs, and event type definitions.

---

## Repository Status (Implemented Today)

| Layer | Implemented today | Planned / simulated |
| --- | --- | --- |
| **Go API (`services/api/`)** | Config validation, structured JSON logging (`log/slog`), PostgreSQL pool (`pgx/v5`), `GET /healthz`, `GET /readyz`, validated `X-Request-ID` middleware, `X-Content-Type-Options: nosniff`, graceful shutdown | Auth, RBAC, `/api/v1/*` commercial endpoints |
| **Go worker (`services/worker/`)** | Shared config, logging, PostgreSQL connectivity, graceful shutdown | Durable transactional outbox claiming & handlers |
| **SQL migrations (`services/migrate/`, `migrations/`)** | Embedded ordered `.up.sql` / `.down.sql` runner with transactional ledger (`0001_platform_metadata`) | Domain schema & advisory locking |
| **Web prototype (`apps/web/`)** | Full interactive Next.js App Router landing page & 15-route Demo Workspace console (deployed at [accordrael.vercel.app](https://accordrael.vercel.app/)) | Live API persistence, real S3 uploads, real auth |
| **Infrastructure & CI** | Docker Compose (`postgres:17-alpine`, MinIO), GitHub Actions (`CI`, `Security checks`), Dependabot | CI Postgres integration tests, production deployment |

For planned product behavior and specifications, see the [product brief](docs/product/product-brief.md) and [core workflows](docs/product/core-workflows.md).

---

## Architecture Overview

AccordRail is structured as a **modular monolith** ([ADR 0001](docs/decisions/0001-modular-monolith.md)): one Go module, separate API/worker/migration executables, PostgreSQL, S3-compatible storage for future evidence binaries, and a Next.js frontend.

```text
  Web Client (apps/web)            External Systems (planned)
   Next.js / TypeScript             ERP / Accounting / Logistics
            |                                 |
            | HTTP/JSON                       |
            v                                 |
  +-------------------------+                 |
  | Go API (services/api)   |                 |
  |  Live: /healthz,/readyz |                 |
  +-------------------------+                 |
            |                                 |
            v                                 |
  +-------------------------+     +-------------------------+
  | Platform & Domain       |     | Go Worker               |
  |  internal/platform/     |     |  (services/worker)      |
  |  internal/<domain>/     |<--->|  Lifecycle ready;       |
  |   (planned domains)     |     |  no job processors yet  |
  +-------------------------+     +-------------------------+
            |
     +------+------+
     |             |
     v             v
+----------+  +------------+
|PostgreSQL|  |   MinIO    |
| (pgx/v5) |  | (S3 API,   |
|          |  |  planned)  |
+----------+  +------------+
```

**Core invariants:** preserve agreement versions and history; enforce server-side organization isolation; use PostgreSQL transactions and constraints; never use floating-point arithmetic for money; store timestamps in UTC; keep domain logic independent of HTTP and persistence.

---

## Technology Stack

| Layer | Technology |
| --- | --- |
| Backend language | Go `1.26.12` (single module in `go.mod`) |
| Database driver | `github.com/jackc/pgx/v5` |
| Database | PostgreSQL `17-alpine` (local Docker Compose) |
| Object storage (planned use) | MinIO (S3-compatible API) |
| Frontend | Next.js `16.x`, React `19.x`, TypeScript `5.x`, Lucide, Recharts |
| Linting & formatting | `gofmt`, `go vet`, ESLint `9.x`, Prettier `3.x` |
| Deployment (prototype) | Vercel (`apps/web` root directory) |
| CI & security | GitHub Actions, `govulncheck`, `npm audit`, Dependabot |

---

## Repository Structure

```text
.
├── apps/web/               # Next.js App Router landing page & interactive prototype console
├── services/
│   ├── api/                # Go HTTP API executable
│   ├── worker/             # Go background worker executable
│   └── migrate/            # Go CLI for SQL migrations (up / down)
├── internal/
│   ├── platform/           # Implemented: config, database, httpapi, logging
│   └── <domain>/           # Reserved directories for planned domain packages
├── migrations/             # Embedded ordered PostgreSQL SQL migrations + runner
├── scripts/dev.sh          # Runs API, worker, and web dev servers together
├── docs/
│   ├── assets/screenshots/ # Genuine screenshots captured from the live prototype
│   ├── product/            # Product brief, requirements, core workflows
│   ├── architecture/       # System, domain, DB, security, event designs
│   ├── decisions/          # Architecture Decision Records (ADRs)
│   └── development/        # Contributor and operational guides
├── .github/                # CI/security workflows, issue/PR templates, Dependabot
├── compose.yaml            # Local PostgreSQL and MinIO services
├── Makefile                # Standard developer commands
├── LICENSE                 # Apache License 2.0
└── .env.example            # Template for local environment variables
```

---

## Local Development

### Prerequisites

- **Go** `1.26.12` (declared in `go.mod`)
- **Node.js** `20+` and **npm**
- **Docker Engine** with **Docker Compose v2** (for PostgreSQL & MinIO)
- **Make** and **Bash**

### Quick start (full local stack)

```sh
git clone https://github.com/Raizeo/AccordRail.git
cd AccordRail
cp .env.example .env
make db-up
make migrate-up
make frontend-install
make dev
```

- Web app: `http://localhost:3000` (console at `http://localhost:3000/console`)
- Go API: `http://localhost:8080` (`GET /healthz`, `GET /readyz`)
- MinIO S3 API: `http://localhost:9000` (console: `http://localhost:9001`)

To preview **only** the frontend prototype (no Go, PostgreSQL, or Docker required):

```sh
make frontend-install
make frontend-dev
```

`scripts/dev.sh` automatically loads `.env` when present. When running Go binaries directly (e.g., `go run ./services/api`), export `DATABASE_URL` or source `.env` first (`set -a && source .env && set +a`). See [local setup](docs/development/local-setup.md) and [frontend development](docs/development/frontend.md).

---

## Environment Variables

Defined in [`.env.example`](.env.example). Local defaults are for development only — never commit `.env` or real credentials.

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `ACCORDRAIL_ENV` | No | `development` | Runtime environment label logged at startup |
| `HTTP_ADDR` | No | `:8080` | Bind address (`host:port`) for the Go HTTP API |
| `DATABASE_URL` | **Yes** (Go) | *(none in app)* | PostgreSQL connection URL (`postgres://` or `postgresql://`) |
| `LOG_LEVEL` | No | `info` | JSON log level: `debug`, `info`, `warn`, or `error` |
| `POSTGRES_DB` / `USER` / `PASSWORD` / `PORT` | No | `accordrail` / `5432` | Local Docker Compose PostgreSQL settings |
| `S3_ENDPOINT` / `REGION` / `BUCKET` | No | `localhost:9000` / `us-east-1` / `accordrail-evidence` | Local S3-compatible storage (planned evidence use) |
| `S3_ACCESS_KEY_ID` / `S3_SECRET_ACCESS_KEY` | No | *(local dev values)* | MinIO root credentials |
| `S3_FORCE_PATH_STYLE` | No | `true` | Path-style addressing for MinIO compatibility |
| `MINIO_PORT` / `MINIO_CONSOLE_PORT` | No | `9000` / `9001` | Local Docker Compose MinIO ports |
| `NEXT_PUBLIC_API_BASE_URL` | No | `http://localhost:8080` | Optional API origin (not required for Vercel demo mode) |

---

## Usage Examples & Testing

```sh
# Operational API probes
curl -i http://localhost:8080/healthz
curl -i -H "X-Request-ID: smoke-check-001" http://localhost:8080/readyz

# Database migrations
make migrate-up
make migrate-down

# Standard verification checks
make check                  # Backend: gofmt check, go test ./..., go vet ./...
make build                  # Build accordrail-api, accordrail-worker, accordrail-migrate
make frontend-check         # Frontend: ESLint, TypeScript typecheck, Next.js build
make frontend-format-check  # Frontend: Prettier check
make compose-config         # Validate compose.yaml
```

---

## Roadmap

Follows the phased sequence in [system architecture](docs/architecture/system-overview.md):

| Phase | Scope | Status |
| --- | --- | --- |
| 1. Foundation | Go module, config, PostgreSQL pool, migrations, logging, health/readiness, interactive web prototype | **In progress / largely complete** |
| 2. Organization & Identity | Organizations, users, memberships, auth, tenant authorization, counterparties | Planned |
| 3. Agreements & Transactions | Versioned agreements, structured terms, transaction lifecycle | Planned |
| 4. Obligations & Workflow | Obligation generation, milestones, durable outbox worker | Planned |
| 5. Evidence & Reconciliation | Object storage uploads, invoices, deterministic exact-decimal reconciliation | Planned |
| 6. Disputes & Settlement | Discrepancy resolution, approvals, idempotent settlement handoff | Planned |
| 7. Workspace & Integrations | Live UI integration, external adapters, observability, deployment hardening | Planned |

---

## Contributing & SWoC 2027

Contributions are welcome! Read [CONTRIBUTING.md](CONTRIBUTING.md) and our [Code of Conduct](CODE_OF_CONDUCT.md) before opening a pull request.

1. Browse open issues labeled [`SWOC-2027`](https://github.com/Raizeo/AccordRail/labels/SWOC-2027).
2. Filter by difficulty (`easy`, `medium`, `hard`) or area (`backend`, `frontend`, `infrastructure`, `security`, `devops`, `documentation`, `testing`).
3. Comment on an unassigned issue to share your plan and request assignment before coding.
4. Fork the repo, create a short-lived branch, run the required checks, and submit a PR using the template.

New to the codebase? Start with the [codebase walkthrough](docs/development/codebase-walkthrough.md) and the [glossary](docs/development/glossary.md).

For security vulnerabilities, **never** open a public issue — see [SECURITY.md](SECURITY.md).

---

## License

AccordRail is licensed under the [Apache License 2.0](LICENSE).

Under the terms of the Apache License 2.0, **commercial use, modification, distribution, and private use** are permitted, subject to the license conditions (including preserving license and attribution notices and providing no warranty or liability). Refer to [`LICENSE`](LICENSE) for the complete, binding terms. Third-party dependencies remain subject to their own respective licenses.
