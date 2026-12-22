package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-oauth/requeststate"
	"github.com/giantswarm/mcp-oauth/security"
	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	"github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	orgv1alpha1 "github.com/giantswarm/organization-operator/api/v1alpha1"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/giantswarm/connector-manager/internal/buildinfo"
	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/gitops"
	"github.com/giantswarm/connector-manager/internal/kube"
	"github.com/giantswarm/connector-manager/internal/service"
)

// The installation of the access tests: muster's namespace, applied from git
// by the Kustomization flux; the Platform public namespace; the organization
// acme's namespace and public namespace, beta's public namespace, and git's
// namespace, applied from git by flux. muster serves the organizations'
// namespaces through its namespace selector.
const (
	platformNS   = "agent-platform"
	publicNS     = "public-agents"
	acme         = "acme"
	orgNS        = "org-acme"
	orgPublicNS  = "public-agents-acme"
	beta         = "beta"
	betaPublicNS = "public-agents-beta"
	gitOrg       = "git"
	gitOrgNS     = "org-git"
)

// The labels agent-platform-operator sets on an organization's namespaces,
// written out here so that a wrong name in the service fails the tests.
const (
	orgLabel    = "agent-platform.giantswarm.io/organization"
	orgUIDLabel = "agent-platform.giantswarm.io/organization-uid"
	spaceLabel  = "agent-platform.giantswarm.io/space"
)

// hostedCredential is the credential in the URL of a GitRepository on a host
// that is not GitHub: no answer and no log line may show it.
const hostedCredential = "fixture-password"

// organizationsGVR is organization-operator's cluster-scoped Organization.
var organizationsGVR = orgv1alpha1.GroupVersion.WithResource("organizations")

var (
	gitopsRepo = forge.Repository{Owner: "giantswarm", Name: "lab-gitops"}
	forgedRepo = forge.Repository{Owner: "giantswarm", Name: "forged-gitops"}
)

// userKey carries the caller's name in a test's context, where production
// carries the caller's ID token.
type userKey struct{}

// envClients hands out the envtest users' clients: the caller's by the name
// in the context, connector-manager's own as the user connector-manager.
type envClients struct {
	own   *kube.Clients
	users map[string]*kube.Clients
}

func (e envClients) Own() *kube.Clients { return e.own }

func (e envClients) Caller(ctx context.Context) (*kube.Clients, error) {
	name, _ := ctx.Value(userKey{}).(string)
	c, ok := e.users[name]
	if !ok {
		return nil, assert.AnError
	}
	return c, nil
}

// harness drives the tools as a client does, through MCP and REST, against
// a kube-apiserver serving muster's MCPServer CRD and its Secret-reference
// admission policy.
type harness struct {
	t       *testing.T
	ctx     context.Context
	cfg     service.Config
	svc     *service.Service
	admin   dynamic.Interface
	typed   kubernetes.Interface
	mcp     *mcpserver.MCPServer
	rest    http.Handler
	remote  *forgetest.Remote
	clients envClients
	logs    *bytes.Buffer
	// beforeWrite, when set, runs before each update or delete of a connector
	// that a caller sends to the API server.
	beforeWrite func()
	// recipient is the age recipient the gitops repository's .sops.yaml
	// names for its secret files, of a key pair made per run.
	recipient string
}

var (
	kustomizationGVR = gitops.KustomizationGVR
	gitRepositoryGVR = gitops.GitRepositoryGVR
)

