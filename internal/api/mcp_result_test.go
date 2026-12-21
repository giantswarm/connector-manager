package api

import (
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/service"
)

// TestJSONResultIsStructured: a success answer carries the value as
// structuredContent and the same JSON as its one text block.
func TestJSONResultIsStructured(t *testing.T) {
	for name, value := range map[string]any{
		"listing":   &service.Listing{Connectors: []connector.Connector{{Name: "github", Namespace: "agents-acme", Kustomization: "flux-giantswarm/acme"}}},
		"connector": &connector.Connector{Name: "github", Namespace: "muster"},
		"write":     &service.Result{Mode: "apply", Next: "done"},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := jsonResult(value)
			require.NoError(t, err)
			assert.False(t, res.IsError)
			assert.Same(t, value, res.StructuredContent)
			require.Len(t, res.Content, 1)
			text, ok := res.Content[0].(mcp.TextContent)
			require.True(t, ok)
			want, err := json.Marshal(value)
			require.NoError(t, err)
			assert.JSONEq(t, string(want), text.Text)
		})
	}
}
