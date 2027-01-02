// Package service composes the agreement, audit and idempotency stores into
// the transactions the API needs. It holds no commercial rules: those stay in
// internal/agreement.
package service

import (
	"context"
	"crypto/rand"
	"fmt"
	"time"

	"github.com/Raizeo/AccordRail/internal/agreement"
	"github.com/Raizeo/AccordRail/internal/agreement/postgres"
	"github.com/Raizeo/AccordRail/internal/audit"
	"github.com/Raizeo/AccordRail/internal/platform/idempotency"
	"github.com/jackc/pgx/v5/pgxpool"
)

// CreateCommand is one authorized request to create an agreement. The
// organization and actor must come from a verified authorization context.
type CreateCommand struct {
	Agreement      *agreement.Agreement
	OrganizationID string
	ActorID        string
	IdempotencyKey string
	// Fingerprint identifies the request content; see idempotency.Fingerprint.
	Fingerprint string
	// Render builds the response stored for replays of this key.
	Render func(postgres.Record) (idempotency.Response, error)
}

// Service persists agreements together with their audit events.
type Service struct {
	pool        *pgxpool.Pool
	agreements  *postgres.Store
	audit       *audit.Store
	idempotency *idempotency.Store
}

// New returns a Service backed by pool.
func New(pool *pgxpool.Pool) *Service {
	return &Service{
		pool:        pool,
		agreements:  postgres.NewStore(pool),
		audit:       audit.NewStore(pool),
		idempotency: idempotency.NewStore(idempotency.DefaultTTL),
	}
}

// GetByID loads an agreement that orgID is the buyer or supplier of.
func (s *Service) GetByID(ctx context.Context, orgID, id string) (postgres.Record, error) {
	return s.agreements.GetByID(ctx, orgID, id)
}

// Create inserts the agreement, its first version, an audit event and the
// idempotency record in one transaction. A repeat of an earlier request returns
// that request's stored response and writes nothing. Reusing the key for a
// different request returns idempotency.ErrKeyConflict.
func (s *Service) Create(ctx context.Context, cmd CreateCommand) (idempotency.Response, error) {
	var none idempotency.Response
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return none, fmt.Errorf("begin create agreement: %w", err)
	}
	defer tx.Rollback(ctx)

	scope := idempotency.Scope{
		OrganizationID: cmd.OrganizationID,
		ActorID:        cmd.ActorID,
		Operation:      "agreement.create",
		Key:            cmd.IdempotencyKey,
	}
	claim, err := s.idempotency.BeginTx(ctx, tx, scope, cmd.Fingerprint)
	if err != nil {
		return none, err
	}
	if claim.Status == idempotency.StatusReplay {
		return *claim.Response, nil
	}

	record, err := s.agreements.Create(ctx, tx, cmd.Agreement)
	if err != nil {
		return none, err
	}
	event, err := audit.NewEvent(
		NewID(), cmd.OrganizationID, cmd.ActorID,
		"agreement.created", "agreement", cmd.Agreement.ID(), time.Now(),
		map[string]any{
			"buyer_org_id":    cmd.Agreement.BuyerOrganizationID(),
			"supplier_org_id": cmd.Agreement.SupplierOrganizationID(),
			"version_number":  record.CurrentVersionNumber,
		},
	)
	if err != nil {
		return none, fmt.Errorf("build audit event: %w", err)
	}
	if _, err := s.audit.Append(ctx, tx, event); err != nil {
		return none, err
	}

	response, err := cmd.Render(record)
	if err != nil {
		return none, fmt.Errorf("render agreement response: %w", err)
	}
	if err := s.idempotency.CompleteTx(ctx, tx, scope, response); err != nil {
		return none, fmt.Errorf("complete idempotency record: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return none, fmt.Errorf("commit create agreement: %w", err)
	}
	return response, nil
}

// NewID returns a random (version 4) UUID.
func NewID() string {
	var b [16]byte
	rand.Read(b[:]) // never returns an error
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