// TestEnvtestConnectors is seam 1 of the plan: the tools against a real API
// server, callers with and without the rights. Skipped without envtest
// binaries: run via `make test-envtest`.
func TestEnvtestConnectors(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run via `make test-envtest`")
	}
	h := newHarness(t)

	t.Run("a caller without the call's verbs gets the same refusal for an existing Public connector and a missing one", func(t *testing.T) {
		for _, row := range []struct {
			user  string
			tools []string
		}{
			{"outsider", append([]string{ToolGetConnector}, writeTools...)},
			{"viewer", writeTools}, // may get, and write nowhere
		} {
			for _, tool := range row.tools {
				existing, isErr := h.tool(row.user, tool, callArgs(tool, "existing", nil))
				require.True(t, isErr, existing)
				assert.True(t, strings.HasPrefix(existing, "forbidden: "), existing)
				missing, _ := h.tool(row.user, tool, callArgs(tool, "no-such-connector", nil))
				assert.Equal(t, existing, missing, "%s %s: a missing connector answers as an existing one", row.user, tool)
			}
		}
		created, isErr := h.tool("outsider", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "sneaky", "spec": plainSpec()})
		require.True(t, isErr)
		assert.True(t, strings.HasPrefix(created, "forbidden: "), created)
		h.assertAbsent(platformNS, "sneaky")
		after := h.get(platformNS, "existing")
		assert.NotEqual(t, true, after.Object["spec"].(map[string]any)["suspended"], "nothing was written")
	})

	testOwners(t, h)
	t.Run("an organization admin rotates one credential shared by two connectors", func(t *testing.T) {
		testConnectorCredentialRotation(t, h)
	})

	t.Run("a viewer reads connectors with header values hidden and may not write", func(t *testing.T) {
		text, isErr := h.tool("viewer", ToolGetConnector, map[string]any{"name": "existing"})
		require.False(t, isErr, text)
		assert.Contains(t, text, `"X-Muster-Toolset": "(hidden)"`)
		assert.NotContains(t, text, "ops-tools")
		text, isErr = h.tool("viewer", ToolListConnectors, nil)
		require.False(t, isErr, text)
		assert.Contains(t, text, `"name": "existing"`)
		assert.NotContains(t, text, "ops-tools")
		text, isErr = h.tool("viewer", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "viewer-made", "spec": plainSpec()})
		require.True(t, isErr)
		assert.True(t, strings.HasPrefix(text, "forbidden: "), text)
		h.assertAbsent(platformNS, "viewer-made")
	})

	t.Run("an editor creates, dry-runs, updates, suspends, resumes, restarts and deletes in apply mode", func(t *testing.T) {
		text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "docs", "spec": plainSpec(), "dryRun": true})
		require.False(t, isErr, text)
		h.assertAbsent(platformNS, "docs")

		text, isErr = h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "docs", "spec": plainSpec()})
		require.False(t, isErr, text)
		obj := h.get(platformNS, "docs")
		assert.Equal(t, "https://docs.example.com/mcp", obj.Object["spec"].(map[string]any)["url"])
		assert.Equal(t, connector.ManagedBy, obj.GetLabels()[connector.ManagedByLabel])

		// What muster's approval tools wrote stays through an update.
		obj.Object["spec"].(map[string]any)["approval"] = map[string]any{"rule": "Ask"}
		_, err := h.admin.Resource(connector.GVR).Namespace(platformNS).Update(h.ctx, obj, metav1.UpdateOptions{})
		require.NoError(t, err)

		updated := plainSpec()
		updated["description"] = "Product docs"
		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "docs", "spec": updated})
		require.False(t, isErr, text)
		obj = h.get(platformNS, "docs")
		assert.Equal(t, "Product docs", obj.Object["spec"].(map[string]any)["description"])
		assert.Equal(t, map[string]any{"rule": "Ask"}, obj.Object["spec"].(map[string]any)["approval"], "update keeps the approval settings")

		text, isErr = h.tool("editor", ToolSuspendConnector, map[string]any{"name": "docs"})
		require.False(t, isErr, text)
		assert.Equal(t, true, h.get(platformNS, "docs").Object["spec"].(map[string]any)["suspended"])
		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "docs", "spec": updated})
		require.False(t, isErr, text)
		assert.Equal(t, true, h.get(platformNS, "docs").Object["spec"].(map[string]any)["suspended"], "update keeps the suspension")
		text, isErr = h.tool("editor", ToolSuspendConnector, map[string]any{"name": "docs", "suspended": false})
		require.False(t, isErr, text)
		assert.NotEqual(t, true, h.get(platformNS, "docs").Object["spec"].(map[string]any)["suspended"])

		text, isErr = h.tool("editor", ToolRestartConnector, map[string]any{"name": "docs"})
		require.False(t, isErr, text)
		requested, _, _ := unstructured.NestedString(h.get(platformNS, "docs").Object, "spec", "restartRequestedAt")
		assert.NotEmpty(t, requested)

		text, isErr = h.tool("editor", ToolDeleteConnector, map[string]any{"name": "docs", "dryRun": true})
		require.False(t, isErr, text)
		h.get(platformNS, "docs")
		text, isErr = h.tool("editor", ToolDeleteConnector, map[string]any{"name": "docs"})
		require.False(t, isErr, text)
		h.assertAbsent(platformNS, "docs")
	})

	t.Run("the same calls work through REST", func(t *testing.T) {
		status, body := h.call("editor", http.MethodPost, "/api/v1/connectors", map[string]any{"preset": "ask-all", "name": "rest-made", "spec": plainSpec()})
		require.Equal(t, http.StatusCreated, status, string(body))
		status, body = h.call("editor", http.MethodGet, "/api/v1/connectors/rest-made", nil)
		require.Equal(t, http.StatusOK, status, string(body))
		status, body = h.call("editor", http.MethodPatch, "/api/v1/connectors/rest-made", map[string]any{"spec": map[string]any{"description": "via REST"}})
		require.Equal(t, http.StatusOK, status, string(body))
		status, body = h.call("editor", http.MethodPatch, "/api/v1/connectors/rest-made", map[string]any{"spec": map[string]any{"description": nil}})
		require.Equal(t, http.StatusOK, status, string(body))
		spec := h.get(platformNS, "rest-made").Object["spec"].(map[string]any)
		assert.NotContains(t, spec, "description", "null removes the field")
		assert.Equal(t, plainSpec()["url"], spec["url"], "a field left out keeps its stored value")
		status, body = h.call("editor", http.MethodPost, "/api/v1/connectors/rest-made/suspend", map[string]any{})
		require.Equal(t, http.StatusOK, status, string(body))
		assert.Equal(t, true, h.get(platformNS, "rest-made").Object["spec"].(map[string]any)["suspended"])
		status, body = h.call("editor", http.MethodDelete, "/api/v1/connectors/rest-made", nil)
		require.Equal(t, http.StatusOK, status, string(body))
		h.assertAbsent(platformNS, "rest-made")
		status, body = h.call("outsider", http.MethodGet, "/api/v1/connectors/rest-made", nil)
		assert.Equal(t, http.StatusForbidden, status, string(body))
	})

	t.Run("existing Secret references: one the person may get is admitted, another refused in both modes, and a delete leaves the Secret", func(t *testing.T) {
		withKey := plainSpec()
		withKey["headersFrom"] = []any{map[string]any{"name": "Authorization", "valueFrom": map[string]any{"type": "Secret", "name": "kagi-key", "key": "token"}}}
		text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "kagi", "spec": withKey})
		require.False(t, isErr, text)

		withOther := plainSpec()
		withOther["auth"] = map[string]any{"type": "oauth", "authorizationServer": map[string]any{
			"issuer": "https://auth.example.com", "clientCredentialsSecretRef": map[string]any{"name": "other-secret"},
		}}
		for _, mode := range []string{service.ModeApply, service.ModeCommit} {
			text, isErr = h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "other", "spec": withOther, "mode": mode})
			require.True(t, isErr, text)
			assert.True(t, strings.HasPrefix(text, "forbidden: "), text)
			assert.Contains(t, text, "only when they may get it", "the admission policy's own answer")
			h.assertAbsent(platformNS, "other")
		}
		assert.Empty(t, h.remote.PullRequests(), "no pull request for a refused reference")

		text, isErr = h.tool("editor", ToolDeleteConnector, map[string]any{"name": "kagi"})
		require.False(t, isErr, text)
		_, err := h.typed.CoreV1().Secrets(platformNS).Get(h.ctx, "kagi-key", metav1.GetOptions{})
		require.NoError(t, err, "the Secret the connector named stays")
	})

	t.Run("a credential in a plain header value is refused", func(t *testing.T) {
		spec := plainSpec()
		spec["headers"] = map[string]any{"X-Api-Key": "s3cr3t"}
		text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "leaky", "spec": spec})
		require.True(t, isErr)
		assert.True(t, strings.HasPrefix(text, "invalid_request: "), text)
		assert.NotContains(t, text, "s3cr3t")
		h.assertAbsent(platformNS, "leaky")
	})

	t.Run("an organization admin writes in the organization's namespace only", func(t *testing.T) {
		text, isErr := h.tool("orgadmin", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "team", "organization": acme, "spec": plainSpec()})
		require.False(t, isErr, text)
		h.get(orgNS, "team")
		text, isErr = h.tool("orgadmin", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "team", "spec": plainSpec()})
		require.True(t, isErr)
		assert.Equal(t, "forbidden: you may not create connectors (mcpservers.muster.giantswarm.io) in namespace agent-platform", text)
	})

	t.Run("a live edit of a connector managed in git is refused, and mode commit changes it in its repository", func(t *testing.T) {
		spec := plainSpec()
		spec["description"] = "from the portal"
		text, isErr := h.tool("editor", ToolUpdateConnector, map[string]any{"name": "git-managed", "spec": spec})
		require.True(t, isErr)
		assert.True(t, strings.HasPrefix(text, "gitops_owned: "), text)
		assert.Contains(t, text, "mode commit")

		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "git-managed", "spec": spec, "mode": service.ModeCommit})
		require.False(t, isErr, text)
		var res service.Result
		require.NoError(t, json.Unmarshal([]byte(text), &res))
		require.NotNil(t, res.Commit)
		assert.Equal(t, gitopsRepo.String(), res.Commit.Repository)
		assert.NotEmpty(t, res.Commit.PullRequest)
		file := h.prFile(gitopsRepo, "platform/connector-manager/agent-platform.git-managed.yaml")
		assert.Contains(t, file, "from the portal")
		assert.NotContains(t, file, "kustomize.toolkit.fluxcd.io", "Flux's labels are Flux's to set")
		assert.NotEqual(t, "from the portal", h.get(platformNS, "git-managed").Object["spec"].(map[string]any)["description"], "nothing changed live")
	})

	t.Run("a suspension or restart in mode commit starts from the connector's file in git, so what differs live does not go into git", func(t *testing.T) {
		const file = "platform/connector-manager/agent-platform.drifted.yaml"
		const gitURL = "https://drifted-in-git.example.com/mcp"
		for _, row := range []struct {
			tool string
			want map[string]any
			// stamped is the field the tool sets to the time of the call.
			stamped string
		}{
			{tool: ToolSuspendConnector, want: map[string]any{"type": "streamable-http", "url": gitURL, "suspended": true}},
			{tool: ToolRestartConnector, want: map[string]any{"type": "streamable-http", "url": gitURL}, stamped: "restartRequestedAt"},
		} {
			t.Run(row.tool, func(t *testing.T) {
				text, isErr := h.tool("editor", row.tool, map[string]any{"name": "drifted", "mode": service.ModeCommit})
				require.False(t, isErr, text)
				var inPR unstructured.Unstructured
				require.NoError(t, sigsyaml.Unmarshal([]byte(h.prFile(gitopsRepo, file)), &inPR.Object))
				assert.Equal(t, map[string]string{"example.com/team": "docs"}, inPR.GetLabels(), "the labels git holds")
				spec, _, _ := unstructured.NestedMap(inPR.Object, "spec")
				if row.stamped != "" {
					assert.NotEmpty(t, spec[row.stamped])
					delete(spec, row.stamped)
				}
				assert.Equal(t, row.want, spec)
			})
		}
	})

	t.Run("a change in mode commit of a connector whose file in git does not hold it alone is refused, and no pull request opens", func(t *testing.T) {
		before := len(h.remote.PullRequests())
		for name, holds := range map[string]string{
			"misfiled": "its document is not MCPServer misfiled",
			"doubled":  "it holds 2 documents",
		} {
			text, isErr := h.tool("editor", ToolSuspendConnector, map[string]any{"name": name, "mode": service.ModeCommit})
			require.True(t, isErr, text)
			assert.True(t, strings.HasPrefix(text, "conflict: connector agent-platform/"+name+": platform/connector-manager/agent-platform."+name+".yaml"), text)
			assert.Contains(t, text, holds+", so connector-manager does not change it there")
		}
		assert.Len(t, h.remote.PullRequests(), before, "no pull request")
	})

	t.Run("the dry run in mode commit checks the connector of the file in git, with the change", func(t *testing.T) {
		before := len(h.remote.PullRequests())
		text, isErr := h.tool("editor", ToolSuspendConnector, map[string]any{"name": "broken", "mode": service.ModeCommit})
		require.True(t, isErr, text)
		assert.True(t, strings.HasPrefix(text, "invalid_request: suspend connector agent-platform/broken as its file in git holds it: "), text)
		assert.Contains(t, text, "urll")
		assert.Len(t, h.remote.PullRequests(), before, "no pull request")
	})

	t.Run("a connector its file in git makes a Platform server is refused in mode commit before Flux applied the label, as a live Platform server is", func(t *testing.T) {
		before := len(h.remote.PullRequests())
		for tool, args := range map[string]map[string]any{
			ToolUpdateConnector:      {"spec": plainSpec()},
			ToolSuspendConnector:     {},
			ToolRestartConnector:     {},
			ToolSetConnectorApproval: {"approval": map[string]any{"rule": "Ask"}},
			ToolDeleteConnector:      {},
		} {
			for _, dryRun := range []bool{true, false} {
				text, isErr := h.tool("editor", tool, withArg(withArg(withArg(args, "name", "promoted"), "mode", service.ModeCommit), "dryRun", dryRun))
				require.True(t, isErr, "%s: %s", tool, text)
				assert.Equal(t, "not_found: agent-platform/promoted is a Platform server (label "+connector.ToolGroupLabel+"), not a connector: connector-manager neither shows nor changes it", text, tool)
			}
		}
		assert.Len(t, h.remote.PullRequests(), before, "no pull request")
	})

	t.Run("a write that meets a new status is made again, and one that meets another change is a conflict", func(t *testing.T) {
		defer func() { h.beforeWrite = nil }()
		connectors := h.admin.Resource(connector.GVR).Namespace(platformNS)
		count := int64(0)
		newStatus := func(name string) func() {
			return func() {
				h.beforeWrite = nil
				count++
				obj := h.get(platformNS, name)
				obj.Object["status"] = map[string]any{"restartCount": count}
				_, err := connectors.UpdateStatus(h.ctx, obj, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
		}
		text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"name": "reported", "spec": plainSpec(), "preset": "ask-all"})
		require.False(t, isErr, text)

		for _, row := range []struct {
			tool string
			args map[string]any
		}{
			{ToolUpdateConnector, map[string]any{"spec": map[string]any{"description": "changed"}, "etag": h.connector("reported").ETag}},
			{ToolSetConnectorApproval, map[string]any{"approval": map[string]any{"rule": "Block"}}},
		} {
			h.beforeWrite = newStatus("reported")
			text, isErr = h.tool("editor", row.tool, withArg(row.args, "name", "reported"))
			require.False(t, isErr, "%s: %s", row.tool, text)
			require.Nil(t, h.beforeWrite, "the status changed before the write")
		}
		assert.Equal(t, map[string]any{"rule": "Block"}, h.approval(platformNS, "reported"))
		assert.Equal(t, "changed", nested(t, h.get(platformNS, "reported"), "spec", "description"))
		assert.Equal(t, count, nested(t, h.get(platformNS, "reported"), "status", "restartCount"), "the status stays muster's")

		for name, change := range map[string]func(*unstructured.Unstructured){
			"spec": func(obj *unstructured.Unstructured) {
				obj.Object["spec"].(map[string]any)["url"] = "https://theirs.example.com/mcp"
			},
			"label": func(obj *unstructured.Unstructured) {
				obj.SetLabels(map[string]string{connector.ToolGroupLabel: "docs"})
			},
		} {
			for _, tool := range []string{ToolSuspendConnector, ToolDeleteConnector} {
				obj := connectorObject(platformNS, "contested", plainSpec())
				_, err := connectors.Create(h.ctx, obj, metav1.CreateOptions{})
				require.NoError(t, err)
				h.beforeWrite = func() {
					h.beforeWrite = nil
					theirs := h.get(platformNS, "contested")
					change(theirs)
					_, err := connectors.Update(h.ctx, theirs, metav1.UpdateOptions{})
					require.NoError(t, err)
				}
				text, isErr = h.tool("editor", tool, map[string]any{"name": "contested"})
				require.True(t, isErr, "%s after a new %s: %s", tool, name, text)
				assert.True(t, strings.HasPrefix(text, "conflict: "), text)
				assert.Equal(t, false, nested(t, h.get(platformNS, "contested"), "spec", "suspended"), "nothing was written")
				require.NoError(t, connectors.Delete(h.ctx, "contested", metav1.DeleteOptions{}))
			}
		}

		h.beforeWrite = newStatus("reported")
		text, isErr = h.tool("editor", ToolDeleteConnector, map[string]any{"name": "reported"})
		require.False(t, isErr, text)
		h.assertAbsent(platformNS, "reported")
	})

	t.Run("a placeholder Flux fills in stays in the pull request, and the change is checked on the live connector", func(t *testing.T) {
		const file = "platform/connector-manager/agent-platform.templated.yaml"
		for tool, field := range map[string]string{ToolSuspendConnector: "suspended", ToolRestartConnector: "restartRequestedAt"} {
			t.Run(tool, func(t *testing.T) {
				text, isErr := h.tool("editor", tool, map[string]any{"name": "templated", "mode": service.ModeCommit})
				require.False(t, isErr, text)
				res := h.result(text)
				require.NotNil(t, res.Commit)
				assert.Equal(t, "connector-manager/"+strings.TrimSuffix(tool, "_connector")+"-agent-platform-templated", res.Commit.Branch)
				var inPR unstructured.Unstructured
				require.NoError(t, sigsyaml.Unmarshal([]byte(h.prFile(gitopsRepo, file)), &inPR.Object))
				spec, _, _ := unstructured.NestedMap(inPR.Object, "spec")
				assert.Equal(t, "${TEMPLATED_URL}", spec["url"])
				assert.NotEmpty(t, spec[field], "the change")
			})
		}
	})

	t.Run("a file that leaves the namespace to its Kustomization's targetNamespace is changed, and keeps it out", func(t *testing.T) {
		text, isErr := h.tool("editor", ToolSuspendConnector, map[string]any{"name": "pinned", "mode": service.ModeCommit})
		require.False(t, isErr, text)
		var res service.Result
		require.NoError(t, json.Unmarshal([]byte(text), &res))
		require.NotNil(t, res.Commit)
		assert.Equal(t, "connector-manager/suspend-agent-platform-pinned", res.Commit.Branch)
		var inPR unstructured.Unstructured
		require.NoError(t, sigsyaml.Unmarshal([]byte(h.prFile(gitopsRepo, "pinned/connector-manager/agent-platform.pinned.yaml")), &inPR.Object))
		assert.Empty(t, inPR.GetNamespace(), "the namespace stays out")
		spec, _, _ := unstructured.NestedMap(inPR.Object, "spec")
		assert.Equal(t, map[string]any{"type": "streamable-http", "url": "https://pinned-in-git.example.com/mcp", "suspended": true}, spec)
	})

	t.Run("forged Flux labels neither block a live edit nor choose the pull request's repository", func(t *testing.T) {
		spec := plainSpec()
		spec["description"] = "edited"
		text, isErr := h.tool("editor", ToolUpdateConnector, map[string]any{"name": "forged", "spec": spec, "mode": service.ModeCommit, "dryRun": true})
		require.False(t, isErr, text)
		var res service.Result
		require.NoError(t, json.Unmarshal([]byte(text), &res))
		assert.Equal(t, gitopsRepo.String(), res.Commit.Repository, "the namespace's repository, not the one the forged label names")

		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "forged", "spec": spec})
		require.False(t, isErr, text)
		assert.Equal(t, "edited", h.get(platformNS, "forged").Object["spec"].(map[string]any)["description"])
	})

	t.Run("a new connector in mode commit goes where the namespace comes from, after the dry run as the person", func(t *testing.T) {
		text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "committed", "spec": plainSpec(), "mode": service.ModeCommit})
		require.False(t, isErr, text)
		h.assertAbsent(platformNS, "committed")
		assert.Contains(t, h.prFile(gitopsRepo, "platform/connector-manager/agent-platform.committed.yaml"), "https://docs.example.com/mcp")
		assert.Empty(t, h.remote.Files(forgedRepo, "main")["forged/connector-manager/agent-platform.committed.yaml"])
	})

	t.Run("a display name and tags are written on create, read back, kept or replaced on update and removed when cleared", func(t *testing.T) {
		text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "named", "spec": plainSpec(), "displayName": "  Product docs ", "tags": []any{"docs", "product"}})
		require.False(t, isErr, text)
		obj := h.get(platformNS, "named")
		assert.Equal(t, "Product docs", obj.GetAnnotations()[toolkitk8s.DisplayNameAnnotation])
		assert.Equal(t, "docs,product", obj.GetAnnotations()[toolkitk8s.TagsAnnotation])
		c := h.connector("named")
		assert.Equal(t, "Product docs", c.DisplayName)
		assert.Equal(t, []string{"docs", "product"}, c.Tags)

		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "named", "spec": map[string]any{"description": "spec only"}})
		require.False(t, isErr, text)
		c = h.connector("named")
		assert.Equal(t, "Product docs", c.DisplayName, "an update without displayName keeps it")
		assert.Equal(t, []string{"docs", "product"}, c.Tags, "an update without tags keeps them")

		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "named", "displayName": "Docs", "tags": []any{"docs"}})
		require.False(t, isErr, text)
		c = h.connector("named")
		assert.Equal(t, "Docs", c.DisplayName)
		assert.Equal(t, []string{"docs"}, c.Tags)
		assert.Equal(t, "spec only", c.Spec["description"], "an update without spec keeps it")

		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "named", "tags": []any{"Docs"}})
		require.True(t, isErr, text)
		assert.Contains(t, text, `tag "Docs" must be`)
		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "named"})
		require.True(t, isErr, text)
		assert.Contains(t, text, "send spec, displayName or tags")

		for _, removal := range []map[string]any{{"displayName": "", "tags": []any{}}, {"displayName": nil, "tags": nil}} {
			text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "named", "displayName": "Docs", "tags": []any{"docs"}})
			require.False(t, isErr, text)
			removal["name"] = "named"
			text, isErr = h.tool("editor", ToolUpdateConnector, removal)
			require.False(t, isErr, text)
			obj = h.get(platformNS, "named")
			assert.NotContains(t, obj.GetAnnotations(), toolkitk8s.DisplayNameAnnotation, "%v removes", removal)
			assert.NotContains(t, obj.GetAnnotations(), toolkitk8s.TagsAnnotation, "%v removes", removal)
		}
	})

	t.Run("an etag read before someone else renamed the connector is refused", func(t *testing.T) {
		text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "renamed", "spec": plainSpec(), "displayName": "Docs"})
		require.False(t, isErr, text)
		read := h.connector("renamed")

		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "renamed", "displayName": "Their docs"})
		require.False(t, isErr, text)
		assert.NotEqual(t, read.ETag, h.connector("renamed").ETag, "a rename changes the etag, though not the generation")

		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "renamed", "displayName": "My docs", "etag": read.ETag})
		require.True(t, isErr, text)
		assert.Contains(t, text, "has changed since you read it")
		assert.Equal(t, "Their docs", h.connector("renamed").DisplayName)
	})

	t.Run("a display name and tags go into git in mode commit, on create and on update", func(t *testing.T) {
		text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "committed-named", "spec": plainSpec(), "displayName": "Docs", "tags": []any{"docs"}, "mode": service.ModeCommit})
		require.False(t, isErr, text)
		var inPR unstructured.Unstructured
		require.NoError(t, sigsyaml.Unmarshal([]byte(h.prFile(gitopsRepo, "platform/connector-manager/agent-platform.committed-named.yaml")), &inPR.Object))
		assert.Equal(t, "Docs", inPR.GetAnnotations()[toolkitk8s.DisplayNameAnnotation])
		assert.Equal(t, "docs", inPR.GetAnnotations()[toolkitk8s.TagsAnnotation])

		stored := h.get(platformNS, "git-managed")
		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "git-managed", "displayName": "Managed docs", "tags": []any{"gitops"}})
		require.True(t, isErr, text)
		assert.True(t, strings.HasPrefix(text, "gitops_owned: "), text)
		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "git-managed", "displayName": "Managed docs", "tags": []any{"gitops"}, "mode": service.ModeCommit})
		require.False(t, isErr, text)
		res := h.result(text)
		require.NotNil(t, res.Commit)
		inPR = unstructured.Unstructured{}
		require.NoError(t, sigsyaml.Unmarshal(h.remote.Files(gitopsRepo, res.Commit.Branch)["platform/connector-manager/agent-platform.git-managed.yaml"], &inPR.Object))
		assert.Equal(t, "Managed docs", inPR.GetAnnotations()[toolkitk8s.DisplayNameAnnotation])
		assert.Equal(t, "gitops", inPR.GetAnnotations()[toolkitk8s.TagsAnnotation])
		storedSpec, err := json.Marshal(stored.Object["spec"])
		require.NoError(t, err)
		specInPR, err := json.Marshal(inPR.Object["spec"])
		require.NoError(t, err)
		assert.JSONEq(t, string(storedSpec), string(specInPR), "an update without spec leaves it as stored")
		assert.NotContains(t, h.get(platformNS, "git-managed").GetAnnotations(), toolkitk8s.DisplayNameAnnotation, "nothing changed live")
	})

	t.Run("REST writes and reads a display name and tags", func(t *testing.T) {
		status, body := h.call("editor", http.MethodPost, "/api/v1/connectors", map[string]any{"preset": "ask-all", "name": "rest-named", "spec": plainSpec(), "displayName": "Docs", "tags": []string{"docs"}})
		require.Equal(t, http.StatusCreated, status, string(body))
		status, body = h.call("editor", http.MethodPatch, "/api/v1/connectors/rest-named", map[string]any{"displayName": "REST docs"})
		require.Equal(t, http.StatusOK, status, string(body))
		status, body = h.call("editor", http.MethodGet, "/api/v1/connectors/rest-named", nil)
		require.Equal(t, http.StatusOK, status, string(body))
		var c connector.Connector
		require.NoError(t, json.Unmarshal(body, &c))
		assert.Equal(t, "REST docs", c.DisplayName)
		assert.Equal(t, []string{"docs"}, c.Tags, "tags left out are kept")
		status, body = h.call("editor", http.MethodPatch, "/api/v1/connectors/rest-named", map[string]any{"tags": []string{"Bad"}})
		assert.Equal(t, http.StatusBadRequest, status, string(body))
		status, body = h.call("editor", http.MethodPatch, "/api/v1/connectors/rest-named", map[string]any{})
		assert.Equal(t, http.StatusBadRequest, status, string(body))
		status, body = h.call("editor", http.MethodPatch, "/api/v1/connectors/rest-named", map[string]any{"displayName": nil, "tags": nil})
		require.Equal(t, http.StatusOK, status, string(body))
		obj := h.get(platformNS, "rest-named")
		assert.NotContains(t, obj.GetAnnotations(), toolkitk8s.DisplayNameAnnotation, "null removes, as in JSON Merge Patch")
		assert.NotContains(t, obj.GetAnnotations(), toolkitk8s.TagsAnnotation, "null removes, as in JSON Merge Patch")
	})

	t.Run("a new connector gets autoStart true unless its spec sets it, in the dry run's answer, in git and live", func(t *testing.T) {
		withAutoStart := func(value any) map[string]any {
			spec := plainSpec()
			spec["autoStart"] = value
			return spec
		}
		// The CRD defaults autoStart to false, and muster serves no tool of
		// such a connector until restart_connector.
		for _, row := range []struct {
			name string
			spec map[string]any
			want bool
		}{
			{name: "left-out", spec: plainSpec(), want: true},
			{name: "null", spec: withAutoStart(nil), want: true},
			{name: "off", spec: withAutoStart(false), want: false},
		} {
			t.Run(row.name, func(t *testing.T) {
				name := "autostart-" + row.name
				text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": name, "spec": row.spec, "dryRun": true})
				require.False(t, isErr, text)
				assert.Equal(t, row.want, h.result(text).Connector.Spec["autoStart"], "the dry run's answer")

				text, isErr = h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": name, "spec": row.spec, "mode": service.ModeCommit})
				require.False(t, isErr, text)
				var inPR unstructured.Unstructured
				require.NoError(t, sigsyaml.Unmarshal([]byte(h.prFile(gitopsRepo, "platform/connector-manager/agent-platform."+name+".yaml")), &inPR.Object))
				assert.Equal(t, row.want, inPR.Object["spec"].(map[string]any)["autoStart"], "the file in git")

				text, isErr = h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": name, "spec": row.spec})
				require.False(t, isErr, text)
				assert.Equal(t, row.want, h.get(platformNS, name).Object["spec"].(map[string]any)["autoStart"], "the stored connector")
			})
		}
	})

	t.Run("an update changes only the spec fields it sends, and a null autoStart keeps its stored value, in the dry run's answer, in git and live", func(t *testing.T) {
		created := func(autoStart any) map[string]any {
			spec := plainSpec()
			spec["timeout"] = int64(30)
			if autoStart != nil {
				spec["autoStart"] = autoStart
			}
			return spec
		}
		// The API server defaults autoStart to false, which would leave the
		// connector unserved after muster's next start.
		for _, row := range []struct {
			name    string
			created map[string]any
			sent    map[string]any
			want    bool
		}{
			{name: "left-out", created: created(nil), sent: map[string]any{}, want: true},
			{name: "null", created: created(nil), sent: map[string]any{"autoStart": nil}, want: true},
			{name: "kept-off", created: created(false), sent: map[string]any{}, want: false},
			{name: "kept-off-null", created: created(false), sent: map[string]any{"autoStart": nil}, want: false},
			{name: "sent-off", created: created(nil), sent: map[string]any{"autoStart": false}, want: false},
		} {
			t.Run(row.name, func(t *testing.T) {
				name := "update-autostart-" + row.name
				text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": name, "spec": row.created})
				require.False(t, isErr, text)
				sent := maps.Clone(row.sent)
				sent["description"] = "updated"
				assertSpec := func(spec map[string]any, where string) {
					t.Helper()
					assert.Equal(t, "updated", spec["description"], where)
					assert.Equal(t, plainSpec()["url"], spec["url"], "%s: a field left out keeps its stored value", where)
					assert.EqualValues(t, 30, spec["timeout"], "%s: a field left out keeps its stored value", where)
					assert.Equal(t, row.want, spec["autoStart"], where)
				}

				text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": name, "spec": sent, "dryRun": true})
				require.False(t, isErr, text)
				assertSpec(h.result(text).Connector.Spec, "the dry run's answer")

				text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": name, "spec": sent, "mode": service.ModeCommit})
				require.False(t, isErr, text)
				var inPR unstructured.Unstructured
				require.NoError(t, sigsyaml.Unmarshal([]byte(h.prFile(gitopsRepo, "platform/connector-manager/agent-platform."+name+".yaml")), &inPR.Object))
				assertSpec(inPR.Object["spec"].(map[string]any), "the file in git")

				text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": name, "spec": sent})
				require.False(t, isErr, text)
				assertSpec(h.get(platformNS, name).Object["spec"].(map[string]any), "the stored connector")
			})
		}
	})

	t.Run("an edit of a connector that another Kustomization lists goes to that Kustomization's directory, not its namespace's", func(t *testing.T) {
		text, isErr := h.tool("editor", ToolSuspendConnector, map[string]any{"name": "elsewhere"})
		require.True(t, isErr, text)
		assert.True(t, strings.HasPrefix(text, "gitops_owned: "), text)

		text, isErr = h.tool("editor", ToolSuspendConnector, map[string]any{"name": "elsewhere", "mode": service.ModeCommit, "dryRun": true})
		require.False(t, isErr, text)
		var res service.Result
		require.NoError(t, json.Unmarshal([]byte(text), &res))
		require.NotNil(t, res.Commit)
		assert.Equal(t, gitopsRepo.String(), res.Commit.Repository)
		assert.Equal(t, "apps/connector-manager", res.Commit.Directory)
		assert.Equal(t, "flux-system/apps", res.Commit.Kustomization)
	})

	t.Run("labels that their Kustomization cannot confirm yet refuse a live edit and a commit, and a view names no Kustomization", func(t *testing.T) {
		const unconfirmed = "Kustomization flux-system/pending, named by the labels of MCPServer agent-platform/pending, has recorded no inventory"
		text, isErr := h.tool("editor", ToolSuspendConnector, map[string]any{"name": "pending"})
		require.True(t, isErr, text)
		assert.True(t, strings.HasPrefix(text, "gitops_owned: "+unconfirmed), text)
		assert.Contains(t, text, "call again once Flux applied Kustomization flux-system/pending")
		assert.NotContains(t, text, "mode commit", "mode commit refuses it too")
		assert.NotEqual(t, true, h.get(platformNS, "pending").Object["spec"].(map[string]any)["suspended"], "nothing was written")

		before := len(h.remote.PullRequests())
		text, isErr = h.tool("editor", ToolSuspendConnector, map[string]any{"name": "pending", "mode": service.ModeCommit})
		require.True(t, isErr, text)
		assert.True(t, strings.HasPrefix(text, "conflict: "+unconfirmed), text)
		assert.Contains(t, text, "call again once Flux applied Kustomization flux-system/pending")
		assert.NotContains(t, text, "mode apply", "mode apply refuses it too")
		assert.Len(t, h.remote.PullRequests(), before, "no pull request")

		assert.Empty(t, h.kustomization("pending"))
	})

	t.Run("a connector or a namespace that a Kustomization applies from a source that is not git is refused in both modes, naming that source", func(t *testing.T) {
		const applied = "MCPServer agent-platform/from-oci is applied by the Flux Kustomization flux-system/oci from the OCIRepository flux-system/apps, which is not a git source"
		text, isErr := h.tool("editor", ToolSuspendConnector, map[string]any{"name": "from-oci"})
		require.True(t, isErr, text)
		assert.Equal(t, "gitops_owned: "+applied+": a live write would be undone on the next reconciliation. Change it in that source", text)
		assert.NotEqual(t, true, h.get(platformNS, "from-oci").Object["spec"].(map[string]any)["suspended"], "nothing was written")

		before := len(h.remote.PullRequests())
		text, isErr = h.tool("editor", ToolSuspendConnector, map[string]any{"name": "from-oci", "mode": service.ModeCommit})
		require.True(t, isErr, text)
		assert.Equal(t, "invalid_request: "+applied+": Flux applies it from there, so a file in a GitHub repository would not be applied. Change it in that source; nothing was written", text)

		text, isErr = h.tool("cluster-editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "new", "organization": "oci", "spec": plainSpec(), "mode": service.ModeCommit})
		require.True(t, isErr, text)
		assert.Equal(t, "invalid_request: Namespace org-oci is applied by the Flux Kustomization flux-system/oci from the OCIRepository flux-system/apps, which is not a git source: Flux applies it from there, so a file in a GitHub repository would not be applied. Change it in that source; nothing was written", text)
		assert.Len(t, h.remote.PullRequests(), before, "no pull request")
	})

	t.Run("a connector whose Kustomization's GitRepository follows no branch is refused in both modes, naming the cause", func(t *testing.T) {
		text, isErr := h.tool("editor", ToolSuspendConnector, map[string]any{"name": "tagged"})
		require.True(t, isErr, text)
		assert.True(t, strings.HasPrefix(text, "gitops_owned: connector agent-platform/tagged is managed in git, applied by Kustomization flux-system/tagged, whose source gives no commit target"), text)
		assert.Contains(t, text, `git repository follows no branch: spec.ref is not a branch: gitrepository flux-system/tagged-gitops checks out spec.ref.tag "v1.0.0"`)
		assert.NotContains(t, text, "use mode commit", "mode commit refuses it too")
		assert.NotEqual(t, true, h.get(platformNS, "tagged").Object["spec"].(map[string]any)["suspended"], "nothing was written")

		text, isErr = h.tool("editor", ToolSuspendConnector, map[string]any{"name": "tagged", "mode": service.ModeCommit, "dryRun": true})
		require.True(t, isErr, text)
		assert.Equal(t, `invalid_request: no commit target: git repository follows no branch: spec.ref is not a branch: gitrepository flux-system/tagged-gitops checks out spec.ref.tag "v1.0.0"`, text)
	})

	t.Run("a refusal for a GitRepository that is not on GitHub names it without the credential in its URL, in the answer and the log", func(t *testing.T) {
		h.logs.Reset()
		text, isErr := h.tool("editor", ToolSuspendConnector, map[string]any{"name": "hosted"})
		require.True(t, isErr, text)
		assert.Equal(t, "gitops_owned: connector agent-platform/hosted is managed in git, applied by Kustomization flux-system/hosted, whose source gives no commit target (gitrepository flux-system/hosted-gitops: not a GitHub repository URL): a live change would be reverted by Flux, and mode commit has no file to change; change it where Flux applies it from", text)

		text, isErr = h.tool("editor", ToolSuspendConnector, map[string]any{"name": "hosted", "mode": service.ModeCommit, "dryRun": true})
		require.True(t, isErr, text)
		assert.Equal(t, "invalid_request: no commit target: gitrepository flux-system/hosted-gitops: not a GitHub repository URL", text)
		assert.Contains(t, h.logs.String(), "hosted-gitops", "the log has both refusals")
		assert.NotContains(t, h.logs.String(), hostedCredential)
	})

	t.Run("a connector that its Kustomization would move to another namespace is refused in mode commit", func(t *testing.T) {
		text, isErr := h.tool("editor", ToolSuspendConnector, map[string]any{"name": "moved", "mode": service.ModeCommit, "dryRun": true})
		require.True(t, isErr, text)
		assert.Equal(t, "invalid_request: Kustomization flux-system/moving sets targetNamespace moved-to, which would move the connector out of agent-platform", text)
	})

	t.Run("labels of a Kustomization that applies to another cluster, that does not list the connector or that is gone neither block a live edit nor choose the commit target", func(t *testing.T) {
		for _, name := range []string{"remote-listed", "unlisted", "orphan"} {
			t.Run(name, func(t *testing.T) {
				assert.Empty(t, h.kustomization(name))
				text, isErr := h.tool("editor", ToolSuspendConnector, map[string]any{"name": name, "mode": service.ModeCommit, "dryRun": true})
				require.False(t, isErr, text)
				var res service.Result
				require.NoError(t, json.Unmarshal([]byte(text), &res))
				require.NotNil(t, res.Commit)
				assert.Equal(t, "platform/connector-manager", res.Commit.Directory, "the directory of the connector's namespace")
				assert.Equal(t, "flux-system/flux", res.Commit.Kustomization)

				text, isErr = h.tool("editor", ToolSuspendConnector, map[string]any{"name": name})
				require.False(t, isErr, text)
				assert.Equal(t, true, h.get(platformNS, name).Object["spec"].(map[string]any)["suspended"], "written live")
			})
		}
	})

	t.Run("a new connector in mode commit is refused where its namespace's Kustomization gives no commit target", func(t *testing.T) {
		before := len(h.remote.PullRequests())
		for _, row := range []struct{ namespace, prefix, reason string }{
			{"org-pending", "invalid_request: namespace org-pending is not applied from git", "Kustomization flux-system/pending, named by the labels of Namespace org-pending, has recorded no inventory"},
			{"org-moving", "invalid_request: ", "Kustomization flux-system/moving applies namespace org-moving but sets spec.targetNamespace moved-to, which would move the connector out of org-moving"},
			{"org-remote", "invalid_request: namespace org-remote is not applied from git", "Kustomization flux-system/remote, named by the labels of Namespace org-remote, applies to another cluster (spec.kubeConfig)"},
		} {
			t.Run(row.namespace, func(t *testing.T) {
				organization := strings.TrimPrefix(row.namespace, "org-")
				text, isErr := h.tool("cluster-editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "new", "organization": organization, "spec": plainSpec(), "mode": service.ModeCommit, "dryRun": true})
				require.True(t, isErr, text)
				assert.True(t, strings.HasPrefix(text, row.prefix), text)
				assert.Contains(t, text, row.reason)
			})
		}
		assert.Len(t, h.remote.PullRequests(), before, "no pull request")
	})

	t.Run("a connector whose file is a secret file by its name is refused in mode commit, its dry run too, and no pull request opens", func(t *testing.T) {
		before := len(h.remote.PullRequests())
		var answers []string
		for _, dryRun := range []bool{true, false} {
			text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "vault-secrets", "spec": plainSpec(), "mode": service.ModeCommit, "dryRun": dryRun})
			require.True(t, isErr, text)
			assert.True(t, strings.HasPrefix(text, "invalid_request: "), text)
			assert.Contains(t, text, "platform/connector-manager/agent-platform.vault-secrets.yaml")
			assert.Contains(t, text, "or use mode apply", "a new connector may be written live")
			answers = append(answers, text)
		}
		assert.Equal(t, answers[0], answers[1], "the dry run answers the same refusal")
		assert.Len(t, h.remote.PullRequests(), before, "no pull request")
		h.assertAbsent(platformNS, "vault-secrets")
	})

	t.Run("a connector managed in git at a secret file's path is refused in mode commit with a way out that works for it, and a delete in mode commit removes it", func(t *testing.T) {
		file := "platform/connector-manager/agent-platform.git-secrets.yaml"
		before := len(h.remote.PullRequests())
		text, isErr := h.tool("editor", ToolUpdateConnector, map[string]any{"name": "git-secrets", "spec": plainSpec(), "mode": service.ModeCommit})
		require.True(t, isErr, text)
		assert.True(t, strings.HasPrefix(text, "invalid_request: "), text)
		assert.Contains(t, text, file)
		assert.Contains(t, text, "delete it in mode commit")
		assert.NotContains(t, text, "mode apply", "mode apply refuses a connector Flux applies")
		assert.Len(t, h.remote.PullRequests(), before, "no pull request")

		text, isErr = h.tool("editor", ToolDeleteConnector, map[string]any{"name": "git-secrets", "mode": service.ModeCommit})
		require.False(t, isErr, text)
		var res service.Result
		require.NoError(t, json.Unmarshal([]byte(text), &res))
		require.NotNil(t, res.Commit)
		assert.NotEmpty(t, res.Commit.PullRequest)
		assert.Contains(t, res.Commit.Files, gitops.File{Path: file, Action: "remove"})
		assert.Empty(t, h.prFile(gitopsRepo, file), "the pull request removes the file")
	})

	t.Run("fields muster's Go types lack stay through an update, and an unknown field is refused", func(t *testing.T) {
		spec := plainSpec()
		spec["requestMeta"] = map[string]any{"example.com/route": "west"}
		text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "routed", "spec": spec})
		require.False(t, isErr, text)
		text, isErr = h.tool("editor", ToolGetConnector, map[string]any{"name": "routed"})
		require.False(t, isErr, text)
		var read connector.Connector
		require.NoError(t, json.Unmarshal([]byte(text), &read))
		read.Spec["description"] = "routed west"
		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "routed", "spec": read.Spec})
		require.False(t, isErr, text)
		assert.Equal(t, map[string]any{"example.com/route": "west"}, h.get(platformNS, "routed").Object["spec"].(map[string]any)["requestMeta"])

		spec["urll"] = "typo"
		text, isErr = h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "typo", "spec": spec})
		require.True(t, isErr)
		assert.True(t, strings.HasPrefix(text, "invalid_request: "), text)
		h.assertAbsent(platformNS, "typo")
	})

	t.Run("an argument of the wrong type is refused, never read as its default", func(t *testing.T) {
		for _, dryRun := range []any{"yes", nil} {
			text, isErr := h.tool("editor", ToolDeleteConnector, map[string]any{"name": "existing", "dryRun": dryRun})
			require.True(t, isErr, "dryRun %v", dryRun)
			assert.True(t, strings.HasPrefix(text, "invalid_request: "), text)
			h.get(platformNS, "existing")
		}
	})

	t.Run("mode commit puts no stored credential into git, and its dry run hides header values", func(t *testing.T) {
		before := len(h.remote.PullRequests())
		text, isErr := h.tool("editor", ToolSuspendConnector, map[string]any{"name": "legacy", "mode": service.ModeCommit})
		require.True(t, isErr)
		assert.True(t, strings.HasPrefix(text, "invalid_request: "), text)
		assert.NotContains(t, text, "s3cret-live")
		assert.Len(t, h.remote.PullRequests(), before, "no pull request")

		text, isErr = h.tool("editor", ToolSuspendConnector, map[string]any{"name": "existing", "mode": service.ModeCommit, "dryRun": true})
		require.False(t, isErr, text)
		assert.Contains(t, text, "X-Muster-Toolset: (hidden)")
		assert.NotContains(t, text, "ops-tools")
	})

	t.Run("create_connector needs approval settings: without them nothing is written; a preset writes its rule only and says so; approval is written as sent", func(t *testing.T) {
		text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"name": "unreviewed", "spec": plainSpec()})
		require.True(t, isErr, text)
		assert.Equal(t, "invalid_request: create_connector needs the connector's approval settings: pass preset (recommended, allow-all, ask-all) or approval {rule, tools}", text)
		status, body := h.call("editor", http.MethodPost, "/api/v1/connectors", map[string]any{"name": "unreviewed", "spec": plainSpec()})
		assert.Equal(t, http.StatusBadRequest, status, string(body))
		inSpec := plainSpec()
		inSpec["approval"] = map[string]any{"rule": "Allow"}
		text, isErr = h.tool("editor", ToolCreateConnector, map[string]any{"name": "unreviewed", "spec": inSpec, "preset": "ask-all"})
		require.True(t, isErr, text)
		assert.Contains(t, text, "pass the approval settings as create_connector's preset or approval, not in the spec")
		h.assertAbsent(platformNS, "unreviewed")

		text, isErr = h.tool("editor", ToolCreateConnector, map[string]any{"name": "preset-made", "spec": plainSpec(), "preset": "recommended"})
		require.False(t, isErr, text)
		assert.Contains(t, h.result(text).Note, "only its rule Ask was written")
		assert.Equal(t, map[string]any{"rule": "Ask"}, h.approval(platformNS, "preset-made"))

		explicit := map[string]any{"rule": "Block", "tools": map[string]any{"search": "Allow"}}
		text, isErr = h.tool("editor", ToolCreateConnector, map[string]any{"name": "explicit-made", "spec": plainSpec(), "approval": explicit})
		require.False(t, isErr, text)
		assert.Empty(t, h.result(text).Note)
		assert.Equal(t, explicit, h.approval(platformNS, "explicit-made"))

		text, isErr = h.tool("editor", ToolCreateConnector, map[string]any{"name": "reviewed-in-git", "spec": plainSpec(), "approval": explicit, "mode": service.ModeCommit})
		require.False(t, isErr, text)
		var inPR unstructured.Unstructured
		require.NoError(t, sigsyaml.Unmarshal([]byte(h.prFile(gitopsRepo, "platform/connector-manager/agent-platform.reviewed-in-git.yaml")), &inPR.Object))
		assert.Equal(t, explicit, inPR.Object["spec"].(map[string]any)["approval"], "the file in git")
	})

	t.Run("set_connector_approval writes spec.approval as the caller: a preset expands from the tools sent, a dry run writes nothing, and RBAC refuses a caller without update", func(t *testing.T) {
		text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"name": "reviewed", "spec": plainSpec(), "preset": "ask-all"})
		require.False(t, isErr, text)
		catalogue := []any{
			map[string]any{"name": "search", "description": "Search", "annotations": map[string]any{"readOnlyHint": true}},
			map[string]any{"name": "publish", "annotations": map[string]any{"destructiveHint": true}},
		}
		expanded := map[string]any{"rule": "Ask", "tools": map[string]any{"search": "Allow", "publish": "Ask"}}

		text, isErr = h.tool("editor", ToolSetConnectorApproval, map[string]any{"name": "reviewed", "preset": "recommended", "tools": catalogue, "dryRun": true})
		require.False(t, isErr, text)
		assert.Equal(t, expanded, h.result(text).Connector.Spec["approval"], "the dry run's answer")
		assert.Empty(t, h.result(text).Connector.ETag, "a dry run's version is of no write")
		assert.Equal(t, map[string]any{"rule": "Ask"}, h.approval(platformNS, "reviewed"), "nothing was written")

		text, isErr = h.tool("editor", ToolSetConnectorApproval, map[string]any{"name": "reviewed", "preset": "recommended", "tools": catalogue})
		require.False(t, isErr, text)
		assert.Empty(t, h.result(text).Note)
		assert.Equal(t, expanded, h.approval(platformNS, "reviewed"))

		text, isErr = h.tool("editor", ToolSetConnectorApproval, map[string]any{"name": "reviewed", "preset": "allow-all"})
		require.False(t, isErr, text)
		assert.Contains(t, h.result(text).Note, "only its rule Allow was written")
		assert.Equal(t, map[string]any{"rule": "Allow"}, h.approval(platformNS, "reviewed"))

		for _, user := range []string{"viewer", "outsider"} {
			text, isErr = h.tool(user, ToolSetConnectorApproval, map[string]any{"name": "reviewed", "approval": map[string]any{"rule": "Block"}})
			require.True(t, isErr, text)
			assert.True(t, strings.HasPrefix(text, "forbidden: you may not get and update connectors"), text)
		}
		assert.Equal(t, map[string]any{"rule": "Allow"}, h.approval(platformNS, "reviewed"), "nothing was written")

		status, body := h.call("editor", http.MethodPut, "/api/v1/connectors/reviewed/approval", map[string]any{"approval": map[string]any{"rule": "Block"}})
		require.Equal(t, http.StatusOK, status, string(body))
		assert.Equal(t, map[string]any{"rule": "Block"}, h.approval(platformNS, "reviewed"))
		status, body = h.call("editor", http.MethodPut, "/api/v1/connectors/reviewed/approval", map[string]any{"preset": "ask-all", "approval": map[string]any{"rule": "Ask"}})
		assert.Equal(t, http.StatusBadRequest, status, string(body))
		assert.Contains(t, string(body), "pass either preset or approval, not both")
	})

	t.Run("set_connector_approval in mode commit changes only spec.approval in the connector's file in git", func(t *testing.T) {
		text, isErr := h.tool("editor", ToolSetConnectorApproval, map[string]any{"name": "drifted", "approval": map[string]any{"rule": "Ask"}, "mode": service.ModeCommit})
		require.False(t, isErr, text)
		res := h.result(text)
		require.NotNil(t, res.Commit)
		assert.Equal(t, "connector-manager/set-approval-agent-platform-drifted", res.Commit.Branch)
		var inPR unstructured.Unstructured
		require.NoError(t, sigsyaml.Unmarshal([]byte(h.prFile(gitopsRepo, "platform/connector-manager/agent-platform.drifted.yaml")), &inPR.Object))
		assert.Equal(t, map[string]string{"example.com/team": "docs"}, inPR.GetLabels(), "the labels git holds")
		spec, _, _ := unstructured.NestedMap(inPR.Object, "spec")
		assert.Equal(t, map[string]any{"type": "streamable-http", "url": "https://drifted-in-git.example.com/mcp", "approval": map[string]any{"rule": "Ask"}}, spec)
		assert.Nil(t, h.approval(platformNS, "drifted"), "nothing changed live")
	})

	t.Run("an etag from get or list refuses an update or set_connector_approval of a connector that changed since; muster's status does not change it", func(t *testing.T) {
		text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"name": "versioned", "spec": plainSpec(), "preset": "ask-all"})
		require.False(t, isErr, text)
		read := h.connector("versioned")
		require.NotEmpty(t, read.ETag)
		text, isErr = h.tool("editor", ToolListConnectors, nil)
		require.False(t, isErr, text)
		var listed struct{ Connectors []connector.Connector }
		require.NoError(t, json.Unmarshal([]byte(text), &listed))
		for _, c := range listed.Connectors {
			if c.Name == "versioned" {
				assert.Equal(t, read.ETag, c.ETag, "list answers get's etag")
			}
		}

		// muster's reconciler writes the status, which moves no etag.
		obj := h.get(platformNS, "versioned")
		obj.Object["status"] = map[string]any{"restartCount": int64(1)}
		_, err := h.admin.Resource(connector.GVR).Namespace(platformNS).UpdateStatus(h.ctx, obj, metav1.UpdateOptions{})
		require.NoError(t, err)
		assert.Equal(t, read.ETag, h.connector("versioned").ETag)

		first := plainSpec()
		first["description"] = "first"
		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "versioned", "spec": first, "ifMatch": read.ETag})
		require.False(t, isErr, text)

		second := plainSpec()
		second["description"] = "second"
		for tool, args := range map[string]map[string]any{
			ToolUpdateConnector:      {"name": "versioned", "spec": second, "ifMatch": read.ETag},
			ToolSetConnectorApproval: {"name": "versioned", "approval": map[string]any{"rule": "Block"}, "ifMatch": read.ETag},
		} {
			text, isErr = h.tool("editor", tool, args)
			require.True(t, isErr, text)
			assert.Equal(t, "precondition_failed: connector agent-platform/versioned has changed since you read it (ifMatch is not its etag now): read it again with get_connector and make your change on what it holds now", text, tool)
		}
		stored := h.get(platformNS, "versioned").Object["spec"].(map[string]any)
		assert.Equal(t, "first", stored["description"], "nothing was written")
		assert.Equal(t, map[string]any{"rule": "Ask"}, stored["approval"], "nothing was written")

		status, body, header := h.request("editor", http.MethodGet, "/api/v1/connectors/versioned", nil, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		current := h.connector("versioned").ETag
		assert.NotEqual(t, read.ETag, current)
		assert.Equal(t, `"`+current+`"`, header.Get("ETag"))
		for ifMatch, want := range map[string]struct {
			status int
			code   string
		}{`"` + read.ETag + `"`: {http.StatusPreconditionFailed, "precondition_failed"}, read.ETag: {http.StatusBadRequest, "invalid_request"}} {
			status, body, _ = h.request("editor", http.MethodPatch, "/api/v1/connectors/versioned", map[string]any{"spec": second}, http.Header{"If-Match": {ifMatch}})
			assert.Equal(t, want.status, status, string(body))
			var refusal struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(body, &refusal), string(body))
			assert.Equal(t, want.code, refusal.Error.Code, ifMatch)
		}
		assert.Equal(t, "first", h.get(platformNS, "versioned").Object["spec"].(map[string]any)["description"], "a stale If-Match writes nothing")
		status, body, _ = h.request("editor", http.MethodPatch, "/api/v1/connectors/versioned", map[string]any{"spec": second}, http.Header{"If-Match": {header.Get("ETag")}})
		require.Equal(t, http.StatusOK, status, string(body))
		assert.Equal(t, "second", h.get(platformNS, "versioned").Object["spec"].(map[string]any)["description"], "getConnector's ETag writes the change")
		// The tag read before the PATCH is stale for the approval now.
		status, body, _ = h.request("editor", http.MethodPut, "/api/v1/connectors/versioned/approval", map[string]any{"approval": map[string]any{"rule": "Block"}}, http.Header{"If-Match": {header.Get("ETag")}})
		assert.Equal(t, http.StatusPreconditionFailed, status, string(body))
		var refusal struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(body, &refusal), string(body))
		assert.Equal(t, "precondition_failed", refusal.Error.Code)
		assert.Equal(t, map[string]any{"rule": "Ask"}, h.approval(platformNS, "versioned"), "a stale If-Match writes no approval")
		status, body, header = h.request("editor", http.MethodGet, "/api/v1/connectors/versioned", nil, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		status, body, _ = h.request("editor", http.MethodPut, "/api/v1/connectors/versioned/approval", map[string]any{"approval": map[string]any{"rule": "Block"}}, http.Header{"If-Match": {header.Get("ETag")}})
		require.Equal(t, http.StatusOK, status, string(body))
		assert.Equal(t, map[string]any{"rule": "Block"}, h.approval(platformNS, "versioned"))
	})

	t.Run("etag is mcp-toolkit's: a stale one refuses update_connector and set_connector_approval as a conflict, muster's status does not change it, and it wins over ifMatch", func(t *testing.T) {
		text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"name": "etagged", "spec": plainSpec(), "preset": "ask-all"})
		require.False(t, isErr, text)
		read := h.connector("etagged")
		assert.Equal(t, toolkitk8s.ETag(h.get(platformNS, "etagged")), read.ETag, "get answers the helper's etag")
		assert.True(t, strings.HasPrefix(read.ETag, "W/"), "the etag is weak: %s", read.ETag)
		text, isErr = h.tool("editor", ToolListConnectors, nil)
		require.False(t, isErr, text)
		var listed struct{ Connectors []connector.Connector }
		require.NoError(t, json.Unmarshal([]byte(text), &listed))
		found := false
		for _, c := range listed.Connectors {
			if c.Name == "etagged" {
				found = true
				assert.Equal(t, read.ETag, c.ETag, "list answers get's etag")
			}
		}
		require.True(t, found, "list has the connector")

		// muster's reconciler writes the status after the read: no generation
		// change, so the etag read before still writes.
		obj := h.get(platformNS, "etagged")
		obj.Object["status"] = map[string]any{"restartCount": int64(1)}
		_, err := h.admin.Resource(connector.GVR).Namespace(platformNS).UpdateStatus(h.ctx, obj, metav1.UpdateOptions{})
		require.NoError(t, err)
		first := plainSpec()
		first["description"] = "first"
		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "etagged", "spec": first, "etag": read.ETag})
		require.False(t, isErr, text)
		assert.Equal(t, "first", h.get(platformNS, "etagged").Object["spec"].(map[string]any)["description"])

		current := h.connector("etagged").ETag
		assert.NotEqual(t, read.ETag, current, "a spec change moves the etag")
		text, isErr = h.tool("editor", ToolSetConnectorApproval, map[string]any{"name": "etagged", "approval": map[string]any{"rule": "Allow"}, "etag": current})
		require.False(t, isErr, text)
		assert.Equal(t, map[string]any{"rule": "Allow"}, h.approval(platformNS, "etagged"))

		second := plainSpec()
		second["description"] = "second"
		// A stale etag is refused, also when a current ifMatch comes with it:
		// etag decides.
		now := h.connector("etagged").ETag
		update := map[string]any{"name": "etagged", "spec": second, "etag": current}
		approval := map[string]any{"name": "etagged", "approval": map[string]any{"rule": "Block"}, "etag": current}
		for _, call := range []struct {
			tool string
			args map[string]any
		}{
			{ToolUpdateConnector, update},
			{ToolSetConnectorApproval, approval},
			{ToolUpdateConnector, withArg(update, "ifMatch", now)},
			{ToolSetConnectorApproval, withArg(approval, "ifMatch", now)},
		} {
			text, isErr = h.tool("editor", call.tool, call.args)
			require.True(t, isErr, text)
			assert.Equal(t, "conflict: connector agent-platform/etagged has changed since you read it (etag is not its etag now): read it again with get_connector and make your change on what it holds now", text, "%s %v", call.tool, call.args)
		}
		stored := h.get(platformNS, "etagged").Object["spec"].(map[string]any)
		assert.Equal(t, "first", stored["description"], "nothing was written")
		assert.Equal(t, map[string]any{"rule": "Allow"}, stored["approval"], "nothing was written")

		// With both, etag decides and a stale ifMatch is ignored.
		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "etagged", "spec": second, "etag": h.connector("etagged").ETag, "ifMatch": read.ETag})
		require.False(t, isErr, text)
		assert.Equal(t, "second", h.get(platformNS, "etagged").Object["spec"].(map[string]any)["description"])
		text, isErr = h.tool("editor", ToolSetConnectorApproval, map[string]any{"name": "etagged", "approval": map[string]any{"rule": "Block"}, "etag": h.connector("etagged").ETag, "ifMatch": read.ETag})
		require.False(t, isErr, text)
		assert.Equal(t, map[string]any{"rule": "Block"}, h.approval(platformNS, "etagged"))

		// Neither: no check, as before.
		third := plainSpec()
		third["description"] = "third"
		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "etagged", "spec": third})
		require.False(t, isErr, text)
		assert.Equal(t, "third", h.get(platformNS, "etagged").Object["spec"].(map[string]any)["description"])
		text, isErr = h.tool("editor", ToolSetConnectorApproval, map[string]any{"name": "etagged", "approval": map[string]any{"rule": "Ask"}})
		require.False(t, isErr, text)
		assert.Equal(t, map[string]any{"rule": "Ask"}, h.approval(platformNS, "etagged"))
	})

	t.Run("update_connector keeps approval settings it repeats and refuses others, pointing at set_connector_approval", func(t *testing.T) {
		text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"name": "kept", "spec": plainSpec(), "approval": map[string]any{"rule": "Ask"}})
		require.False(t, isErr, text)
		spec := h.connector("kept").Spec
		spec["description"] = "repeated"
		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "kept", "spec": spec})
		require.False(t, isErr, text)
		spec["approval"] = map[string]any{"rule": "Allow"}
		text, isErr = h.tool("editor", ToolUpdateConnector, map[string]any{"name": "kept", "spec": spec})
		require.True(t, isErr, text)
		assert.Equal(t, "invalid_request: spec.approval: change the approval settings with set_connector_approval; send it unchanged or leave it out", text)
		stored := h.get(platformNS, "kept").Object["spec"].(map[string]any)
		assert.Equal(t, "repeated", stored["description"])
		assert.Equal(t, map[string]any{"rule": "Ask"}, stored["approval"])
	})

	t.Run("every write is logged with the person, the namespace, the connector and the mode, and no header value", func(t *testing.T) {
		h.logs.Reset()
		spec := plainSpec()
		spec["headers"] = map[string]any{"X-Tenant": "tenant-value-9"}
		text, isErr := h.tool("editor", ToolCreateConnector, map[string]any{"preset": "ask-all", "name": "logged", "spec": spec})
		require.False(t, isErr, text)
		_, isErr = h.tool("outsider", ToolDeleteConnector, map[string]any{"name": "logged"})
		require.True(t, isErr)
		var records []map[string]any
		for line := range strings.SplitSeq(strings.TrimSpace(h.logs.String()), "\n") {
			var record map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &record), line)
			records = append(records, record)
		}
		require.Len(t, records, 2)
		for i, want := range []struct{ msg, person, tool string }{
			{"connector write", "editor", ToolCreateConnector},
			{"connector write refused", "outsider", ToolDeleteConnector},
		} {
			assert.Equal(t, want.msg, records[i]["msg"])
			assert.Equal(t, map[string]any{"issuer": "https://dex.example.test", "subject": want.person}, records[i]["person"])
			assert.Equal(t, want.tool, records[i]["tool"])
			assert.Equal(t, platformNS, records[i]["namespace"])
			assert.Equal(t, "logged", records[i]["connector"])
			assert.Equal(t, service.ModeApply, records[i]["mode"])
		}
		assert.NotContains(t, h.logs.String(), "tenant-value-9")
	})
}

