package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	agreementpg "github.com/Raizeo/AccordRail/internal/agreement/postgres"
	"github.com/Raizeo/AccordRail/internal/agreement/service"
	"github.com/Raizeo/AccordRail/internal/authz"
	"github.com/Raizeo/AccordRail/internal/platform/idempotency"
	"github.com/Raizeo/AccordRail/internal/platform/metrics"
	"github.com/Raizeo/AccordRail/internal/reconciliation"
	reconciliationpg "github.com/Raizeo/AccordRail/internal/reconciliation/postgres"
)

const (
	buyerOrg    = "11111111-1111-4111-8111-111111111111"
	supplierOrg = "22222222-2222-4222-8222-222222222222"
	otherOrg    = "33333333-3333-4333-8333-333333333333"
)

var allPermissions = []authz.Permission{
	PermissionAgreementCreate, PermissionAgreementRead,
	PermissionReconciliationSubmit, PermissionReconciliationRead,
}

// testAuthenticator maps a bearer token to an organization membership.
type testAuthenticator map[string]struct {
	org         string
	permissions []authz.Permission
}

func newTestAuthenticator() testAuthenticator {
	a := testAuthenticator{}
	for token, org := range map[string]string{"buyer": buyerOrg, "supplier": supplierOrg, "other": otherOrg} {
		entry := a[token]
		entry.org, entry.permissions = org, allPermissions
		a[token] = entry
	}
	entry := a["buyer"]
	entry.permissions = nil
	a["nobody"] = entry
	return a
}

func (a testAuthenticator) Authenticate(r *http.Request) (authz.AuthContext, error) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if _, ok := a[token]; !ok {
		return authz.AuthContext{}, errors.New("unknown credential")
	}
	return authz.ResolveContext(r.Context(), a, authz.Actor{ID: token, Active: true}, a[token].org)
}

func (a testAuthenticator) Resolve(_ context.Context, actorID, orgID string) (authz.Organization, authz.Membership, error) {
	return authz.Organization{ID: orgID, Status: authz.OrgActive},
		authz.NewMembership("m-"+actorID, actorID, orgID, "member", authz.MembershipActive, a[actorID].permissions), nil
}

// forgingAuthenticator returns a context that ResolveContext never sealed.
type forgingAuthenticator struct{}

func (forgingAuthenticator) Authenticate(*http.Request) (authz.AuthContext, error) {
	return authz.AuthContext{}, nil
}

type fakeAgreements struct {
	records map[string]agreementpg.Record
	err     error
	created int
}

func (f *fakeAgreements) Create(_ context.Context, cmd service.CreateCommand) (idempotency.Response, error) {
	if f.err != nil {
		return idempotency.Response{}, f.err
	}
	f.created++
	record := agreementpg.Record{Agreement: cmd.Agreement, Revision: 1, CurrentVersionNumber: 1}
	f.records[cmd.Agreement.ID()] = record
	return cmd.Render(record)
}

func (f *fakeAgreements) GetByID(_ context.Context, orgID, id string) (agreementpg.Record, error) {
	record, ok := f.records[id]
	if !ok || (orgID != record.Agreement.BuyerOrganizationID() && orgID != record.Agreement.SupplierOrganizationID()) {
		return agreementpg.Record{}, agreementpg.ErrNotFound
	}
	return record, f.err
}

type fakeRuns struct {
	stored  reconciliationpg.StoredRun
	created bool
	err     error
	got     reconciliationpg.Submission
}

func (f *fakeRuns) Submit(_ context.Context, sub reconciliationpg.Submission) (reconciliationpg.StoredRun, bool, error) {
	f.got = sub
	return f.stored, f.created, f.err
}

func (f *fakeRuns) GetByID(_ context.Context, orgID *string, id string) (reconciliationpg.StoredRun, error) {
	if orgID == nil || f.stored.OrganizationID == nil || *orgID != *f.stored.OrganizationID || id != f.stored.ID {
		return reconciliationpg.StoredRun{}, reconciliationpg.ErrNotFound
	}
	return f.stored, f.err
}

const agreementBody = `{
  "buyer_org_id": "` + buyerOrg + `",
  "supplier_org_id": "` + supplierOrg + `",
  "effective_at": "2027-01-01T00:00:00Z",
  "terms": {
    "currency": "USD",
    "acceptance_criteria": "Pass QC",
    "payment_term_days": 30,
    "line_items": [
      {"line_id": "L1", "description": "Components", "quantity": 10000, "unit": "pcs",
       "unit_price": {"amount": "2.50", "currency": "USD"}}
    ]
  }
}`

const runBody = `{
  "transaction_id": "tx-1", "agreement_version_id": "agv-1", "rule_set_version": "v1",
  "evaluated_at": "2027-01-02T00:00:00Z", "unit": "pcs",
  "contracted_quantity": 10000, "delivered_quantity": 9800, "accepted_quantity": 9750, "invoiced_quantity": 10000,
  "contract_unit_price": {"amount": "2.50", "currency": "USD"},
  "invoiced_unit_price": {"amount": "2.50", "currency": "USD"},
  "invoiced_subtotal": {"amount": "25000.00", "currency": "USD"},
  "invoiced_tax": {"amount": "0.00", "currency": "USD"},
  "invoiced_total": {"amount": "25000.00", "currency": "USD"}
}`

