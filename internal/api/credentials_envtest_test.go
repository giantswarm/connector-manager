package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/giantswarm/credential-api/client"
	"github.com/giantswarm/gitops-commit/sopsenc"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/service"
)

// The fake credential-api's page origin and the suffix it gives new Secrets.
const (
	pageOrigin   = "https://credentials.example.test"
	secretSuffix = "-x7k2q"
	managerToken = "manager-token" // #nosec G101 -- a test token
	musterURL    = "https://muster.example.test"
)

// fakeCredentialAPI is credential-api's manager API: it keeps operations,
// and save stands for the person who enters the value on its page.
type fakeCredentialAPI struct {
	t      *testing.T
	h      *harness
	mu     sync.Mutex
	ops    map[string]*fakeOperation
	order  []string
	server *httptest.Server
}

type fakeOperation struct {
	request client.Request
	status  client.Status
}

func newFakeCredentialAPI(t *testing.T, h *harness) *fakeCredentialAPI {
	f := &fakeCredentialAPI{t: t, h: h, ops: map[string]*fakeOperation{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/operations", f.open)
	mux.HandleFunc("GET /v1/operations/{id}", f.read)
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+managerToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.server.Close)
	api, err := client.New(f.server.URL, func(context.Context) (string, error) { return managerToken, nil }, f.server.Client())
	require.NoError(t, err)
	h.svc.WithCredentials(service.CredentialConfig{API: api, MusterURL: musterURL})
	return f
}

func (f *fakeCredentialAPI) open(w http.ResponseWriter, r *http.Request) {
	var request client.Request
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&request); err != nil || len(request.Fields.Properties) == 0 || len(request.Consumers) == 0 ||
		(request.Mode == client.ModeCommit) != (len(request.Recipients) > 0) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, op := range f.ops {
		if op.request.RequestID != request.RequestID {
			continue
		}
		if !reflect.DeepEqual(op.request, request) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		status := op.status
		status.File = ""
		writeFake(w, http.StatusOK, status)
		return
	}
	id := fmt.Sprintf("op-%d", len(f.ops)+1)
	op := &fakeOperation{request: request, status: client.Status{ID: id, State: client.StatePending, Mode: request.Mode, ExpiresAt: time.Now().Add(15 * time.Minute), URL: pageOrigin + "/credentials/" + id}}
	f.ops[id] = op
	f.order = append(f.order, id)
	writeFake(w, http.StatusCreated, op.status)
}

func (f *fakeCredentialAPI) read(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	op, ok := f.ops[r.PathValue("id")]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	writeFake(w, http.StatusOK, op.status)
}

// latest is the operation opened last.
func (f *fakeCredentialAPI) latest(t *testing.T) fakeOperation {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	require.NotEmpty(t, f.order, "an operation is open")
	return *f.ops[f.order[len(f.order)-1]]
}

func (f *fakeCredentialAPI) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.ops)
}

// saveOptions change what a save writes, for a file that does not match its
// operation.
type saveOptions struct {
	namespace string
}

// save is the person's save of operation id on the page: in mode apply the
// Secret's write as user, in mode commit the encrypted file.
func (f *fakeCredentialAPI) save(t *testing.T, user, id string, opts saveOptions) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	op := f.ops[id]
	require.NotNil(t, op)
	name := op.request.Secret
	if op.request.Verb == client.VerbCreate {
		name += secretSuffix
	}
	data := map[string][]byte{}
	for key := range op.request.Fields.Properties {
		data[key] = []byte("value-" + key + "-" + id)
	}
	if op.request.Mode == client.ModeApply {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: op.request.Namespace,
			Annotations: map[string]string{"credential.giantswarm.io/operation": id}}, Type: corev1.SecretTypeOpaque, Data: data}
		secrets := f.h.clients.users[user].Clientset.CoreV1().Secrets(op.request.Namespace)
		var err error
		if op.request.Verb == client.VerbCreate {
			_, err = secrets.Create(f.h.ctx, secret, metav1.CreateOptions{})
		} else {
			_, err = secrets.Update(f.h.ctx, secret, metav1.UpdateOptions{})
		}
		require.NoError(t, err, "the person's write of Secret %s", name)
	} else {
		namespace := op.request.Namespace
		if opts.namespace != "" {
			namespace = opts.namespace
		}
		file, err := sopsenc.EncryptSecret(sopsenc.Secret{Name: name, Namespace: namespace, Data: data}, op.request.Recipients)
		require.NoError(t, err)
		op.status.File = string(file)
	}
	op.status.State, op.status.Secret = client.StateComplete, name
	return name
}

