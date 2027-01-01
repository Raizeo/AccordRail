package outbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Status represents the lifecycle state of an outbox event.
type Status string

const (
	StatusPending    Status = "pending"
	StatusProcessing Status = "processing"
	StatusSucceeded  Status = "succeeded"
	StatusFailed     Status = "failed"
	StatusDeadLetter Status = "dead_letter"
)

// NewEvent defines an event to be enqueued inside an existing database transaction.
type NewEvent struct {
	OrganizationID *string
	EventType      string
	AggregateType  string
	AggregateID    string
	IdempotencyKey string
	Payload        json.RawMessage
	MaxAttempts    int
}

// Event represents a persisted outbox event row.
type Event struct {
	ID             string
	OrganizationID *string
	EventType      string
	AggregateType  string
	AggregateID    string
	IdempotencyKey string
	Payload        json.RawMessage
	Status         Status
	Attempts       int
	MaxAttempts    int
	NextAttemptAt  time.Time
	LockedAt       *time.Time
	LockedBy       *string
	LastError      *string
	CreatedAt      time.Time
	ProcessedAt    *time.Time
}

// Store performs transactional outbox persistence and durable lease operations.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store backed by the provided PostgreSQL connection pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

func validateNewEvent(event NewEvent) error {
	if strings.TrimSpace(event.EventType) == "" {
		return fmt.Errorf("%w: event_type is required", ErrInvalidEvent)
	}
	if strings.TrimSpace(event.AggregateType) == "" {
		return fmt.Errorf("%w: aggregate_type is required", ErrInvalidEvent)
	}
	if strings.TrimSpace(event.AggregateID) == "" {
		return fmt.Errorf("%w: aggregate_id is required", ErrInvalidEvent)
	}
	if strings.TrimSpace(event.IdempotencyKey) == "" {
		return fmt.Errorf("%w: idempotency_key is required", ErrInvalidEvent)
	}
	if event.OrganizationID != nil && strings.TrimSpace(*event.OrganizationID) == "" {
		return fmt.Errorf("%w: organization_id cannot be empty string", ErrInvalidEvent)
	}
	trimmed := bytes.TrimSpace(event.Payload)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return fmt.Errorf("%w: payload must be a valid JSON object", ErrInvalidEvent)
	}
	if event.MaxAttempts < 0 {
		return fmt.Errorf("%w: max_attempts cannot be negative", ErrInvalidEvent)
	}
	return nil
}

// Enqueue inserts an outbox event within the caller's transaction so domain state
// and event creation commit or roll back atomically.
//
// Idempotency keys are scoped to the event's organization, with a separate
// global scope for system events (nil OrganizationID). Within that scope,
// matching event_type, aggregate_type, aggregate_id, and payload return
// (existingID, false, nil); differing attributes return ErrIdempotencyConflict.
func (s *Store) Enqueue(ctx context.Context, tx pgx.Tx, event NewEvent) (string, bool, error) {
	if tx == nil {
		return "", false, errors.New("outbox enqueue requires a non-nil transaction")
	}
	if err := validateNewEvent(event); err != nil {
		return "", false, err
	}
	maxAttempts := event.MaxAttempts
	if maxAttempts == 0 {
		maxAttempts = defaultMaxAttempts
	}

	const insertPrefix = `
		INSERT INTO outbox_events (
			organization_id,
			event_type,
			aggregate_type,
			aggregate_id,
			idempotency_key,
			payload,
			max_attempts
		)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7)
	`

	const selectPrefix = `
		SELECT
			id,
			(
				event_type = $2
				AND aggregate_type = $3
				AND aggregate_id = $4
				AND payload = $5::jsonb
			) AS matches
		FROM outbox_events
		WHERE idempotency_key = $1
	`

	// Infer the partial unique index for the same scope used by the lookup.
	// A duplicate in another scope must neither block insertion nor be read.
	insertSQL := insertPrefix + `
		ON CONFLICT (idempotency_key) WHERE organization_id IS NULL DO NOTHING
		RETURNING id
	`
	selectExistingSQL := selectPrefix + `AND organization_id IS NULL`
	selectArgs := []any{event.IdempotencyKey, event.EventType, event.AggregateType, event.AggregateID, string(event.Payload)}
	if event.OrganizationID != nil {
		insertSQL = insertPrefix + `
			ON CONFLICT (organization_id, idempotency_key) WHERE organization_id IS NOT NULL DO NOTHING
			RETURNING id
		`
		selectExistingSQL = selectPrefix + `AND organization_id = $6`
		selectArgs = append(selectArgs, event.OrganizationID)
	}

	// Retry once if the conflicting row is deleted between INSERT and SELECT under READ COMMITTED.
	for attempt := 0; attempt < 2; attempt++ {
		var id string
		err := tx.QueryRow(
			ctx,
			insertSQL,
			event.OrganizationID,
			event.EventType,
			event.AggregateType,
			event.AggregateID,
			event.IdempotencyKey,
			string(event.Payload),
			maxAttempts,
		).Scan(&id)
		if err == nil {
			return id, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", false, fmt.Errorf("insert outbox event: %w", err)
		}

		var matches bool
		err = tx.QueryRow(ctx, selectExistingSQL, selectArgs...).Scan(&id, &matches)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", false, fmt.Errorf("load existing outbox event: %w", err)
		}
		if !matches {
			return "", false, ErrIdempotencyConflict
		}
		return id, false, nil
	}

	return "", false, errors.New("outbox enqueue conflicted with concurrent deletion")
}

