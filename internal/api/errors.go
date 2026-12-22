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
	problems "github.com/giantswarm/mcp-toolkit/problem"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/gitops"
)

// The problems only connector-manager has.
var (
	// docs/errors.md documents it.
	namespaceNotServed = problems.Type{
		URI:    "https://github.com/giantswarm/connector-manager/blob/main/docs/errors.md#namespace_not_served",
		Title:  "Namespace not served by muster",
		Status: http.StatusUnprocessableEntity,
		Code:   "namespace_not_served",
	}
	preconditionFailed = blank(http.StatusPreconditionFailed, "precondition_failed")
	internalError      = blank(http.StatusInternalServerError, "internal_error")
	timeout            = blank(http.StatusGatewayTimeout, "timeout")
)

// blank is a problem its status describes (RFC 9457 Section 4.2.1).
func blank(status int, code string) problems.Type {
	return problems.Type{URI: "about:blank", Title: http.StatusText(status), Status: status, Code: code}
}

// classify is an error's problem type, the same for REST and MCP.
func classify(err error) problems.Type {
	if _, oversized := errors.AsType[*http.MaxBytesError](err); oversized {
		return problems.RequestTooLarge
	}
	if _, ok := errors.AsType[*gitops.GrantRequiredError](err); ok {
		return problems.GrantRequired
	}
	switch {
	case errors.Is(err, apperr.ErrInvalidToken):
		return problems.InvalidToken
	case errors.Is(err, apperr.ErrForbidden):
		return problems.Forbidden
	case errors.Is(err, apperr.ErrNotFound), errors.Is(err, organization.ErrNotFound):
		return problems.NotFound
	case errors.Is(err, apperr.ErrNotServed):
		return namespaceNotServed
	case errors.Is(err, apperr.ErrInvalid), errors.Is(err, organization.ErrInvalid):
		return problems.InvalidRequest
	case errors.Is(err, apperr.ErrGitOpsOwned):
		return problems.GitOpsOwned
	case errors.Is(err, apperr.ErrConflict), errors.Is(err, organization.ErrConflict):
		return problems.Conflict
	case errors.Is(err, apperr.ErrPreconditionFailed):
		return preconditionFailed
	case errors.Is(err, apperr.ErrUnsupported):
		return problems.Unsupported
	case errors.Is(err, context.DeadlineExceeded):
		return timeout
	case errors.Is(err, apperr.ErrUnavailable), errors.Is(err, organization.ErrUnavailable):
		return problems.Unavailable
	default:
		return internalError
	}
}

// publicMessage is what a caller is told of err: the message of a refusal
// about their own request; for a failure of the server or a dependency, the
// code alone, the details going to the log.
func publicMessage(err error, t problems.Type) string {
	if t.Status >= http.StatusInternalServerError && t.Status != http.StatusNotImplemented {
		slog.Error("call failed", "code", t.Code, "error", err)
		return "the call failed on connector-manager's side; the log has the details"
	}
	message := err.Error()
	// The class's own text opens the message ("forbidden: you may not ..."),
	// and the code says it already.
	for _, class := range []error{apperr.ErrInvalid, apperr.ErrNotFound, apperr.ErrForbidden, apperr.ErrConflict, apperr.ErrPreconditionFailed, apperr.ErrGitOpsOwned,
		apperr.ErrNotServed, apperr.ErrUnsupported, apperr.ErrInvalidToken} {
		if errors.Is(err, class) {
			message = strings.TrimPrefix(message, class.Error()+": ")
		}
	}
	return message
}

// problem is a REST error answer: RFC 9457 problem details with the code the
// MCP tool error carries too.
type problem struct {
	Type   string `json:"type" doc:"The problem type's documentation, or about:blank when the status says it all"`
	Title  string `json:"title" doc:"The problem type's summary, or with about:blank the HTTP status's text"`
	Status int    `json:"status" doc:"HTTP status code"`
	Detail string `json:"detail,omitempty" doc:"What failed, without upstream details"`
	Code   string `json:"code" doc:"Stable error code clients switch on: invalid_request, forbidden, grant_required, not_found, ..."`
	// Apps are the provider Apps (muster's names) the person must grant,
	// with code grant_required.
	Apps []string `json:"apps,omitempty" doc:"With grant_required, muster's names of the provider Apps to grant"`
}

func newProblem(t problems.Type, detail string) *problem {
	return &problem{Type: t.URI, Title: t.Title, Status: t.Status, Detail: detail, Code: t.Code}
}

// problem is err's problem details.
func (h *REST) problem(_ context.Context, err error) *problem {
	t := classify(err)
	answer := newProblem(t, publicMessage(err, t))
	if grant, ok := errors.AsType[*gitops.GrantRequiredError](err); ok {
		answer.Apps = []string{grant.App}
	}
	return answer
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
		return newProblem(blank(status, internalError.Code), "the call failed on connector-manager's side; the log has the details")
	case status == http.StatusRequestEntityTooLarge:
		return newProblem(problems.RequestTooLarge, message)
	case status == http.StatusUnprocessableEntity && !unexpected:
		return newProblem(problems.InvalidRequest, message)
	default:
		return newProblem(blank(status, problems.InvalidRequest.Code), message)
	}
}
