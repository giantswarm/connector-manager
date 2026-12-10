package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/connector-manager/internal/service"
)

// TestAPageURLTheElicitorRefusesStaysOutOfTheAnswer: the library elicits
// only an https page. A page it refuses fails the call as the server's
// failure, without the URL, which would reach the model through the answer.
func TestAPageURLTheElicitorRefusesStaysOutOfTheAnswer(t *testing.T) {
	tools := &credentialTools{elicitor: newTestElicitor(t)}
	handler := tools.run(func(context.Context, mcp.CallToolRequest) (*service.Result, error) {
		return &service.Result{Pending: true, Credential: &service.CredentialResult{Elicitation: &service.Elicitation{
			Mode: service.ElicitationModeURL, ElicitationID: "op-1", URL: "http://credentials.example.test/operations/op-1", Message: "Enter the connector's API key.",
		}}}, nil
	})
	req := mcp.CallToolRequest{}
	req.Params.Name = ToolCreateConnector
	req.Params.Arguments = map[string]any{"name": "docs"}

	res, err := handler(t.Context(), req)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.True(t, res.IsError)
	answer, err := json.Marshal(res)
	require.NoError(t, err)
	assert.Contains(t, string(answer), "internal_error")
	assert.NotContains(t, string(answer), "credentials.example.test")
}