func plainSpec() map[string]any {
	return map[string]any{"type": "streamable-http", "url": "https://docs.example.com/mcp"}
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{"testdata/crds"},
		ErrorIfCRDPathMissing: true,
		CRDs:                  []*apiextensionsv1.CustomResourceDefinition{openCRD(kustomizationGVR, "Kustomization"), openCRD(gitRepositoryGVR, "GitRepository")},
	}
	cfg, err := env.Start()
	require.NoError(t, err, "start envtest")
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	ctx := t.Context()
	typed, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	admin, err := dynamic.NewForConfig(cfg)
	require.NoError(t, err)
	h := &harness{t: t, ctx: ctx, admin: admin, typed: typed, remote: forgetest.NewRemote(), logs: &bytes.Buffer{}}

	identity, err := age.GenerateHybridIdentity()
	require.NoError(t, err)
	h.recipient = identity.Recipient().String()
	h.seedCluster()
	clients := envClients{users: map[string]*kube.Clients{}}
	for name, groups := range map[string][]string{
		"outsider": nil, "viewer": nil, "editor": nil, "orgadmin": nil, "orgeditor": nil, "orgowner": nil, "everyone": nil, "gitadmin": nil, "cluster-editor": nil, "updater": nil, "named-updater": nil, "connector-manager": nil,
	} {
		user, err := env.AddUser(envtest.User{Name: name, Groups: groups}, cfg)
		require.NoError(t, err)
		config := user.Config()
		config.Wrap(func(next http.RoundTripper) http.RoundTripper { return connectorWrites{h: h, next: next} })
		clients.users[name] = clientsOf(t, config)
	}
	clients.own = clients.users["connector-manager"]
	h.clients = clients

	// inGit is the file in git of the connector name of muster's namespace.
	inGit := func(name, url string) string {
		return "apiVersion: muster.giantswarm.io/v1alpha1\nkind: MCPServer\nmetadata:\n  name: " + name + "\n  namespace: " + platformNS + "\nspec:\n  type: streamable-http\n  url: " + url + "\n"
	}
	h.remote.AddBranch(gitopsRepo, "main", map[string][]byte{
		".sops.yaml":                  []byte("creation_rules:\n  - path_regex: .*(secret|credential).*\n    encrypted_regex: ^(data|stringData)$\n    age: " + h.recipient + "\n"),
		"platform/kustomization.yaml": []byte("resources:\n  - connector-manager\n"),
		"platform/connector-manager/kustomization.yaml": []byte("resources:\n  - agent-platform.git-managed.yaml\n  - agent-platform.git-secrets.yaml\n" +
			"  - agent-platform.drifted.yaml\n  - agent-platform.misfiled.yaml\n  - agent-platform.doubled.yaml\n  - agent-platform.broken.yaml\n  - agent-platform.templated.yaml\n  - agent-platform.promoted.yaml\n" +
			"  - org-git.ledger.yaml\n"),
		"platform/connector-manager/agent-platform.git-managed.yaml": []byte(inGit("git-managed", "https://git.example.com/mcp")),
		// A secret file's path by its name, written before gitops-commit
		// refused anything but Secrets there.
		"platform/connector-manager/agent-platform.git-secrets.yaml": []byte(inGit("git-secrets", "https://git.example.com/mcp")),
		// Changed in git since Flux applied it: another URL and a label.
		"platform/connector-manager/agent-platform.drifted.yaml": []byte("apiVersion: muster.giantswarm.io/v1alpha1\nkind: MCPServer\nmetadata:\n  name: drifted\n  namespace: " + platformNS +
			"\n  labels:\n    example.com/team: docs\nspec:\n  type: streamable-http\n  url: https://drifted-in-git.example.com/mcp\n"),
		// Files at the paths of connectors that hold another connector, and
		// the connector with another object.
		"platform/connector-manager/agent-platform.misfiled.yaml": []byte(inGit("other", "https://other.example.com/mcp")),
		"platform/connector-manager/agent-platform.doubled.yaml":  []byte(inGit("doubled", "https://doubled.example.com/mcp") + "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: doubled-values\n"),
		// A field the API server refuses, and a URL that flux's
		// spec.postBuild.substitute fills in.
		"platform/connector-manager/agent-platform.broken.yaml":    []byte(inGit("broken", "https://broken.example.com/mcp") + "  urll: typo\n"),
		"platform/connector-manager/agent-platform.templated.yaml": []byte(inGit("templated", "${TEMPLATED_URL}")),
		// A Platform server since this file got the label, which Flux has not
		// applied yet.
		"platform/connector-manager/agent-platform.promoted.yaml": []byte(strings.Replace(inGit("promoted", "https://promoted.example.com/mcp"), "\nspec:", "\n  labels:\n    "+connector.ToolGroupLabel+": docs\nspec:", 1)),
		// A connector of an organization, whose key a person enters.
		"platform/connector-manager/org-git.ledger.yaml": []byte(strings.Replace(inGit("ledger", "https://ledger.example.com/mcp"), "namespace: "+platformNS, "namespace: "+gitOrgNS, 1)),
		// The directory of the Kustomization pinned, which sets
		// spec.targetNamespace: the file leaves the namespace out.
		"pinned/kustomization.yaml":                           []byte("resources:\n  - connector-manager\n"),
		"pinned/connector-manager/kustomization.yaml":         []byte("resources:\n  - agent-platform.pinned.yaml\n"),
		"pinned/connector-manager/agent-platform.pinned.yaml": []byte("apiVersion: muster.giantswarm.io/v1alpha1\nkind: MCPServer\nmetadata:\n  name: pinned\nspec:\n  type: streamable-http\n  url: https://pinned-in-git.example.com/mcp\n"),
		// The directory of the Kustomization apps.
		"apps/kustomization.yaml":                              []byte("resources:\n  - connector-manager\n"),
		"apps/connector-manager/kustomization.yaml":            []byte("resources:\n  - agent-platform.elsewhere.yaml\n"),
		"apps/connector-manager/agent-platform.elsewhere.yaml": []byte(inGit("elsewhere", "https://elsewhere.example.com/mcp")),
	})
	h.remote.AddBranch(forgedRepo, "main", map[string][]byte{"forged/kustomization.yaml": []byte("resources: []\n")})
	committer := gitops.NewCommitter(func(string) (gitops.Remote, error) { return h.remote, nil }, "github-app",
		func(context.Context) (*gitops.GitHubUserAccessToken, error) {
			return &gitops.GitHubUserAccessToken{Login: "jane", Token: "ghu_test"}, nil
		}, clients.own.Dynamic)
	selector, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: orgLabel, Operator: metav1.LabelSelectorOpExists}}})
	require.NoError(t, err)
	// Before the Change-over: new Public connectors go to muster's namespace.
	h.cfg = service.Config{MusterNamespace: platformNS, NamespaceSelector: selector}
	svc := service.New(clients, h.cfg, slog.New(slog.NewJSONHandler(h.logs, nil))).WithCommitter(committer)
	h.svc = svc
	h.mcp = NewMCPServer(svc, buildinfo.Info{Version: "test"}, WithElicitor(newTestElicitor(t)))
	mux := http.NewServeMux()
	NewREST(svc, nil).Register(mux)
	h.rest = mux
	h.waitForPolicy()
	return h
}

