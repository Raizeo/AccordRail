package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Raizeo/AccordRail/internal/agreement/service"
	reconciliationpg "github.com/Raizeo/AccordRail/internal/reconciliation/postgres"
	"github.com/Raizeo/AccordRail/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// openAPIPool returns a migrated pool confined to a schema of its own.
func openAPIPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("DATABASE_URL is not set in CI; API PostgreSQL integration tests must not be skipped")
		}
		t.Skip("DATABASE_URL is not set; skipping API PostgreSQL integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	base, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(base.Close)
	ident := pgx.Identifier{fmt.Sprintf("test_api_%d", time.Now().UnixNano())}.Sanitize()
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+ident); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = base.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+ident+" CASCADE") })

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = ident
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := migrations.Up(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

func TestV1PostgresIntegration(t *testing.T) {
	pool := openAPIPool(t)
	h := testHandler(testOptions(service.New(pool), reconciliationpg.NewStore(pool)))

	rows := func(table string) (n int) {
		t.Helper()
		if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	resourceID := func(body []byte) string {
		t.Helper()
		var v struct{ ID string }
		if err := json.Unmarshal(body, &v); err != nil || v.ID == "" {
			t.Fatalf("response has no id: %s", body)
		}
		return v.ID
	}

	t.Run("agreements", func(t *testing.T) {
		post := call{method: http.MethodPost, path: "/api/v1/agreements", token: "buyer", key: "agr-1",
			// Finer than PostgreSQL's microseconds: create and read must still agree.
			body: strings.Replace(agreementBody, "00:00:00Z", "00:00:00.123456789Z", 1)}
		first := serve(h, post)
		if first.Code != http.StatusCreated {
			t.Fatalf("create = %d: %s", first.Code, first.Body)
		}
		replay := serve(h, post)
		if replay.Code != http.StatusCreated || replay.Body.String() != first.Body.String() {
			t.Fatalf("replay = %d: %s", replay.Code, replay.Body)
		}
		mismatch := post
		mismatch.body = strings.Replace(post.body, "Pass QC", "Anything", 1)
		wantError(t, serve(h, mismatch), http.StatusConflict, "idempotency_conflict")
		if a, v, e := rows("agreements"), rows("agreement_versions"), rows("audit_events"); a != 1 || v != 1 || e != 1 {
			t.Fatalf("agreements, versions, audit events = %d, %d, %d; want 1 each", a, v, e)
		}

		id := resourceID(first.Body.Bytes())
		var org, actor, resource string
		if err := pool.QueryRow(context.Background(),
			"SELECT organization_id, actor_id, resource_id FROM audit_events").Scan(&org, &actor, &resource); err != nil {
			t.Fatal(err)
		}
		if org != buyerOrg || actor != "buyer" || resource != id {
			t.Errorf("audit event = %s %s %s", org, actor, resource)
		}

		for _, token := range []string{"buyer", "supplier"} {
			got := serve(h, call{method: http.MethodGet, path: "/api/v1/agreements/" + id, token: token})
			if got.Code != http.StatusOK {
				t.Fatalf("GET as %s = %d: %s", token, got.Code, got.Body)
			}
			var read, created agreementResponse
			if err := json.Unmarshal(got.Body.Bytes(), &read); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(first.Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			if !read.CurrentVersion.EffectiveAt.Equal(created.CurrentVersion.EffectiveAt) {
				t.Errorf("effective_at = %s, created %s", read.CurrentVersion.EffectiveAt, created.CurrentVersion.EffectiveAt)
			}
		}
		wantError(t, serve(h, call{method: http.MethodGet, path: "/api/v1/agreements/" + id, token: "other"}),
			http.StatusNotFound, "not_found")
	})

	t.Run("concurrent retries create one agreement", func(t *testing.T) {
		before := rows("agreements")
		post := call{method: http.MethodPost, path: "/api/v1/agreements", token: "buyer", key: "agr-race", body: agreementBody}
		var wg sync.WaitGroup
		bodies := make([]string, 8)
		for i := range bodies {
			wg.Go(func() {
				rec := serve(h, post)
				bodies[i] = fmt.Sprint(rec.Code, " ", rec.Body)
			})
		}
		wg.Wait()
		for _, body := range bodies {
			if body != bodies[0] || !strings.HasPrefix(body, "201 ") {
				t.Fatalf("responses differ: %s / %s", bodies[0], body)
			}
		}
		if got := rows("agreements"); got != before+1 {
			t.Fatalf("agreements = %d, want %d", got, before+1)
		}
	})

	t.Run("reconciliation runs", func(t *testing.T) {
		post := call{method: http.MethodPost, path: "/api/v1/reconciliation-runs", token: "buyer", key: "run-1", body: runBody}
		first := serve(h, post)
		if first.Code != http.StatusCreated {
			t.Fatalf("create = %d: %s", first.Code, first.Body)
		}
		replay := serve(h, post)
		if replay.Code != http.StatusOK || replay.Body.String() != first.Body.String() {
			t.Fatalf("replay = %d:\n%s\n%s", replay.Code, replay.Body, first.Body)
		}
		mismatch := post
		mismatch.body = strings.Replace(runBody, `"accepted_quantity": 9750`, `"accepted_quantity": 9000`, 1)
		conflict := serve(h, mismatch)
		wantError(t, conflict, http.StatusConflict, "idempotency_conflict")
		if strings.Contains(conflict.Body.String(), "9750") {
			t.Errorf("conflict leaks the earlier input: %s", conflict.Body)
		}
		if n := rows("reconciliation_runs"); n != 1 {
			t.Fatalf("runs = %d, want 1", n)
		}

		path := "/api/v1/reconciliation-runs/" + resourceID(first.Body.Bytes())
		got := serve(h, call{method: http.MethodGet, path: path, token: "buyer"})
		if got.Code != http.StatusOK || got.Body.String() != first.Body.String() {
			t.Fatalf("get = %d: %s", got.Code, got.Body)
		}
		for _, token := range []string{"supplier", "other"} {
			wantError(t, serve(h, call{method: http.MethodGet, path: path, token: token}), http.StatusNotFound, "not_found")
		}
	})
}
