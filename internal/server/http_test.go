package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-oauth/providers/oidc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/connector-manager/internal/api"
	"github.com/giantswarm/connector-manager/internal/buildinfo"
	"github.com/giantswarm/connector-manager/internal/service"
)

// TestListenersKeepRESTAndMCPApart: the REST listener serves no MCP and the
// MCP listener no REST, so the network policy that admits muster alone to
// the MCP port holds for the MCP tools.
func TestListenersKeepRESTAndMCPApart(t *testing.T) {
	svc := service.New(nil, service.Config{DefaultNamespace: "agent-platform"}, nil)
	srv, err := New(Config{Addr: "127.0.0.1:0", MCPAddr: "127.0.0.1:0", MCPPath: "/mcp"}, svc, api.NewMCPServer(svc, buildinfo.Info{Version: "test"}), slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)

	status := func(h http.Handler, method, path string) int {
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		}
		req := httptest.NewRequest(method, path, body)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	assert.Equal(t, http.StatusOK, status(srv.RESTHandler(), http.MethodGet, "/api/v1/openapi.yaml"))
	assert.Equal(t, http.StatusOK, status(srv.RESTHandler(), http.MethodGet, "/healthz"))
	assert.Equal(t, http.StatusNotFound, status(srv.RESTHandler(), http.MethodPost, "/mcp"), "no MCP on the REST listener")
	assert.Equal(t, http.StatusOK, status(srv.MCPHandler(), http.MethodPost, "/mcp"))
	assert.Equal(t, http.StatusNotFound, status(srv.MCPHandler(), http.MethodGet, "/api/v1/openapi.yaml"), "no REST on the MCP listener")
}

// TestDelegatedTokensAreRefused: a validated token that carries an actor
// (RFC 8693 act) never reaches a tool.
func TestDelegatedTokensAreRefused(t *testing.T) {
	reached := false
	next := refuseDelegated(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusNoContent)
	}))
	serve := func(user *providers.UserInfo) int {
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		req = req.WithContext(handler.ContextWithUserInfo(req.Context(), user))
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, req)
		return rec.Code
	}
	assert.Equal(t, http.StatusForbidden, serve(&providers.UserInfo{ID: "alice", ActorSubject: "system:serviceaccount:kagent:agent"}))
	assert.False(t, reached, "an agent acting for alice")
	assert.Equal(t, http.StatusForbidden, serve(&providers.UserInfo{ID: "alice", ActorChain: []oidc.ActorClaim{{Subject: "agent"}}}))
	assert.False(t, reached)
	assert.Equal(t, http.StatusNoContent, serve(&providers.UserInfo{ID: "alice", Issuer: "https://dex.example.com"}))
	assert.True(t, reached, "alice herself")
}
