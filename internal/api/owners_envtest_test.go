package api

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/connector-manager/internal/connector"
)

// writeTools are the tools that change an existing connector.
var writeTools = []string{ToolUpdateConnector, ToolSetConnectorApproval, ToolDeleteConnector, ToolSuspendConnector, ToolRestartConnector}

// callArgs are the arguments of a call of tool on connector name of owner
// (organization and public), with what else tool requires.
func callArgs(tool, name string, owner map[string]any) map[string]any {
	args := map[string]any{"name": name}
	maps.Copy(args, owner)
	switch tool {
	case ToolCreateConnector:
		args["preset"] = "ask-all"
		args["spec"] = plainSpec()
	case ToolUpdateConnector:
		args["spec"] = map[string]any{"description": "changed"}
	case ToolSetConnectorApproval:
		args["preset"] = "allow-all"
	}
	return args
}

// listed are the connectors of a list_connectors answer, as
// namespace/name.
func listed(t *testing.T, text string) []string {
	t.Helper()
	var answer struct{ Connectors []connector.Connector }
	require.NoError(t, json.Unmarshal([]byte(text), &answer), text)
	out := []string{}
	for _, c := range answer.Connectors {
		out = append(out, c.Namespace+"/"+c.Name)
	}
	return out
}

// testOwners is seam 1 of the organizations and the Public connectors: every
// tool takes organization and public, and without organization acts on the
// platform's Public connectors where they are.
func testOwners(t *testing.T, h *harness) {
	after := h.changedOver()

	t.Run("an organization's connectors are reached by organization, those of its public namespace with public too", func(t *testing.T) {
		for _, row := range []struct {
			public    bool
			namespace string
		}{{false, orgNS}, {true, orgPublicNS}} {
			owner := map[string]any{"organization": acme, "public": row.public}
			text, isErr := h.tool("orgadmin", ToolCreateConnector, callArgs(ToolCreateConnector, "both-sides", owner))
			require.False(t, isErr, text)
			assert.Equal(t, row.namespace, h.result(text).Connector.Namespace)
			text, isErr = h.tool("orgadmin", ToolSuspendConnector, callArgs(ToolSuspendConnector, "both-sides", owner))
			require.False(t, isErr, text)
			assert.Equal(t, true, nested(t, h.get(row.namespace, "both-sides"), "spec", "suspended"))
			text, isErr = h.tool("orgadmin", ToolListConnectors, owner)
			require.False(t, isErr, text)
			assert.Contains(t, listed(t, text), row.namespace+"/both-sides")
		}
		status, body := h.call("orgadmin", http.MethodGet, "/api/v1/connectors/acme-public?organization=acme&public=true", nil)
		require.Equal(t, http.StatusOK, status, string(body))
		assert.Contains(t, string(body), `"namespace":"`+orgPublicNS+`"`)
		status, body = h.call("orgadmin", http.MethodPatch, "/api/v1/connectors/acme-public", map[string]any{"organization": acme, "public": true, "spec": map[string]any{"description": "via REST"}})
		require.Equal(t, http.StatusOK, status, string(body))
		assert.Equal(t, "via REST", nested(t, h.get(orgPublicNS, "acme-public"), "spec", "description"))

		text, isErr := h.tool("orgadmin", ToolListConnectors, map[string]any{"public": true})
		require.True(t, isErr, text)
		assert.True(t, strings.HasPrefix(text, "invalid_request: public needs organization"), text)
	})

	t.Run("a caller not authorized for an organization gets not found, as for one that does not exist; one who may update its Organization is authorized", func(t *testing.T) {
		for _, tool := range append([]string{ToolListConnectors, ToolGetConnector, ToolCreateConnector}, writeTools...) {
			existing, isErr := h.tool("outsider", tool, callArgs(tool, "shared", map[string]any{"organization": acme}))
			require.True(t, isErr, existing)
			assert.Equal(t, "not_found: organization acme not found", existing, tool)
			missing, _ := h.tool("outsider", tool, callArgs(tool, "shared", map[string]any{"organization": "no-such-org"}))
			assert.Equal(t, "not_found: organization no-such-org not found", missing, tool)
		}
		text, isErr := h.tool("orgadmin", ToolGetConnector, map[string]any{"name": "shared", "organization": beta, "public": true})
		require.True(t, isErr, text)
		assert.Equal(t, "not_found: organization beta not found", text, "acme's admin is not authorized for beta")
		text, isErr = h.tool("orgowner", ToolListConnectors, map[string]any{"organization": acme})
		require.True(t, isErr, text)
		assert.Equal(t, "forbidden: you may not list connectors (mcpservers.muster.giantswarm.io) in namespace org-acme", text, "authorized for the organization, then RBAC decides")
		_, described, _ := unstructured.NestedFieldNoCopy(h.get(orgNS, "shared").Object, "spec", "description")
		assert.False(t, described, "nothing was written")
	})

	t.Run("one name in organization A's namespace and B's public namespace is reached through each organization", func(t *testing.T) {
		for _, row := range []struct {
			organization string
			public       bool
			namespace    string
		}{{acme, false, orgNS}, {beta, true, betaPublicNS}} {
			owner := map[string]any{"organization": row.organization, "public": row.public}
			text, isErr := h.tool("cluster-editor", ToolGetConnector, callArgs(ToolGetConnector, "shared", owner))
			require.False(t, isErr, text)
			assert.Contains(t, text, "https://"+row.namespace+".shared.example.com/mcp")
			args := callArgs(ToolUpdateConnector, "shared", owner)
			args["spec"] = map[string]any{"description": row.organization}
			text, isErr = h.tool("cluster-editor", ToolUpdateConnector, args)
			require.False(t, isErr, text)
		}
		assert.Equal(t, acme, nested(t, h.get(orgNS, "shared"), "spec", "description"))
		assert.Equal(t, beta, nested(t, h.get(betaPublicNS, "shared"), "spec", "description"))
	})

	t.Run("a person who may read a public namespace's connectors lists them without any right on its Organization", func(t *testing.T) {
		text, isErr := h.tool("everyone", ToolListConnectors, map[string]any{"organization": beta, "public": true})
		require.False(t, isErr, text)
		assert.Equal(t, []string{betaPublicNS + "/shared"}, listed(t, text))
		text, isErr = h.tool("everyone", ToolListConnectors, map[string]any{"organization": beta})
		require.True(t, isErr, text)
		assert.Equal(t, "not_found: organization beta not found", text, "not authorized for beta's own namespace")
	})

	t.Run("an organization whose reported namespace does not carry its labels is not ready", func(t *testing.T) {
		for _, row := range []struct {
			organization string
			public       bool
			namespace    string
		}{
			{"stale", false, "org-stale"},               // another organization's name
			{"stale", true, "org-beta"},                 // another organization's namespace
			{"renamed", false, "org-renamed"},           // another Organization's UID
			{"inward", true, "org-inward"},              // no public label on a public namespace
			{"outward", false, "public-agents-outward"}, // the public label on a namespace of its own
			{"unclaimed", false, "org-unclaimed"},       // no UID label
		} {
			space := "namespace"
			if row.public {
				space = "public namespace"
			}
			text, isErr := h.tool("cluster-editor", ToolListConnectors, map[string]any{"organization": row.organization, "public": row.public})
			require.True(t, isErr, text)
			assert.Equal(t, "conflict: organization "+row.organization+" is not ready yet: its "+space+" "+row.namespace+" does not exist yet or does not carry the organization's labels; nothing was read or written, try again shortly", text)
		}
	})

	t.Run("an organization namespace muster does not serve is refused", func(t *testing.T) {
		cfg := h.cfg
		cfg.NamespaceSelector = nil
		text, isErr := h.with(cfg).tool("orgadmin", ToolListConnectors, map[string]any{"organization": acme})
		require.True(t, isErr, text)
		assert.Equal(t, "namespace_not_served: muster does not serve namespace org-acme of organization acme: muster's mcpServerNamespaceSelector does not select it", text)
	})

	t.Run("a new Public connector goes to muster's namespace before the Change-over and to the Platform public namespace after; one that forwards the person's identity to muster's namespace either way", func(t *testing.T) {
		identity := plainSpec()
		identity["auth"] = map[string]any{"type": "none", "forwardToken": true}
		for _, row := range []struct {
			when      string
			h         *harness
			namespace string
		}{{"before", h, platformNS}, {"after", after, publicNS}} {
			text, isErr := row.h.tool("editor", ToolCreateConnector, callArgs(ToolCreateConnector, "plain-"+row.when, nil))
			require.False(t, isErr, text)
			h.get(row.namespace, "plain-"+row.when)
			args := callArgs(ToolCreateConnector, "identity-"+row.when, nil)
			args["spec"] = identity
			text, isErr = row.h.tool("editor", ToolCreateConnector, args)
			require.False(t, isErr, text)
			h.get(platformNS, "identity-"+row.when)
			h.assertAbsent(publicNS, "identity-"+row.when)
		}
		h.assertAbsent(publicNS, "plain-before")
		h.assertAbsent(platformNS, "plain-after")
	})

	t.Run("after the Change-over a connector not moved yet is found and changed in muster's namespace, and list reads both namespaces", func(t *testing.T) {
		text, isErr := after.tool("editor", ToolSuspendConnector, map[string]any{"name": "not-moved"})
		require.False(t, isErr, text)
		assert.Equal(t, true, nested(t, h.get(platformNS, "not-moved"), "spec", "suspended"))
		h.assertAbsent(publicNS, "not-moved")
		text, isErr = after.tool("editor", ToolGetConnector, map[string]any{"name": "relocated"})
		require.False(t, isErr, text)
		assert.Contains(t, text, `"namespace": "`+publicNS+`"`)
		text, isErr = after.tool("editor", ToolListConnectors, nil)
		require.False(t, isErr, text)
		assert.Subset(t, listed(t, text), []string{platformNS + "/not-moved", publicNS + "/relocated"})
	})

	t.Run("a new Public connector under a name the platform uses, in either namespace, is refused, naming what uses it", func(t *testing.T) {
		for _, row := range []struct {
			h          *harness
			name, uses string
		}{
			{after, "not-moved", "connector agent-platform/not-moved"},
			{after, "relocated", "connector public-agents/relocated"},
			{h, "kubernetes", "Platform server agent-platform/kubernetes"},
		} {
			text, isErr := row.h.tool("editor", ToolCreateConnector, callArgs(ToolCreateConnector, row.name, nil))
			require.True(t, isErr, text)
			assert.Equal(t, "conflict: the platform already uses the name "+row.name+": "+row.uses+"; choose another name, nothing was written", text)
		}
		h.assertAbsent(publicNS, "not-moved")
	})

	t.Run("one name in both namespaces of the Public connectors is refused on every call, and neither object changes", func(t *testing.T) {
		versions := map[string]string{platformNS: h.get(platformNS, "twin").GetResourceVersion(), publicNS: h.get(publicNS, "twin").GetResourceVersion()}
		for _, tool := range append([]string{ToolGetConnector, ToolCreateConnector}, writeTools...) {
			text, isErr := after.tool("editor", tool, callArgs(tool, "twin", nil))
			require.True(t, isErr, text)
			assert.Equal(t, "conflict: the name twin is used in both agent-platform/twin and public-agents/twin, and muster serves one server per name: rename one of them in Git, where it is written; nothing was changed", text, tool)
		}
		for namespace, version := range versions {
			assert.Equal(t, version, h.get(namespace, "twin").GetResourceVersion(), "%s/twin is unchanged", namespace)
		}
	})

	t.Run("a Platform server is neither listed, shown nor written", func(t *testing.T) {
		for _, row := range []struct {
			user, namespace string
			owner           map[string]any
		}{{"editor", platformNS, nil}, {"orgadmin", orgNS, map[string]any{"organization": acme}}} {
			version := h.get(row.namespace, "kubernetes").GetResourceVersion()
			text, isErr := h.tool(row.user, ToolListConnectors, row.owner)
			require.False(t, isErr, text)
			assert.NotContains(t, listed(t, text), row.namespace+"/kubernetes")
			for _, tool := range append([]string{ToolGetConnector}, writeTools...) {
				text, isErr := h.tool(row.user, tool, callArgs(tool, "kubernetes", row.owner))
				require.True(t, isErr, text)
				assert.Equal(t, "not_found: "+row.namespace+"/kubernetes is a Platform server (label agent-platform.giantswarm.io/tool-group), not a connector: connector-manager neither shows nor changes it", text, tool)
			}
			assert.Equal(t, version, h.get(row.namespace, "kubernetes").GetResourceVersion())
		}
	})

	t.Run("a caller who may read Public connectors in one namespace lists those, and a call on a name is refused until it may read both", func(t *testing.T) {
		text, isErr := after.tool("viewer", ToolListConnectors, nil)
		require.False(t, isErr, text)
		names := listed(t, text)
		assert.Contains(t, names, platformNS+"/not-moved")
		assert.NotContains(t, names, publicNS+"/relocated")
		text, isErr = after.tool("viewer", ToolGetConnector, map[string]any{"name": "not-moved"})
		require.True(t, isErr, text)
		assert.Equal(t, "forbidden: you may not get connectors (mcpservers.muster.giantswarm.io) in namespace public-agents", text)
		text, isErr = after.tool("outsider", ToolListConnectors, nil)
		require.True(t, isErr, text)
		assert.Equal(t, "forbidden: you may not list connectors (mcpservers.muster.giantswarm.io) in namespace agent-platform or public-agents", text)
	})

	t.Run("for a caller who may read where it writes, permissions in get, list and REST are true exactly where the matching write is not refused by RBAC", func(t *testing.T) {
		acmeOwn, acmePublic := map[string]any{"organization": acme}, map[string]any{"organization": acme, "public": true}
		for _, row := range []struct {
			user  string
			h     *harness
			owner map[string]any
			// name is a connector of the namespace the call names that no
			// Kustomization applies, so that only RBAC refuses its writes.
			name                   string
			update, remove, create bool
		}{
			// Connector admins: of the platform's namespaces, and of acme's.
			{"editor", h, nil, "not-moved", true, true, true},
			{"editor", after, nil, "relocated", true, true, true},
			{"orgadmin", h, acmeOwn, "shared", true, true, true},
			{"orgadmin", h, acmePublic, "acme-public", true, true, true},
			// Readers: of muster's namespace, and of beta's public namespace.
			{"viewer", h, nil, "not-moved", false, false, false},
			{"everyone", h, map[string]any{"organization": beta, "public": true}, "shared", false, false, false},
			// update without delete, and create in muster's namespace and
			// acme's public namespace only: createConnectors asks where a new
			// connector of the call goes.
			{"updater", h, nil, "not-moved", true, false, true},
			{"updater", after, nil, "relocated", true, false, false},
			{"updater", h, acmeOwn, "shared", true, false, false},
			{"updater", h, acmePublic, "acme-public", true, false, true},
			// acme's organization editor.
			{"orgeditor", h, acmeOwn, "shared", true, true, true},
		} {
			wantConnector := map[string]any{"updateConnector": row.update, "deleteConnector": row.remove}
			query := url.Values{}
			for k, v := range row.owner {
				query.Set(k, fmt.Sprint(v))
			}
			what := fmt.Sprintf("%s on %s of %v", row.user, row.name, row.owner)

			// permitted is a connector or a list as a client reads its
			// permissions.
			type permitted struct {
				Namespace, Name string
				Permissions     map[string]any
			}
			var listing struct {
				Connectors  []permitted
				Permissions map[string]any
			}
			text, isErr := row.h.tool(row.user, ToolListConnectors, row.owner)
			require.False(t, isErr, text)
			require.NoError(t, json.Unmarshal([]byte(text), &listing), text)
			status, body := row.h.call(row.user, http.MethodGet, "/api/v1/connectors?"+query.Encode(), nil)
			require.Equal(t, http.StatusOK, status, string(body))
			assert.JSONEq(t, text, string(body), "%s: REST lists as MCP does", what)
			assert.Equal(t, map[string]any{"createConnectors": row.create}, listing.Permissions, what)
			assert.True(t, slices.ContainsFunc(listing.Connectors, func(c permitted) bool { return c.Name == row.name }), "%s: %s is listed", what, row.name)
			for _, c := range listing.Connectors {
				assert.Equal(t, wantConnector, c.Permissions, "%s: %s/%s listed", what, c.Namespace, c.Name)
			}

			var got permitted
			text, isErr = row.h.tool(row.user, ToolGetConnector, callArgs(ToolGetConnector, row.name, row.owner))
			require.False(t, isErr, text)
			require.NoError(t, json.Unmarshal([]byte(text), &got), text)
			assert.Equal(t, wantConnector, got.Permissions, what)
			status, body = row.h.call(row.user, http.MethodGet, "/api/v1/connectors/"+row.name+"?"+query.Encode(), nil)
			require.Equal(t, http.StatusOK, status, string(body))
			assert.JSONEq(t, text, string(body), "%s: REST gets as MCP does", what)

			// The writes, each as a dry run: refused by RBAC exactly where
			// the permission is false.
			for tool, permitted := range map[string]bool{
				ToolUpdateConnector: row.update, ToolSetConnectorApproval: row.update, ToolSuspendConnector: row.update, ToolRestartConnector: row.update,
				ToolDeleteConnector: row.remove, ToolCreateConnector: row.create,
			} {
				name := row.name
				if tool == ToolCreateConnector {
					name = "permitted"
				}
				args := callArgs(tool, name, row.owner)
				args["dryRun"] = true
				text, isErr := row.h.tool(row.user, tool, args)
				if permitted {
					assert.False(t, isErr, "%s: %s: %s", what, tool, text)
				} else {
					assert.True(t, strings.HasPrefix(text, "forbidden: you may not "), "%s: %s: %s", what, tool, text)
				}
			}
		}
	})

	t.Run("updateConnector is asked on the connector's name: a role that grants update on one name permits that connector only", func(t *testing.T) {
		text, isErr := h.tool("named-updater", ToolListConnectors, nil)
		require.False(t, isErr, text)
		var listing struct {
			Connectors []struct {
				Name        string
				Permissions map[string]any
			}
		}
		require.NoError(t, json.Unmarshal([]byte(text), &listing), text)
		permissions := map[string]any{}
		for _, c := range listing.Connectors {
			permissions[c.Name] = c.Permissions
		}
		for name, update := range map[string]bool{"not-moved": true, "existing": false} {
			assert.Equal(t, map[string]any{"updateConnector": update, "deleteConnector": false}, permissions[name], name)
			args := callArgs(ToolUpdateConnector, name, nil)
			args["dryRun"] = true
			text, isErr := h.tool("named-updater", ToolUpdateConnector, args)
			if update {
				assert.False(t, isErr, "%s: %s", name, text)
			} else {
				assert.True(t, strings.HasPrefix(text, "forbidden: you may not "), "%s: %s", name, text)
			}
		}
	})

	t.Run("a call that still sends namespace is refused, and nothing is written", func(t *testing.T) {
		text, isErr := h.tool("orgadmin", ToolDeleteConnector, map[string]any{"name": "shared", "namespace": orgNS})
		require.True(t, isErr, text)
		assert.True(t, strings.HasPrefix(text, "invalid_request: namespace is not taken"), text)
		h.get(orgNS, "shared")
		status, body := h.call("cluster-editor", http.MethodDelete, "/api/v1/connectors/shared?namespace="+orgNS, nil)
		assert.Equal(t, http.StatusBadRequest, status, string(body))
		h.get(orgNS, "shared")
	})
}
