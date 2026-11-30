package api

import (
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/giantswarm/mcp-toolkit/tooldesc"
	tooldescmcpgo "github.com/giantswarm/mcp-toolkit/tooldesc/mcpgo"
	"github.com/giantswarm/mcp-toolkit/tooldesc/tooldesctest"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/connector-manager/internal/buildinfo"
	"github.com/giantswarm/connector-manager/internal/service"
)

// docsServer registers every tool: the set does not depend on the
// configuration.
var docsServer = sync.OnceValue(func() *mcpserver.MCPServer {
	return NewMCPServer(service.New(nil, service.Config{}, nil), buildinfo.Info{Version: "docs"})
})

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
// writes. muster and clients decide from these hints whether to ask.
func TestToolAnnotations(t *testing.T) {
	reads := []string{ToolGetInfo, ToolListConnectors, ToolGetConnector}
	registered := docsServer().ListTools()
	require.Len(t, registered, len(ToolNames()))
	for _, name := range ToolNames() {
		tool := registered[name].Tool
		read := slices.Contains(reads, name)
		assert.Equal(t, mcp.ToBoolPtr(read), tool.Annotations.ReadOnlyHint, name)
		if read {
			assert.Equal(t, mcp.ToBoolPtr(false), tool.Annotations.DestructiveHint, name)
			continue
		}
		assert.Contains(t, tool.InputSchema.Properties, argDryRun, name)
		assert.Contains(t, tool.InputSchema.Properties, argMode, name)
		assert.Contains(t, tool.InputSchema.Properties, argNamespace, name)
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
