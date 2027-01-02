package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Raizeo/AccordRail/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func waitForListenerPID(t *testing.T, ctx context.Context, pool *pgxpool.Pool, excludePID int32) int32 {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var pid int32
		err := pool.QueryRow(ctx, `
			SELECT pid
			FROM pg_stat_activity
			WHERE datname = current_database()
			  AND state = 'idle'
			  AND pid <> pg_backend_pid()
			  AND pid <> $1
			  AND query ILIKE 'LISTEN%accordrail_outbox%'
			ORDER BY backend_start DESC
			LIMIT 1
		`, excludePID).Scan(&pid)
		if err == nil {
			return pid
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("query pg_stat_activity error = %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for active LISTEN %s session (excludePID=%d)", DefaultNotifyChannel, excludePID)
	return 0
}

func enqueueAndCommit(t *testing.T, ctx context.Context, pool *pgxpool.Pool, store *Store, eventType, aggID, key string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin() error = %v", err)
	}
	if _, _, err := store.Enqueue(ctx, tx, NewEvent{
		EventType:      eventType,
		AggregateType:  "test",
		AggregateID:    aggID,
		IdempotencyKey: key,
		Payload:        json.RawMessage(`{"ok":true}`),
	}); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("Enqueue() error = %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
}

func TestOutboxNotifyTriggerPayloadAndCommitSemantics(t *testing.T) {
	pool := openIsolatedOutboxPool(t)
	store := NewStore(pool)
	ctx := context.Background()

	connCfg := pool.Config().ConnConfig.Copy()
	listenerConn, err := pgx.ConnectConfig(ctx, connCfg)
	if err != nil {
		t.Fatalf("pgx.ConnectConfig() error = %v", err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = listenerConn.Close(closeCtx)
	})

	if _, err := listenerConn.Exec(ctx, "LISTEN "+pgx.Identifier{DefaultNotifyChannel}.Sanitize()); err != nil {
		t.Fatalf("LISTEN error = %v", err)
	}

	// 1. Rolled-back insert must NOT emit a notification.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin() rollback tx error = %v", err)
	}
	if _, _, err := store.Enqueue(ctx, tx, NewEvent{
		EventType:      "test.notify.rollback",
		AggregateType:  "test",
		AggregateID:    "agg-rb",
		IdempotencyKey: uniqueKey("notify-rb"),
		Payload:        json.RawMessage(`{"secret":"must-not-leak"}`),
	}); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("Enqueue() rollback error = %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("Rollback() error = %v", err)
	}

	waitCtx, cancelWait := context.WithTimeout(ctx, 200*time.Millisecond)
	n, err := listenerConn.WaitForNotification(waitCtx)
	cancelWait()
	if err == nil {
		t.Fatalf("unexpected notification after rollback: channel=%q payload=%q", n.Channel, n.Payload)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitForNotification() rollback wait error = %v, want DeadlineExceeded", err)
	}

	// 2. Committed insert emits empty-payload notification on accordrail_outbox.
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin() commit tx error = %v", err)
	}
	if _, _, err := store.Enqueue(ctx, tx, NewEvent{
		EventType:      "test.notify.commit",
		AggregateType:  "test",
		AggregateID:    "agg-ok",
		IdempotencyKey: uniqueKey("notify-ok"),
		Payload:        json.RawMessage(`{"tenant_id":"tenant-123","amount":"100.00"}`),
	}); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("Enqueue() commit error = %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}

	waitCtx, cancelWait = context.WithTimeout(ctx, 2*time.Second)
	n, err = listenerConn.WaitForNotification(waitCtx)
	cancelWait()
	if err != nil {
		t.Fatalf("WaitForNotification() after commit error = %v", err)
	}
	if n.Channel != DefaultNotifyChannel {
		t.Fatalf("notification channel = %q, want %q", n.Channel, DefaultNotifyChannel)
	}
	if n.Payload != "" {
		t.Fatalf("notification payload = %q, want empty string", n.Payload)
	}
}