// SweepExhausted moves up to limit expired processing leases whose attempts
// have reached max_attempts into dead_letter.
func (s *Store) SweepExhausted(ctx context.Context, leaseCutoff time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin exhausted outbox sweep: %w", err)
	}
	defer tx.Rollback(ctx)

	count, err := sweepExhaustedTx(ctx, tx, leaseCutoff, limit)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit exhausted outbox sweep: %w", err)
	}
	return count, nil
}

func sweepExhaustedTx(ctx context.Context, tx pgx.Tx, leaseCutoff time.Time, limit int) (int64, error) {
	const sql = `
		WITH expired AS (
			SELECT id
			FROM outbox_events
			WHERE status = 'processing'
			  AND locked_at <= $1
			  AND attempts >= max_attempts
			ORDER BY locked_at ASC, created_at ASC
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		UPDATE outbox_events AS e
		SET
			status = 'dead_letter',
			locked_at = NULL,
			locked_by = NULL,
			last_error = COALESCE(NULLIF(e.last_error, ''), 'lease expired after reaching max attempts')
		FROM expired
		WHERE e.id = expired.id
	`
	tag, err := tx.Exec(ctx, sql, leaseCutoff, limit)
	if err != nil {
		return 0, fmt.Errorf("sweep exhausted outbox events: %w", err)
	}
	return tag.RowsAffected(), nil
}

// ClaimBatch executes a bounded dead-letter sweep, reclaims expired processing
// leases with remaining attempts, and fills the remaining batch capacity with
// due pending/failed events. All lease timestamps and cutoffs use PostgreSQL's
// transaction clock (now()) so multiple workers share a single time source.
// The claiming transaction is committed before return so handlers never execute
// while holding database locks.
func (s *Store) ClaimBatch(ctx context.Context, workerID string, leaseDuration time.Duration, batchSize int) ([]Event, error) {
	if strings.TrimSpace(workerID) == "" {
		return nil, errors.New("workerID is required")
	}
	if leaseDuration <= 0 {
		return nil, errors.New("leaseDuration must be positive")
	}
	if batchSize <= 0 {
		return nil, nil
	}

	leaseSeconds := leaseDuration.Seconds()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin outbox claim transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	// 1. Bounded sweep of expired leases that already exhausted max_attempts.
	const sweepSQL = `
		WITH expired AS (
			SELECT id
			FROM outbox_events
			WHERE status = 'processing'
			  AND locked_at <= now() - make_interval(secs => $1::double precision)
			  AND attempts >= max_attempts
			ORDER BY locked_at ASC, created_at ASC
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		UPDATE outbox_events AS e
		SET
			status = 'dead_letter',
			locked_at = NULL,
			locked_by = NULL,
			last_error = COALESCE(NULLIF(e.last_error, ''), 'lease expired after reaching max attempts')
		FROM expired
		WHERE e.id = expired.id
	`
	if _, err := tx.Exec(ctx, sweepSQL, leaseSeconds, batchSize); err != nil {
		return nil, fmt.Errorf("sweep exhausted outbox events: %w", err)
	}

	// 2. Reclaim expired processing leases that still have attempts remaining.
	const reclaimSQL = `
		WITH candidates AS (
			SELECT id
			FROM outbox_events
			WHERE status = 'processing'
			  AND locked_at <= now() - make_interval(secs => $1::double precision)
			  AND attempts < max_attempts
			ORDER BY locked_at ASC, created_at ASC
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		UPDATE outbox_events AS e
		SET
			status = 'processing',
			attempts = e.attempts + 1,
			locked_at = now(),
			locked_by = $3
		FROM candidates
		WHERE e.id = candidates.id
		RETURNING
			e.id, e.organization_id, e.event_type, e.aggregate_type, e.aggregate_id,
			e.idempotency_key, e.payload, e.status, e.attempts, e.max_attempts,
			e.next_attempt_at, e.locked_at, e.locked_by, e.last_error, e.created_at, e.processed_at
	`

	claimed, err := scanEvents(tx.Query(ctx, reclaimSQL, leaseSeconds, batchSize, workerID))
	if err != nil {
		return nil, fmt.Errorf("reclaim stale outbox leases: %w", err)
	}

	// 3. Fill remaining batch with due pending/failed events.
	remaining := batchSize - len(claimed)
	if remaining > 0 {
		const claimDueSQL = `
			WITH candidates AS (
				SELECT id
				FROM outbox_events
				WHERE status IN ('pending', 'failed')
				  AND next_attempt_at <= now()
				  AND attempts < max_attempts
				ORDER BY next_attempt_at ASC, created_at ASC
				LIMIT $1
				FOR UPDATE SKIP LOCKED
			)
			UPDATE outbox_events AS e
			SET
				status = 'processing',
				attempts = e.attempts + 1,
				locked_at = now(),
				locked_by = $2
			FROM candidates
			WHERE e.id = candidates.id
			RETURNING
				e.id, e.organization_id, e.event_type, e.aggregate_type, e.aggregate_id,
				e.idempotency_key, e.payload, e.status, e.attempts, e.max_attempts,
				e.next_attempt_at, e.locked_at, e.locked_by, e.last_error, e.created_at, e.processed_at
		`
		due, err := scanEvents(tx.Query(ctx, claimDueSQL, remaining, workerID))
		if err != nil {
			return nil, fmt.Errorf("claim due outbox events: %w", err)
		}
		claimed = append(claimed, due...)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit outbox claim transaction: %w", err)
	}
	return claimed, nil
}