// with is h with the tools of a service of cfg, on the same cluster: an
// installation configured otherwise, without commit mode.
func (h *harness) with(cfg service.Config) *harness {
	other := *h
	other.cfg = cfg
	other.svc = service.New(h.clients, cfg, slog.New(slog.NewJSONHandler(h.logs, nil)))
	other.mcp = NewMCPServer(other.svc, buildinfo.Info{Version: "test"})
	mux := http.NewServeMux()
	NewREST(other.svc, nil).Register(mux)
	other.rest = mux
	return &other
}

// on is h with the tools of server.
func (h *harness) on(server *mcpserver.MCPServer) *harness {
	other := *h
	other.mcp = server
	return &other
}

// changedOver is h on an installation whose Change-over is on: new Public
// connectors go to the Platform public namespace.
func (h *harness) changedOver() *harness {
	cfg := h.cfg
	cfg.PublicNamespace = publicNS
	return h.with(cfg)
}

// newTestElicitor seals requestState with a key made for the run, as the
// server does with the key of its OAUTH_ENCRYPTION_KEY.
func newTestElicitor(t *testing.T) *Elicitor {
	t.Helper()
	secret, err := security.GenerateKey()
	require.NoError(t, err)
	ring, err := security.NewKeyRing(security.Key{ID: 1, Secret: secret})
	require.NoError(t, err)
	sealer, err := requeststate.New(ring)
	require.NoError(t, err)
	elicitor, err := mcpgo.New(sealer)
	require.NoError(t, err)
	return elicitor
}

