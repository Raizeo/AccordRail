package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Raizeo/AccordRail/internal/audit"
	"github.com/Raizeo/AccordRail/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func openIsolatedDeadLetterPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("DATABASE_URL is not set in CI; outbox dead-letter integration tests must not be skipped")
		}
		t.Skip("DATABASE_URL is not set; skipping outbox dead-letter integration tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	basePool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(basePool.Close)

	sanitized := strings.NewReplacer("/", "_", " ", "_", "-", "_").Replace(strings.ToLower(t.Name()))
	suffix := fmt.Sprintf("_%d", time.Now().UnixNano())
	prefix := "test_dlq_"
	maxLen := 63 - len(prefix) - len(suffix)
	if len(sanitized) > maxLen {
		sanitized = sanitized[:maxLen]
	}
	schema := prefix + sanitized + suffix
	ident := pgx.Identifier{schema}.Sanitize()

	if _, err := basePool.Exec(ctx, "CREATE SCHEMA "+ident); err != nil {
		t.Fatalf("create isolated schema %s: %v", schema, err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		_, _ = basePool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+ident+" CASCADE")
		t.Fatalf("ParseConfig: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema

	scopedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		_, _ = basePool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+ident+" CASCADE")
		t.Fatalf("NewWithConfig: %v", err)
	}
	t.Cleanup(func() {
		scopedPool.Close()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = basePool.Exec(cleanupCtx, "DROP SCHEMA IF EXISTS "+ident+" CASCADE")
	})

	if err := migrations.Up(ctx, scopedPool); err != nil {
		t.Fatalf("migrations.Up: %v", err)
	}
	return scopedPool
}

func insertOutboxRow(t *testing.T, pool *pgxpool.Pool, orgID *string, eventType, aggType, aggID, idemKey, payload string, status Status, attempts, maxAttempts int, lastErr *string) string {
	t.Helper()
	var id string
	err := pool.QueryRow(context.Background(), `
		INSERT INTO outbox_events (
			organization_id, event_type, aggregate_type, aggregate_id,
			idempotency_key, payload, status, attempts, max_attempts, last_error,
			processed_at
		)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8, $9, $10, CASE WHEN $7 = 'succeeded' THEN now() ELSE NULL END)
		RETURNING id
	`, orgID, eventType, aggType, aggID, idemKey, payload, string(status), attempts, maxAttempts, lastErr).Scan(&id)
	if err != nil {
		t.Fatalf("insertOutboxRow(%s) error = %v", idemKey, err)
	}
	return id
}

func TestListDeadLettersPaginationAndDiagnosticRedaction(t *testing.T) {
	pool := openIsolatedDeadLetterPool(t)
	store := NewStore(pool)
	ctx := context.Background()

	org1 := "11111111-1111-1111-1111-111111111111"
	secretErr := "failed calling https://user:topsecret@partner.example/hook with Bearer secret-token-123"
	insertOutboxRow(t, pool, &org1, "agreement.activated", "agreement", "agr-1", "k-dlq-1", `{"secret":"ignored"}`, StatusDeadLetter, 5, 5, &secretErr)
	insertOutboxRow(t, pool, &org1, "agreement.activated", "agreement", "agr-2", "k-dlq-2", `{"n":2}`, StatusDeadLetter, 5, 5, nil)
	insertOutboxRow(t, pool, &org1, "evidence.verified", "evidence", "ev-3", "k-dlq-3", `{"n":3}`, StatusDeadLetter, 5, 5, nil)
	insertOutboxRow(t, pool, &org1, "agreement.activated", "agreement", "agr-4", "k-pend-4", `{"n":4}`, StatusPending, 0, 5, nil)

	page1, err := store.ListDeadLetters(ctx, DeadLetterFilter{
		OrganizationID: &org1,
		Limit:          2,
		Offset:         0,
	})
	if err != nil {
		t.Fatalf("ListDeadLetters(page1) error = %v", err)
	}
	if len(page1.Records) != 2 || !page1.HasMore {
		t.Fatalf("page1 = (len=%d, hasMore=%v), want (2, true)", len(page1.Records), page1.HasMore)
	}

	page2, err := store.ListDeadLetters(ctx, DeadLetterFilter{
		OrganizationID: &org1,
		Limit:          2,
		Offset:         2,
	})
	if err != nil {
		t.Fatalf("ListDeadLetters(page2) error = %v", err)
	}
	if len(page2.Records) != 1 || page2.HasMore {
		t.Fatalf("page2 = (len=%d, hasMore=%v), want (1, false)", len(page2.Records), page2.HasMore)
	}

	rec := page2.Records[0]
	if rec.LastError == nil {
		t.Fatal("expected sanitized LastError on oldest dead-letter record")
	}
	if strings.Contains(*rec.LastError, "topsecret") || strings.Contains(*rec.LastError, "secret-token-123") {
		t.Fatalf("LastError leaked credentials: %q", *rec.LastError)
	}
	if !strings.Contains(*rec.LastError, "[REDACTED]") {
		t.Fatalf("LastError = %q, expected [REDACTED]", *rec.LastError)
	}
	if rec.PayloadSizeBytes <= 0 {
		t.Fatalf("PayloadSizeBytes = %d, want > 0", rec.PayloadSizeBytes)
	}
}