// Ack marks a claimed event as succeeded using optimistic lease fencing on
// (id, status='processing', locked_by, attempts).
func (s *Store) Ack(ctx context.Context, event Event) error {
	if event.LockedBy == nil || strings.TrimSpace(*event.LockedBy) == "" {
		return ErrLeaseLost
	}
	const sql = `
		UPDATE outbox_events
		SET
			status = 'succeeded',
			locked_at = NULL,
			locked_by = NULL,
			last_error = NULL,
			processed_at = now()
		WHERE id = $1
		  AND status = 'processing'
		  AND locked_by = $2
		  AND attempts = $3
	`
	tag, err := s.pool.Exec(ctx, sql, event.ID, *event.LockedBy, event.Attempts)
	if err != nil {
		return fmt.Errorf("ack outbox event %s: %w", event.ID, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

// Fail records a failed attempt for a claimed event using optimistic lease fencing.
// It transitions the event to dead_letter when Attempts >= MaxAttempts, otherwise failed.
func (s *Store) Fail(ctx context.Context, event Event, cause error, nextAttemptAt time.Time) (Status, error) {
	if event.LockedBy == nil || strings.TrimSpace(*event.LockedBy) == "" {
		return "", ErrLeaseLost
	}
	nextStatus := StatusAfterFailure(event.Attempts, event.MaxAttempts)
	lastErr := sanitizeError(cause)
	if nextAttemptAt.IsZero() {
		nextAttemptAt = time.Now().UTC()
	}

	const sql = `
		UPDATE outbox_events
		SET
			status = $4,
			next_attempt_at = $5,
			locked_at = NULL,
			locked_by = NULL,
			last_error = NULLIF($6, '')
		WHERE id = $1
		  AND status = 'processing'
		  AND locked_by = $2
		  AND attempts = $3
	`
	tag, err := s.pool.Exec(ctx, sql, event.ID, *event.LockedBy, event.Attempts, string(nextStatus), nextAttemptAt.UTC(), lastErr)
	if err != nil {
		return "", fmt.Errorf("fail outbox event %s: %w", event.ID, err)
	}
	if tag.RowsAffected() == 0 {
		return "", ErrLeaseLost
	}
	return nextStatus, nil
}

func scanEvents(rows pgx.Rows, err error) ([]Event, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(
			&e.ID,
			&e.OrganizationID,
			&e.EventType,
			&e.AggregateType,
			&e.AggregateID,
			&e.IdempotencyKey,
			&e.Payload,
			&e.Status,
			&e.Attempts,
			&e.MaxAttempts,
			&e.NextAttemptAt,
			&e.LockedAt,
			&e.LockedBy,
			&e.LastError,
			&e.CreatedAt,
			&e.ProcessedAt,
		); err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}