// connectorWrites runs the harness's beforeWrite between a tool's read of a
// connector and its write.
type connectorWrites struct {
	h    *harness
	next http.RoundTripper
}

func (c connectorWrites) RoundTrip(r *http.Request) (*http.Response, error) {
	if c.h.beforeWrite != nil && (r.Method == http.MethodPut || r.Method == http.MethodDelete) && strings.Contains(r.URL.Path, "/"+connector.GVR.Resource+"/") {
		c.h.beforeWrite()
	}
	return c.next.RoundTrip(r)
}

func clientsOf(t *testing.T, cfg *rest.Config) *kube.Clients {
	t.Helper()
	dyn, err := dynamic.NewForConfig(cfg)
	require.NoError(t, err)
	cs, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	require.NoError(t, err)
	return &kube.Clients{Dynamic: dyn, Clientset: cs, Discovery: disc}
}

// seedCluster writes the installation: Organizations, namespaces, Secrets,
// roles, Flux objects and connectors.
func (h *harness) seedCluster() {
	t := h.t
	// The organizations, as agent-platform-operator reports and labels their
	// namespaces. The organization namespaces of the resolver's other answers
	// are each applied by the Kustomization of its organization's name
	// (seeded below).
	nsLabels := map[string]map[string]string{
		platformNS:    {gitops.LabelKustomizeName: "flux", gitops.LabelKustomizeNamespace: "flux-system"},
		publicNS:      nil,
		"flux-system": nil,
	}
	flux := map[string]string{gitops.LabelKustomizeName: "flux", gitops.LabelKustomizeNamespace: "flux-system"}
	for _, org := range []struct {
		name, namespace, public string
		flux                    map[string]string
	}{
		{name: acme, namespace: orgNS, public: orgPublicNS},
		{name: beta, namespace: "org-beta", public: betaPublicNS},
		{name: gitOrg, namespace: gitOrgNS, flux: flux},
		{name: "pending", namespace: "org-pending", flux: map[string]string{gitops.LabelKustomizeName: "pending", gitops.LabelKustomizeNamespace: "flux-system"}},
		{name: "oci", namespace: "org-oci", flux: map[string]string{gitops.LabelKustomizeName: "oci", gitops.LabelKustomizeNamespace: "flux-system"}},
		{name: "moving", namespace: "org-moving", flux: map[string]string{gitops.LabelKustomizeName: "moving", gitops.LabelKustomizeNamespace: "flux-system"}},
		{name: "remote", namespace: "org-remote", flux: map[string]string{gitops.LabelKustomizeName: "remote", gitops.LabelKustomizeNamespace: "flux-system"}},
	} {
		uid := h.organization(org.name, org.namespace, org.public)
		labels := map[string]string{orgLabel: org.name, orgUIDLabel: uid}
		maps.Copy(labels, org.flux)
		nsLabels[org.namespace] = labels
		if org.public != "" {
			nsLabels[org.public] = map[string]string{orgLabel: org.name, orgUIDLabel: uid, spaceLabel: "public"}
		}
	}
	// Organizations whose reported namespaces do not carry the labels kept
	// for that report: stale's namespace carries another organization's name
	// and no UID, and stale reports beta's namespace as its public one;
	// inward reports its own namespace as its public one; outward a public
	// namespace as its own; renamed's namespace carries another UID, and
	// unclaimed's none.
	h.organization("stale", "org-stale", "org-beta")
	nsLabels["org-stale"] = map[string]string{orgLabel: acme}
	inward := h.organization("inward", "org-inward", "org-inward")
	nsLabels["org-inward"] = map[string]string{orgLabel: "inward", orgUIDLabel: inward}
	outward := h.organization("outward", "public-agents-outward", "")
	nsLabels["public-agents-outward"] = map[string]string{orgLabel: "outward", orgUIDLabel: outward, spaceLabel: "public"}
	h.organization("renamed", "org-renamed", "")
	nsLabels["org-renamed"] = map[string]string{orgLabel: "renamed", orgUIDLabel: "00000000-0000-0000-0000-000000000000"}
	h.organization("unclaimed", "org-unclaimed", "")
	nsLabels["org-unclaimed"] = map[string]string{orgLabel: "unclaimed"}
	for name, labels := range nsLabels {
		_, err := h.typed.CoreV1().Namespaces().Create(h.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	for _, name := range []string{"kagi-key", "other-secret"} {
		_, err := h.typed.CoreV1().Secrets(platformNS).Create(h.ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}, StringData: map[string]string{"token": "x"}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}

	rbac := h.typed.RbacV1()
	mcpservers := []string{"mcpservers"}
	group := []string{connector.GVR.Group}
	clusterRole := func(name string, rules ...rbacv1.PolicyRule) {
		_, err := rbac.ClusterRoles().Create(h.ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: rules}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	// muster's roles: who reads connectors, and its mcpserver-editor.
	clusterRole("mcpserver-viewer", rbacv1.PolicyRule{APIGroups: group, Resources: mcpservers, Verbs: []string{"get", "list", "watch"}})
	clusterRole("mcpserver-editor", rbacv1.PolicyRule{APIGroups: group, Resources: mcpservers, Verbs: []string{"create", "update", "patch", "delete"}},
		rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"create"}})
	// An organization admin's Secret rights: write, never read.
	clusterRole("secret-writer", rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"create", "update", "delete"}})
	// An organization editor's: connectors only.
	clusterRole("mcpserver-writer", rbacv1.PolicyRule{APIGroups: group, Resources: mcpservers, Verbs: []string{"create", "update", "patch", "delete"}})
	// Who may change connectors but not delete them, and who may create them.
	clusterRole("mcpserver-updater", rbacv1.PolicyRule{APIGroups: group, Resources: mcpservers, Verbs: []string{"update", "patch"}})
	clusterRole("mcpserver-creator", rbacv1.PolicyRule{APIGroups: group, Resources: mcpservers, Verbs: []string{"create"}})
	// Who may update one connector by its name.
	clusterRole("not-moved-updater", rbacv1.PolicyRule{APIGroups: group, Resources: mcpservers, ResourceNames: []string{"not-moved"}, Verbs: []string{"update", "patch"}})
	clusterRole("kagi-key-reader", rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"kagi-key"}, Verbs: []string{"get"}})
	// The rights on acme's Organization of one who manages it.
	clusterRole("acme-owner", rbacv1.PolicyRule{APIGroups: []string{organizationsGVR.Group}, Resources: []string{organizationsGVR.Resource}, ResourceNames: []string{acme}, Verbs: []string{"get", "update"}})
	// connector-manager's own: Organizations, namespaces and Flux objects,
	// read only, as its chart grants them.
	clusterRole("connector-manager", rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get"}},
		rbacv1.PolicyRule{APIGroups: []string{organizationsGVR.Group}, Resources: []string{organizationsGVR.Resource}, Verbs: []string{"get"}},
		rbacv1.PolicyRule{APIGroups: []string{kustomizationGVR.Group}, Resources: []string{kustomizationGVR.Resource}, Verbs: []string{"get"}},
		rbacv1.PolicyRule{APIGroups: []string{gitRepositoryGVR.Group}, Resources: []string{gitRepositoryGVR.Resource}, Verbs: []string{"get"}})
	bind := func(ns, user, role string) {
		subject := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}}
		ref := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role}
		var err error
		if ns == "" {
			_, err = rbac.ClusterRoleBindings().Create(h.ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: user + "-" + role}, Subjects: subject, RoleRef: ref}, metav1.CreateOptions{})
		} else {
			_, err = rbac.RoleBindings(ns).Create(h.ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: user + "-" + role}, Subjects: subject, RoleRef: ref}, metav1.CreateOptions{})
		}
		require.NoError(t, err)
	}
	bind(platformNS, "viewer", "mcpserver-viewer")
	bind(platformNS, "editor", "mcpserver-viewer")
	bind(platformNS, "editor", "mcpserver-editor")
	bind(platformNS, "editor", "kagi-key-reader")
	bind(publicNS, "editor", "mcpserver-viewer")
	bind(publicNS, "editor", "mcpserver-editor")
	bind(orgNS, "orgadmin", "mcpserver-viewer")
	bind(orgNS, "orgadmin", "mcpserver-editor")
	bind(orgNS, "orgadmin", "secret-writer")
	bind(orgPublicNS, "orgadmin", "mcpserver-viewer")
	bind(orgPublicNS, "orgadmin", "mcpserver-editor")
	bind(betaPublicNS, "everyone", "mcpserver-viewer")
	bind("", "orgowner", "acme-owner")
	bind(orgNS, "orgeditor", "mcpserver-viewer")
	bind(orgNS, "orgeditor", "mcpserver-writer")
	bind(gitOrgNS, "gitadmin", "mcpserver-viewer")
	bind(gitOrgNS, "gitadmin", "mcpserver-editor")
	bind(gitOrgNS, "gitadmin", "secret-writer")
	// updater reads and updates connectors in the platform's namespaces and
	// acme's, deletes none, and creates them in muster's namespace and acme's
	// public namespace only.
	for _, ns := range []string{platformNS, publicNS, orgNS, orgPublicNS} {
		bind(ns, "updater", "mcpserver-viewer")
		bind(ns, "updater", "mcpserver-updater")
	}
	bind(platformNS, "updater", "mcpserver-creator")
	bind(orgPublicNS, "updater", "mcpserver-creator")
	bind(platformNS, "named-updater", "mcpserver-viewer")
	bind(platformNS, "named-updater", "not-moved-updater")
	bind("", "cluster-editor", "mcpserver-viewer")
	bind("", "cluster-editor", "mcpserver-editor")
	bind("", "connector-manager", "connector-manager")

	h.apply(kustomizationGVR, "flux-system", map[string]any{
		"metadata": map[string]any{"name": "flux"},
		"spec": map[string]any{"path": "./platform", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "lab-gitops"},
			"postBuild": map[string]any{"substitute": map[string]any{"TEMPLATED_URL": "https://templated.example.com/mcp"}}},
		"status": map[string]any{"inventory": map[string]any{"entries": []any{
			map[string]any{"id": "_" + platformNS + "__Namespace", "v": "v1"},
			map[string]any{"id": "_" + gitOrgNS + "__Namespace", "v": "v1"},
			map[string]any{"id": platformNS + "_git-managed_" + connector.GVR.Group + "_MCPServer", "v": "v1alpha1"},
			map[string]any{"id": platformNS + "_git-secrets_" + connector.GVR.Group + "_MCPServer", "v": "v1alpha1"},
			map[string]any{"id": platformNS + "_drifted_" + connector.GVR.Group + "_MCPServer", "v": "v1alpha1"},
			map[string]any{"id": platformNS + "_misfiled_" + connector.GVR.Group + "_MCPServer", "v": "v1alpha1"},
			map[string]any{"id": platformNS + "_doubled_" + connector.GVR.Group + "_MCPServer", "v": "v1alpha1"},
			map[string]any{"id": platformNS + "_broken_" + connector.GVR.Group + "_MCPServer", "v": "v1alpha1"},
			map[string]any{"id": platformNS + "_templated_" + connector.GVR.Group + "_MCPServer", "v": "v1alpha1"},
			map[string]any{"id": platformNS + "_promoted_" + connector.GVR.Group + "_MCPServer", "v": "v1alpha1"},
			map[string]any{"id": gitOrgNS + "_ledger_" + connector.GVR.Group + "_MCPServer", "v": "v1alpha1"},
		}}},
	})
	h.apply(gitRepositoryGVR, "flux-system", map[string]any{
		"metadata": map[string]any{"name": "lab-gitops"},
		"spec":     map[string]any{"url": "https://github.com/giantswarm/lab-gitops", "ref": map[string]any{"branch": "main"}},
	})
	// forged applies nothing of agent-platform: its inventory is empty.
	h.apply(kustomizationGVR, "flux-system", map[string]any{
		"metadata": map[string]any{"name": "forged"},
		"spec":     map[string]any{"path": "./forged", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "forged-gitops"}},
		"status":   map[string]any{"inventory": map[string]any{"entries": []any{}}},
	})
	h.apply(gitRepositoryGVR, "flux-system", map[string]any{
		"metadata": map[string]any{"name": "forged-gitops"},
		"spec":     map[string]any{"url": "https://github.com/giantswarm/forged-gitops", "ref": map[string]any{"branch": "main"}},
	})
	// The resolver's other answers, each Kustomization from lab-gitops but
	// oci and tagged: apps lists a connector of agent-platform from its own
	// directory; pending has recorded no inventory yet; oci builds from an
	// OCIRepository; tagged builds from a GitRepository that follows a tag;
	// moving moves what it applies to another namespace; remote applies to
	// another cluster.
	inventory := func(ids ...string) map[string]any {
		entries := []any{}
		for _, id := range ids {
			entries = append(entries, map[string]any{"id": id, "v": "v1"})
		}
		return map[string]any{"inventory": map[string]any{"entries": entries}}
	}
	connectorID := func(name string) string { return platformNS + "_" + name + "_" + connector.GVR.Group + "_MCPServer" }
	namespaceID := func(name string) string { return "_" + name + "__Namespace" }
	fromGit := func(path string, more map[string]any) map[string]any {
		spec := map[string]any{"path": path, "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "lab-gitops"}}
		maps.Copy(spec, more)
		return spec
	}
	for _, ks := range []map[string]any{
		{"metadata": map[string]any{"name": "apps"}, "spec": fromGit("./apps", nil), "status": inventory(connectorID("elsewhere"))},
		{"metadata": map[string]any{"name": "pending"}, "spec": fromGit("./pending", nil)},
		{
			"metadata": map[string]any{"name": "oci"},
			"spec":     map[string]any{"path": "./", "prune": true, "sourceRef": map[string]any{"kind": "OCIRepository", "name": "apps"}},
			"status":   inventory(connectorID("from-oci"), namespaceID("org-oci")),
		},
		{
			"metadata": map[string]any{"name": "tagged"},
			"spec":     map[string]any{"path": "./tagged", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "tagged-gitops"}},
			"status":   inventory(connectorID("tagged")),
		},
		{
			"metadata": map[string]any{"name": "hosted"},
			"spec":     map[string]any{"path": "./hosted", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "hosted-gitops"}},
			"status":   inventory(connectorID("hosted")),
		},
		{
			"metadata": map[string]any{"name": "moving"},
			"spec":     fromGit("./moving", map[string]any{"targetNamespace": "moved-to"}),
			"status":   inventory(connectorID("moved"), namespaceID("org-moving")),
		},
		{
			"metadata": map[string]any{"name": "remote"},
			"spec":     fromGit("./remote", map[string]any{"kubeConfig": map[string]any{"configMapRef": map[string]any{"name": "wc-kubeconfig"}}}),
			"status":   inventory(connectorID("remote-listed"), namespaceID("org-remote")),
		},
		{
			"metadata": map[string]any{"name": "pinned"},
			"spec":     fromGit("./pinned", map[string]any{"targetNamespace": platformNS}),
			"status":   inventory(connectorID("pinned")),
		},
	} {
		h.apply(kustomizationGVR, "flux-system", ks)
	}
	h.apply(gitRepositoryGVR, "flux-system", map[string]any{
		"metadata": map[string]any{"name": "tagged-gitops"},
		"spec":     map[string]any{"url": "https://github.com/giantswarm/tagged-gitops", "ref": map[string]any{"tag": "v1.0.0"}},
	})
	// A repository on a host that is not GitHub, whose URL carries a
	// credential.
	h.apply(gitRepositoryGVR, "flux-system", map[string]any{
		"metadata": map[string]any{"name": "hosted-gitops"},
		"spec":     map[string]any{"url": "https://oauth2:" + hostedCredential + "@git.example.com/team/config.git", "ref": map[string]any{"branch": "main"}},
	})

	h.apply(connector.GVR, platformNS, map[string]any{
		"metadata": map[string]any{"name": "existing"},
		"spec":     map[string]any{"type": "streamable-http", "url": "https://ops.example.com/mcp", "headers": map[string]any{"X-Muster-Toolset": "ops-tools"}},
	})
	// A Platform server; a name in both namespaces of the Public connectors;
	// one Public connector not moved yet and one moved; one name in acme's
	// namespace and in beta's public namespace.
	for _, namespace := range []string{platformNS, orgNS} {
		h.apply(connector.GVR, namespace, map[string]any{
			"metadata": map[string]any{"name": "kubernetes", "labels": map[string]any{connector.ToolGroupLabel: "kubernetes"}},
			"spec":     map[string]any{"type": "streamable-http", "url": "https://kubernetes.example.com/mcp"},
		})
	}
	for _, at := range []struct{ namespace, name string }{
		{platformNS, "twin"}, {publicNS, "twin"}, {platformNS, "not-moved"}, {publicNS, "relocated"}, {orgNS, "shared"}, {betaPublicNS, "shared"}, {orgPublicNS, "acme-public"},
	} {
		h.apply(connector.GVR, at.namespace, map[string]any{
			"metadata": map[string]any{"name": at.name},
			"spec":     map[string]any{"type": "streamable-http", "url": "https://" + at.namespace + "." + at.name + ".example.com/mcp"},
		})
	}
	h.apply(connector.GVR, platformNS, map[string]any{
		"metadata": map[string]any{"name": "legacy"},
		"spec":     map[string]any{"type": "streamable-http", "url": "https://legacy.example.com/mcp", "headers": map[string]any{"X-Extra": "Bearer s3cret-live"}},
	})
	fluxLabels := func(name string) map[string]any {
		return map[string]any{gitops.LabelKustomizeName: name, gitops.LabelKustomizeNamespace: "flux-system"}
	}
	h.apply(connector.GVR, platformNS, map[string]any{
		"metadata": map[string]any{"name": "git-managed", "labels": fluxLabels("flux")},
		"spec":     map[string]any{"type": "streamable-http", "url": "https://git.example.com/mcp"},
	})
	h.apply(connector.GVR, platformNS, map[string]any{
		"metadata": map[string]any{"name": "git-secrets", "labels": fluxLabels("flux")},
		"spec":     map[string]any{"type": "streamable-http", "url": "https://git.example.com/mcp"},
	})
	h.apply(connector.GVR, gitOrgNS, map[string]any{
		"metadata": map[string]any{"name": "ledger", "labels": fluxLabels("flux")},
		"spec":     map[string]any{"type": "streamable-http", "url": "https://ledger.example.com/mcp"},
	})
	h.apply(connector.GVR, platformNS, map[string]any{
		"metadata": map[string]any{"name": "forged", "labels": fluxLabels("forged")},
		"spec":     map[string]any{"type": "streamable-http", "url": "https://forged.example.com/mcp"},
	})
	// Connectors labelled by the Kustomizations of the resolver's other
	// answers; unlisted carries flux's labels, which flux does not list, and
	// orphan those of a Kustomization that is gone. flux lists drifted,
	// misfiled, doubled, broken, templated and promoted, and pinned lists pinned, whose
	// files in git differ from them.
	for name, kustomization := range map[string]string{
		"elsewhere": "apps", "pending": "pending", "from-oci": "oci", "tagged": "tagged", "hosted": "hosted", "moved": "moving", "remote-listed": "remote", "unlisted": "flux", "orphan": "removed",
		"drifted": "flux", "misfiled": "flux", "doubled": "flux", "broken": "flux", "templated": "flux", "promoted": "flux", "pinned": "pinned",
	} {
		h.apply(connector.GVR, platformNS, map[string]any{
			"metadata": map[string]any{"name": name, "labels": fluxLabels(kustomization)},
			"spec":     map[string]any{"type": "streamable-http", "url": "https://" + name + ".example.com/mcp"},
		})
	}

	// The policies muster's chart ships.
	files, err := filepath.Glob("testdata/policies/*.yaml")
	require.NoError(t, err)
	for _, file := range files {
		h.applyPolicies(file)
	}
}

