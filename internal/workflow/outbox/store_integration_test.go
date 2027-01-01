package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Raizeo/AccordRail/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func openIntegrationPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("DATABASE_URL is not set in CI; PostgreSQL outbox integration tests must not be skipped")
		}
		t.Skip("DATABASE_URL is not set; skipping PostgreSQL outbox integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New() error = %v", err)
	}
	t.Cleanup(pool.Close)

	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("pool.Ping() error = %v", err)
	}
	return pool
}

func uniqueKey(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

func TestEnqueueRollbackAndIdempotency(t *testing.T) {
	pool := openIntegrationPool(t)
	store := NewStore(pool)
	ctx := context.Background()
	idemKey := uniqueKey("idem-rollback")

	// 1. Atomic rollback leaves no row behind.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin() error = %v", err)
	}
	ev := NewEvent{
		EventType:      "test.rollback",
		AggregateType:  "test",
		AggregateID:    "agg-1",
		IdempotencyKey: idemKey,
		Payload:        json.RawMessage(`{"a":1,"b":2}`),
	}
	if _, inserted, err := store.Enqueue(ctx, tx, ev); err != nil || !inserted {
		t.Fatalf("Enqueue() = (%v, %v), want (inserted=true, err=nil)", inserted, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("Rollback() error = %v", err)
	}

	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE idempotency_key = $1`, idemKey).Scan(&count); err != nil {
		t.Fatalf("count query error = %v", err)
	}
	if count != 0 {
		t.Fatalf("expected rolled back event to be absent, got count=%d", count)
	}

	// 2. Commit succeeds; JSONB with different key ordering is equivalent.
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin() error = %v", err)
	}
	id1, inserted1, err := store.Enqueue(ctx, tx, ev)
	if err != nil || !inserted1 {
		t.Fatalf("Enqueue() first = (%q, %v, %v), want inserted=true", id1, inserted1, err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM outbox_events WHERE id = $1`, id1)
	})

	reordered := ev
	reordered.Payload = json.RawMessage(`{"b": 2, "a": 1}`)
	id2, inserted2, err := store.Enqueue(ctx, tx, reordered)
	if err != nil || inserted2 || id2 != id1 {
		t.Fatalf("Enqueue() reordered JSONB = (%q, %v, %v), want (%q, false, nil)", id2, inserted2, err, id1)
	}

	// 3. An organization can reuse the system event's key independently.
	orgID := "11111111-1111-1111-1111-111111111111"
	withOrg := ev
	withOrg.OrganizationID = &orgID
	orgEventID, inserted, err := store.Enqueue(ctx, tx, withOrg)
	if err != nil || !inserted || orgEventID == id1 {
		t.Fatalf("Enqueue() tenant event = (%q, %v, %v), want a new independent row", orgEventID, inserted, err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM outbox_events WHERE id = $1`, orgEventID)
	})

	// 4. Matching retries return their own scope's existing ID, even when
	// another scope has the same key and attributes.
	for _, scope := range []struct {
		event NewEvent
		id    string
	}{{reordered, id1}, {withOrg, orgEventID}} {
		id, inserted, err := store.Enqueue(ctx, tx, scope.event)
		if err != nil || inserted || id != scope.id {
			t.Fatalf("Enqueue() retry = (%q, %v, %v), want (%q, false, nil)", id, inserted, err, scope.id)
		}

		// Every identity attribute and the JSON payload must agree.
		for _, change := range []func(*NewEvent){
			func(e *NewEvent) { e.Payload = json.RawMessage(`{"a":1,"b":3}`) },
			func(e *NewEvent) { e.EventType = "test.different" },
			func(e *NewEvent) { e.AggregateType = "different" },
			func(e *NewEvent) { e.AggregateID = "different" },
		} {
			conflict := scope.event
			change(&conflict)
			id, inserted, err := store.Enqueue(ctx, tx, conflict)
			if id != "" || inserted || !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatalf("Enqueue() conflict = (%q, %v, %v), want ErrIdempotencyConflict", id, inserted, err)
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
}

func TestClaimBatchDisjointAndFencing(t *testing.T) {
	pool := openIntegrationPool(t)
	store := NewStore(pool)
	ctx := context.Background()

	prefix := uniqueKey("concurrent")
	var ids []string
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin() error = %v", err)
	}
	for i := 0; i < 4; i++ {
		id, _, err := store.Enqueue(ctx, tx, NewEvent{
			EventType:      "test.concurrent",
			AggregateType:  "test",
			AggregateID:    fmt.Sprintf("agg-%d", i),
			IdempotencyKey: fmt.Sprintf("%s-%d", prefix, i),
			Payload:        json.RawMessage(`{"ok":true}`),
			MaxAttempts:    2,
		})
		if err != nil {
			t.Fatalf("Enqueue(%d) error = %v", i, err)
		}
		ids = append(ids, id)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	t.Cleanup(func() {
		for _, id := range ids {
			_, _ = pool.Exec(context.Background(), `DELETE FROM outbox_events WHERE id = $1`, id)
		}
	})

	// Two workers claim concurrently with SKIP LOCKED; no row may be returned to both.
	var wg sync.WaitGroup
	results := make([][]Event, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = store.ClaimBatch(ctx, fmt.Sprintf("worker-%d", idx), 30*time.Second, 2)
		}(i)
	}
	wg.Wait()

	seen := map[string]bool{}
	var stale Event
	haveStale := false
	for i, batch := range results {
		if errs[i] != nil {
			t.Fatalf("worker %d ClaimBatch() error = %v", i, errs[i])
		}
		for _, ev := range batch {
			if seen[ev.ID] {
				t.Fatalf("event %s was claimed by multiple workers concurrently", ev.ID)
			}
			seen[ev.ID] = true
			if !haveStale {
				stale = ev
				haveStale = true
			}
		}
	}
	if !haveStale {
		t.Fatal("expected at least one event to be claimed")
	}

	// Deterministically expire the lease via PostgreSQL clock (no sleep).
	if _, err := pool.Exec(ctx, `UPDATE outbox_events SET locked_at = now() - interval '1 minute' WHERE id = $1`, stale.ID); err != nil {
		t.Fatalf("expire lease error = %v", err)
	}

	reclaimed, err := store.ClaimBatch(ctx, "worker-reclaimer", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("reclaim ClaimBatch() error = %v", err)
	}

	// Both Ack and Fail from the stale worker must return ErrLeaseLost.
	if err := store.Ack(ctx, stale); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale Ack() error = %v, want ErrLeaseLost", err)
	}
	if _, err := store.Fail(ctx, stale, errors.New("stale failure"), time.Now().UTC().Add(time.Minute)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale Fail() error = %v, want ErrLeaseLost", err)
	}

	var foundReclaimed bool
	for _, ev := range reclaimed {
		if ev.ID == stale.ID {
			foundReclaimed = true
			if err := store.Ack(ctx, ev); err != nil {
				t.Fatalf("reclaimer Ack() error = %v", err)
			}
		}
	}
	if !foundReclaimed {
		t.Fatalf("expected expired event %s to be reclaimed", stale.ID)
	}
}

func TestFailRetryDeadLetterAndSweepExhausted(t *testing.T) {
	pool := openIntegrationPool(t)
	store := NewStore(pool)
	ctx := context.Background()

	// 1. Fail schedules a retry, then dead-letters on retry exhaustion.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin() error = %v", err)
	}
	retryID, _, err := store.Enqueue(ctx, tx, NewEvent{
		EventType:      "test.retry",
		AggregateType:  "test",
		AggregateID:    "agg-retry",
		IdempotencyKey: uniqueKey("retry"),
		Payload:        json.RawMessage(`{"try":1}`),
		MaxAttempts:    2,
	})
	if err != nil {
		t.Fatalf("Enqueue() error = %v", err)
	}
	sweepID, _, err := store.Enqueue(ctx, tx, NewEvent{
		EventType:      "test.sweep",
		AggregateType:  "test",
		AggregateID:    "agg-sweep",
		IdempotencyKey: uniqueKey("sweep"),
		Payload:        json.RawMessage(`{"sweep":true}`),
		MaxAttempts:    1,
	})
	if err != nil {
		t.Fatalf("Enqueue() sweep error = %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM outbox_events WHERE id IN ($1, $2)`, retryID, sweepID)
	})

	// Claim and fail first attempt -> status = failed.
	batch, err := store.ClaimBatch(ctx, "worker-retry", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("ClaimBatch() error = %v", err)
	}
	var retryEv Event
	var found bool
	for _, ev := range batch {
		if ev.ID == retryID {
			retryEv = ev
			found = true
		}
	}
	if !found {
		t.Fatalf("expected retry event %s to be claimed", retryID)
	}

	nextStatus, err := store.Fail(ctx, retryEv, errors.New("temporary error"), time.Now().UTC().Add(time.Minute))
	if err != nil || nextStatus != StatusFailed {
		t.Fatalf("Fail() attempt 1 = (%q, %v), want (%q, nil)", nextStatus, err, StatusFailed)
	}

	// Make retry due immediately using DB clock, claim second attempt, fail -> dead_letter.
	if _, err := pool.Exec(ctx, `UPDATE outbox_events SET next_attempt_at = now() - interval '1 second' WHERE id = $1`, retryID); err != nil {
		t.Fatalf("update next_attempt_at error = %v", err)
	}
	batch2, err := store.ClaimBatch(ctx, "worker-retry", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("ClaimBatch() 2 error = %v", err)
	}
	found = false
	for _, ev := range batch2 {
		if ev.ID == retryID {
			retryEv = ev
			found = true
		}
	}
	if !found {
		t.Fatalf("expected retry event %s to be re-claimed", retryID)
	}
	nextStatus, err = store.Fail(ctx, retryEv, errors.New("permanent error"), time.Now().UTC().Add(time.Minute))
	if err != nil || nextStatus != StatusDeadLetter {
		t.Fatalf("Fail() attempt 2 = (%q, %v), want (%q, nil)", nextStatus, err, StatusDeadLetter)
	}

	// 2. SweepExhausted moves expired exhausted lease to dead_letter.
	if _, err := pool.Exec(ctx, `
		UPDATE outbox_events
		SET status = 'processing', attempts = 1, locked_at = now() - interval '10 minutes', locked_by = 'crashed-worker'
		WHERE id = $1
	`, sweepID); err != nil {
		t.Fatalf("prepare sweep row error = %v", err)
	}

	swept, err := store.SweepExhausted(ctx, time.Now().UTC().Add(-time.Minute), 10)
	if err != nil || swept < 1 {
		t.Fatalf("SweepExhausted() = (%d, %v), want >= 1, nil", swept, err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM outbox_events WHERE id = $1`, sweepID).Scan(&status); err != nil {
		t.Fatalf("query sweep status error = %v", err)
	}
	if Status(status) != StatusDeadLetter {
		t.Fatalf("swept event status = %q, want %q", status, StatusDeadLetter)
	}
}

func TestEnqueueConcurrentScopedIdempotency(t *testing.T) {
	pool := openIntegrationPool(t)
	store := NewStore(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	key := uniqueKey("scoped-concurrent")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM outbox_events WHERE idempotency_key = $1`, key)
	})
	orgA := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	orgB := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	scopes := []*string{&orgA, &orgB, nil}

	type result struct {
		scope    int
		id       string
		inserted bool
		err      error
	}
	const retries = 4
	results := make(chan result, len(scopes)*retries)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, org := range scopes {
		event := NewEvent{
			OrganizationID: org,
			EventType:      "test.scoped.concurrent",
			AggregateType:  "test",
			AggregateID:    fmt.Sprintf("scope-%d", i),
			IdempotencyKey: key,
			Payload:        json.RawMessage(fmt.Sprintf(`{"scope":%d}`, i)),
		}
		for j := 0; j < retries; j++ {
			wg.Add(1)
			go func(scope int, event NewEvent) {
				defer wg.Done()
				<-start
				tx, err := pool.Begin(ctx)
				if err != nil {
					results <- result{scope: scope, err: err}
					return
				}
				defer tx.Rollback(ctx)
				id, inserted, err := store.Enqueue(ctx, tx, event)
				if err == nil {
					err = tx.Commit(ctx)
				}
				results <- result{scope: scope, id: id, inserted: inserted, err: err}
			}(i, event)
		}
	}
	close(start)
	wg.Wait()
	close(results)

	ids := make(map[int]string)
	insertions := make(map[int]int)
	for got := range results {
		if got.err != nil || got.id == "" {
			t.Fatalf("scope %d enqueue = (%q, %v): %v", got.scope, got.id, got.inserted, got.err)
		}
		if previous, ok := ids[got.scope]; ok && previous != got.id {
			t.Fatalf("scope %d produced different IDs: %q and %q", got.scope, previous, got.id)
		}
		ids[got.scope] = got.id
		if got.inserted {
			insertions[got.scope]++
		}
	}
	seen := make(map[string]bool)
	for i := range scopes {
		if ids[i] == "" || insertions[i] != 1 || seen[ids[i]] {
			t.Fatalf("scope %d did not produce exactly one independent ID: %v, insertions=%v", i, ids, insertions)
		}
		seen[ids[i]] = true
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE idempotency_key = $1`, key).Scan(&count); err != nil || count != len(scopes) {
		t.Fatalf("scoped row count = %d, err = %v, want %d", count, err, len(scopes))
	}
}

// A dedicated schema isolates migration round trips from the shared integration
// database and permits the production migration runner to be exercised directly.
func openMigrationPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	base := openIntegrationPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	schema := fmt.Sprintf("outbox_migration_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatalf("create migration test schema: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := base.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Errorf("drop migration test schema: %v", err)
		}
	})

	config := base.Config()
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("create migration test pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestScopedIdempotencyMigrationRoundTrip(t *testing.T) {
	pool := openMigrationPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := migrations.Up(ctx, pool); err != nil {
		t.Fatalf("initial migrations.Up(): %v", err)
	}
	if err := migrations.Down(ctx, pool); err != nil {
		t.Fatalf("restore legacy constraint: %v", err)
	}
	const insert = `INSERT INTO outbox_events
		(organization_id, event_type, aggregate_type, aggregate_id, idempotency_key, payload)
		VALUES ($1, 'test.migration', 'test', 'agg', 'migration-key', '{}')
		RETURNING id`
	orgA := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	orgB := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	var oldID, ignored string
	if err := pool.QueryRow(ctx, insert, orgA).Scan(&oldID); err != nil {
		t.Fatalf("legacy insert: %v", err)
	}
	if err := pool.QueryRow(ctx, insert, orgB).Scan(&ignored); !isUniqueViolation(err) {
		t.Fatalf("legacy duplicate insert error = %v, want unique violation", err)
	}

	if err := migrations.Up(ctx, pool); err != nil {
		t.Fatalf("apply scoped migration to populated table: %v", err)
	}
	if err := migrations.Down(ctx, pool); err != nil {
		t.Fatalf("rollback with no duplicates: %v", err)
	}
	if err := pool.QueryRow(ctx, insert, nil).Scan(&ignored); !isUniqueViolation(err) {
		t.Fatalf("restored global uniqueness error = %v, want unique violation", err)
	}
	var id string
	if err := pool.QueryRow(ctx, `SELECT id FROM outbox_events WHERE idempotency_key = 'migration-key'`).Scan(&id); err != nil || id != oldID {
		t.Fatalf("legacy row after round trip = %q, %v; want %q", id, err, oldID)
	}

	if err := migrations.Up(ctx, pool); err != nil {
		t.Fatalf("reapply scoped migration: %v", err)
	}
	if err := pool.QueryRow(ctx, insert, orgB).Scan(&ignored); err != nil {
		t.Fatalf("cross-tenant insert with same key: %v", err)
	}
	if err := pool.QueryRow(ctx, insert, nil).Scan(&ignored); err != nil {
		t.Fatalf("system insert with same key: %v", err)
	}
	if err := migrations.Down(ctx, pool); !isUniqueViolation(err) || err == nil || !strings.Contains(err.Error(), "duplicate keys exist across scopes") {
		t.Fatalf("rollback with duplicates error = %v, want explicit safe refusal", err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE idempotency_key = 'migration-key'`).Scan(&count); err != nil || count != 3 {
		t.Fatalf("rows after failed rollback = %d, %v; want 3", count, err)
	}
	var version string
	if err := pool.QueryRow(ctx, `SELECT version FROM accordrail_schema_migrations ORDER BY version DESC LIMIT 1`).Scan(&version); err != nil || version != "0003_outbox_scoped_idempotency.up.sql" {
		t.Fatalf("migration ledger after failed rollback = %q, %v", version, err)
	}
	for _, scope := range []any{orgA, orgB, nil} {
		if err := pool.QueryRow(ctx, insert, scope).Scan(&ignored); !isUniqueViolation(err) {
			t.Fatalf("scoped uniqueness after failed rollback for %v = %v, want unique violation", scope, err)
		}
	}
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