func TestOutboxNotifyMigrationDownDropsTriggerAndFunction(t *testing.T) {
	pool := openIsolatedOutboxPool(t)
	ctx := context.Background()

	var schema string
	if err := pool.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatalf("current_schema() error = %v", err)
	}

	var triggerCount, fnCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_trigger t
		JOIN pg_class c ON c.oid = t.tgrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = 'outbox_events' AND t.tgname = 'trg_outbox_events_notify'
	`, schema).Scan(&triggerCount); err != nil {
		t.Fatalf("query trigger count error = %v", err)
	}
	if triggerCount != 1 {
		t.Fatalf("expected trigger trg_outbox_events_notify to exist after Up, got count=%d", triggerCount)
	}

	// Roll back through later migrations before checking the notification rollback.
	const target = "0005_outbox_notify.up.sql"
	var applied bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM accordrail_schema_migrations WHERE version = $1)`, target).Scan(&applied); err != nil || !applied {
		t.Fatalf("target migration %s not applied: %v", target, err)
	}
	for {
		var latest string
		if err := pool.QueryRow(ctx, `SELECT version FROM accordrail_schema_migrations ORDER BY version DESC LIMIT 1`).Scan(&latest); err != nil {
			t.Fatalf("read latest migration: %v", err)
		}
		if err := migrations.Down(ctx, pool); err != nil {
			t.Fatalf("migrations.Down() error = %v", err)
		}
		if latest == target {
			break
		}
	}

	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_trigger t
		JOIN pg_class c ON c.oid = t.tgrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = 'outbox_events' AND t.tgname = 'trg_outbox_events_notify'
	`, schema).Scan(&triggerCount); err != nil {
		t.Fatalf("query trigger count after down error = %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = $1 AND p.proname = 'notify_outbox_event'
	`, schema).Scan(&fnCount); err != nil {
		t.Fatalf("query function count after down error = %v", err)
	}
	if triggerCount != 0 || fnCount != 0 {
		t.Fatalf("expected trigger and function dropped after Down, got trigger=%d fn=%d", triggerCount, fnCount)
	}
}

func TestWorkerNotifyWakesImmediatelyOnCommit(t *testing.T) {
	pool := openIsolatedOutboxPool(t)
	store := NewStore(pool)
	reg := NewRegistry()
	ctx := context.Background()

	processed := make(chan string, 1)
	if err := reg.Register("test.notify.worker", HandlerFunc(func(ctx context.Context, event Event) error {
		processed <- event.IdempotencyKey
		return nil
	})); err != nil {
		t.Fatalf("Register() error = %v", err)
	}

	cfg := DefaultConfig()
	cfg.WorkerID = "worker-notify-int"
	cfg.PollInterval = 10 * time.Second
	cfg.LeaseDuration = 5 * time.Second
	cfg.HandlerTimeout = 2 * time.Second
	cfg.ShutdownGrace = 2 * time.Second
	cfg.NotifyEnabled = true
	cfg.NotifyReconnectBase = 25 * time.Millisecond
	cfg.NotifyReconnectMax = 100 * time.Millisecond

	w, err := NewWorker(store, reg, nil, cfg)
	if err != nil {
		t.Fatalf("NewWorker() error = %v", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- w.Run(runCtx) }()

	// Wait deterministically for the dedicated LISTEN connection to become active.
	waitForListenerPID(t, ctx, pool, 0)
	// Let the reconnect catch-up claim complete against the empty table so the
	// next commit proves live NOTIFY wake-up rather than reconnect catch-up.
	time.Sleep(50 * time.Millisecond)

	idemKey := uniqueKey("notify-worker")
	start := time.Now()
	enqueueAndCommit(t, ctx, pool, store, "test.notify.worker", "agg-w", idemKey)

	select {
	case got := <-processed:
		if got != idemKey {
			cancel()
			t.Fatalf("processed key = %q, want %q", got, idemKey)
		}
		if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
			cancel()
			t.Fatalf("worker wake-up took %v; expected < 500ms (PollInterval=10s)", elapsed)
		}
	case <-time.After(500 * time.Millisecond):
		cancel()
		t.Fatal("worker did not wake up via LISTEN/NOTIFY within 500ms (PollInterval=10s)")
	}

	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run() did not exit cleanly after cancel")
	}
}