// organization creates the Organization name with the Agent Platform on,
// reporting namespace and, unless empty, publicNamespace in its status as
// agent-platform-operator does, and answers its UID.
func (h *harness) organization(name, namespace, publicNamespace string) string {
	t := h.t
	org := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"capabilities": map[string]any{"agentPlatform": map[string]any{"enabled": true}}},
	}}
	org.SetGroupVersionKind(organizationsGVR.GroupVersion().WithKind("Organization"))
	org.SetName(name)
	created, err := h.admin.Resource(organizationsGVR).Create(h.ctx, org, metav1.CreateOptions{})
	require.NoError(t, err)
	status := map[string]any{"namespaces": []any{map[string]any{"name": namespace, "capability": "agentPlatform"}}}
	if publicNamespace != "" {
		status["capabilities"] = map[string]any{"agentPlatform": map[string]any{"publicNamespace": publicNamespace}}
	}
	created.Object["status"] = status
	reported, err := h.admin.Resource(organizationsGVR).UpdateStatus(h.ctx, created, metav1.UpdateOptions{})
	require.NoError(t, err)
	kept, _, _ := unstructured.NestedString(reported.Object, "status", "capabilities", "agentPlatform", "publicNamespace")
	require.Equal(t, publicNamespace, kept, "the CRD keeps the public namespace")
	return string(created.GetUID())
}

