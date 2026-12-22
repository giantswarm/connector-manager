// Package apperr holds the error classes every layer of connector-manager
// wraps its refusals in. The api package maps each class to one HTTP status
// and one public code, the same for REST and MCP.
package apperr

import "errors"

var (
	// ErrInvalid is a request the caller can correct.
	ErrInvalid = errors.New("invalid request")
	// ErrNotFound is a connector that does not exist, or an organization
	// that does not exist or the caller is not authorized for.
	ErrNotFound = errors.New("not found")
	// ErrForbidden is a caller whose permissions do not allow the call.
	ErrForbidden = errors.New("forbidden")
	// ErrConflict is a write the current state of the connector or its
	// repository does not allow.
	ErrConflict = errors.New("conflict")
	// ErrPreconditionFailed is a write whose ifMatch names a connector that
	// has changed since the caller read it.
	ErrPreconditionFailed = errors.New("precondition failed")
	// ErrGitOpsOwned is a live write on a connector Flux applies from git.
	ErrGitOpsOwned = errors.New("gitops_owned")
	// ErrNotServed is an organization namespace muster does not serve.
	ErrNotServed = errors.New("namespace not served")
	// ErrUnsupported is a call this installation does not offer, such as
	// commit mode without a GitHub token exchange.
	ErrUnsupported = errors.New("unsupported")
	// ErrUnavailable is a dependency that does not answer.
	ErrUnavailable = errors.New("unavailable")
	// ErrInvalidToken is the caller's own token, missing or refused: a new
	// one fixes it. No other missing or refused credential is one.
	ErrInvalidToken = errors.New("invalid token")
)