func writeFake(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthSpec() map[string]any {
	spec := plainSpec()
	spec["auth"] = map[string]any{"type": "oauth", "authorizationServer": map[string]any{"issuer": "https://auth.example.com"}}
	return spec
}

func apiKey(header string) map[string]any {
	return map[string]any{"type": connector.CredentialAPIKey, "header": header}
}

func (h *harness) result(text string) service.Result {
	h.t.Helper()
	var res service.Result
	require.NoError(h.t, json.Unmarshal([]byte(text), &res), text)
	return res
}

func (h *harness) secretExists(ns, name string) bool {
	h.t.Helper()
	_, err := h.typed.CoreV1().Secrets(ns).Get(h.ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false
	}
	require.NoError(h.t, err)
	return true
}

func nested(t *testing.T, obj *unstructured.Unstructured, fields ...string) any {
	t.Helper()
	v, found, err := unstructured.NestedFieldNoCopy(obj.Object, fields...)
	require.NoError(t, err)
	require.True(t, found, "%v in %v", fields, obj.Object)
	return v
}

// TestEnvtestCredentials is a connector's stored key at the tool seam: the
// value entered on credential-api's page (a fake of its manager API), the
// Secret written by the person, the connector naming it.
func TestEnvtestCredentials(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run via `make test-envtest`")
	}
	h := newHarness(t)
	api := newFakeCredentialAPI(t, h)
	const searchSecret = "tenant-credential-connector-search" + secretSuffix // #nosec G101 -- a Secret's name

	t.Run("an API key connector: a new key in mode apply lands once the person saved it", func(t *testing.T) {
		args := map[string]any{"name": "search", "namespace": orgNS, "spec": plainSpec(), "credential": apiKey("X-API-Key")}
		text, isErr := h.tool("orgadmin", ToolCreateConnector, args)
		require.True(t, isErr, text)
		op := api.latest(t)
		assert.True(t, strings.HasPrefix(text, "url_elicitation_required: Enter the API key of header X-API-Key on credential-api's page."), text)
		assert.NotContains(t, text, pageOrigin, "the page's URL does not pass through the model")
		assert.Contains(t, text, "Dev Portal")
		assert.Equal(t, client.Request{ // #nosec G101 -- a Secret's name, no value
			RequestID: op.request.RequestID, Person: client.Person{Issuer: "https://dex.example.test", Subject: "orgadmin"},
			Namespace: orgNS, Secret: "tenant-credential-connector-search", Mode: client.ModeApply, Verb: client.VerbCreate,
			Fields: client.Fields{Type: "object", Required: []string{"api_key"}, Properties: map[string]client.Field{
				"api_key": {Type: "string", Title: "API key", WriteOnly: true, MinLength: 1, Description: op.request.Fields.Properties["api_key"].Description},
			}},
			Consumers:   []client.Consumer{{Kind: "MCPServer", Name: "search"}},
			Description: "Connector org-acme/search sends this value as header X-API-Key.",
		}, op.request)
		h.assertAbsent(orgNS, "search")

		_, isErr = h.tool("orgadmin", ToolCreateConnector, args)
		require.True(t, isErr)
		assert.Equal(t, 1, api.count(), "the repeated call finds the same operation")

		api.save(t, "orgadmin", op.status.ID, saveOptions{})
		text, isErr = h.tool("orgadmin", ToolCreateConnector, args)
		require.False(t, isErr, text)
		res := h.result(text)
		require.NotNil(t, res.Credential)
		assert.Equal(t, service.CredentialSaved, res.Credential.State)
		assert.Equal(t, searchSecret, res.Credential.Secret)
		assert.NotContains(t, text, "value-api_key")
		assert.Equal(t, []any{map[string]any{"name": "X-API-Key", "valueFrom": map[string]any{"type": "Secret", "name": searchSecret, "key": "api_key"}}},
			nested(t, h.get(orgNS, "search"), "spec", "headersFrom"))
	})

	t.Run("an API key connector: a new key in mode commit lands in one pull request with the connector", func(t *testing.T) {
		args := map[string]any{"name": "wiki", "namespace": gitOrgNS, "spec": plainSpec(), "credential": apiKey("Authorization"), "mode": service.ModeCommit}
		before := len(h.remote.PullRequests())
		_, isErr := h.tool("gitadmin", ToolCreateConnector, args)
		require.True(t, isErr)
		op := api.latest(t)
		assert.Equal(t, client.ModeCommit, op.request.Mode)
		assert.Equal(t, []string{h.recipient}, op.request.Recipients)
		assert.Len(t, h.remote.PullRequests(), before, "no pull request before the value is saved")

		name := api.save(t, "gitadmin", op.status.ID, saveOptions{})
		text, isErr := h.tool("gitadmin", ToolCreateConnector, args)
		require.False(t, isErr, text)
		res := h.result(text)
		assert.Equal(t, service.CredentialCommitted, res.Credential.State)
		require.NotNil(t, res.Commit)
		assert.NotEmpty(t, res.Commit.PullRequest)
		assert.Contains(t, h.prFile(gitopsRepo, "platform/connector-manager/org-git.wiki.yaml"), "name: "+name)
		file := h.prFile(gitopsRepo, "platform/connector-manager/"+name+"-secret.enc.yaml")
		found, err := sopsenc.InspectSecret([]byte(file))
		require.NoError(t, err, "the encrypted Secret lands as credential-api made it")
		assert.Equal(t, gitOrgNS, found.Namespace)
		assert.NotContains(t, file, "value-api_key")
		h.assertAbsent(gitOrgNS, "wiki")
		assert.False(t, h.secretExists(gitOrgNS, name), "nothing is written live in mode commit")
	})

	t.Run("an OAuth client connector: a new client in mode apply, with muster's callback URL to register", func(t *testing.T) {
		args := map[string]any{"name": "tracker", "namespace": orgNS, "spec": oauthSpec(), "credential": map[string]any{"type": connector.CredentialOAuthClient}}
		callback := musterURL + "/oauth/ns/" + orgNS + "/callback"
		text, isErr := h.tool("orgadmin", ToolCreateConnector, args)
		require.True(t, isErr, text)
		assert.Contains(t, text, "First register "+callback+" as the client's callback URL at the authorization server.")
		assert.NotContains(t, text, pageOrigin)
		op := api.latest(t)
		assert.Equal(t, []string{"client_id", "client_secret"}, op.request.Fields.Required)
		assert.Contains(t, op.request.Description, "Register this callback URL (redirect URI) with the client at the authorization server: "+callback)

		name := api.save(t, "orgadmin", op.status.ID, saveOptions{})
		text, isErr = h.tool("orgadmin", ToolCreateConnector, args)
		require.False(t, isErr, text)
		res := h.result(text)
		assert.Equal(t, callback, res.Credential.CallbackURL)
		assert.Equal(t, map[string]any{"name": name, "clientIdKey": "client_id", "clientSecretKey": "client_secret"},
			nested(t, h.get(orgNS, "tracker"), "spec", "auth", "authorizationServer", "clientCredentialsSecretRef"))
	})

	t.Run("an OAuth client connector: a new client in mode commit", func(t *testing.T) {
		args := map[string]any{"name": "tickets", "namespace": gitOrgNS, "spec": oauthSpec(), "credential": map[string]any{"type": connector.CredentialOAuthClient}, "mode": service.ModeCommit}
		text, isErr := h.tool("gitadmin", ToolCreateConnector, args)
		require.True(t, isErr)
		assert.Contains(t, text, musterURL+"/oauth/ns/"+gitOrgNS+"/callback")
		op := api.latest(t)
		name := api.save(t, "gitadmin", op.status.ID, saveOptions{})
		text, isErr = h.tool("gitadmin", ToolCreateConnector, args)
		require.False(t, isErr, text)
		res := h.result(text)
		assert.Equal(t, musterURL+"/oauth/ns/"+gitOrgNS+"/callback", res.Credential.CallbackURL)
		assert.Contains(t, h.prFile(gitopsRepo, "platform/connector-manager/org-git.tickets.yaml"), "clientIdKey: client_id")
		found, err := sopsenc.InspectSecret([]byte(h.prFile(gitopsRepo, "platform/connector-manager/"+name+"-secret.enc.yaml")))
		require.NoError(t, err)
		assert.Equal(t, []string{"client_id", "client_secret"}, found.Keys)
	})

	t.Run("a connector may name an existing Secret: no operation, admission decides", func(t *testing.T) {
		_, err := h.typed.CoreV1().Secrets(orgNS).Create(h.ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "shared-key"}, StringData: map[string]string{"api_key": "x"}}, metav1.CreateOptions{})
		require.NoError(t, err)
		before := api.count()
		credential := apiKey("Authorization")
		credential["secret"] = "shared-key"
		text, isErr := h.tool("orgadmin", ToolCreateConnector, map[string]any{"name": "reuse", "namespace": orgNS, "spec": plainSpec(), "credential": credential})
		require.False(t, isErr, text)
		assert.Equal(t, service.CredentialExisting, h.result(text).Credential.State)
		assert.Equal(t, before, api.count(), "nobody enters a value")
		assert.Equal(t, "shared-key", nested(t, h.get(orgNS, "reuse"), "spec", "headersFrom").([]any)[0].(map[string]any)["valueFrom"].(map[string]any)["name"])

		credential["secret"] = "no-such-key"
		text, isErr = h.tool("orgadmin", ToolCreateConnector, map[string]any{"name": "missing", "namespace": orgNS, "spec": plainSpec(), "credential": credential})
		require.True(t, isErr)
		assert.True(t, strings.HasPrefix(text, "invalid_request: Secret no-such-key does not exist"), text)

		credential["secret"] = searchSecret
		text, isErr = h.tool("orgadmin", ToolCreateConnector, map[string]any{"name": "search-2", "namespace": orgNS, "spec": plainSpec(), "credential": credential})
		require.False(t, isErr, text)
	})

	t.Run("a rotation enters a new value of the Secret every connector naming it sends", func(t *testing.T) {
		before := h.secretData(orgNS, searchSecret)
		credential := apiKey("X-API-Key")
		credential["rotate"] = true
		args := map[string]any{"name": "search", "namespace": orgNS, "spec": plainSpec(), "credential": credential}
		_, isErr := h.tool("orgadmin", ToolUpdateConnector, args)
		require.True(t, isErr)
		op := api.latest(t)
		assert.Equal(t, client.VerbUpdate, op.request.Verb)
		assert.Equal(t, searchSecret, op.request.Secret)
		assert.Equal(t, []client.Consumer{{Kind: "MCPServer", Name: "search"}, {Kind: "MCPServer", Name: "search-2"}}, op.request.Consumers)
		assert.Equal(t, []string{"api_key"}, op.request.Fields.Required)

		api.save(t, "orgadmin", op.status.ID, saveOptions{})
		text, isErr := h.tool("orgadmin", ToolUpdateConnector, args)
		require.False(t, isErr, text)
		res := h.result(text)
		assert.Equal(t, service.CredentialSaved, res.Credential.State)
		assert.Contains(t, res.Credential.Next, "every connector naming it sends the new value")
		assert.NotEqual(t, before, h.secretData(orgNS, searchSecret))
		assert.Equal(t, searchSecret, nested(t, h.get(orgNS, "search"), "spec", "headersFrom").([]any)[0].(map[string]any)["valueFrom"].(map[string]any)["name"])
	})

	t.Run("an editor who may not write Secrets is refused by the dry run, before any page opens", func(t *testing.T) {
		before := api.count()
		text, isErr := h.tool("orgeditor", ToolCreateConnector, map[string]any{"name": "sneaky", "namespace": orgNS, "spec": plainSpec(), "credential": apiKey("X-API-Key")})
		require.True(t, isErr)
		assert.Equal(t, "forbidden: entering the API key of header X-API-Key needs an organization admin: you may not create Secrets in namespace org-acme, so no page was opened and nothing was written", text)
		assert.Equal(t, before, api.count())
		h.assertAbsent(orgNS, "sneaky")
	})

	t.Run("a dry run checks the Secret's write and the connector's, and opens no page", func(t *testing.T) {
		before := api.count()
		text, isErr := h.tool("orgadmin", ToolCreateConnector, map[string]any{"name": "dry", "namespace": orgNS, "spec": plainSpec(), "credential": apiKey("X-API-Key"), "dryRun": true})
		require.False(t, isErr, text)
		assert.Equal(t, service.CredentialNeeded, h.result(text).Credential.State)
		assert.Equal(t, before, api.count())
		h.assertAbsent(orgNS, "dry")
	})

	t.Run("an encrypted file whose metadata does not match its operation is refused", func(t *testing.T) {
		args := map[string]any{"name": "mismatch", "namespace": gitOrgNS, "spec": plainSpec(), "credential": apiKey("X-API-Key"), "mode": service.ModeCommit}
		_, isErr := h.tool("gitadmin", ToolCreateConnector, args)
		require.True(t, isErr)
		op := api.latest(t)
		name := api.save(t, "gitadmin", op.status.ID, saveOptions{namespace: orgNS})
		before := len(h.remote.PullRequests())
		text, isErr := h.tool("gitadmin", ToolCreateConnector, args)
		require.True(t, isErr)
		assert.Equal(t, "conflict: credential-api's encrypted file of Secret "+name+" holds Secret org-acme/"+name+"; nothing was written. Call again with another requestId to enter it again", text)
		assert.Len(t, h.remote.PullRequests(), before)
	})

	t.Run("a delete keeps a Secret another connector names and deletes it with the last", func(t *testing.T) {
		text, isErr := h.tool("orgadmin", ToolDeleteConnector, map[string]any{"name": "search", "namespace": orgNS})
		require.False(t, isErr, text)
		assert.Empty(t, h.result(text).DeletedSecrets)
		assert.True(t, h.secretExists(orgNS, searchSecret), "search-2 still names it")

		text, isErr = h.tool("orgadmin", ToolDeleteConnector, map[string]any{"name": "search-2", "namespace": orgNS, "dryRun": true})
		require.False(t, isErr, text)
		assert.Equal(t, []string{searchSecret}, h.result(text).DeletedSecrets)
		assert.True(t, h.secretExists(orgNS, searchSecret), "a dry run deletes nothing")

		text, isErr = h.tool("orgadmin", ToolDeleteConnector, map[string]any{"name": "search-2", "namespace": orgNS})
		require.False(t, isErr, text)
		assert.Equal(t, []string{searchSecret}, h.result(text).DeletedSecrets)
		assert.False(t, h.secretExists(orgNS, searchSecret))

		text, isErr = h.tool("orgadmin", ToolDeleteConnector, map[string]any{"name": "reuse", "namespace": orgNS})
		require.False(t, isErr, text)
		assert.True(t, h.secretExists(orgNS, "shared-key"), "a Secret credential-api did not write for a connector stays")
	})

	t.Run("organization connectors still cannot use muster's identities", func(t *testing.T) {
		exchange := map[string]any{"enabled": true, "connectorId": "giantswarm"}
		exchange["dexTokenEndpoint"] = "https://dex.example.test/token"
		identities := map[string]map[string]any{
			"family":                 {"family": map[string]any{"name": "clusters", "instanceArg": "cluster"}},
			"auth.forwardToken":      {"auth": map[string]any{"type": "none", "forwardToken": true}},
			"auth.tokenExchange":     {"auth": map[string]any{"type": "none", "tokenExchange": exchange}},
			"auth.type sigv4":        {"auth": map[string]any{"type": "sigv4", "sigv4": map[string]any{"region": "eu-west-1"}}, "requestMeta": map[string]any{"AWS_REGION": "eu-west-1"}},
			"auth.requiredAudiences": {"auth": map[string]any{"type": "none", "requiredAudiences": []any{"kubernetes"}}},
		}
		for field, extra := range identities {
			spec := plainSpec()
			for k, v := range extra {
				spec[k] = v
			}
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				text, isErr := h.tool("orgadmin", ToolCreateConnector, map[string]any{"name": "identity", "namespace": orgNS, "spec": spec, "dryRun": true})
				assert.True(c, isErr, text)
				assert.Contains(c, text, "gets no identity from muster: "+field)
			}, 30*time.Second, 200*time.Millisecond, "%s is refused in an organization namespace", field)
		}
		spec := plainSpec()
		spec["auth"] = map[string]any{"type": "none", "principalAudience": "org-acme-principal"}
		text, isErr := h.tool("orgadmin", ToolCreateConnector, map[string]any{"name": "identity", "namespace": orgNS, "spec": spec})
		require.True(t, isErr)
		assert.Contains(t, text, "principalAudience org-acme-principal may not be sent")
		h.assertAbsent(orgNS, "identity")
	})
}

