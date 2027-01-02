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

	// 3. Distinguishes NULL vs non-NULL organization_id.
	orgID := "11111111-1111-1111-1111-111111111111"
	withOrg := ev
	withOrg.OrganizationID = &orgID
	if _, _, err := store.Enqueue(ctx, tx, withOrg); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("Enqueue() org NULL vs non-NULL error = %v, want ErrIdempotencyConflict", err)
	}

	// 4. Conflicting payload returns ErrIdempotencyConflict.
	conflict := ev
	conflict.Payload = json.RawMessage(`{"a":1,"b":3}`)
	if _, _, err := store.Enqueue(ctx, tx, conflict); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("Enqueue() conflict error = %v, want ErrIdempotencyConflict", err)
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

type outboxRowSnapshot struct {
	Status    Status
	Attempts  int
	LockedAt  *time.Time
	LockedBy  *string
	LastError *string
}

func openIsolatedOutboxPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	basePool := openIntegrationPool(t)
	dsn := os.Getenv("DATABASE_URL")

	sanitized := strings.NewReplacer("/", "_", " ", "_", "-", "_").Replace(strings.ToLower(t.Name()))
	suffix := fmt.Sprintf("_%d", time.Now().UnixNano())
	prefix := "test_outbox_"
	maxName := 63 - len(prefix) - len(suffix)
	if len(sanitized) > maxName {
		sanitized = sanitized[:maxName]
	}
	schema := prefix + sanitized + suffix
	ident := pgx.Identifier{schema}.Sanitize()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := basePool.Exec(ctx, "CREATE SCHEMA "+ident); err != nil {
		t.Fatalf("create isolated schema %s: %v", schema, err)
	}

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		_, _ = basePool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+ident+" CASCADE")
		t.Fatalf("pgxpool.ParseConfig() error = %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema

	scopedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		_, _ = basePool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+ident+" CASCADE")
		t.Fatalf("pgxpool.NewWithConfig() error = %v", err)
	}
	// Registered after openIntegrationPool's basePool.Close so LIFO cleanup drops schema first.
	t.Cleanup(func() {
		scopedPool.Close()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = basePool.Exec(cleanupCtx, "DROP SCHEMA IF EXISTS "+ident+" CASCADE")
	})

	if err := scopedPool.Ping(ctx); err != nil {
		t.Fatalf("scopedPool.Ping() error = %v", err)
	}
	if err := migrations.Up(ctx, scopedPool); err != nil {
		t.Fatalf("migrations.Up() in isolated schema %s: %v", schema, err)
	}
	return scopedPool
}

type claimFixture struct {
	exhaustedID   string
	reclaimableID string
	dueID         string
	before        map[string]outboxRowSnapshot
}

func seedClaimBatchFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) claimFixture {
	t.Helper()
	var f claimFixture
	f.before = make(map[string]outboxRowSnapshot, 3)

	if err := pool.QueryRow(ctx, `
		INSERT INTO outbox_events (
			event_type, aggregate_type, aggregate_id, idempotency_key, payload,
			status, attempts, max_attempts, next_attempt_at, locked_at, locked_by
		)
		VALUES (
			'test.exhausted', 'test', 'agg-ex', $1, '{"stage":"exhausted"}'::jsonb,
			'processing', 2, 2, now() - interval '5 minutes', now() - interval '2 minutes', 'crashed-exhausted'
		)
		RETURNING id
	`, uniqueKey("ex")).Scan(&f.exhaustedID); err != nil {
		t.Fatalf("seed exhausted row: %v", err)
	}

	if err := pool.QueryRow(ctx, `
		INSERT INTO outbox_events (
			event_type, aggregate_type, aggregate_id, idempotency_key, payload,
			status, attempts, max_attempts, next_attempt_at, locked_at, locked_by
		)
		VALUES (
			'test.reclaim', 'test', 'agg-rec', $1, '{"stage":"reclaim"}'::jsonb,
			'processing', 1, 3, now() - interval '5 minutes', now() - interval '2 minutes', 'crashed-reclaim'
		)
		RETURNING id
	`, uniqueKey("rec")).Scan(&f.reclaimableID); err != nil {
		t.Fatalf("seed reclaimable row: %v", err)
	}

	if err := pool.QueryRow(ctx, `
		INSERT INTO outbox_events (
			event_type, aggregate_type, aggregate_id, idempotency_key, payload,
			status, attempts, max_attempts, next_attempt_at
		)
		VALUES (
			'test.due', 'test', 'agg-due', $1, '{"stage":"due"}'::jsonb,
			'pending', 0, 3, now() - interval '1 second'
		)
		RETURNING id
	`, uniqueKey("due")).Scan(&f.dueID); err != nil {
		t.Fatalf("seed due row: %v", err)
	}

	for _, id := range []string{f.exhaustedID, f.reclaimableID, f.dueID} {
		f.before[id] = loadOutboxSnapshot(t, ctx, pool, id)
	}
	return f
}