// applyPolicies creates the admission policies and bindings of file.
func (h *harness) applyPolicies(file string) {
	t := h.t
	raw, err := os.ReadFile(file) // #nosec G304 -- the test's own fixtures
	require.NoError(t, err)
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		var obj unstructured.Unstructured
		if err := decoder.Decode(&obj.Object); err == io.EOF {
			break
		} else {
			require.NoError(t, err)
		}
		if len(obj.Object) == 0 {
			continue
		}
		gvr := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicies"}
		if obj.GetKind() == "ValidatingAdmissionPolicyBinding" {
			gvr.Resource = "validatingadmissionpolicybindings"
		}
		_, err := h.admin.Resource(gvr).Create(h.ctx, &obj, metav1.CreateOptions{})
		require.NoError(t, err)
	}
}

func (h *harness) apply(gvr schema.GroupVersionResource, ns string, content map[string]any) {
	obj := &unstructured.Unstructured{Object: content}
	kind := map[schema.GroupVersionResource]string{kustomizationGVR: "Kustomization", gitRepositoryGVR: "GitRepository", connector.GVR: connector.Kind}[gvr]
	obj.SetGroupVersionKind(gvr.GroupVersion().WithKind(kind))
	obj.SetNamespace(ns)
	_, err := h.admin.Resource(gvr).Namespace(ns).Create(h.ctx, obj, metav1.CreateOptions{})
	require.NoError(h.t, err)
}