func testOptions(agreements AgreementService, runs ReconciliationStore) Options {
	return Options{
		Agreements:         agreements,
		ReconciliationRuns: runs,
		Authenticator:      newTestAuthenticator(),
		Policy:             authz.NewDefaultPolicy(nil),
	}
}

func testHandler(opts Options) http.Handler {
	return newServerWithOptions(stubPinger{}, slog.New(slog.NewTextHandler(io.Discard, nil)), opts).Handler
}

type call struct {
	method, path, token, body string
	contentType, key          string
	headers                   map[string]string
}

func serve(h http.Handler, c call) *httptest.ResponseRecorder {
	req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.method == http.MethodPost {
		if c.contentType == "" {
			c.contentType = "application/json"
		}
		req.Header.Set("Content-Type", c.contentType)
	}
	if c.key != "" {
		req.Header.Set("Idempotency-Key", c.key)
	}
	for name, value := range c.headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d: %s", rec.Code, status, rec.Body)
	}
	if got := decodeErrorBody(t, rec).Error.Code; got != code {
		t.Fatalf("code = %q, want %q", got, code)
	}
}

var v1Calls = []call{
	{method: http.MethodPost, path: "/api/v1/agreements", body: agreementBody, key: "k"},
	{method: http.MethodGet, path: "/api/v1/agreements/a1"},
	{method: http.MethodPost, path: "/api/v1/reconciliation-runs", body: runBody, key: "k"},
	{method: http.MethodGet, path: "/api/v1/reconciliation-runs/r1"},
}

func TestV1FailsClosed(t *testing.T) {
	noAuthenticator := testOptions(&fakeAgreements{}, &fakeRuns{})
	noAuthenticator.Authenticator = nil
	noPolicy := testOptions(&fakeAgreements{}, &fakeRuns{})
	noPolicy.Policy = nil
	forged := testOptions(&fakeAgreements{}, &fakeRuns{})
	forged.Authenticator = forgingAuthenticator{}

	for name, tc := range map[string]struct {
		opts  Options
		token string
	}{
		"no authenticator":   {noAuthenticator, "buyer"},
		"no policy":          {noPolicy, "buyer"},
		"unsealed context":   {forged, "buyer"},
		"missing credential": {testOptions(&fakeAgreements{}, &fakeRuns{}), ""},
		"bad credential":     {testOptions(&fakeAgreements{}, &fakeRuns{}), "forged"},
	} {
		for _, c := range v1Calls {
			t.Run(name+" "+c.method+" "+c.path, func(t *testing.T) {
				c.token = tc.token
				c.headers = map[string]string{"X-Org-ID": buyerOrg}
				wantError(t, serve(testHandler(tc.opts), c), http.StatusUnauthorized, "unauthorized")
			})
		}
	}
}

func TestV1RoutesNeedTheirStores(t *testing.T) {
	for _, c := range v1Calls {
		wantError(t, serve(NewServer(stubPinger{}).Handler, c), http.StatusNotFound, "not_found")
	}
}

func TestV1PermissionDenied(t *testing.T) {
	h := testHandler(testOptions(&fakeAgreements{}, &fakeRuns{}))
	for _, c := range v1Calls {
		c.token = "nobody"
		wantError(t, serve(h, c), http.StatusForbidden, "forbidden")
	}
}

func TestV1Agreements(t *testing.T) {
	agreements := &fakeAgreements{records: map[string]agreementpg.Record{}}
	h := testHandler(testOptions(agreements, nil))
	post := call{method: http.MethodPost, path: "/api/v1/agreements", token: "buyer", key: "k1", body: agreementBody}

	created := serve(h, post)
	if created.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", created.Code, created.Body)
	}
	var body agreementResponse
	if err := json.Unmarshal(created.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(created.Body.String(), `"unit_price":{"amount":"2.50","currency":"USD"}`) {
		t.Errorf("money is not a decimal string: %s", created.Body)
	}

	for token, status := range map[string]int{"buyer": 200, "supplier": 200, "other": 404} {
		got := serve(h, call{method: http.MethodGet, path: "/api/v1/agreements/" + body.ID, token: token})
		if got.Code != status {
			t.Errorf("GET as %s = %d, want %d", token, got.Code, status)
		}
	}

	t.Run("caller must be a party", func(t *testing.T) {
		c := post
		c.token = "other"
		wantError(t, serve(h, c), http.StatusForbidden, "forbidden")
	})
	for name, tc := range map[string]struct {
		change func(*call)
		status int
		code   string
	}{
		"missing key":   {func(c *call) { c.key = "" }, 400, "invalid_request"},
		"long key":      {func(c *call) { c.key = strings.Repeat("k", 256) }, 400, "invalid_request"},
		"content type":  {func(c *call) { c.contentType = "text/plain" }, 415, "unsupported_media_type"},
		"too large":     {func(c *call) { c.body = `{"buyer_org_id":"` + strings.Repeat("a", 1<<20) + `"}` }, 413, "payload_too_large"},
		"unknown field": {func(c *call) { c.body = `{"status":"active"}` }, 400, "invalid_json"},
		"malformed":     {func(c *call) { c.body = `{` }, 400, "invalid_json"},
		"float money": {func(c *call) { c.body = strings.Replace(c.body, `"2.50"`, `2.50`, 1) },
			400, "invalid_json"},
		"domain rule": {func(c *call) { c.body = strings.Replace(c.body, `"quantity": 10000`, `"quantity": 0`, 1) },
			400, "invalid_request"},
	} {
		t.Run(name, func(t *testing.T) {
			c := post
			tc.change(&c)
			wantError(t, serve(h, c), tc.status, tc.code)
		})
	}
	if agreements.created != 1 {
		t.Errorf("created = %d, want 1", agreements.created)
	}

	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"conflict":    {idempotency.ErrKeyConflict, 409, "idempotency_conflict"},
		"in progress": {idempotency.ErrInProgress, 409, "request_in_progress"},
		"internal":    {errors.New("pq: secret detail"), 500, "internal_error"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := serve(testHandler(testOptions(&fakeAgreements{err: tc.err}, nil)), post)
			wantError(t, rec, tc.status, tc.code)
			if strings.Contains(rec.Body.String(), "secret") {
				t.Errorf("response leaks the error: %s", rec.Body)
			}
		})
	}
}

