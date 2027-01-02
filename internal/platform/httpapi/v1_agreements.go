package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/Raizeo/AccordRail/internal/agreement"
	agreementpg "github.com/Raizeo/AccordRail/internal/agreement/postgres"
	"github.com/Raizeo/AccordRail/internal/agreement/service"
	"github.com/Raizeo/AccordRail/internal/authz"
	"github.com/Raizeo/AccordRail/internal/platform/idempotency"
	"github.com/Raizeo/AccordRail/internal/platform/money"
)

// AgreementService is what the agreement routes need; *service.Service
// implements it.
type AgreementService interface {
	Create(ctx context.Context, cmd service.CreateCommand) (idempotency.Response, error)
	GetByID(ctx context.Context, orgID, id string) (agreementpg.Record, error)
}

type createAgreementRequest struct {
	BuyerOrgID    string     `json:"buyer_org_id"`
	SupplierOrgID string     `json:"supplier_org_id"`
	EffectiveAt   time.Time  `json:"effective_at"`
	ExpiresAt     *time.Time `json:"expires_at"`
	Terms         termsBody  `json:"terms"`
}

type termsBody struct {
	Currency           string         `json:"currency"`
	AcceptanceCriteria string         `json:"acceptance_criteria"`
	PaymentTermDays    int64          `json:"payment_term_days"`
	LineItems          []lineItemBody `json:"line_items"`
}

type lineItemBody struct {
	LineID           string      `json:"line_id"`
	Description      string      `json:"description"`
	Quantity         int64       `json:"quantity"`
	Unit             string      `json:"unit"`
	UnitPrice        money.Money `json:"unit_price"`
	DeliveryDeadline *time.Time  `json:"delivery_deadline,omitempty"`
}

type agreementResponse struct {
	ID             string              `json:"id"`
	BuyerOrgID     string              `json:"buyer_org_id"`
	SupplierOrgID  string              `json:"supplier_org_id"`
	Status         string              `json:"status"`
	Revision       int                 `json:"revision"`
	CurrentVersion agreementVersionDTO `json:"current_version"`
	CreatedAt      time.Time           `json:"created_at"`
	UpdatedAt      time.Time           `json:"updated_at"`
}