// TestEnvtestCredentialElicitation is the shape of a pending value for each
// protocol revision: an input request of the tool result from 2026-07-28,
// -32042 URLElicitationRequiredError and then notifications/elicitation/complete
// for a 2025-11-25 client that declared URL elicitation, and a refusal with
// the page's link for any other.
func TestEnvtestCredentialElicitation(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run via `make test-envtest`")
	}
	h := newHarness(t)
	api := newFakeCredentialAPI(t, h)
	args := func(name string) map[string]any {
		return map[string]any{"name": name, "namespace": orgNS, "spec": plainSpec(), "credential": apiKey("X-API-Key")}
	}

	t.Run("2026-07-28: an input request of the tool result; a declined one writes nothing", func(t *testing.T) {
		response := h.rawCall(h.as("orgadmin"), toolCall(ToolCreateConnector, args("modern"), modernMeta(true)))
		require.Nil(t, response["error"], response)
		result := response["result"].(map[string]any)
		require.Equal(t, "input_required", result["resultType"])
		requests := result["inputRequests"].(map[string]any)
		require.Len(t, requests, 1)
		op := api.latest(t)
		request := requests[credentialInputPrefix+op.status.ID].(map[string]any)
		assert.Equal(t, string(mcp.MethodElicitationCreate), request["method"])
		params := request["params"].(map[string]any)
		assert.Equal(t, "url", params["mode"])
		assert.Equal(t, op.status.URL, params["url"])
		assert.Equal(t, op.status.ID, params["elicitationId"])

		declined := modernMeta(true)
		declined["inputResponses"] = map[string]any{credentialInputPrefix + op.status.ID: map[string]any{"action": "decline"}}
		response = h.rawCall(h.as("orgadmin"), toolCall(ToolCreateConnector, args("modern"), declined))
		result = response["result"].(map[string]any)
		assert.Equal(t, true, result["isError"])
		h.assertAbsent(orgNS, "modern")

		api.save(t, "orgadmin", op.status.ID, saveOptions{})
		response = h.rawCall(h.as("orgadmin"), toolCall(ToolCreateConnector, args("modern"), modernMeta(true)))
		require.Nil(t, response["error"], response)
		assert.NotEqual(t, true, response["result"].(map[string]any)["isError"], response)
		h.get(orgNS, "modern")
	})

	t.Run("2025-11-25 with URL elicitation: -32042, then the completion notification", func(t *testing.T) {
		session, ctx := h.legacySession(mcp.ProtocolVersion20251125, true)
		response := h.rawCall(ctx, toolCall(ToolCreateConnector, args("legacy"), nil))
		refusal := response["error"].(map[string]any)
		require.EqualValues(t, mcp.URL_ELICITATION_REQUIRED, refusal["code"])
		elicitations := refusal["data"].(map[string]any)["elicitations"].([]any)
		require.Len(t, elicitations, 1)
		op := api.latest(t)
		assert.Equal(t, op.status.URL, elicitations[0].(map[string]any)["url"])
		assert.Equal(t, op.status.ID, elicitations[0].(map[string]any)["elicitationId"])

		api.save(t, "orgadmin", op.status.ID, saveOptions{})
		select {
		case notification := <-session.ch:
			raw, err := json.Marshal(notification)
			require.NoError(t, err)
			assert.Contains(t, string(raw), "notifications/elicitation/complete")
			assert.Contains(t, string(raw), op.status.ID)
		case <-time.After(10 * time.Second):
			t.Fatal("no notifications/elicitation/complete")
		}
		response = h.rawCall(ctx, toolCall(ToolCreateConnector, args("legacy"), nil))
		require.Nil(t, response["error"], response)
		h.get(orgNS, "legacy")
	})

	t.Run("without URL elicitation: a refusal without the page's URL, pointing to a client with URL elicitation or the Dev Portal", func(t *testing.T) {
		_, ctx := h.legacySession(mcp.ProtocolVersion20251125, false)
		response := h.rawCall(ctx, toolCall(ToolCreateConnector, args("plain"), nil))
		require.Nil(t, response["error"], response)
		result := response["result"].(map[string]any)
		assert.Equal(t, true, result["isError"])
		assert.Nil(t, result["structuredContent"])
		content := result["content"].([]any)
		require.Len(t, content, 1, "no resource link")
		text := content[0].(map[string]any)["text"].(string)
		assert.Contains(t, text, "Repeat the call from a client with URL elicitation support, or make the change in the Dev Portal.")
		raw, err := json.Marshal(response)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), pageOrigin)
		assert.NotContains(t, string(raw), api.latest(t).status.ID)
		h.assertAbsent(orgNS, "plain")
	})
}

