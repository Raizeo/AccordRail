# API

[OpenAPI 3.1](openapi.yaml) · [Server](../../internal/platform/httpapi/server.go) · [/api/v1 handlers](../../internal/platform/httpapi/v1.go) · [Tests](../../internal/platform/httpapi/v1_test.go)

Use `GET /healthz` to check that HTTP responds. Use `GET /readyz` to decide whether to send traffic. The process can be healthy while its dependency is unavailable. The ping gets a two-second context deadline.

Both probes return `Content-Type: application/json; charset=utf-8` and `X-Content-Type-Options: nosniff`. A supplied `X-Request-ID` of 1–128 ASCII letters, digits, hyphens, underscores, periods or colons is echoed even on a 503. Missing or invalid IDs are ignored without generating replacements. Use these IDs only for diagnostics.

## Commercial API

| Route | Permission | Success |
| --- | --- | --- |
| `POST /api/v1/agreements` | `agreement:create` | `201`, also for an identical retry |
| `GET /api/v1/agreements/{id}` | `agreement:read` | `200` for the buyer or supplier |
| `POST /api/v1/reconciliation-runs` | `reconciliation:submit` | `201`, then `200` for an identical retry |
| `GET /api/v1/reconciliation-runs/{id}` | `reconciliation:read` | `200` for the submitting organization |

Both `POST` routes require an `Idempotency-Key` header. Agreement keys are scoped to organization and actor and kept for 24 hours; after that the key creates a new agreement. Reconciliation keys are scoped to the organization and do not expire. Reconciliation routes need UUID organization IDs, because that is how runs are stored.

Errors use `{"error": {"code", "message", "request_id"}}`. Responses give money as a decimal string with its currency. Collection routes, amendments and settlement are not implemented.

### Enabling authentication

AccordRail ships no identity provider, so the API server sets no `Authenticator` and every `/api/v1` request gets `401`. To enable the routes, implement [`httpapi.Authenticator`](../../internal/platform/httpapi/v1.go) in your deployment and set it in `services/api/main.go`:

```go
type Authenticator interface {
	Authenticate(r *http.Request) (authz.AuthContext, error)
}
```

Verify the credential, then build the context with `authz.ResolveContext`, which checks the actor's membership of the organization. Never take the organization from an unverified header such as `X-Org-ID`. The configured policy grants only the permissions listed on the membership; replace `authz.NewDefaultPolicy(nil)` to grant them by role.

## Keeping the contract current

Update the contract and handler tests with each route change. Check success and failure responses, status codes, headers and examples. From the repository root with Go and openapi-spec-validator installed, run

```sh
go test ./internal/platform/httpapi   # set DATABASE_URL for the integration test
python -m openapi_spec_validator docs/api/openapi.yaml
```
