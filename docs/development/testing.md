# Testing strategy

Backend verification is `make check`: gofmt check, `go test ./...`, and `go vet ./...`. Use unit tests for domain rules and integration tests for PostgreSQL constraints and transaction behaviour. The platform foundation includes unit tests for configuration validation (`internal/platform/config`), operational HTTP handlers and request-ID filtering (`internal/platform/httpapi`), log-level setup (`internal/platform/logging`), and migration ordering/pairing (`migrations`). No commercial domain tests exist yet because no commercial behaviour has been implemented.

When adding commercial workflows, cover valid and invalid transitions, cross-organization authorization, duplicate requests/events, partial delivery and acceptance, transaction rollback, retry behaviour, and historical version preservation. Keep tests deterministic and avoid using production credentials or customer data.

## Fuzz tests

`internal/platform/money` and `internal/reconciliation` have Go fuzz targets in `fuzz_test.go`. They compare results with exact `math/big` arithmetic and check the documented invariants: no panic, overflow is an error, equivalent input gives the same run, discrepancies and status agree, and a stored run can be replayed.

`go test ./...`, and so `make check`, runs only their fixed seeds and the inputs in `testdata/fuzz/`. This is fast and deterministic. To search for new inputs:

```sh
make fuzz                     # every target, 20,000 inputs each
make fuzz FUZZTIME=2m         # every target, two minutes each
go test ./internal/platform/money -run '^$' -fuzz '^FuzzParseDecimal$' -fuzztime 2m
```

When a target fails, Go writes the minimized input to `testdata/fuzz/<target>/` in that package. Fix the bug, keep the file as a regression test, and commit both. Add a named case to the ordinary tests if the input is hard to read.

The **Fuzz** workflow runs `make fuzz` weekly, by hand, and on pull requests that change these packages. It is separate from CI, because fuzzing is random: a failure can be an older bug that the pull request did not cause. It uploads the failing input.

## Frontend and infrastructure

Frontend verification is `make frontend-check`: ESLint, TypeScript, and production build. Compose validation is `make compose-config`; it parses `compose.yaml` without starting any service. Shell script linting is `make shellcheck`, which needs [ShellCheck](https://www.shellcheck.net/) installed locally.

CI has separate backend, frontend, Compose and shell script, Go vulnerability, and npm audit jobs. In addition to the backend checks and build, and the frontend lint, type, and build steps, it fails a pull request on Prettier formatting differences (`make frontend-format-check` locally), an invalid `compose.yaml`, or any ShellCheck finding in `scripts/dev.sh`.