func (h *harness) secretData(ns, name string) map[string][]byte {
	h.t.Helper()
	secret, err := h.typed.CoreV1().Secrets(ns).Get(h.ctx, name, metav1.GetOptions{})
	require.NoError(h.t, err)
	return secret.Data
}

// rawCall sends one JSON-RPC message and answers the whole response.
func (h *harness) rawCall(ctx context.Context, msg map[string]any) map[string]any {
	h.t.Helper()
	raw, err := json.Marshal(msg)
	require.NoError(h.t, err)
	out, err := json.Marshal(h.mcp.HandleMessage(ctx, raw))
	require.NoError(h.t, err)
	var parsed map[string]any
	require.NoError(h.t, json.Unmarshal(out, &parsed), string(out))
	return parsed
}

func toolCall(name string, args map[string]any, extra map[string]any) map[string]any {
	params := map[string]any{"name": name, "arguments": args}
	for k, v := range extra {
		params[k] = v
	}
	return map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": params}
}

// modernMeta is the _meta of a 2026-07-28 request; withURL declares URL
// elicitation.
func modernMeta(withURL bool) map[string]any {
	capabilities := map[string]any{}
	if withURL {
		capabilities["elicitation"] = map[string]any{"url": map[string]any{}}
	}
	return map[string]any{"_meta": map[string]any{
		mcp.MetaKeyProtocolVersion:    mcp.ProtocolVersion20260728,
		mcp.MetaKeyClientInfo:         map[string]any{"name": "t", "version": "0"},
		mcp.MetaKeyClientCapabilities: capabilities,
	}}
}

