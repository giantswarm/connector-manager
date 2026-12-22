package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/gitops"
)

// TestErrorCodes pins each error's status and code, in the REST problem and
// at the start of the MCP tool error's text. Only the caller's own token
// answers 401: mcp-oauth adds the invalid_token challenge to it.
func TestErrorCodes(t *testing.T) {
	for code, tc := range map[string]struct {
		err    error
		status int
	}{
		"invalid_token":        {fmt.Errorf("%w: token expired", apperr.ErrInvalidToken), http.StatusUnauthorized},
		"forbidden":            {fmt.Errorf("%w: entering a credential needs your own sign-in", apperr.ErrForbidden), http.StatusForbidden},
		"grant_required":       {&gitops.GrantRequiredError{App: "github", Reason: "grant it"}, http.StatusForbidden},
		"not_found":            {apperr.ErrNotFound, http.StatusNotFound},
		"conflict":             {apperr.ErrConflict, http.StatusConflict},
		"gitops_owned":         {apperr.ErrGitOpsOwned, http.StatusConflict},
		"precondition_failed":  {apperr.ErrPreconditionFailed, http.StatusPreconditionFailed},
		"namespace_not_served": {apperr.ErrNotServed, http.StatusUnprocessableEntity},
		"internal_error":       {errors.New("private"), http.StatusInternalServerError},
		"unsupported":          {apperr.ErrUnsupported, http.StatusNotImplemented},
		"unavailable":          {apperr.ErrUnavailable, http.StatusServiceUnavailable},
	} {
		t.Run(code, func(t *testing.T) {
			answer := (&REST{}).problem(t.Context(), tc.err)
			require.Equal(t, tc.status, answer.Status)
			require.Equal(t, code, answer.Code)
			require.NotEmpty(t, answer.Title)

			result := errResult(tc.err)
			require.True(t, result.IsError)
			require.Equal(t, code+": "+answer.Detail, result.Content[0].(mcp.TextContent).Text)
		})
	}
}

func TestAGrantRequiredProblemNamesTheApp(t *testing.T) {
	encoded, err := json.Marshal((&REST{}).problem(t.Context(), &gitops.GrantRequiredError{App: "github", Reason: "grant it"}))
	require.NoError(t, err)
	require.JSONEq(t, `{
		"type": "https://github.com/giantswarm/mcp-toolkit/blob/main/docs/problems.md#grant_required",
		"title": "Provider App grant required",
		"status": 403,
		"detail": "grant it",
		"code": "grant_required",
		"apps": ["github"]
	}`, string(encoded))
}
