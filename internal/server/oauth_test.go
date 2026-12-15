package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/giantswarm/mcp-oauth/oauthtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/giantswarm/connector-manager/internal/api"
	"github.com/giantswarm/connector-manager/internal/buildinfo"
	"github.com/giantswarm/connector-manager/internal/kube"
	"github.com/giantswarm/connector-manager/internal/service"
)

const (
	serverIssuer = "https://connector-manager.example.test"
	platformNS   = "agent-platform"
)

// kubeAPI is a Kubernetes API server that records the bearer of every
// request and the verb of every access review, and allows every review: the
// review's decision is the API server's, so what this server must get right
// is the identity it asks for.
type kubeAPI struct {
	mu      sync.Mutex
	bearers map[string][]string // path -> Authorization headers
	verbs   []string            // the verb of each access review
}

func (k *kubeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	isReview := r.Method == http.MethodPost && r.URL.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews"
	verb := ""
	if isReview {
		// The typed client may send protobuf: the scheme's decoder reads
		// either.
		body, _ := io.ReadAll(r.Body)
		if obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, nil); err == nil {
			if review, ok := obj.(*authorizationv1.SelfSubjectAccessReview); ok && review.Spec.ResourceAttributes != nil {
				verb = review.Spec.ResourceAttributes.Verb
			}
		}
	}
	k.mu.Lock()
	k.bearers[r.URL.Path] = append(k.bearers[r.URL.Path], r.Header.Get("Authorization"))
	if isReview {
		k.verbs = append(k.verbs, verb)
	}
	k.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case isReview:
		_, _ = io.WriteString(w, `{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","status":{"allowed":true}}`)
	case r.URL.Path == "/apis/muster.giantswarm.io/v1alpha1/namespaces/"+platformNS+"/mcpservers":
		_, _ = io.WriteString(w, `{"apiVersion":"muster.giantswarm.io/v1alpha1","kind":"MCPServerList","metadata":{},"items":[]}`)
	default:
		http.NotFound(w, r)
	}
}

func (k *kubeAPI) seen(path string) []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.bearers[path]...)
}

func (k *kubeAPI) reviewed() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.verbs...)
}

func (k *kubeAPI) reset() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.bearers = map[string][]string{}
	k.verbs = nil
}

