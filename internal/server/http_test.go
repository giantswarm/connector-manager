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
	"github.com/giantswarm/mcp-toolkit/httpx"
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
	svc := service.New(nil, service.Config{MusterNamespace: "agent-platform"}, nil)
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

// A proxy in the same pod forwards to a loopback listener with the public
// Host: refused on both listeners until it is an allowed host, by the origin
// check and by mcp-go's DNS rebinding check alike. A trusted browser origin
// is served, any other refused; the probes stay open.
func TestOriginPolicy(t *testing.T) {
	const publicHost = "connector-manager.example.test"
	svc := service.New(nil, service.Config{MusterNamespace: "agent-platform"}, nil)
	newServer := func(t *testing.T, origins httpx.OriginPolicy) *Server {
		t.Helper()
		srv, err := New(Config{Addr: "127.0.0.1:0", MCPAddr: "127.0.0.1:0", MCPPath: "/mcp", Origins: origins}, svc, api.NewMCPServer(svc, buildinfo.Info{Version: "test"}), slog.New(slog.NewTextHandler(io.Discard, nil)))
		require.NoError(t, err)
		return srv
	}
	status := func(t *testing.T, h http.Handler, method, path, host, origin string) int {
		t.Helper()
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		}
		listener := httptest.NewServer(h)
		defer listener.Close()
		req, err := http.NewRequestWithContext(t.Context(), method, listener.URL+path, body)
		require.NoError(t, err)
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := listener.Client().Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode
	}
	rest := func(t *testing.T, srv *Server, host, origin string) int {
		return status(t, srv.RESTHandler(), http.MethodGet, "/api/v1/openapi.yaml", host, origin)
	}
	mcp := func(t *testing.T, srv *Server, host, origin string) int {
		return status(t, srv.MCPHandler(), http.MethodPost, "/mcp", host, origin)
	}

	open := newServer(t, httpx.OriginPolicy{})
	assert.Equal(t, http.StatusForbidden, rest(t, open, publicHost, ""))
	assert.Equal(t, http.StatusForbidden, mcp(t, open, publicHost, ""))
	assert.Equal(t, http.StatusOK, status(t, open.RESTHandler(), http.MethodGet, "/healthz", publicHost, ""), "the probes are not checked")
	assert.Equal(t, http.StatusForbidden, rest(t, open, "localhost", "https://portal.example.test"))

	proxied := newServer(t, httpx.OriginPolicy{AllowedHosts: []string{publicHost}})
	assert.Equal(t, http.StatusOK, rest(t, proxied, publicHost, ""))
	assert.Equal(t, http.StatusOK, mcp(t, proxied, publicHost, ""))

	trusted := newServer(t, httpx.OriginPolicy{TrustedOrigins: []string{"https://portal.example.test"}})
	assert.Equal(t, http.StatusOK, rest(t, trusted, "localhost", "https://portal.example.test"))
	assert.Equal(t, http.StatusOK, mcp(t, trusted, "localhost", "https://portal.example.test"))
	assert.Equal(t, http.StatusForbidden, rest(t, trusted, "localhost", "https://attacker.example.test"))
	assert.Equal(t, http.StatusForbidden, mcp(t, trusted, "localhost", "https://attacker.example.test"))

	_, err := New(Config{Addr: "127.0.0.1:0", Origins: httpx.OriginPolicy{TrustedOrigins: []string{"portal.example.test"}}}, svc, nil, nil)
	require.Error(t, err)
}