func TestWorkerNotifyReconnectsAfterBackendKill(t *testing.T) {
	pool := openIsolatedOutboxPool(t)
	store := NewStore(pool)
	reg := NewRegistry()
	ctx := context.Background()

	processed := make(chan string, 4)
	if err := reg.Register("test.notify.reconnect", HandlerFunc(func(ctx context.Context, event Event) error {
		processed <- event.IdempotencyKey
		return nil
	})); err != nil {
		t.Fatalf("Register() error = %v", err)
	}

	cfg := DefaultConfig()
	cfg.WorkerID = "worker-notify-reconnect"
	cfg.PollInterval = 10 * time.Second
	cfg.LeaseDuration = 5 * time.Second
	cfg.HandlerTimeout = 2 * time.Second
	cfg.ShutdownGrace = 2 * time.Second
	cfg.NotifyEnabled = true
	cfg.NotifyReconnectBase = 25 * time.Millisecond
	cfg.NotifyReconnectMax = 100 * time.Millisecond

	w, err := NewWorker(store, reg, nil, cfg)
	if err != nil {
		t.Fatalf("NewWorker() error = %v", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- w.Run(runCtx) }()

	// 1. Confirm initial LISTEN session and low-latency wake-up.
	pid1 := waitForListenerPID(t, ctx, pool, 0)
	time.Sleep(50 * time.Millisecond)

	key1 := uniqueKey("notify-before-kill")
	start1 := time.Now()
	enqueueAndCommit(t, ctx, pool, store, "test.notify.reconnect", "agg-r1", key1)
	select {
	case got := <-processed:
		if got != key1 {
			cancel()
			t.Fatalf("first processed key = %q, want %q", got, key1)
		}
		if elapsed := time.Since(start1); elapsed >= 500*time.Millisecond {
			cancel()
			t.Fatalf("first wake-up took %v; expected < 500ms", elapsed)
		}
	case <-time.After(500 * time.Millisecond):
		cancel()
		t.Fatal("initial LISTEN/NOTIFY wake-up exceeded 500ms")
	}

	// 2. Kill the listener's PostgreSQL backend and confirm automatic reconnect on a new PID.
	var terminated bool
	if err := pool.QueryRow(ctx, `SELECT pg_terminate_backend($1)`, pid1).Scan(&terminated); err != nil {
		cancel()
		t.Fatalf("pg_terminate_backend(%d) error = %v", pid1, err)
	}
	if !terminated {
		cancel()
		t.Fatalf("expected pg_terminate_backend(%d) to return true", pid1)
	}

	pid2 := waitForListenerPID(t, ctx, pool, pid1)
	if pid2 == pid1 {
		cancel()
		t.Fatalf("expected new listener backend PID after terminate, still %d", pid2)
	}
	// Let the reconnect catch-up claim complete before testing live wake-up on pid2.
	time.Sleep(50 * time.Millisecond)

	// 3. Confirm low-latency LISTEN/NOTIFY wake-ups resumed after reconnect (PollInterval=10s).
	key2 := uniqueKey("notify-after-kill")
	start2 := time.Now()
	enqueueAndCommit(t, ctx, pool, store, "test.notify.reconnect", "agg-r2", key2)
	select {
	case got := <-processed:
		if got != key2 {
			cancel()
			t.Fatalf("second processed key = %q, want %q", got, key2)
		}
		if elapsed := time.Since(start2); elapsed >= 500*time.Millisecond {
			cancel()
			t.Fatalf("post-reconnect wake-up took %v; expected < 500ms (PollInterval=10s)", elapsed)
		}
	case <-time.After(500 * time.Millisecond):
		cancel()
		t.Fatal("worker did not resume LISTEN/NOTIFY wake-ups within 500ms after reconnect")
	}

	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run() did not exit cleanly after cancel")
	}
}

func TestWorkerNotifyFallsBackToPollingOnPostgresError(t *testing.T) {
	pool := openIsolatedOutboxPool(t)
	store := NewStore(pool)
	reg := NewRegistry()
	ctx := context.Background()

	processed := make(chan string, 1)
	if err := reg.Register("test.notify.fallback", HandlerFunc(func(ctx context.Context, event Event) error {
		processed <- event.IdempotencyKey
		return nil
	})); err != nil {
		t.Fatalf("Register() error = %v", err)
	}

	cfg := DefaultConfig()
	cfg.WorkerID = "worker-notify-fallback"
	cfg.PollInterval = 50 * time.Millisecond
	cfg.LeaseDuration = 5 * time.Second
	cfg.HandlerTimeout = 2 * time.Second
	cfg.ShutdownGrace = 2 * time.Second
	cfg.NotifyEnabled = true
	cfg.NotifyReconnectBase = 50 * time.Millisecond
	cfg.NotifyReconnectMax = 100 * time.Millisecond

	failConnect := func(context.Context) (notifyConn, error) {
		return nil, errors.New("simulated listener connect failure")
	}
	w, err := newWorkerWithNotify(store, reg, nil, cfg, failConnect)
	if err != nil {
		t.Fatalf("newWorkerWithNotify() error = %v", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- w.Run(runCtx) }()

	idemKey := uniqueKey("notify-fallback")
	tx, err := pool.Begin(ctx)
	if err != nil {
		cancel()
		t.Fatalf("Begin() error = %v", err)
	}
	if _, _, err := store.Enqueue(ctx, tx, NewEvent{
		EventType:      "test.notify.fallback",
		AggregateType:  "test",
		AggregateID:    "agg-fb",
		IdempotencyKey: idemKey,
		Payload:        json.RawMessage(`{"fallback":true}`),
	}); err != nil {
		_ = tx.Rollback(ctx)
		cancel()
		t.Fatalf("Enqueue() error = %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		cancel()
		t.Fatalf("Commit() error = %v", err)
	}

	select {
	case got := <-processed:
		if got != idemKey {
			cancel()
			t.Fatalf("processed key = %q, want %q", got, idemKey)
		}
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("worker did not process event via polling fallback")
	}

	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() error = %v", err)
	}
}
