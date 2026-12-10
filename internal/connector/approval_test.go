package connector

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"

	"github.com/giantswarm/connector-manager/internal/apperr"
)

// TestApprovalSettingsRefuseWhatMustersConnectorWritesRefuse: the approval
// arguments of create_connector and set_connector_approval are refused as
// muster's v0 connector write tools refused them, each with a message that
// says what to send instead.
func TestApprovalSettingsRefuseWhatMustersConnectorWritesRefuse(t *testing.T) {
	for name, tc := range map[string]struct {
		args ApprovalArgs
		want string
	}{
		"neither":                    {ApprovalArgs{}, "set_connector_approval needs the connector's approval settings: pass preset (recommended, allow-all, ask-all) or approval {rule, tools}"},
		"both":                       {ApprovalArgs{Preset: "ask-all", Approval: map[string]any{"rule": "Ask"}}, "pass either preset or approval, not both"},
		"an unknown preset":          {ApprovalArgs{Preset: "everything"}, `unknown approval preset "everything": use one of recommended, allow-all, ask-all`},
		"a preset that is no string": {ApprovalArgs{Preset: true}, "preset must be one of recommended, allow-all, ask-all"},
		"an empty approval":          {ApprovalArgs{Approval: map[string]any{}}, "approval needs a rule (Allow, Ask or Block) or tool entries; to allow everything say so with rule Allow or preset allow-all"},
		"an approval with no rule and no tool entry": {ApprovalArgs{Approval: map[string]any{"tools": map[string]any{}}}, "approval needs a rule (Allow, Ask or Block) or tool entries; to allow everything say so with rule Allow or preset allow-all"},
		"an approval that is no object":              {ApprovalArgs{Approval: "Allow"}, "approval must be an object {rule, tools}"},
		"an unknown key":                             {ApprovalArgs{Approval: map[string]any{"rule": "Ask", "default": "Allow"}}, "approval takes rule and tools, not default"},
		"an unknown rule":                            {ApprovalArgs{Approval: map[string]any{"rule": "allow"}}, "approval.rule must be Allow, Ask or Block"},
		"an unknown tool setting":                    {ApprovalArgs{Approval: map[string]any{"tools": map[string]any{"search": "Deny"}}}, "approval.tools.search must be Allow, Ask or Block"},
		"tools with approval":                        {ApprovalArgs{Approval: map[string]any{"rule": "Ask"}, Tools: []any{}}, "tools are what a preset expands from; approval is written as sent and takes no tools"},
		"a tool without a name":                      {ApprovalArgs{Preset: "recommended", Tools: []any{map[string]any{"annotations": map[string]any{}}}}, "tools[0].name must be the tool's own name, as spec.approval keys it"},
		"a tool named twice":                         {ApprovalArgs{Preset: "recommended", Tools: []any{map[string]any{"name": "search"}, map[string]any{"name": "search"}}}, "tools names search twice"},
		"annotations that are no object":             {ApprovalArgs{Preset: "recommended", Tools: []any{map[string]any{"name": "search", "annotations": "readOnly"}}}, "tools[0].annotations must be the tool's MCP annotations (readOnlyHint, destructiveHint, ...)"},
	} {
		t.Run(name, func(t *testing.T) {
			approval, _, err := tc.args.Settings("set_connector_approval")
			require.Error(t, err)
			assert.Nil(t, approval)
			assert.True(t, errors.Is(err, apperr.ErrInvalid), err)
			assert.Equal(t, apperr.ErrInvalid.Error()+": "+tc.want, err.Error())
		})
	}
}

// TestApprovalSettingsExpandAPresetFromTheToolsSent: a preset expands from
// the tools as muster's catalogue lists them, their annotations read from
// the entries (other members left alone); without tools only its rule is
// written, and the note says so. Explicit settings are written as sent.
func TestApprovalSettingsExpandAPresetFromTheToolsSent(t *testing.T) {
	catalogue := []any{
		map[string]any{"name": "search", "description": "Search the docs", "annotations": map[string]any{"readOnlyHint": true}, "inputSchema": map[string]any{"type": "object"}},
		map[string]any{"name": "publish", "annotations": map[string]any{"readOnlyHint": false, "destructiveHint": true}},
		map[string]any{"name": "sync"},
	}
	approval, note, err := ApprovalArgs{Preset: "recommended", Tools: catalogue}.Settings("set_connector_approval")
	require.NoError(t, err)
	assert.Equal(t, &musterv1alpha1.MCPServerApproval{Rule: "Ask", Tools: map[string]string{"search": "Allow", "publish": "Ask", "sync": "Ask"}}, approval)
	assert.Empty(t, note)

	approval, note, err = ApprovalArgs{Preset: "allow-all"}.Settings("create_connector")
	require.NoError(t, err)
	assert.Equal(t, &musterv1alpha1.MCPServerApproval{Rule: "Allow"}, approval)
	assert.Contains(t, note, "no tools were sent for preset allow-all to expand to, so only its rule Allow was written")

	approval, note, err = ApprovalArgs{Approval: map[string]any{"rule": "Block", "tools": map[string]any{"search": "Allow"}}}.Settings("create_connector")
	require.NoError(t, err)
	assert.Equal(t, &musterv1alpha1.MCPServerApproval{Rule: "Block", Tools: map[string]string{"search": "Allow"}}, approval)
	assert.Empty(t, note)
}