// TestOAuthActsAsThePerson runs both listeners as the resource server the
// chart configures (mcp-oauth's trusted OpenID Provider, no authorization
// server of its own) against a fake Dex and a recording Kubernetes API: a
// call without a token gets the challenge that names the protected-resource
// metadata, a delegated token is refused before any Kubernetes call, and the
// person's ID token is the bearer of the access reviews (the call's check and
// its permissions) and the read, through REST and through stateless MCP
// calls.
func TestOAuthActsAsThePerson(t *testing.T) {
	idp := oauthtest.New(t)
	settings := oauthtest.Settings(t, map[string]string{
		"OAUTH_ISSUER":                         serverIssuer,
		"OAUTH_ENABLE_AUTHORIZATION_SERVER":    "false",
		"OAUTH_AUTHORIZATION_SERVERS":          idp.Issuer,
		"OAUTH_REQUIRE_RESOURCE_ACCESS_TOKENS": "false",
		"OAUTH_TRUSTED_ISSUERS": idp.TrustedIssuers(t, []string{"agent-platform", "dex-k8s-authenticator"}, map[string]any{
			"openIDProvider": true, "acceptedTypHeaders": []string{"", "JWT"}, "allowPrivateIPJWKSHosts": []string{oauthtest.IssuerHost},
		}),
	})

	apiServer := &kubeAPI{bearers: map[string][]string{}}
	kubeServer := httptest.NewServer(apiServer)
	t.Cleanup(kubeServer.Close)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters: [{name: test, cluster: {server: "`+kubeServer.URL+`"}}]
users: [{name: connector-manager, user: {}}]
contexts: [{name: test, context: {cluster: test, user: connector-manager}}]
current-context: test
`), 0o600))
	clients, err := kube.New(kube.Config{Kubeconfig: kubeconfig, AsCaller: true})
	require.NoError(t, err)

	log := slog.New(slog.DiscardHandler)
	svc := service.New(clients, service.Config{MusterNamespace: platformNS}, log)
	srv, err := New(Config{Addr: "127.0.0.1:0", MCPAddr: "127.0.0.1:0", MCPPath: "/mcp", OAuth: &OAuthConfig{Settings: settings}},
		svc, api.NewMCPServer(svc, buildinfo.Info{Version: "test"}), log)
	require.NoError(t, err)

	serve := func(h http.Handler, method, path, bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	listConnectors := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_connectors","arguments":{}}}`
	reviews, reads := "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews", "/apis/muster.giantswarm.io/v1alpha1/namespaces/"+platformNS+"/mcpservers"

	t.Run("a call without a token is challenged with its protected-resource metadata", func(t *testing.T) {
		for _, c := range []struct {
			handler      http.Handler
			method, path string
			body         string
			resource     string
		}{
			{srv.RESTHandler(), http.MethodGet, "/api/v1/connectors", "", "/api/v1"},
			{srv.MCPHandler(), http.MethodPost, "/mcp", listConnectors, "/mcp"},
		} {
			rec := serve(c.handler, c.method, c.path, "", c.body)
			require.Equal(t, http.StatusUnauthorized, rec.Code, c.path)
			challenge := rec.Header().Get("WWW-Authenticate")
			assert.Contains(t, challenge, "Bearer", c.path)
			assert.Contains(t, challenge, `resource_metadata="`+serverIssuer+"/.well-known/oauth-protected-resource"+c.resource+`"`, c.path)

			rec = serve(c.handler, http.MethodGet, "/.well-known/oauth-protected-resource"+c.resource, "", "")
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var metadata struct {
				Resource             string   `json:"resource"`
				AuthorizationServers []string `json:"authorization_servers"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &metadata))
			assert.Equal(t, serverIssuer+c.resource, metadata.Resource)
			assert.Equal(t, []string{idp.Issuer}, metadata.AuthorizationServers)
		}
		assert.Empty(t, apiServer.seen(reviews))
	})

	t.Run("a delegated token is refused before any Kubernetes call", func(t *testing.T) {
		apiServer.reset()
		delegated := idp.IDToken(t, []string{"agent-platform"}, map[string]any{"azp": "agent-platform", "act": map[string]any{"sub": "system:serviceaccount:kagent:agent"}})
		assert.Equal(t, http.StatusForbidden, serve(srv.RESTHandler(), http.MethodGet, "/api/v1/connectors", delegated, "").Code)
		assert.Equal(t, http.StatusForbidden, serve(srv.MCPHandler(), http.MethodPost, "/mcp", delegated, listConnectors).Code)
		assert.Empty(t, apiServer.seen(reviews))
		assert.Empty(t, apiServer.seen(reads))
	})

	person := idp.IDToken(t, []string{"agent-platform"}, map[string]any{"azp": "agent-platform"})

	t.Run("REST: the person's ID token is the bearer of the reviews and the read", func(t *testing.T) {
		apiServer.reset()
		rec := serve(srv.RESTHandler(), http.MethodGet, "/api/v1/connectors", person, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, []string{"list", "create"}, apiServer.reviewed(), "the call's check, then createConnectors")
		assert.Equal(t, []string{"Bearer " + person, "Bearer " + person}, apiServer.seen(reviews))
		assert.Equal(t, []string{"Bearer " + person}, apiServer.seen(reads))
	})

	t.Run("MCP: stateless calls, each without initialize or a session, act as the person", func(t *testing.T) {
		apiServer.reset()
		for range 2 {
			rec := serve(srv.MCPHandler(), http.MethodPost, "/mcp", person, listConnectors)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Empty(t, rec.Header().Get("Mcp-Session-Id"))
			assert.NotContains(t, rec.Body.String(), `"isError"`)
			assert.Contains(t, rec.Body.String(), `\"connectors\": []`)
		}
		assert.Equal(t, []string{"list", "create", "list", "create"}, apiServer.reviewed(), "each call's check, then its createConnectors")
		assert.Equal(t, []string{"Bearer " + person, "Bearer " + person, "Bearer " + person, "Bearer " + person}, apiServer.seen(reviews))
		assert.Equal(t, []string{"Bearer " + person, "Bearer " + person}, apiServer.seen(reads))
	})
}
