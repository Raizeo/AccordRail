package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/Raizeo/AccordRail/internal/authz"
	"github.com/Raizeo/AccordRail/internal/reconciliation"
	reconciliationpg "github.com/Raizeo/AccordRail/internal/reconciliation/postgres"
)

// ReconciliationStore is what the reconciliation run routes need;
// *postgres.Store in internal/reconciliation implements it. It requires
// organization IDs to be UUIDs.
type ReconciliationStore interface {
	Submit(ctx context.Context, sub reconciliationpg.Submission) (reconciliationpg.StoredRun, bool, error)
	GetByID(ctx context.Context, organizationID *string, id string) (reconciliationpg.StoredRun, error)
}

// reconciliationInputView is the run input without its MarshalJSON method, so
// amounts are written as money.Money's decimal strings.
type reconciliationInputView reconciliation.ReconciliationInput

type reconciliationRunResponse struct {
	ID            string                       `json:"id"`
	Status        reconciliation.Status        `json:"status"`
	InitiatedBy   string                       `json:"initiated_by"`
	CreatedAt     time.Time                    `json:"created_at"`
	Input         reconciliationInputView      `json:"input"`
	Discrepancies []reconciliation.Discrepancy `json:"discrepancies"`
}

func newRunResponse(stored reconciliationpg.StoredRun) reconciliationRunResponse {
	return reconciliationRunResponse{
		ID:            stored.ID,
		Status:        stored.Run.Status,
		InitiatedBy:   stored.InitiatedBy,
		CreatedAt:     stored.CreatedAt,
		Input:         reconciliationInputView(stored.Run.Input),
		Discrepancies: stored.Run.Discrepancies,
	}
}

// isInputError reports whether err describes a bad submission rather than a
// failure of the server.
func isInputError(err error) bool {
	for _, target := range []error{
		reconciliationpg.ErrInvalidSubmission,
		reconciliation.ErrInvalidInput,
		reconciliation.ErrNegativeValue,
		reconciliation.ErrInvalidCurrency,
		reconciliation.ErrCurrencyMismatch,
		reconciliation.ErrOverflow,
		reconciliation.ErrUnknownRuleSet,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func (a api) createReconciliationRun(runs ReconciliationStore) v1Handler {
	return func(w http.ResponseWriter, r *http.Request, caller authz.AuthContext) {
		if !a.authorize(w, r, caller, PermissionReconciliationSubmit, ownResource(caller, "reconciliation_run", "new")) {
			return
		}
		key, ok := idempotencyKey(w, r)
		if !ok {
			return
		}
		var input reconciliation.ReconciliationInput
		if !decodeBody(w, r, &input) {
			return
		}
		org := caller.OrganizationID()
		stored, created, err := runs.Submit(r.Context(), reconciliationpg.Submission{
			OrganizationID: &org,
			IdempotencyKey: key,
			InitiatedBy:    caller.Actor().ID,
			Input:          input,
		})
		switch {
		case errors.Is(err, reconciliationpg.ErrIdempotencyConflict):
			idempotencyConflict(w, r)
		case err != nil && isInputError(err):
			// These errors describe only the submitted values.
			invalidRequest(w, r, err.Error())
		case err != nil:
			a.internalError(w, r, err)
		case created:
			w.Header().Set("Location", "/api/v1/reconciliation-runs/"+stored.ID)
			writeJSON(w, http.StatusCreated, newRunResponse(stored))
		default:
			writeJSON(w, http.StatusOK, newRunResponse(stored))
		}
	}
}

func (a api) getReconciliationRun(runs ReconciliationStore) v1Handler {
	return func(w http.ResponseWriter, r *http.Request, caller authz.AuthContext) {
		id := r.PathValue("id")
		if !a.authorize(w, r, caller, PermissionReconciliationRead, ownResource(caller, "reconciliation_run", id)) {
			return
		}
		org := caller.OrganizationID()
		stored, err := runs.GetByID(r.Context(), &org, id)
		if errors.Is(err, reconciliationpg.ErrNotFound) {
			notFound(w, r)
			return
		}
		if err != nil {
			a.internalError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, newRunResponse(stored))
	}
}
