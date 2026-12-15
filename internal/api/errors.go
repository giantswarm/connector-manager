package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/validation"
	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/gitops"
)

// statusGrantRequired is muster's provider App contract: a tool result whose
// structured status it is names, under apps, the Apps the call needs.
const statusGrantRequired = "grant_required"

// codeInvalidRequest is the code of a request the server refuses as it is.
const codeInvalidRequest = "invalid_request"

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
	case errors.Is(err, apperr.ErrNotFound), errors.Is(err, organization.ErrNotFound):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, apperr.ErrNotServed):
		return http.StatusUnprocessableEntity, "namespace_not_served"
	case errors.Is(err, apperr.ErrInvalid), errors.Is(err, organization.ErrInvalid):
		return http.StatusBadRequest, codeInvalidRequest
	case errors.Is(err, apperr.ErrGitOpsOwned):
		return http.StatusConflict, "gitops_owned"
	case errors.Is(err, apperr.ErrConflict), errors.Is(err, organization.ErrConflict):
		return http.StatusConflict, "conflict"
	case errors.Is(err, apperr.ErrPreconditionFailed):
		return http.StatusPreconditionFailed, "precondition_failed"
	case errors.Is(err, gitops.ErrRepositoryUnavailable):
		return http.StatusPreconditionFailed, "repository_unavailable"
	case errors.Is(err, apperr.ErrUnsupported):
		return http.StatusNotImplemented, "unsupported"
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, "timeout"
	case errors.Is(err, apperr.ErrUnavailable), errors.Is(err, organization.ErrUnavailable):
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
	for _, class := range []error{apperr.ErrInvalid, apperr.ErrNotFound, apperr.ErrForbidden, apperr.ErrConflict, apperr.ErrPreconditionFailed, apperr.ErrGitOpsOwned,
		apperr.ErrNotServed, apperr.ErrUnsupported, apperr.ErrAuthRequired, gitops.ErrRepositoryUnavailable} {
		if errors.Is(err, class) {
			message = strings.TrimPrefix(message, class.Error()+": ")
		}
	}
	return message
}

// problem is a REST error answer: RFC 9457 problem details whose error
// member carries the code and message the MCP tool error carries too.
type problem struct {
	Type   string      `json:"type" doc:"about:blank"`
	Title  string      `json:"title" doc:"The HTTP status's text"`
	Status int         `json:"status" doc:"HTTP status code"`
	Detail string      `json:"detail,omitempty" doc:"What failed, without upstream details"`
	Err    errorDetail `json:"error"`
}

// errorDetail is the error member of a problem.
type errorDetail struct {
	Code    string `json:"code" doc:"Stable error code clients switch on: invalid_request, forbidden, grant_required, not_found, ..."`
	Message string `json:"message" doc:"What failed, without upstream details"`
	// Apps are the provider Apps (muster's names) the person must grant,
	// with code grant_required.
	Apps []string `json:"apps,omitempty" doc:"With grant_required, muster's names of the provider Apps to grant"`
}

func newProblem(status int, detail errorDetail) *problem {
	return &problem{Type: "about:blank", Title: http.StatusText(status), Status: status, Detail: detail.Message, Err: detail}
}

// problem is err's problem details.
func (h *REST) problem(_ context.Context, err error) *problem {
	status, code := statusFor(err)
	detail := errorDetail{Code: code, Message: publicMessage(err, status, code)}
	if grant, ok := errors.AsType[*gitops.ErrGrantRequired](err); ok {
		detail.Apps = []string{grant.App}
	}
	return newProblem(status, detail)
}

func (p *problem) Error() string { return p.Detail }

// GetStatus is the response status (huma.StatusError).
func (p *problem) GetStatus() int { return p.Status }

// ContentType is RFC 9457's media type (huma.ContentTypeFilter).
func (p *problem) ContentType(string) string { return "application/problem+json" }

// There is one huma API per process: its own errors (a refused body or
// parameter) are problems too, so the document and the answers name one
// error type. NewError also builds the error schema of every operation huma
// registers, which is no failure.
func init() {
	huma.NewError = func(status int, message string, errs ...error) huma.StatusError {
		return humaProblem(status, message, errs)
	}
	huma.NewErrorWithContext = func(_ huma.Context, status int, message string, errs ...error) huma.StatusError {
		return humaProblem(status, message, errs)
	}
}

// humaProblem is huma's refusal of a request as a problem: 400
// invalid_request, except a body member the route does not take (422
// invalid_request), a body over the limit (413 request_too_large) and a
// failure of the server (500 internal_error). Any other status huma names
// keeps its own, with invalid_request.
// A refused value is left out of the message: for a missing or unexpected
// member it is the whole request, which can carry secrets.
func humaProblem(status int, message string, errs []error) *problem {
	details := make([]string, 0, len(errs))
	unexpected := false
	for _, err := range errs {
		if err == nil {
			continue
		}
		detail := &huma.ErrorDetail{Message: err.Error()}
		if located, ok := err.(huma.ErrorDetailer); ok {
			detail = located.ErrorDetail()
		}
		unexpected = unexpected || detail.Message == validation.MsgUnexpectedProperty
		if detail.Location != "" {
			details = append(details, detail.Location+": "+detail.Message)
		} else {
			details = append(details, detail.Message)
		}
	}
	if len(details) > 0 {
		message += ": " + strings.Join(slices.Compact(details), "; ")
	}
	switch {
	case status >= http.StatusInternalServerError:
		slog.Error("request failed", "status", status, "error", message)
		return newProblem(status, errorDetail{Code: "internal_error", Message: "the call failed on connector-manager's side; the log has the details"})
	case status == http.StatusRequestEntityTooLarge:
		return newProblem(status, errorDetail{Code: "request_too_large", Message: message})
	case status == http.StatusUnprocessableEntity && unexpected:
		return newProblem(status, errorDetail{Code: codeInvalidRequest, Message: message})
	case status == http.StatusUnprocessableEntity:
		return newProblem(http.StatusBadRequest, errorDetail{Code: codeInvalidRequest, Message: message})
	default:
		return newProblem(status, errorDetail{Code: codeInvalidRequest, Message: message})
	}
}
