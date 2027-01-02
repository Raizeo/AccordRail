package outbox

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Raizeo/AccordRail/internal/audit"
	"github.com/Raizeo/AccordRail/internal/platform/tracing"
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
// Traceparent and Tracestate are optional W3C Trace Context fields; when both are
// empty, Enqueue captures valid trace context from ctx if present. Invalid values
// are safely dropped and stored as NULL without failing the transaction.
type NewEvent struct {
	OrganizationID *string
	EventType      string
	AggregateType  string
	AggregateID    string
	IdempotencyKey string
	Payload        json.RawMessage
	MaxAttempts    int
	Traceparent    string
	Tracestate     string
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
	Traceparent    string
	Tracestate     string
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
// If an event with the same idempotency_key already exists with matching
// organization_id, event_type, aggregate_type, aggregate_id, and payload,
// Enqueue returns (existingID, false, nil). If any of those fields differ,
// Enqueue returns ErrIdempotencyConflict. Trace context fields (traceparent,
// tracestate) are intentionally excluded from idempotency equality so retries
// carrying new trace IDs do not cause false conflicts; the original persisted
// trace context is preserved.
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

	tc := resolveTraceContextForEnqueue(ctx, event)

	const insertSQL = `
		INSERT INTO outbox_events (
			organization_id,
			event_type,
			aggregate_type,
			aggregate_id,
			idempotency_key,
			payload,
			max_attempts,
			traceparent,
			tracestate
		)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8, $9)
		ON CONFLICT (idempotency_key) DO NOTHING
		RETURNING id
	`

	const selectExistingSQL = `
		SELECT
			id,
			(
				organization_id IS NOT DISTINCT FROM $2
				AND event_type = $3
				AND aggregate_type = $4
				AND aggregate_id = $5
				AND payload = $6::jsonb
			) AS matches
		FROM outbox_events
		WHERE idempotency_key = $1
	`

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
			nullableString(tc.Traceparent),
			nullableString(tc.Tracestate),
		).Scan(&id)
		if err == nil {
			return id, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", false, fmt.Errorf("insert outbox event: %w", err)
		}

		var matches bool
		err = tx.QueryRow(
			ctx,
			selectExistingSQL,
			event.IdempotencyKey,
			event.OrganizationID,
			event.EventType,
			event.AggregateType,
			event.AggregateID,
			string(event.Payload),
		).Scan(&id, &matches)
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
	return s.sweepExhausted(ctx, leaseCutoff, limit, nil)
}