func loadOutboxSnapshot(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id string) outboxRowSnapshot {
	t.Helper()
	var s outboxRowSnapshot
	if err := pool.QueryRow(ctx, `
		SELECT status, attempts, locked_at, locked_by, last_error
		FROM outbox_events
		WHERE id = $1
	`, id).Scan(&s.Status, &s.Attempts, &s.LockedAt, &s.LockedBy, &s.LastError); err != nil {
		t.Fatalf("load snapshot for %s: %v", id, err)
	}
	return s
}

func assertSnapshotEqual(t *testing.T, label string, got, want outboxRowSnapshot) {
	t.Helper()
	if got.Status != want.Status || got.Attempts != want.Attempts {
		t.Fatalf("%s status/attempts = (%q, %d), want (%q, %d)", label, got.Status, got.Attempts, want.Status, want.Attempts)
	}
	if (got.LockedAt == nil) != (want.LockedAt == nil) || (got.LockedAt != nil && !got.LockedAt.Equal(*want.LockedAt)) {
		t.Fatalf("%s locked_at = %v, want %v", label, got.LockedAt, want.LockedAt)
	}
	if (got.LockedBy == nil) != (want.LockedBy == nil) || (got.LockedBy != nil && *got.LockedBy != *want.LockedBy) {
		t.Fatalf("%s locked_by = %v, want %v", label, got.LockedBy, want.LockedBy)
	}
	if (got.LastError == nil) != (want.LastError == nil) || (got.LastError != nil && *got.LastError != *want.LastError) {
		t.Fatalf("%s last_error = %v, want %v", label, got.LastError, want.LastError)
	}
}