func TestReplayDeadLetterEligibilityAuditAndConcurrency(t *testing.T) {
	pool := openIsolatedDeadLetterPool(t)
	store := NewStore(pool)
	auditStore := audit.NewStore(pool)
	ctx := context.Background()

	org1 := "22222222-2222-2222-2222-222222222222"
	payload := `{"agreement_id":"agr-99","version":2}`
	idemKey := "replay-idem-99"
	dlqID := insertOutboxRow(t, pool, &org1, "agreement.approved", "agreement", "agr-99", idemKey, payload, StatusDeadLetter, 5, 5, nil)
	pendingID := insertOutboxRow(t, pool, &org1, "agreement.approved", "agreement", "agr-100", "pend-idem-100", payload, StatusPending, 0, 5, nil)
	succeededID := insertOutboxRow(t, pool, &org1, "agreement.approved", "agreement", "agr-101", "succ-idem-101", payload, StatusSucceeded, 1, 5, nil)

	// Ineligible states and missing IDs must be rejected.
	if _, err := store.ReplayDeadLetter(ctx, ReplayRequest{EventID: "00000000-0000-0000-0000-000000000000", OperatorID: "op-1", Reason: "check"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReplayDeadLetter(missing) error = %v, want ErrNotFound", err)
	}
	for _, badID := range []string{pendingID, succeededID} {
		if _, err := store.ReplayDeadLetter(ctx, ReplayRequest{EventID: badID, OperatorID: "op-1", Reason: "check"}); !errors.Is(err, ErrNotDeadLetter) {
			t.Fatalf("ReplayDeadLetter(%s) error = %v, want ErrNotDeadLetter", badID, err)
		}
	}

	// Concurrent replay attempts on the same dead-letter event:
	// exactly one must succeed and one must fail with ErrNotDeadLetter.
	var wg sync.WaitGroup
	results := make([]Event, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = store.ReplayDeadLetter(ctx, ReplayRequest{
				EventID:    dlqID,
				OperatorID: fmt.Sprintf("operator-%d", idx+1),
				Reason:     "downstream webhook endpoint restored",
			})
		}(i)
	}
	wg.Wait()

	var successes int
	var notDeadLetter int
	var replayed Event
	for i := 0; i < 2; i++ {
		if errs[i] == nil {
			successes++
			replayed = results[i]
		} else if errors.Is(errs[i], ErrNotDeadLetter) {
			notDeadLetter++
		} else {
			t.Fatalf("unexpected replay error[%d]: %v", i, errs[i])
		}
	}
	if successes != 1 || notDeadLetter != 1 {
		t.Fatalf("concurrent replay outcomes = (%d successes, %d ErrNotDeadLetter), want (1, 1)", successes, notDeadLetter)
	}

	// Verify identity, payload, idempotency_key, and reset fields.
	if replayed.ID != dlqID {
		t.Fatalf("replayed.ID = %q, want %q", replayed.ID, dlqID)
	}
	if replayed.IdempotencyKey != idemKey {
		t.Fatalf("replayed.IdempotencyKey = %q, want %q", replayed.IdempotencyKey, idemKey)
	}
	// PostgreSQL jsonb may reorder object keys and change whitespace.
	var gotPayload, wantPayload any
	if err := json.Unmarshal(replayed.Payload, &gotPayload); err != nil {
		t.Fatalf("decode replayed payload: %v", err)
	}
	if err := json.Unmarshal([]byte(payload), &wantPayload); err != nil {
		t.Fatalf("decode expected payload: %v", err)
	}
	if !reflect.DeepEqual(gotPayload, wantPayload) {
		t.Fatalf("replayed.Payload = %s, want %s", replayed.Payload, payload)
	}
	if replayed.Status != StatusPending || replayed.Attempts != 0 || replayed.LockedAt != nil || replayed.LockedBy != nil || replayed.LastError != nil {
		t.Fatalf("replayed state not properly reset: %+v", replayed)
	}

	// Verify exactly one audit event was recorded atomically.
	auditEvents, err := auditStore.ListByResource(ctx, org1, "outbox_event", dlqID, audit.ListFilter{})
	if err != nil {
		t.Fatalf("auditStore.ListByResource() error = %v", err)
	}
	if len(auditEvents) != 1 {
		t.Fatalf("auditEvents len = %d, want 1", len(auditEvents))
	}
	if auditEvents[0].Action != "outbox.dead_letter.replayed" {
		t.Fatalf("audit action = %q, want outbox.dead_letter.replayed", auditEvents[0].Action)
	}

	// Verify the replayed event can be claimed and acknowledged normally.
	claimed, err := store.ClaimBatch(ctx, "worker-replay", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("ClaimBatch() error = %v", err)
	}
	var found bool
	for _, ev := range claimed {
		if ev.ID == dlqID {
			found = true
			if err := store.Ack(ctx, ev); err != nil {
				t.Fatalf("Ack(replayed) error = %v", err)
			}
		}
	}
	if !found {
		t.Fatalf("replayed event %s was not claimed by ClaimBatch", dlqID)
	}
}
