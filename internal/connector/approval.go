package connector

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/giantswarm/muster/v5/pkg/toolapproval"
	"github.com/mark3labs/mcp-go/mcp"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"

	"github.com/giantswarm/connector-manager/internal/apperr"
)

// ApprovalArgs are a write's approval arguments as the caller sent them; one
// that was not sent, or sent as null, is nil. muster enforces the settings;
// connector-manager only writes them, with muster's own values and preset
// expansion (toolapproval).
type ApprovalArgs struct {
	// Preset is a preset's name: toolapproval.ApprovalPresets().
	Preset any
	// Approval is explicit settings, {rule, tools}.
	Approval any
	// Tools are the tools a preset expands from: the connector's tools as the
	// caller read them from muster's catalogue, each {name, annotations} with
	// its own name, the key spec.approval uses.
	Tools any
}

// Settings are the approval settings the arguments ask for, refused as
// muster's connector write tools refuse them: both preset and approval,
// neither, an unknown preset, an empty approval, an unknown key or value. A
// preset expands from the tools sent; note tells the caller when there were
// none, so that only the preset's rule is written. tool names the call in
// the refusal for neither.
func (a ApprovalArgs) Settings(tool string) (approval *musterv1alpha1.MCPServerApproval, note string, err error) {
	refuse := func(format string, args ...any) (*musterv1alpha1.MCPServerApproval, string, error) {
		return nil, "", fmt.Errorf("%w: "+format, append([]any{apperr.ErrInvalid}, args...)...)
	}
	switch {
	case a.Preset != nil && a.Approval != nil:
		return refuse("pass either preset or approval, not both")
	case a.Approval != nil && a.Tools != nil:
		return refuse("tools are what a preset expands from; approval is written as sent and takes no tools")
	case a.Preset != nil:
		name, ok := a.Preset.(string)
		if !ok {
			return refuse("preset must be one of %s", strings.Join(toolapproval.ApprovalPresets(), ", "))
		}
		tools, err := toolsFrom(a.Tools)
		if err != nil {
			return nil, "", err
		}
		expanded, err := toolapproval.ExpandApprovalPreset(name, tools)
		if err != nil {
			return refuse("%v", err)
		}
		if len(tools) == 0 {
			note = fmt.Sprintf("no tools were sent for preset %s to expand to, so only its rule %s was written: every tool of the connector follows it and is reported new "+
				"until set_connector_approval sets per-tool settings from the tools muster's catalogue lists", name, expanded.Rule)
		}
		return expanded, note, nil
	case a.Approval != nil:
		approval, err := explicitSettings(a.Approval)
		return approval, "", err
	}
	return refuse("%s needs the connector's approval settings: pass preset (%s) or approval {rule, tools}", tool, strings.Join(toolapproval.ApprovalPresets(), ", "))
}

// explicitSettings reads approval settings sent as {rule, tools}.
func explicitSettings(raw any) (*musterv1alpha1.MCPServerApproval, error) {
	object, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: approval must be an object {rule, tools}", apperr.ErrInvalid)
	}
	// Settings with no rule and no tool entry would mark the connector
	// reviewed while it allows everything.
	empty := fmt.Errorf("%w: approval needs a rule (%s) or tool entries; to allow everything say so with rule %s or preset %s",
		apperr.ErrInvalid, settingValues(), toolapproval.ApprovalAllow, toolapproval.ApprovalPresetAllowAll)
	if len(object) == 0 {
		return nil, empty
	}
	approval := &musterv1alpha1.MCPServerApproval{}
	for _, key := range slices.Sorted(maps.Keys(object)) {
		switch key {
		case "rule":
			rule, ok := setting(object[key])
			if !ok {
				return nil, fmt.Errorf("%w: approval.rule must be %s", apperr.ErrInvalid, settingValues())
			}
			approval.Rule = rule
		case "tools":
			entries, ok := object[key].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%w: approval.tools must map tool names to %s", apperr.ErrInvalid, settingValues())
			}
			approval.Tools = make(map[string]string, len(entries))
			for _, name := range slices.Sorted(maps.Keys(entries)) {
				value, ok := setting(entries[name])
				if !ok {
					return nil, fmt.Errorf("%w: approval.tools.%s must be %s", apperr.ErrInvalid, name, settingValues())
				}
				approval.Tools[name] = value
			}
		default:
			return nil, fmt.Errorf("%w: approval takes rule and tools, not %s", apperr.ErrInvalid, key)
		}
	}
	if approval.Rule == "" && len(approval.Tools) == 0 {
		return nil, empty
	}
	return approval, nil
}

// setting reads one of muster's approval values.
func setting(raw any) (string, bool) {
	value, _ := raw.(string)
	return value, value == toolapproval.ApprovalAllow || value == toolapproval.ApprovalAsk || value == toolapproval.ApprovalBlock
}

func settingValues() string {
	return toolapproval.ApprovalAllow + ", " + toolapproval.ApprovalAsk + " or " + toolapproval.ApprovalBlock
}

// toolsFrom reads the tools a preset expands from: a list of {name,
// annotations}. Other members of a catalogue entry (description,
// inputSchema) are left alone.
func toolsFrom(raw any) ([]mcp.Tool, error) {
	if raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%w: tools must be a list of {name, annotations}", apperr.ErrInvalid)
	}
	tools := make([]mcp.Tool, 0, len(list))
	seen := map[string]bool{}
	for i, entry := range list {
		object, ok := entry.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: tools[%d] must be an object {name, annotations}", apperr.ErrInvalid, i)
		}
		name, _ := object["name"].(string)
		if name == "" {
			return nil, fmt.Errorf("%w: tools[%d].name must be the tool's own name, as spec.approval keys it", apperr.ErrInvalid, i)
		}
		if seen[name] {
			return nil, fmt.Errorf("%w: tools names %s twice", apperr.ErrInvalid, name)
		}
		seen[name] = true
		tool := mcp.Tool{Name: name}
		if annotations, sent := object["annotations"]; sent && annotations != nil {
			raw, err := json.Marshal(annotations)
			if err == nil {
				err = json.Unmarshal(raw, &tool.Annotations)
			}
			if _, isObject := annotations.(map[string]any); !isObject || err != nil {
				return nil, fmt.Errorf("%w: tools[%d].annotations must be the tool's MCP annotations (readOnlyHint, destructiveHint, ...)", apperr.ErrInvalid, i)
			}
		}
		tools = append(tools, tool)
	}
	return tools, nil
}

// approvalValue is approval as spec.approval holds it.
func approvalValue(approval *musterv1alpha1.MCPServerApproval) map[string]any {
	out, _ := normalize(approval).(map[string]any)
	return out
}

// WithApproval is obj with spec.approval set to approval.
func WithApproval(obj *unstructured.Unstructured, approval *musterv1alpha1.MCPServerApproval) (*unstructured.Unstructured, error) {
	out := obj.DeepCopy()
	return out, unstructured.SetNestedMap(out.Object, approvalValue(approval), "spec", "approval")
}

// HoldsApproval reports whether spec's approval is approval: a CRD that does
// not know the field drops it.
func HoldsApproval(spec Spec, approval *musterv1alpha1.MCPServerApproval) bool {
	return reflect.DeepEqual(normalize(spec["approval"]), normalize(approvalValue(approval)))
}
