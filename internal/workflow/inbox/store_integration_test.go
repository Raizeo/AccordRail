package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Raizeo/AccordRail/internal/events"
	"github.com/Raizeo/AccordRail/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func openIntegrationPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("DATABASE_URL is not set in CI; PostgreSQL inbox integration tests must not be skipped")
		}
		t.Skip("DATABASE_URL is not set; skipping PostgreSQL inbox integration tests")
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

func uniqueID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

func TestRecordDuplicateAndSeparateConsumers(t *testing.T) {
	pool := openIntegrationPool(t)
	store := NewStore(pool)
	ctx := context.Background()

	consumerA := uniqueID("consumer-a")
	consumerB := uniqueID("consumer-b")
	eventID := uniqueID("evt")
	orgID := "11111111-1111-1111-1111-111111111111"

	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM consumer_inbox WHERE event_id = $1`, eventID)
	})

	// 1. First delivery for consumerA is accepted.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin() error = %v", err)
	}
	first, err := store.Record(ctx, tx, Entry{
		ConsumerID:     consumerA,
		EventID:        eventID,
		EventType:      "invoice.created",
		OrganizationID: &orgID,
		Retention:      time.Hour,
	})
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("first Record() error = %v", err)
	}
	if first.Status != StatusAccepted || first.IsDuplicate() {
		_ = tx.Rollback(ctx)
		t.Fatalf("first Result = %+v, want StatusAccepted", first)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}

	// 2. Duplicate delivery for consumerA returns a stable StatusDuplicate result.
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin() error = %v", err)
	}
	dup, err := store.Record(ctx, tx, Entry{
		ConsumerID:     consumerA,
		EventID:        eventID,
		EventType:      "invoice.created",
		OrganizationID: &orgID,
		Retention:      24 * time.Hour,
	})
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("duplicate Record() error = %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	if dup.Status != StatusDuplicate || !dup.IsDuplicate() {
		t.Fatalf("duplicate Result = %+v, want StatusDuplicate", dup)
	}
	if !dup.ProcessedAt.Equal(first.ProcessedAt) || !dup.ExpiresAt.Equal(first.ExpiresAt) {
		t.Fatalf("duplicate timestamps (%v, %v) != first (%v, %v)", dup.ProcessedAt, dup.ExpiresAt, first.ProcessedAt, first.ExpiresAt)
	}
	if dup.OrganizationID == nil || *dup.OrganizationID != orgID {
		t.Fatalf("duplicate OrganizationID = %v, want %q", dup.OrganizationID, orgID)
	}

	// 3. Different consumer can independently process the same event.
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin() error = %v", err)
	}
	other, err := store.RecordEnvelope(ctx, tx, consumerB, events.Envelope{
		SchemaVersion:  events.SchemaVersionV1,
		EventID:        eventID,
		EventType:      "invoice.created",
		AggregateType:  "invoice",
		AggregateID:    "inv-1",
		OrganizationID: &orgID,
		OccurredAt:     time.Now().UTC(),
		Payload:        json.RawMessage(`{"amount_minor":500,"secret":"never-persisted"}`),
	}, time.Hour)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("RecordEnvelope() error = %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	if other.Status != StatusAccepted || other.IsDuplicate() {
		t.Fatalf("consumerB Result = %+v, want StatusAccepted", other)
	}
}

func TestRecordConcurrentDuplicateDeliveries(t *testing.T) {
	pool := openIntegrationPool(t)
	store := NewStore(pool)
	ctx := context.Background()

	consumerID := uniqueID("concurrent-consumer")
	eventID := uniqueID("concurrent-evt")

	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM consumer_inbox WHERE consumer_id = $1 AND event_id = $2`, consumerID, eventID)
	})

	const workers = 8
	start := make(chan struct{})
	results := make(chan Result, workers)
	errs := make(chan error, workers)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start

			tx, err := pool.Begin(ctx)
			if err != nil {
				errs <- err
				return
			}
			res, err := store.Record(ctx, tx, Entry{
				ConsumerID: consumerID,
				EventID:    eventID,
				EventType:  "agreement.signed",
			})
			if err != nil {
				_ = tx.Rollback(ctx)
				errs <- err
				return
			}
			if err := tx.Commit(ctx); err != nil {
				errs <- err
				return
			}
			results <- res
		}()
	}

	close(start)
	wg.Wait()
	close(results)
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent Record() error = %v", err)
	}

	var acceptedCount, duplicateCount int
	for res := range results {
		switch res.Status {
		case StatusAccepted:
			acceptedCount++
		case StatusDuplicate:
			duplicateCount++
		default:
			t.Fatalf("unexpected status %q", res.Status)
		}
	}

	if acceptedCount != 1 || duplicateCount != workers-1 {
		t.Fatalf("concurrent outcomes: accepted=%d duplicate=%d, want accepted=1 duplicate=%d", acceptedCount, duplicateCount, workers-1)
	}
}

