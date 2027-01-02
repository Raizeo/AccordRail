package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/Raizeo/AccordRail/internal/authz"
	"github.com/Raizeo/AccordRail/internal/platform/idempotency"
	"github.com/Raizeo/AccordRail/internal/platform/logging"
)

// Permissions checked by the /api/v1 routes.
const (
	PermissionAgreementCreate      authz.Permission = "agreement:create"
	PermissionAgreementRead        authz.Permission = "agreement:read"
	PermissionReconciliationSubmit authz.Permission = "reconciliation:submit"
	PermissionReconciliationRead   authz.Permission = "reconciliation:read"
)

// Authenticator verifies a request credential and returns the caller's
// authorization context, built with authz.ResolveContext. It must not trust an
// organization ID the client merely claims, such as a raw X-Org-ID header.
type Authenticator interface {
	Authenticate(r *http.Request) (authz.AuthContext, error)
}

// api holds what the /api/v1 handlers share.
type api struct {
	logger *slog.Logger
	authn  Authenticator
	policy authz.Policy
}

type v1Handler func(w http.ResponseWriter, r *http.Request, caller authz.AuthContext)

// authenticated fails closed: without an Authenticator and a Policy every
// request is rejected.
func (a api) authenticated(next v1Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		unauthorized := func() {
			WriteError(w, r, http.StatusUnauthorized, "unauthorized", "authentication is required")
		}
		if a.authn == nil || a.policy == nil {
			unauthorized()
			return
		}
		caller, err := a.authn.Authenticate(r)
		if err != nil {
			unauthorized()
			return
		}
		// WithAuthContext rejects a context that ResolveContext did not seal.
		ctx, err := authz.WithAuthContext(r.Context(), caller)
		if err != nil {
			unauthorized()
			return
		}
		next(w, r.WithContext(ctx), caller)
	}
}

// authorize writes the error response and returns false if the policy refuses.
// Access to another organization's resource reads as not found, so that its
// existence is not revealed.
func (a api) authorize(w http.ResponseWriter, r *http.Request, caller authz.AuthContext, permission authz.Permission, resource authz.Resource) bool {
	err := a.policy.Authorize(r.Context(), caller, permission, resource)
	switch {
	case err == nil:
		return true
	case errors.Is(err, authz.ErrCrossOrganizationAccess):
		notFound(w, r)
	case errors.Is(err, authz.ErrPermissionDenied):
		forbidden(w, r)
	default:
		a.internalError(w, r, err)
	}
	return false
}

// ownResource describes a resource of the caller's own organization.
func ownResource(caller authz.AuthContext, resourceType, id string) authz.Resource {
	return authz.Resource{Type: resourceType, ID: id, OwnerOrgID: caller.OrganizationID()}
}

func (a api) internalError(w http.ResponseWriter, r *http.Request, err error) {
	if !errors.Is(err, context.Canceled) {
		a.logger.Error("api request failed",
			"method", r.Method,
			"path", r.URL.Path,
			"error", logging.Sanitize(err.Error(), 0),
		)
	}
	WriteError(w, r, http.StatusInternalServerError, "internal_error", "an internal error occurred")
}

func notFound(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusNotFound, "not_found", "resource not found")
}

func forbidden(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusForbidden, "forbidden", "you are not allowed to perform this action")
}

func invalidRequest(w http.ResponseWriter, r *http.Request, message string) {
	WriteError(w, r, http.StatusBadRequest, "invalid_request", message)
}

func idempotencyConflict(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusConflict, "idempotency_conflict", "Idempotency-Key was already used with a different request")
}

// idempotencyKey returns the required Idempotency-Key header, writing the error
// response if it is missing or too long.
func idempotencyKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > idempotency.MaxKeyLength {
		invalidRequest(w, r, "Idempotency-Key header of 1 to 255 bytes is required")
		return "", false
	}
	return key, true
}

// decodeBody is DecodeJSON that writes the error response itself.
func decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	err := DecodeJSON(w, r, dst, 0)
	if err == nil {
		return true
	}
	var requestErr *RequestError
	if errors.As(err, &requestErr) {
		WriteError(w, r, requestErr.Status, requestErr.Code, requestErr.Message)
	} else {
		invalidRequest(w, r, "request body could not be read")
	}
	return false
}

func encodeResponse(status int, body any) (idempotency.Response, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return idempotency.Response{}, err
	}
	return idempotency.Response{
		StatusCode:  status,
		ContentType: "application/json; charset=utf-8",
		Body:        append(encoded, '\n'),
	}, nil
}
