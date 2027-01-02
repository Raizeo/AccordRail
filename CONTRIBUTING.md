# Contributing to AccordRail

Thank you for your interest in contributing to AccordRail! Every contribution should strengthen agreement-to-settlement traceability and respect the architectural boundaries in our [domain model](docs/architecture/domain-model.md) and [ADRs](docs/decisions/README.md).

If you are participating in **Social Winter of Code (SWoC) 2027**, welcome — jump to [SWoC 2027 & issue claiming](#swoc-2027--issue-claiming) for how to pick up your first task.

---

## Forking and cloning

1. Fork [`Raizeo/AccordRail`](https://github.com/Raizeo/AccordRail) on GitHub.
2. Clone your fork locally:

   ```sh
   git clone https://github.com/<your-username>/AccordRail.git
   cd AccordRail
   ```

3. Add the upstream remote so you can stay in sync:

   ```sh
   git remote add upstream https://github.com/Raizeo/AccordRail.git
   git fetch upstream
   ```

---

## Local development setup

### Prerequisites

- Go `1.26.12` (declared in `go.mod`)
- Node.js `20+` and npm
- Docker Engine with Docker Compose v2 (needed for PostgreSQL and MinIO)
- Make and Bash

### First-time setup

```sh
cp .env.example .env
make db-up
make migrate-up
make frontend-install
make dev
```

- Go API: `http://localhost:8080/healthz` and `http://localhost:8080/readyz`
- Next.js web app: `http://localhost:3000`
- MinIO console: `http://localhost:9001`

See [docs/development/local-setup.md](docs/development/local-setup.md) for isolated service commands and troubleshooting.

---

## Branch naming conventions

Always branch from an up-to-date `main` branch using a short, descriptive name:

| Prefix | Use for |
| --- | --- |
| `feat/<short-name>` | New product or platform capability |
| `fix/<short-name>` | Bug fix |
| `docs/<short-name>` | Documentation-only changes |
| `test/<short-name>` | Adding or improving tests |
| `chore/<short-name>` | Tooling, CI, dependency, or maintenance work |

Example: `git checkout -b fix/readyz-timeout-handling upstream/main`

---

## Coding standards

### General & security invariants

- **Do not fabricate features, data, or integrations** to make an API or UI look complete.
- **Organization isolation is mandatory:** never trust a client-supplied organization ID; verify membership and resource authorization.
- **Preserve history:** commercial agreements, audit events, and reconciliation runs must not be silently overwritten.
- **Money & time:** never use floating-point arithmetic for monetary values; store all timestamps in UTC.
- **Untrusted input:** validate external input, return safe public errors, and never log credentials, tokens, document contents, or sensitive commercial data.
- **Keep dependencies minimal:** avoid adding brokers, workflow engines, or heavy libraries without a documented requirement and ADR.

### Go (backend)

- Keep business behavior in `internal/`; keep `services/` entry points small.
- Keep domain logic independent of HTTP transport and PostgreSQL persistence.
- Pass `context.Context` through all I/O and handle errors explicitly with helpful wrapping.
- Format code with `make gofmt` (or `gofmt -w .`).
- Follow explicit constructor injection; avoid unnecessary abstractions.

### TypeScript / Next.js (frontend)

- Keep frontend code in `apps/web/` using Next.js App Router and strict TypeScript.
- Keep server/client component boundaries explicit.
- Do not store secrets in browser-exposed (`NEXT_PUBLIC_*`) variables.
- Follow the Prettier configuration in `apps/web/.prettierrc.json`.

### Database & migrations

- Add ordered `<NNNN>_<description>.up.sql` and matching `.down.sql` files under `migrations/`.
- Keep migrations forward-conscious and narrowly scoped.
- Enforce invariants with PostgreSQL constraints, foreign keys, and transactions.
- Never commit secrets, real credentials, or customer documents.

---

## Commit conventions

Use [Conventional Commits](https://www.conventionalcommits.org/):

```text
<type>(<optional-scope>): <short imperative summary>
```

Examples:

- `feat(agreement): preserve amendment version history`
- `fix(httpapi): validate X-Request-ID characters`
- `test(config): cover invalid DATABASE_URL inputs`
- `docs(readme): document local environment variables`
- `chore(ci): switch frontend install to npm ci`

---

## Testing requirements

Run the relevant checks before opening or updating a pull request:

| Area changed | Commands to run |
| --- | --- |
| Backend / migrations | `make check && make build` |
| Frontend (`apps/web/`) | `make frontend-check && make frontend-format-check` |
| Docker Compose | `make compose-config` |

When adding commercial or domain behavior, include focused tests covering:

- Valid and invalid state transitions
- Cross-organization authorization boundaries
- Duplicate requests / retries / idempotency
- Partial delivery and partial acceptance
- Transaction rollback and historical version preservation

Never claim a check passed unless you actually ran it and observed it succeed.

---

## Pull request workflow

1. Keep PRs focused on a single issue or logical change. Avoid unrelated refactors.
2. Push your branch to your fork and open a PR against `main`.
3. Fill out every section of [`.github/pull_request_template.md`](.github/pull_request_template.md), including:
   - Summary of the problem and change
   - Linked issue (e.g. `Closes #12`)
   - Exact verification commands executed and their results
   - Any migration, security, or configuration impact
4. Ensure all GitHub Actions checks (backend, frontend, security) are green.
5. Respond constructively to review feedback and push follow-up commits rather than opening a duplicate PR.

---

## SWoC 2027 & issue claiming

- Look for issues labeled `SWOC-2027`. Difficulty labels are `easy`, `medium`, and `hard`; area labels are `backend`, `frontend`, `infrastructure`, `security`, `devops`, `documentation`, and `testing`.
- **Claim before coding:** comment on an unassigned issue to briefly explain your plan and ask a maintainer to assign it to you.
- **One active issue at a time:** finish or release your current issue before claiming another so more contributors can participate in parallel.
- **Communicate early:** if you get stuck or can no longer finish an issue, post an update so maintainers can help or reassign it.
- **Quality over volume:** small, well-tested PRs that match the repository's architecture and invariants are reviewed faster than large speculative changes.

---

## Need help?

- Check existing documentation under `docs/` (`product/`, `architecture/`, `decisions/`, `development/`).
- Ask questions in a comment on the relevant GitHub issue.
- For security vulnerabilities, never open a public issue — follow [SECURITY.md](SECURITY.md).

---

## Licensing

AccordRail is licensed under the [Apache License 2.0](LICENSE). By submitting a contribution to this repository, you agree that your contribution will be licensed under the Apache License 2.0 in accordance with Section 5 of the [`LICENSE`](LICENSE) file, unless you explicitly state otherwise in writing.

Do not submit code, documentation, or assets whose license is incompatible with the Apache License 2.0, and preserve existing third-party attribution and license notices when applicable.