func TestClaimBatchRollsBackAfterSweep(t *testing.T) {
	t.Parallel()
	pool := openIsolatedOutboxPool(t)
	store := NewStore(pool)
	ctx := context.Background()
	f := seedClaimBatchFixture(t, ctx, pool)

	sentinel := errors.New("failpoint after sweep")
	_, err := store.claimBatch(ctx, "worker-new", 30*time.Second, 10, func(stage claimStage) error {
		if stage == claimAfterSweep {
			return sentinel
		}
		return nil
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("claimBatch() error = %v, want %v", err, sentinel)
	}

	assertSnapshotEqual(t, "exhausted", loadOutboxSnapshot(t, ctx, pool, f.exhaustedID), f.before[f.exhaustedID])
	assertSnapshotEqual(t, "reclaimable", loadOutboxSnapshot(t, ctx, pool, f.reclaimableID), f.before[f.reclaimableID])
	assertSnapshotEqual(t, "due", loadOutboxSnapshot(t, ctx, pool, f.dueID), f.before[f.dueID])
}

func TestClaimBatchRollsBackAfterReclaim(t *testing.T) {
	t.Parallel()
	pool := openIsolatedOutboxPool(t)
	store := NewStore(pool)
	ctx := context.Background()
	f := seedClaimBatchFixture(t, ctx, pool)

	sentinel := errors.New("failpoint after reclaim")
	_, err := store.claimBatch(ctx, "worker-new", 30*time.Second, 10, func(stage claimStage) error {
		if stage == claimAfterReclaim {
			return sentinel
		}
		return nil
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("claimBatch() error = %v, want %v", err, sentinel)
	}

	assertSnapshotEqual(t, "exhausted", loadOutboxSnapshot(t, ctx, pool, f.exhaustedID), f.before[f.exhaustedID])
	assertSnapshotEqual(t, "reclaimable", loadOutboxSnapshot(t, ctx, pool, f.reclaimableID), f.before[f.reclaimableID])
	assertSnapshotEqual(t, "due", loadOutboxSnapshot(t, ctx, pool, f.dueID), f.before[f.dueID])
}

func TestClaimBatchRollsBackAfterClaimDue(t *testing.T) {
	t.Parallel()
	pool := openIsolatedOutboxPool(t)
	store := NewStore(pool)
	ctx := context.Background()
	f := seedClaimBatchFixture(t, ctx, pool)

	sentinel := errors.New("failpoint after claimDue")
	_, err := store.claimBatch(ctx, "worker-new", 30*time.Second, 10, func(stage claimStage) error {
		if stage == claimAfterDue {
			return sentinel
		}
		return nil
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("claimBatch() error = %v, want %v", err, sentinel)
	}

	assertSnapshotEqual(t, "exhausted", loadOutboxSnapshot(t, ctx, pool, f.exhaustedID), f.before[f.exhaustedID])
	assertSnapshotEqual(t, "reclaimable", loadOutboxSnapshot(t, ctx, pool, f.reclaimableID), f.before[f.reclaimableID])
	assertSnapshotEqual(t, "due", loadOutboxSnapshot(t, ctx, pool, f.dueID), f.before[f.dueID])
}

func TestClaimBatchCommitsAllThreeStages(t *testing.T) {
	t.Parallel()
	pool := openIsolatedOutboxPool(t)
	store := NewStore(pool)
	ctx := context.Background()
	f := seedClaimBatchFixture(t, ctx, pool)

	claimed, err := store.ClaimBatch(ctx, "worker-commit", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("ClaimBatch() error = %v", err)
	}
	if len(claimed) != 2 {
		t.Fatalf("ClaimBatch() returned %d events, want 2", len(claimed))
	}
	seen := map[string]bool{}
	for _, ev := range claimed {
		if seen[ev.ID] {
			t.Fatalf("duplicate claimed event %s", ev.ID)
		}
		seen[ev.ID] = true
	}
	if !seen[f.reclaimableID] || !seen[f.dueID] {
		t.Fatalf("claimed IDs = %v, want {%s, %s}", seen, f.reclaimableID, f.dueID)
	}

	ex := loadOutboxSnapshot(t, ctx, pool, f.exhaustedID)
	if ex.Status != StatusDeadLetter || ex.LockedAt != nil || ex.LockedBy != nil || ex.LastError == nil || *ex.LastError == "" {
		t.Fatalf("exhausted after commit = %+v, want dead_letter with cleared lock and non-empty last_error", ex)
	}
	rec := loadOutboxSnapshot(t, ctx, pool, f.reclaimableID)
	if rec.Status != StatusProcessing || rec.Attempts != 2 || rec.LockedBy == nil || *rec.LockedBy != "worker-commit" {
		t.Fatalf("reclaimable after commit = %+v, want processing/attempts=2/worker-commit", rec)
	}
	due := loadOutboxSnapshot(t, ctx, pool, f.dueID)
	if due.Status != StatusProcessing || due.Attempts != 1 || due.LockedBy == nil || *due.LockedBy != "worker-commit" {
		t.Fatalf("due after commit = %+v, want processing/attempts=1/worker-commit", due)
	}
}

func TestSweepExhaustedRollbackAndCommit(t *testing.T) {
	t.Parallel()
	pool := openIsolatedOutboxPool(t)
	store := NewStore(pool)
	ctx := context.Background()

	var id string
	if err := pool.QueryRow(ctx, `
		INSERT INTO outbox_events (
			event_type, aggregate_type, aggregate_id, idempotency_key, payload,
			status, attempts, max_attempts, next_attempt_at, locked_at, locked_by
		)
		VALUES (
			'test.sweep.tx', 'test', 'agg-sweep-tx', $1, '{"ok":true}'::jsonb,
			'processing', 1, 1, now() - interval '5 minutes', now() - interval '10 minutes', 'crashed-worker'
		)
		RETURNING id
	`, uniqueKey("sweep-tx")).Scan(&id); err != nil {
		t.Fatalf("seed sweep row: %v", err)
	}
	before := loadOutboxSnapshot(t, ctx, pool, id)

	sentinel := errors.New("failpoint before sweep commit")
	_, err := store.sweepExhausted(ctx, time.Now().UTC().Add(-time.Minute), 10, func() error {
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("sweepExhausted() error = %v, want %v", err, sentinel)
	}
	assertSnapshotEqual(t, "sweep rolled back", loadOutboxSnapshot(t, ctx, pool, id), before)

	count, err := store.SweepExhausted(ctx, time.Now().UTC().Add(-time.Minute), 10)
	if err != nil || count != 1 {
		t.Fatalf("SweepExhausted() = (%d, %v), want (1, nil)", count, err)
	}
	after := loadOutboxSnapshot(t, ctx, pool, id)
	if after.Status != StatusDeadLetter || after.LockedAt != nil || after.LockedBy != nil || after.LastError == nil || *after.LastError == "" {
		t.Fatalf("sweep after commit = %+v, want dead_letter with cleared lock and non-empty last_error", after)
	}
}

func TestEnqueueMultiWriteRollbackOnConflictAndSQLFailure(t *testing.T) {
	t.Parallel()
	pool := openIsolatedOutboxPool(t)
	store := NewStore(pool)
	ctx := context.Background()

	// Seed an existing row to trigger ErrIdempotencyConflict inside a later tx.
	existingKey := uniqueKey("existing")
	seedTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("seed Begin() error = %v", err)
	}
	if _, _, err := store.Enqueue(ctx, seedTx, NewEvent{
		EventType:      "test.seed",
		AggregateType:  "test",
		AggregateID:    "agg-seed",
		IdempotencyKey: existingKey,
		Payload:        json.RawMessage(`{"v":1}`),
	}); err != nil {
		_ = seedTx.Rollback(ctx)
		t.Fatalf("seed Enqueue() error = %v", err)
	}
	if err := seedTx.Commit(ctx); err != nil {
		t.Fatalf("seed Commit() error = %v", err)
	}

	t.Run("rollback after ErrIdempotencyConflict drops earlier enqueue", func(t *testing.T) {
		keyA := uniqueKey("conflict-a")
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("Begin() error = %v", err)
		}
		if _, inserted, err := store.Enqueue(ctx, tx, NewEvent{
			EventType:      "test.a",
			AggregateType:  "test",
			AggregateID:    "agg-a",
			IdempotencyKey: keyA,
			Payload:        json.RawMessage(`{"a":1}`),
		}); err != nil || !inserted {
			_ = tx.Rollback(ctx)
			t.Fatalf("Enqueue(A) = (%v, %v), want (true, nil)", inserted, err)
		}
		if _, _, err := store.Enqueue(ctx, tx, NewEvent{
			EventType:      "test.seed",
			AggregateType:  "test",
			AggregateID:    "agg-seed",
			IdempotencyKey: existingKey,
			Payload:        json.RawMessage(`{"v":2}`),
		}); !errors.Is(err, ErrIdempotencyConflict) {
			_ = tx.Rollback(ctx)
			t.Fatalf("Enqueue(conflict) error = %v, want ErrIdempotencyConflict", err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatalf("Rollback() error = %v", err)
		}

		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE idempotency_key = $1`, keyA).Scan(&count); err != nil {
			t.Fatalf("count keyA: %v", err)
		}
		if count != 0 {
			t.Fatalf("expected keyA rolled back, got count=%d", count)
		}
	})

	t.Run("rollback after SQL check constraint error drops earlier enqueue", func(t *testing.T) {
		keyA := uniqueKey("check-a")
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("Begin() error = %v", err)
		}
		idA, inserted, err := store.Enqueue(ctx, tx, NewEvent{
			EventType:      "test.a",
			AggregateType:  "test",
			AggregateID:    "agg-a",
			IdempotencyKey: keyA,
			Payload:        json.RawMessage(`{"a":1}`),
		})
		if err != nil || !inserted {
			_ = tx.Rollback(ctx)
			t.Fatalf("Enqueue(A) = (%v, %v), want (true, nil)", inserted, err)
		}
		if _, err := tx.Exec(ctx, `UPDATE outbox_events SET status = 'bogus' WHERE id = $1`, idA); err == nil {
			_ = tx.Rollback(ctx)
			t.Fatal("expected CHECK constraint failure for invalid status")
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatalf("Rollback() error = %v", err)
		}

		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE idempotency_key = $1`, keyA).Scan(&count); err != nil {
			t.Fatalf("count keyA: %v", err)
		}
		if count != 0 {
			t.Fatalf("expected keyA rolled back after constraint error, got count=%d", count)
		}
	})

	t.Run("commit persists multiple enqueued events atomically", func(t *testing.T) {
		keyA := uniqueKey("commit-a")
		keyB := uniqueKey("commit-b")
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("Begin() error = %v", err)
		}
		for _, k := range []string{keyA, keyB} {
			if _, inserted, err := store.Enqueue(ctx, tx, NewEvent{
				EventType:      "test.commit",
				AggregateType:  "test",
				AggregateID:    "agg-commit",
				IdempotencyKey: k,
				Payload:        json.RawMessage(`{"ok":true}`),
			}); err != nil || !inserted {
				_ = tx.Rollback(ctx)
				t.Fatalf("Enqueue(%s) = (%v, %v), want (true, nil)", k, inserted, err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("Commit() error = %v", err)
		}

		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE idempotency_key IN ($1, $2) AND status = 'pending'`, keyA, keyB).Scan(&count); err != nil {
			t.Fatalf("count committed rows: %v", err)
		}
		if count != 2 {
			t.Fatalf("expected 2 committed pending rows, got %d", count)
		}
	})
}

func TestTraceContextPersistenceAndConstraints(t *testing.T) {
	pool := openIntegrationPool(t)
	store := NewStore(pool)
	ctx := context.Background()

	const (
		validTP1 = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
		validTP2 = "00-11111111111111111111111111111111-2222222222222222-01"
		validTS  = "vendor=value1"
	)

	idemKey := uniqueKey("trace-persist")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin() error = %v", err)
	}
	id, inserted, err := store.Enqueue(ctx, tx, NewEvent{
		EventType:      "test.trace",
		AggregateType:  "test",
		AggregateID:    "agg-trace",
		IdempotencyKey: idemKey,
		Payload:        json.RawMessage(`{"k":"v"}`),
		Traceparent:    validTP1,
		Tracestate:     validTS,
	})
	if err != nil || !inserted {
		t.Fatalf("Enqueue() = (%q, %v, %v), want inserted=true", id, inserted, err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM outbox_events WHERE id = $1`, id)
	})

	// Retry with a different traceparent must NOT cause ErrIdempotencyConflict.
	id2, inserted2, err := store.Enqueue(ctx, tx, NewEvent{
		EventType:      "test.trace",
		AggregateType:  "test",
		AggregateID:    "agg-trace",
		IdempotencyKey: idemKey,
		Payload:        json.RawMessage(`{"k":"v"}`),
		Traceparent:    validTP2,
	})
	if err != nil || inserted2 || id2 != id {
		t.Fatalf("retry Enqueue() = (%q, %v, %v), want (%q, false, nil)", id2, inserted2, err, id)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}

	batch, err := store.ClaimBatch(ctx, "worker-trace", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("ClaimBatch() error = %v", err)
	}
	var claimed *Event
	for i := range batch {
		if batch[i].ID == id {
			claimed = &batch[i]
			break
		}
	}
	if claimed == nil {
		t.Fatalf("expected event %s to be claimed", id)
	}
	if claimed.Traceparent != validTP1 || claimed.Tracestate != validTS {
		t.Fatalf("claimed trace = %q / %q, want %q / %q", claimed.Traceparent, claimed.Tracestate, validTP1, validTS)
	}
	_ = store.Ack(ctx, *claimed)

	// Invalid traceparent passed to Enqueue is dropped safely and persisted as NULL.
	tx2, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin() 2 error = %v", err)
	}
	badID, _, err := store.Enqueue(ctx, tx2, NewEvent{
		EventType:      "test.trace.bad",
		AggregateType:  "test",
		AggregateID:    "agg-trace-bad",
		IdempotencyKey: uniqueKey("trace-bad"),
		Payload:        json.RawMessage(`{}`),
		Traceparent:    "malformed",
		Tracestate:     validTS,
	})
	if err != nil {
		t.Fatalf("Enqueue() invalid trace should not fail: %v", err)
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("Commit() 2 error = %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM outbox_events WHERE id = $1`, badID)
	})
	var storedTP, storedTS *string
	if err := pool.QueryRow(ctx, `SELECT traceparent, tracestate FROM outbox_events WHERE id = $1`, badID).Scan(&storedTP, &storedTS); err != nil {
		t.Fatalf("query stored trace error = %v", err)
	}
	if storedTP != nil || storedTS != nil {
		t.Fatalf("expected NULL trace columns for invalid input, got %v / %v", storedTP, storedTS)
	}

	// Database CHECK constraint rejects malformed traceparent on direct SQL insert.
	_, err = pool.Exec(ctx, `
		INSERT INTO outbox_events (event_type, aggregate_type, aggregate_id, idempotency_key, payload, traceparent)
		VALUES ('test.bad', 'test', 'agg', $1, '{}'::jsonb, '00-00000000000000000000000000000000-00f067aa0ba902b7-01')
	`, uniqueKey("sql-check"))
	if err == nil {
		t.Fatal("expected CHECK constraint error for zero trace ID")
	}
}