func TestV1ReconciliationRuns(t *testing.T) {
	var input reconciliation.ReconciliationInput
	if err := json.Unmarshal([]byte(runBody), &input); err != nil {
		t.Fatal(err)
	}
	org := buyerOrg
	runs := &fakeRuns{created: true, stored: reconciliationpg.StoredRun{
		ID: "r1", OrganizationID: &org,
		Run: reconciliation.ReconciliationRun{Input: input, Status: reconciliation.StatusDiscrepancyDetected},
	}}
	h := testHandler(testOptions(nil, runs))
	post := call{method: http.MethodPost, path: "/api/v1/reconciliation-runs", token: "buyer", key: "k1", body: runBody}

	created := serve(h, post)
	if created.Code != http.StatusCreated || created.Header().Get("Location") != "/api/v1/reconciliation-runs/r1" {
		t.Fatalf("create = %d %q: %s", created.Code, created.Header().Get("Location"), created.Body)
	}
	if !strings.Contains(created.Body.String(), `"invoiced_total":{"amount":"25000.00","currency":"USD"}`) {
		t.Errorf("money is not a decimal string: %s", created.Body)
	}
	if *runs.got.OrganizationID != buyerOrg || runs.got.InitiatedBy != "buyer" {
		t.Errorf("submission = %+v", runs.got)
	}
	runs.created = false
	if rec := serve(h, post); rec.Code != http.StatusOK {
		t.Errorf("replay = %d", rec.Code)
	}

	get := call{method: http.MethodGet, path: "/api/v1/reconciliation-runs/r1", token: "buyer"}
	if rec := serve(h, get); rec.Code != http.StatusOK {
		t.Errorf("get = %d", rec.Code)
	}
	get.token = "supplier"
	wantError(t, serve(h, get), http.StatusNotFound, "not_found")

	unknown := post
	unknown.body = `{"organization_id":"` + otherOrg + `"}`
	wantError(t, serve(h, unknown), http.StatusBadRequest, "invalid_json")

	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"conflict": {reconciliationpg.ErrIdempotencyConflict, 409, "idempotency_conflict"},
		"rules":    {reconciliation.ErrInvalidInput, 400, "invalid_request"},
		"internal": {errors.New("connection refused"), 500, "internal_error"},
	} {
		t.Run(name, func(t *testing.T) {
			runs.err = tc.err
			wantError(t, serve(h, post), tc.status, tc.code)
		})
	}
}

func TestV1MetricsUseRouteTemplates(t *testing.T) {
	opts := testOptions(&fakeAgreements{}, &fakeRuns{})
	opts.MetricsEnabled, opts.Metrics = true, metrics.NewRegistry()
	h := testHandler(opts)
	for _, path := range []string{
		"/api/v1/agreements/aaaa-1111", "/api/v1/agreements/bbbb-2222",
		"/api/v1/reconciliation-runs/cccc-3333",
	} {
		serve(h, call{method: http.MethodGet, path: path, token: "buyer"})
	}
	serve(h, v1Calls[0])
	serve(h, v1Calls[2])

	out := serve(h, call{method: http.MethodGet, path: "/metrics"}).Body.String()
	for _, route := range []string{
		`route="/api/v1/agreements"`, `route="/api/v1/agreements/{id}"`,
		`route="/api/v1/reconciliation-runs"`, `route="/api/v1/reconciliation-runs/{id}"`,
	} {
		if !strings.Contains(out, route) {
			t.Errorf("metrics lack %s", route)
		}
	}
	for _, id := range []string{"aaaa-1111", "bbbb-2222", "cccc-3333"} {
		if strings.Contains(out, id) {
			t.Errorf("metrics contain raw ID %s", id)
		}
	}
}