type agreementVersionDTO struct {
	VersionNumber int64      `json:"version_number"`
	EffectiveAt   time.Time  `json:"effective_at"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	Terms         termsBody  `json:"terms"`
}

// dbTime drops precision PostgreSQL cannot store, so that the response to a
// create matches later reads. The zero time stands for an absent value.
func dbTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.UTC().Truncate(time.Microsecond)
}

func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// domainAgreement validates the request through the domain constructors.
func (req createAgreementRequest) domainAgreement(id string) (*agreement.Agreement, error) {
	items := make([]agreement.LineItem, len(req.Terms.LineItems))
	for i, item := range req.Terms.LineItems {
		var err error
		items[i], err = agreement.NewLineItem(item.LineID, item.Description, item.Quantity, item.Unit,
			item.UnitPrice, dbTime(item.DeliveryDeadline))
		if err != nil {
			return nil, err
		}
	}
	terms, err := agreement.NewTerms(req.Terms.Currency, items, req.Terms.AcceptanceCriteria, req.Terms.PaymentTermDays)
	if err != nil {
		return nil, err
	}
	return agreement.NewAgreement(id, req.BuyerOrgID, req.SupplierOrgID, agreement.VersionInput{
		EffectiveAt: dbTime(&req.EffectiveAt),
		ExpiresAt:   dbTime(req.ExpiresAt),
		Terms:       terms,
	})
}

func newAgreementResponse(record agreementpg.Record) (agreementResponse, error) {
	agg := record.Agreement
	version, err := agg.CurrentVersion()
	if err != nil {
		return agreementResponse{}, err
	}
	terms := version.Terms()
	items := make([]lineItemBody, 0, len(terms.LineItems()))
	for _, item := range terms.LineItems() {
		items = append(items, lineItemBody{
			LineID:           item.LineID(),
			Description:      item.Description(),
			Quantity:         item.Quantity(),
			Unit:             item.Unit(),
			UnitPrice:        item.UnitPrice(),
			DeliveryDeadline: optionalTime(item.DeliveryDeadline()),
		})
	}
	return agreementResponse{
		ID:            agg.ID(),
		BuyerOrgID:    agg.BuyerOrganizationID(),
		SupplierOrgID: agg.SupplierOrganizationID(),
		Status:        string(agg.Status()),
		Revision:      record.Revision,
		CurrentVersion: agreementVersionDTO{
			VersionNumber: version.VersionNumber(),
			EffectiveAt:   version.EffectiveAt(),
			ExpiresAt:     optionalTime(version.ExpiresAt()),
			Terms: termsBody{
				Currency:           terms.CurrencyCode(),
				AcceptanceCriteria: terms.AcceptanceCriteria(),
				PaymentTermDays:    terms.PaymentTermDays(),
				LineItems:          items,
			},
		},
		CreatedAt: record.CreatedAt,
		UpdatedAt: record.UpdatedAt,
	}, nil
}

func (a api) createAgreement(agreements AgreementService) v1Handler {
	return func(w http.ResponseWriter, r *http.Request, caller authz.AuthContext) {
		if !a.authorize(w, r, caller, PermissionAgreementCreate, ownResource(caller, "agreement", "new")) {
			return
		}
		key, ok := idempotencyKey(w, r)
		if !ok {
			return
		}
		var req createAgreementRequest
		if !decodeBody(w, r, &req) {
			return
		}
		agg, err := req.domainAgreement(service.NewID())
		if err != nil {
			// Domain validation errors describe only the submitted values.
			invalidRequest(w, r, err.Error())
			return
		}
		if org := caller.OrganizationID(); org != agg.BuyerOrganizationID() && org != agg.SupplierOrganizationID() {
			forbidden(w, r)
			return
		}
		canonical, err := json.Marshal(req)
		if err != nil {
			a.internalError(w, r, err)
			return
		}
		response, err := agreements.Create(r.Context(), service.CreateCommand{
			Agreement:      agg,
			OrganizationID: caller.OrganizationID(),
			ActorID:        caller.Actor().ID,
			IdempotencyKey: key,
			Fingerprint:    idempotency.Fingerprint(r.Method, "agreement.create", canonical),
			Render: func(record agreementpg.Record) (idempotency.Response, error) {
				body, err := newAgreementResponse(record)
				if err != nil {
					return idempotency.Response{}, err
				}
				return encodeResponse(http.StatusCreated, body)
			},
		})
		switch {
		case errors.Is(err, idempotency.ErrKeyConflict):
			idempotencyConflict(w, r)
		case errors.Is(err, idempotency.ErrInProgress):
			WriteError(w, r, http.StatusConflict, "request_in_progress", "a request with this Idempotency-Key is still in progress")
		case err != nil:
			a.internalError(w, r, err)
		default:
			w.Header().Set("Content-Type", response.ContentType)
			w.WriteHeader(response.StatusCode)
			_, _ = w.Write(response.Body)
		}
	}
}

func (a api) getAgreement(agreements AgreementService) v1Handler {
	return func(w http.ResponseWriter, r *http.Request, caller authz.AuthContext) {
		id := r.PathValue("id")
		// Refuse a caller without the permission before looking anything up.
		if !a.authorize(w, r, caller, PermissionAgreementRead, ownResource(caller, "agreement", id)) {
			return
		}
		record, err := agreements.GetByID(r.Context(), caller.OrganizationID(), id)
		if errors.Is(err, agreementpg.ErrNotFound) {
			notFound(w, r)
			return
		}
		if err != nil {
			a.internalError(w, r, err)
			return
		}
		// Both parties to an agreement may read it.
		if !a.authorize(w, r, caller, PermissionAgreementRead, authz.Resource{
			Type:             "agreement",
			ID:               record.Agreement.ID(),
			OwnerOrgID:       record.Agreement.BuyerOrganizationID(),
			SharedWithOrgIDs: []string{record.Agreement.SupplierOrganizationID()},
		}) {
			return
		}
		body, err := newAgreementResponse(record)
		if err != nil {
			a.internalError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, body)
	}
}
