package api

import (
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	"github.com/giantswarm/mcp-toolkit/tooldesc"
	tooldescmcpgo "github.com/giantswarm/mcp-toolkit/tooldesc/mcpgo"
	"github.com/giantswarm/mcp-toolkit/tooldesc/tooldesctest"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/connector-manager/internal/buildinfo"
	"github.com/giantswarm/connector-manager/internal/gitops"
	"github.com/giantswarm/connector-manager/internal/service"
)

// docsServer registers every tool with commit mode on, so the document shows
// every mode: the set of tools does not depend on the configuration, the mode
// enum does.
var docsServer = sync.OnceValue(func() *mcpserver.MCPServer {
	return newServer(true)
})

// newServer is the MCP server of an installation with commit mode on or off.
func newServer(commit bool) *mcpserver.MCPServer {
	svc := service.New(nil, service.Config{}, nil)
	if commit {
		svc.WithCommitter(gitops.NewCommitter(nil, "", nil, nil))
	}
	return NewMCPServer(svc, buildinfo.Info{Version: "docs"})
}

// TestToolsDocIsCurrent keeps docs/tools.md, every tool's description and
// input schema as a model reads them, equal to the registered tools.
// TOOLS_DOC_UPDATE=1 rewrites the file (`make tools-doc`).
func TestToolsDocIsCurrent(t *testing.T) {
	page, err := tooldescmcpgo.RenderServerDoc(docsServer(), "# The tools\n\nGenerated from the registered tools (`make tools-doc`); through muster every tool is `x_<server>_<name>`.")
	require.NoError(t, err)
	tooldesctest.AssertDocFile(t, "../../docs/tools.md", page)
}

// TestToolDescriptionBudgets holds the registered descriptions to the
// budget of giantswarm/giantswarm#38592.
func TestToolDescriptionBudgets(t *testing.T) {
	require.NoError(t, tooldescmcpgo.CheckServer(docsServer(), tooldesc.DefaultBudget))
}

// TestToolAnnotations: the reads say they change nothing, every write says it
// writes. muster and clients decide from these hints whether to ask. Every
// tool takes organization and public, and none namespace.
func TestToolAnnotations(t *testing.T) {
	reads := []string{ToolListConnectors, ToolGetConnector}
	registered := docsServer().ListTools()
	require.Len(t, registered, len(ToolNames()))
	for _, name := range ToolNames() {
		tool := registered[name].Tool
		assert.Contains(t, tool.InputSchema.Properties, organization.ArgOrganization, name)
		assert.Contains(t, tool.InputSchema.Properties, organization.ArgPublic, name)
		assert.NotContains(t, tool.InputSchema.Properties, argNamespace, name)
		read := slices.Contains(reads, name)
		assert.Equal(t, mcp.ToBoolPtr(read), tool.Annotations.ReadOnlyHint, name)
		if read {
			assert.Equal(t, mcp.ToBoolPtr(false), tool.Annotations.DestructiveHint, name)
			continue
		}
		assert.Contains(t, tool.InputSchema.Properties, argDryRun, name)
		assert.Contains(t, tool.InputSchema.Properties, argMode, name)
	}
}

// TestToolConventions holds the tools to the MCP specification's tool rules
// and mcp-toolkit's conventions, an output schema on every tool among them.
func TestToolConventions(t *testing.T) {
	require.NoError(t, tooldescmcpgo.CheckServerConventions(docsServer(), tooldesc.Conventions{}))
}

// TestStaleWriteArguments: update_connector and set_connector_approval take
// etag and, for one more release, ifMatch, both optional; ifMatch's
// description names etag as its replacement.
func TestStaleWriteArguments(t *testing.T) {
	registered := docsServer().ListTools()
	for _, name := range []string{ToolUpdateConnector, ToolSetConnectorApproval} {
		schema := registered[name].Tool.InputSchema
		assert.Contains(t, schema.Properties, argETag, name)
		assert.Contains(t, schema.Properties, argIfMatch, name)
		assert.NotContains(t, schema.Required, argETag, name)
		assert.NotContains(t, schema.Required, argIfMatch, name)
		ifMatch, ok := schema.Properties[argIfMatch].(map[string]any)
		require.True(t, ok, name)
		assert.True(t, strings.HasPrefix(ifMatch["description"].(string), "Renamed to etag; this name will be removed."), "%s: %v", name, ifMatch["description"])
	}
}

// TestModeEnumFollowsCommitMode: a write tool's mode enum is what the
// installation takes, so a client learns from tools/list whether it may
// commit; without commit mode it offers apply only.
func TestModeEnumFollowsCommitMode(t *testing.T) {
	for commit, want := range map[bool][]string{false: {service.ModeApply}, true: {service.ModeApply, service.ModeCommit}} {
		for name, tool := range newServer(commit).ListTools() {
			mode, ok := tool.Tool.InputSchema.Properties[argMode].(map[string]any)
			if !ok {
				continue
			}
			assert.Equal(t, want, mode["enum"], "%s with commit mode %v", name, commit)
		}
	}
}

// TestChartApprovalMapNamesTheRegisteredTools keeps the chart's tool approval
// map (muster.mcpServer.approval.tools) equal to the registered tools: the
// chart writes every tool out, so a tool missing from it falls to the rule
// and a stale key misleads the reviewer.
func TestChartApprovalMapNamesTheRegisteredTools(t *testing.T) {
	raw, err := os.ReadFile("../../helm/connector-manager/values.yaml")
	require.NoError(t, err)
	var values struct {
		Muster struct {
			MCPServer struct {
				Approval struct {
					Tools map[string]string `json:"tools"`
				} `json:"approval"`
			} `json:"mcpServer"`
		} `json:"muster"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &values))
	var inChart []string
	for name := range values.Muster.MCPServer.Approval.Tools {
		inChart = append(inChart, name)
	}
	registered := slices.Clone(ToolNames())
	slices.Sort(inChart)
	slices.Sort(registered)
	assert.Equal(t, registered, inChart, "helm/connector-manager/values.yaml muster.mcpServer.approval.tools must name exactly the registered tools")
}