func (s *Store) sweepExhausted(ctx context.Context, leaseCutoff time.Time, limit int, beforeCommit func() error) (int64, error) {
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
	if beforeCommit != nil {
		if err := beforeCommit(); err != nil {
			return 0, err
		}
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
			ORDER BY locked_at ASC, created_at ASC, id ASC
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

type claimStage int

const (
	claimAfterSweep claimStage = iota + 1
	claimAfterReclaim
	claimAfterDue
)

// ClaimBatch executes a bounded dead-letter sweep, reclaims expired processing
// leases with remaining attempts, and fills the remaining batch capacity with
// due pending/failed events. It preserves concurrency across independent
// aggregates while preventing a later event from being claimed or reclaimed
// when an earlier nonterminal event (pending, failed, or processing, including
// not-yet-due rows) exists by (created_at, id) within the same
// (aggregate_type, aggregate_id, organization_id) stream using null-safe
// organization_id matching. All lease timestamps and cutoffs use PostgreSQL's
// transaction clock (now()) so multiple workers share a single time source.
// The claiming transaction is committed before return so handlers never execute
// while holding database locks.
func (s *Store) ClaimBatch(ctx context.Context, workerID string, leaseDuration time.Duration, batchSize int) ([]Event, error) {
	return s.claimBatch(ctx, workerID, leaseDuration, batchSize, nil)
}

func (s *Store) claimBatch(ctx context.Context, workerID string, leaseDuration time.Duration, batchSize int, hook func(claimStage) error) ([]Event, error) {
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
			ORDER BY locked_at ASC, created_at ASC, id ASC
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
	if hook != nil {
		if err := hook(claimAfterSweep); err != nil {
			return nil, err
		}
	}

	// 2. Reclaim expired processing leases that still have attempts remaining.
	const reclaimSQL = `
		WITH candidates AS (
			SELECT e.id
			FROM outbox_events AS e
			WHERE e.status = 'processing'
			  AND e.locked_at <= now() - make_interval(secs => $1::double precision)
			  AND e.attempts < e.max_attempts
			  AND NOT EXISTS (
				SELECT 1
				FROM outbox_events AS earlier
				WHERE earlier.aggregate_type = e.aggregate_type
				  AND earlier.aggregate_id = e.aggregate_id
				  AND earlier.organization_id IS NOT DISTINCT FROM e.organization_id
				  AND earlier.status IN ('pending', 'failed', 'processing')
				  AND (earlier.created_at, earlier.id) < (e.created_at, e.id)
			  )
			ORDER BY e.locked_at ASC, e.created_at ASC, e.id ASC
			LIMIT $2
			FOR UPDATE OF e SKIP LOCKED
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
			e.idempotency_key, e.payload, e.traceparent, e.tracestate, e.status, e.attempts, e.max_attempts,
			e.next_attempt_at, e.locked_at, e.locked_by, e.last_error, e.created_at, e.processed_at
	`

	claimed, err := scanEvents(tx.Query(ctx, reclaimSQL, leaseSeconds, batchSize, workerID))
	if err != nil {
		return nil, fmt.Errorf("reclaim stale outbox leases: %w", err)
	}
	if hook != nil {
		if err := hook(claimAfterReclaim); err != nil {
			return nil, err
		}
	}

	// 3. Fill remaining batch with due pending/failed events.
	remaining := batchSize - len(claimed)
	if remaining > 0 {
		const claimDueSQL = `
			WITH candidates AS (
				SELECT e.id
				FROM outbox_events AS e
				WHERE e.status IN ('pending', 'failed')
				  AND e.next_attempt_at <= now()
				  AND e.attempts < e.max_attempts
				  AND NOT EXISTS (
					SELECT 1
					FROM outbox_events AS earlier
					WHERE earlier.aggregate_type = e.aggregate_type
					  AND earlier.aggregate_id = e.aggregate_id
					  AND earlier.organization_id IS NOT DISTINCT FROM e.organization_id
					  AND earlier.status IN ('pending', 'failed', 'processing')
					  AND (earlier.created_at, earlier.id) < (e.created_at, e.id)
				  )
				ORDER BY e.next_attempt_at ASC, e.created_at ASC, e.id ASC
				LIMIT $1
				FOR UPDATE OF e SKIP LOCKED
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
				e.idempotency_key, e.payload, e.traceparent, e.tracestate, e.status, e.attempts, e.max_attempts,
				e.next_attempt_at, e.locked_at, e.locked_by, e.last_error, e.created_at, e.processed_at
		`
		due, err := scanEvents(tx.Query(ctx, claimDueSQL, remaining, workerID))
		if err != nil {
			return nil, fmt.Errorf("claim due outbox events: %w", err)
		}
		claimed = append(claimed, due...)
		if hook != nil {
			if err := hook(claimAfterDue); err != nil {
				return nil, err
			}
		}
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

// ListDeadLetters returns a paginated, credential-safe diagnostic view of
// outbox events currently in dead_letter status. Raw payload bytes are omitted.
func (s *Store) ListDeadLetters(ctx context.Context, filter DeadLetterFilter) (DeadLetterPage, error) {
	if s.pool == nil {
		return DeadLetterPage{}, fmt.Errorf("%w: pool is required", ErrInvalidReplayRequest)
	}
	limit, offset, err := validateDeadLetterFilter(filter)
	if err != nil {
		return DeadLetterPage{}, err
	}

	var where strings.Builder
	where.WriteString("WHERE status = 'dead_letter'")
	var args []any

	if filter.OrganizationID != nil {
		args = append(args, *filter.OrganizationID)
		fmt.Fprintf(&where, " AND organization_id = $%d", len(args))
	}
	if strings.TrimSpace(filter.EventType) != "" {
		args = append(args, filter.EventType)
		fmt.Fprintf(&where, " AND event_type = $%d", len(args))
	}
	if strings.TrimSpace(filter.AggregateType) != "" {
		args = append(args, filter.AggregateType)
		fmt.Fprintf(&where, " AND aggregate_type = $%d", len(args))
	}

	querySQL := fmt.Sprintf(`
		SELECT
			id,
			organization_id,
			event_type,
			aggregate_type,
			aggregate_id,
			idempotency_key,
			status,
			attempts,
			max_attempts,
			last_error,
			octet_length(payload::text) AS payload_size_bytes,
			created_at,
			next_attempt_at
		FROM outbox_events
		%s
		ORDER BY created_at DESC, id DESC
		LIMIT $%d OFFSET $%d
	`, where.String(), len(args)+1, len(args)+2)
	args = append(args, limit+1, offset)

	rows, err := s.pool.Query(ctx, querySQL, args...)
	if err != nil {
		return DeadLetterPage{}, fmt.Errorf("list dead-letter outbox events: %w", err)
	}
	defer rows.Close()

	var records []DeadLetterRecord
	for rows.Next() {
		var rec DeadLetterRecord
		var rawLastErr *string
		if err := rows.Scan(
			&rec.ID,
			&rec.OrganizationID,
			&rec.EventType,
			&rec.AggregateType,
			&rec.AggregateID,
			&rec.IdempotencyKey,
			&rec.Status,
			&rec.Attempts,
			&rec.MaxAttempts,
			&rawLastErr,
			&rec.PayloadSizeBytes,
			&rec.CreatedAt,
			&rec.NextAttemptAt,
		); err != nil {
			return DeadLetterPage{}, fmt.Errorf("scan dead-letter outbox event: %w", err)
		}
		rec.LastError = sanitizeDiagnosticError(rawLastErr)
		rec.CreatedAt = rec.CreatedAt.UTC()
		rec.NextAttemptAt = rec.NextAttemptAt.UTC()
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return DeadLetterPage{}, fmt.Errorf("iterate dead-letter outbox events: %w", err)
	}

	hasMore := len(records) > limit
	if hasMore {
		records = records[:limit]
	}
	return DeadLetterPage{
		Records: records,
		HasMore: hasMore,
	}, nil
}

// ReplayDeadLetter transitions a dead-letter outbox event back to pending for a
// fresh attempt while preserving its ID, payload, and idempotency_key, and
// atomically records an audit event with the operator identity and reason.
//
// Concurrent replay calls serialize on FOR UPDATE; the second caller observes
// the updated non-dead-letter status and receives ErrNotDeadLetter.
func (s *Store) ReplayDeadLetter(ctx context.Context, req ReplayRequest) (Event, error) {
	if s.pool == nil {
		return Event{}, fmt.Errorf("%w: pool is required", ErrInvalidReplayRequest)
	}
	if err := validateReplayRequest(req); err != nil {
		return Event{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Event{}, fmt.Errorf("begin outbox dead-letter replay: %w", err)
	}
	defer tx.Rollback(ctx)

	const lockSQL = `
		SELECT
			id, organization_id, event_type, aggregate_type, aggregate_id,
			idempotency_key, payload, status, attempts, max_attempts,
			next_attempt_at, locked_at, locked_by, last_error, created_at, processed_at
		FROM outbox_events
		WHERE id = $1
		FOR UPDATE
	`
	var existing Event
	err = tx.QueryRow(ctx, lockSQL, req.EventID).Scan(
		&existing.ID,
		&existing.OrganizationID,
		&existing.EventType,
		&existing.AggregateType,
		&existing.AggregateID,
		&existing.IdempotencyKey,
		&existing.Payload,
		&existing.Status,
		&existing.Attempts,
		&existing.MaxAttempts,
		&existing.NextAttemptAt,
		&existing.LockedAt,
		&existing.LockedBy,
		&existing.LastError,
		&existing.CreatedAt,
		&existing.ProcessedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Event{}, fmt.Errorf("%w: %s", ErrNotFound, req.EventID)
	}
	if err != nil {
		return Event{}, fmt.Errorf("lock outbox event %s for replay: %w", req.EventID, err)
	}
	if existing.Status != StatusDeadLetter {
		return Event{}, fmt.Errorf("%w: event %s has status %q", ErrNotDeadLetter, existing.ID, existing.Status)
	}

	const replaySQL = `
		UPDATE outbox_events
		SET
			status = 'pending',
			attempts = 0,
			next_attempt_at = now(),
			locked_at = NULL,
			locked_by = NULL,
			last_error = NULL,
			processed_at = NULL
		WHERE id = $1
		  AND status = 'dead_letter'
		RETURNING
			id, organization_id, event_type, aggregate_type, aggregate_id,
			idempotency_key, payload, status, attempts, max_attempts,
			next_attempt_at, locked_at, locked_by, last_error, created_at, processed_at
	`
	var updated Event
	err = tx.QueryRow(ctx, replaySQL, req.EventID).Scan(
		&updated.ID,
		&updated.OrganizationID,
		&updated.EventType,
		&updated.AggregateType,
		&updated.AggregateID,
		&updated.IdempotencyKey,
		&updated.Payload,
		&updated.Status,
		&updated.Attempts,
		&updated.MaxAttempts,
		&updated.NextAttemptAt,
		&updated.LockedAt,
		&updated.LockedBy,
		&updated.LastError,
		&updated.CreatedAt,
		&updated.ProcessedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Event{}, fmt.Errorf("%w: event %s is no longer in dead_letter status", ErrNotDeadLetter, req.EventID)
	}
	if err != nil {
		return Event{}, fmt.Errorf("replay outbox event %s: %w", req.EventID, err)
	}

	orgID := "platform"
	if updated.OrganizationID != nil && strings.TrimSpace(*updated.OrganizationID) != "" {
		orgID = *updated.OrganizationID
	}
	auditEv, err := audit.NewEvent(
		newAuditEventID(updated.ID),
		orgID,
		req.OperatorID,
		"outbox.dead_letter.replayed",
		"outbox_event",
		updated.ID,
		time.Now().UTC(),
		map[string]any{
			"reason":            strings.TrimSpace(req.Reason),
			"previous_attempts": existing.Attempts,
			"max_attempts":      existing.MaxAttempts,
			"event_type":        existing.EventType,
			"aggregate_type":    existing.AggregateType,
			"aggregate_id":      existing.AggregateID,
			"idempotency_key":   existing.IdempotencyKey,
		},
	)
	if err != nil {
		return Event{}, fmt.Errorf("%w: %v", ErrInvalidReplayRequest, err)
	}
	if _, err := audit.NewStore(s.pool).Append(ctx, tx, auditEv); err != nil {
		return Event{}, fmt.Errorf("record audit event for outbox replay %s: %w", updated.ID, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return Event{}, fmt.Errorf("commit outbox dead-letter replay %s: %w", updated.ID, err)
	}
	return updated, nil
}

func scanEvents(rows pgx.Rows, err error) ([]Event, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		var e Event
		var traceparent, tracestate sql.NullString
		if err := rows.Scan(
			&e.ID,
			&e.OrganizationID,
			&e.EventType,
			&e.AggregateType,
			&e.AggregateID,
			&e.IdempotencyKey,
			&e.Payload,
			&traceparent,
			&tracestate,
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
		if traceparent.Valid {
			e.Traceparent = traceparent.String
		}
		if tracestate.Valid {
			e.Tracestate = tracestate.String
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

func resolveTraceContextForEnqueue(ctx context.Context, event NewEvent) tracing.TraceContext {
	if event.Traceparent != "" || event.Tracestate != "" {
		tc, _ := tracing.SanitizeTraceContext(event.Traceparent, event.Tracestate)
		return tc
	}
	return tracing.FromContext(ctx)
}

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
