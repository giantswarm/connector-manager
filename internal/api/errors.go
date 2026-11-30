package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/gitops"
)

// statusGrantRequired is muster's provider App contract: a tool result whose
// structured status it is names, under apps, the Apps the call needs.
const statusGrantRequired = "grant_required"

// statusFor is an error's HTTP status and public code, the same for REST and
// MCP.
func statusFor(err error) (int, string) {
	if _, oversized := errors.AsType[*http.MaxBytesError](err); oversized {
		return http.StatusRequestEntityTooLarge, "request_too_large"
	}
	if _, ok := errors.AsType[*gitops.ErrGrantRequired](err); ok {
		return http.StatusForbidden, statusGrantRequired
	}
	switch {
	case errors.Is(err, apperr.ErrAuthRequired):
		return http.StatusUnauthorized, "auth_required"
	case errors.Is(err, apperr.ErrForbidden):
		return http.StatusForbidden, "forbidden"
	case errors.Is(err, apperr.ErrNotFound):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, apperr.ErrNotServed):
		return http.StatusUnprocessableEntity, "namespace_not_served"
	case errors.Is(err, apperr.ErrInvalid):
		return http.StatusBadRequest, "invalid_request"
	case errors.Is(err, apperr.ErrGitOpsOwned):
		return http.StatusConflict, "gitops_owned"
	case errors.Is(err, apperr.ErrConflict):
		return http.StatusConflict, "conflict"
	case errors.Is(err, gitops.ErrRepositoryUnavailable):
		return http.StatusPreconditionFailed, "repository_unavailable"
	case errors.Is(err, apperr.ErrUnsupported):
		return http.StatusNotImplemented, "unsupported"
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, "timeout"
	case errors.Is(err, apperr.ErrUnavailable):
		return http.StatusServiceUnavailable, "unavailable"
	default:
		return http.StatusInternalServerError, "internal_error"
	}
}

// publicMessage is what a caller is told of err: the message of a refusal
// about their own request; for a failure of the server or a dependency, the
// code alone, the details going to the log.
func publicMessage(err error, status int, code string) string {
	if status >= http.StatusInternalServerError && status != http.StatusNotImplemented {
		slog.Error("call failed", "code", code, "error", err)
		return "the call failed on connector-manager's side; the log has the details"
	}
	message := err.Error()
	// The class's own text opens the message ("forbidden: you may not ..."),
	// and the code says it already.
	for _, class := range []error{apperr.ErrInvalid, apperr.ErrNotFound, apperr.ErrForbidden, apperr.ErrConflict, apperr.ErrGitOpsOwned,
		apperr.ErrNotServed, apperr.ErrUnsupported, apperr.ErrAuthRequired, gitops.ErrRepositoryUnavailable} {
		if errors.Is(err, class) {
			message = strings.TrimPrefix(message, class.Error()+": ")
		}
	}
	return message
}