// legacySession is a client session of a protocol before 2026-07-28, which
// keeps the capabilities it declared at initialize.
type legacySession struct {
	mu           sync.Mutex
	capabilities mcp.ClientCapabilities
	version      string
	id           string
	ch           chan mcp.JSONRPCNotification
}

func (s *legacySession) Initialize()                                         {}
func (s *legacySession) Initialized() bool                                   { return true }
func (s *legacySession) NotificationChannel() chan<- mcp.JSONRPCNotification { return s.ch }
func (s *legacySession) SessionID() string                                   { return s.id }
func (s *legacySession) GetClientInfo() mcp.Implementation                   { return mcp.Implementation{} }
func (s *legacySession) SetClientInfo(mcp.Implementation)                    {}
func (s *legacySession) GetClientCapabilities() mcp.ClientCapabilities {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capabilities
}
func (s *legacySession) SetClientCapabilities(c mcp.ClientCapabilities) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.capabilities = c
}
func (s *legacySession) ProtocolVersion() string { return s.version }
func (s *legacySession) SetProtocolVersion(v string) {
	s.version = v
}

// legacySession initializes a session of orgadmin with a protocol before
// 2026-07-28 that declares, or not, URL elicitation.
func (h *harness) legacySession(version string, withURL bool) (*legacySession, context.Context) {
	h.t.Helper()
	session := &legacySession{id: fmt.Sprintf("legacy-%v", withURL), ch: make(chan mcp.JSONRPCNotification, 16)}
	require.NoError(h.t, h.mcp.RegisterSession(h.ctx, session))
	h.t.Cleanup(func() { h.mcp.UnregisterSession(context.Background(), session.SessionID()) })
	ctx := h.mcp.WithContext(h.as("orgadmin"), session)
	capabilities := map[string]any{}
	if withURL {
		capabilities["elicitation"] = map[string]any{"url": map[string]any{}}
	}
	res := h.rawCall(ctx, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{
		"protocolVersion": version, "capabilities": capabilities, "clientInfo": map[string]any{"name": "t", "version": "0"},
	}})
	require.Nil(h.t, res["error"], res)
	return session, ctx
}

var _ mcpserver.SessionWithClientInfo = (*legacySession)(nil)