func TestRecordAndSideEffectAtomicityAndRollback(t *testing.T) {
	pool := openIntegrationPool(t)
	store := NewStore(pool)
	ctx := context.Background()

	// Create a temporary table for a sample local consumer side effect.
	sideEffectTable := fmt.Sprintf("inbox_side_effect_test_%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s (event_id text PRIMARY KEY, applied_count integer NOT NULL)`, pgx.Identifier{sideEffectTable}.Sanitize())); err != nil {
		t.Fatalf("create side-effect table: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), fmt.Sprintf(`DROP TABLE IF EXISTS %s`, pgx.Identifier{sideEffectTable}.Sanitize()))
	})

	consumerID := uniqueID("atomic-consumer")
	eventID := uniqueID("atomic-evt")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM consumer_inbox WHERE consumer_id = $1 AND event_id = $2`, consumerID, eventID)
	})

	apply := func(shouldFail bool) (Result, error) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return Result{}, err
		}
		res, err := store.Record(ctx, tx, Entry{
			ConsumerID: consumerID,
			EventID:    eventID,
			EventType:  "obligation.fulfilled",
		})
		if err != nil {
			_ = tx.Rollback(ctx)
			return Result{}, err
		}
		if res.Status == StatusAccepted {
			_, err = tx.Exec(
				ctx,
				fmt.Sprintf(`INSERT INTO %s (event_id, applied_count) VALUES ($1, 1) ON CONFLICT (event_id) DO UPDATE SET applied_count = %s.applied_count + 1`,
					pgx.Identifier{sideEffectTable}.Sanitize(),
					pgx.Identifier{sideEffectTable}.Sanitize(),
				),
				eventID,
			)
			if err != nil {
				_ = tx.Rollback(ctx)
				return Result{}, err
			}
		}
		if shouldFail {
			_ = tx.Rollback(ctx)
			return res, nil
		}
		if err := tx.Commit(ctx); err != nil {
			return Result{}, err
		}
		return res, nil
	}

	// 1. Rolled back transaction leaves neither inbox marker nor local mutation.
	if _, err := apply(true); err != nil {
		t.Fatalf("apply(rollback) error = %v", err)
	}
	var markerCount, effectCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM consumer_inbox WHERE consumer_id = $1 AND event_id = $2`, consumerID, eventID).Scan(&markerCount); err != nil {
		t.Fatalf("count inbox error = %v", err)
	}
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %s WHERE event_id = $1`, pgx.Identifier{sideEffectTable}.Sanitize()), eventID).Scan(&effectCount); err != nil {
		t.Fatalf("count side effect error = %v", err)
	}
	if markerCount != 0 || effectCount != 0 {
		t.Fatalf("after rollback: markerCount=%d effectCount=%d, want 0, 0", markerCount, effectCount)
	}

	// 2. Retried delivery after rollback commits both marker and side effect together.
	res1, err := apply(false)
	if err != nil {
		t.Fatalf("apply(commit) error = %v", err)
	}
	if res1.Status != StatusAccepted {
		t.Fatalf("retried delivery status = %q, want %q", res1.Status, StatusAccepted)
	}

	// 3. Duplicate delivery skips side effect; applied_count stays 1.
	res2, err := apply(false)
	if err != nil {
		t.Fatalf("apply(duplicate) error = %v", err)
	}
	if res2.Status != StatusDuplicate {
		t.Fatalf("duplicate delivery status = %q, want %q", res2.Status, StatusDuplicate)
	}

	var appliedCount int
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT applied_count FROM %s WHERE event_id = $1`, pgx.Identifier{sideEffectTable}.Sanitize()), eventID).Scan(&appliedCount); err != nil {
		t.Fatalf("select applied_count error = %v", err)
	}
	if appliedCount != 1 {
		t.Fatalf("applied_count = %d, want 1", appliedCount)
	}
}