// waitForPolicy waits until the Secret-reference policy refuses a write that
// names a Secret its writer may not get: the API server compiles a policy
// and its binding some time after they are created.
func (h *harness) waitForPolicy() {
	probe := connectorObject(platformNS, "policy-probe", map[string]any{"type": "streamable-http", "url": "https://probe.example.com/mcp",
		"headersFrom": []any{map[string]any{"name": "X", "valueFrom": map[string]any{"type": "Secret", "name": "other-secret", "key": "token"}}}})
	editor := h.clients.users["editor"].Dynamic
	require.Eventually(h.t, func() bool {
		_, err := editor.Resource(connector.GVR).Namespace(platformNS).Create(h.ctx, probe, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return apierrors.IsForbidden(err) || apierrors.IsInvalid(err)
	}, 30*time.Second, 200*time.Millisecond, "the Secret-reference policy is in force")
}

func connectorObject(ns, name string, spec map[string]any) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	obj.SetGroupVersionKind(connector.GVK)
	obj.SetNamespace(ns)
	obj.SetName(name)
	return obj
}

// as is the context of a call by user: the name the clients are picked by,
// and the identity mcp-oauth would have validated.
func (h *harness) as(user string) context.Context {
	ctx := context.WithValue(h.ctx, userKey{}, user)
	return handler.ContextWithUserInfo(ctx, &providers.UserInfo{Issuer: "https://dex.example.test", ID: user, ClientID: "muster"})
}

// tool calls an MCP tool as user and answers its text and whether it is an
// error.
func (h *harness) tool(user, name string, args map[string]any) (string, bool) {
	h.t.Helper()
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	require.NoError(h.t, err)
	resp := h.mcp.HandleMessage(h.as(user), raw)
	out, err := json.Marshal(resp)
	require.NoError(h.t, err)
	var parsed struct {
		Result mcp.CallToolResult `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(h.t, json.Unmarshal(out, &parsed), string(out))
	require.Nil(h.t, parsed.Error, string(out))
	require.NotEmpty(h.t, parsed.Result.Content, string(out))
	text, ok := parsed.Result.Content[0].(mcp.TextContent)
	require.True(h.t, ok, string(out))
	return text.Text, parsed.Result.IsError
}

// call sends a REST request as user.
func (h *harness) call(user, method, path string, body any) (int, []byte) {
	h.t.Helper()
	status, answer, _ := h.request(user, method, path, body, nil)
	return status, answer
}

// request sends a REST request with headers as user, and answers the
// response's headers too.
func (h *harness) request(user, method, path string, body any, header http.Header) (int, []byte, http.Header) {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(h.t, err)
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequestWithContext(h.as(user), method, path, reader)
	maps.Copy(req.Header, header)
	rec := httptest.NewRecorder()
	h.rest.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes(), rec.Header()
}

// connector is get_connector's answer for a connector of muster's
// namespace, read by the editor.
func (h *harness) connector(name string) connector.Connector {
	h.t.Helper()
	text, isErr := h.tool("editor", ToolGetConnector, map[string]any{"name": name})
	require.False(h.t, isErr, text)
	var c connector.Connector
	require.NoError(h.t, json.Unmarshal([]byte(text), &c))
	return c
}

// approval is a stored connector's spec.approval.
func (h *harness) approval(ns, name string) any {
	h.t.Helper()
	return h.get(ns, name).Object["spec"].(map[string]any)["approval"]
}

// withArg is a copy of args with key set to value.
func withArg(args map[string]any, key string, value any) map[string]any {
	out := maps.Clone(args)
	out[key] = value
	return out
}

func (h *harness) get(ns, name string) *unstructured.Unstructured {
	h.t.Helper()
	obj, err := h.admin.Resource(connector.GVR).Namespace(ns).Get(h.ctx, name, metav1.GetOptions{})
	require.NoError(h.t, err)
	return obj
}

// kustomization is get_connector's kustomization of a connector in muster's
// namespace, read by the editor.
func (h *harness) kustomization(name string) string {
	h.t.Helper()
	return h.connector(name).Kustomization
}

func (h *harness) assertAbsent(ns, name string) {
	h.t.Helper()
	_, err := h.admin.Resource(connector.GVR).Namespace(ns).Get(h.ctx, name, metav1.GetOptions{})
	assert.True(h.t, apierrors.IsNotFound(err), "%s/%s is not written: %v", ns, name, err)
}

// prFile is a file of the head of the newest open pull request in repo.
func (h *harness) prFile(repo forge.Repository, path string) string {
	h.t.Helper()
	prs := h.remote.PullRequests()
	for i := len(prs) - 1; i >= 0; i-- {
		if prs[i].Repository == repo {
			return string(h.remote.Files(repo, prs[i].Head)[path])
		}
	}
	h.t.Fatalf("no pull request in %s", repo)
	return ""
}

func openCRD(gvr schema.GroupVersionResource, kind string) *apiextensionsv1.CustomResourceDefinition {
	preserve := true
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: gvr.Resource + "." + gvr.Group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: gvr.Group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: kind, ListKind: kind + "List", Plural: gvr.Resource, Singular: strings.ToLower(kind)},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: gvr.Version, Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve}},
			}},
		},
	}
}