func TestRecordRejectsMalformedIdentifiersInTx(t *testing.T) {
	pool := openIntegrationPool(t)
	store := NewStore(pool)
	ctx := context.Background()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin() error = %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	_, err = store.Record(ctx, tx, Entry{
		ConsumerID: "bad consumer",
		EventID:    "evt-1",
	})
	if !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("Record(malformed consumer_id) error = %v, want ErrInvalidEntry", err)
	}

	badOrg := "not-a-uuid"
	_, err = store.Record(ctx, tx, Entry{
		ConsumerID:     "consumer-1",
		EventID:        "evt-1",
		OrganizationID: &badOrg,
	})
	if !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("Record(malformed organization_id) error = %v, want ErrInvalidEntry", err)
	}
}

func TestMigrationRollbackRemovesConsumerInbox(t *testing.T) {
	basePool := openIntegrationPool(t)
	dsn := os.Getenv("DATABASE_URL")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	schema := fmt.Sprintf("test_inbox_mig_%d", time.Now().UnixNano())
	ident := pgx.Identifier{schema}.Sanitize()
	if _, err := basePool.Exec(ctx, "CREATE SCHEMA "+ident); err != nil {
		t.Fatalf("create isolated schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = basePool.Exec(cleanupCtx, "DROP SCHEMA IF EXISTS "+ident+" CASCADE")
	})

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("pgxpool.ParseConfig() error = %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema

	scopedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("pgxpool.NewWithConfig() error = %v", err)
	}
	defer scopedPool.Close()

	if err := migrations.Up(ctx, scopedPool); err != nil {
		t.Fatalf("migrations.Up() error = %v", err)
	}

	var exists bool
	if err := scopedPool.QueryRow(ctx, `SELECT to_regclass('consumer_inbox') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatalf("to_regclass(consumer_inbox) error = %v", err)
	}
	if !exists {
		t.Fatal("expected consumer_inbox to exist after migrations.Up()")
	}

	// Later migrations may have been added since the inbox migration.
	// Roll back in ledger order until the migration under test is removed.
	const target = "0006_consumer_inbox.up.sql"
	var applied bool
	if err := scopedPool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM accordrail_schema_migrations WHERE version = $1)`, target).Scan(&applied); err != nil || !applied {
		t.Fatalf("target migration %s not applied: %v", target, err)
	}
	for {
		var latest string
		if err := scopedPool.QueryRow(ctx, `SELECT version FROM accordrail_schema_migrations ORDER BY version DESC LIMIT 1`).Scan(&latest); err != nil {
			t.Fatalf("read latest migration: %v", err)
		}
		if err := migrations.Down(ctx, scopedPool); err != nil {
			t.Fatalf("migrations.Down() error = %v", err)
		}
		if latest == target {
			break
		}
	}

	if err := scopedPool.QueryRow(ctx, `SELECT to_regclass('consumer_inbox') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatalf("to_regclass(consumer_inbox) after Down error = %v", err)
	}
	if exists {
		t.Fatal("expected consumer_inbox to be removed after migrations.Down()")
	}
}
