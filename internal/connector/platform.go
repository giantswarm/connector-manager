package connector

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/connector-manager/internal/apperr"
)

// ToolGroupLabel marks a Platform server: an MCPServer the agent-platform
// chart registers for one of its tool groups. It is not a connector: list
// and get leave it out, and no write changes it.
const ToolGroupLabel = "agent-platform.giantswarm.io/tool-group"

// NotPlatformServer is the label selector of a list that leaves out the
// Platform servers.
const NotPlatformServer = "!" + ToolGroupLabel

// IsPlatformServer reports whether obj is a Platform server.
func IsPlatformServer(obj *unstructured.Unstructured) bool {
	_, ok := obj.GetLabels()[ToolGroupLabel]
	return ok
}

// RefusePlatformServer refuses a call on obj, live or as its file in git
// holds it, when it is a Platform server.
func RefusePlatformServer(obj *unstructured.Unstructured) error {
	if !IsPlatformServer(obj) {
		return nil
	}
	return fmt.Errorf("%w: %s/%s is a Platform server (label %s), not a connector: connector-manager neither shows nor changes it",
		apperr.ErrNotFound, obj.GetNamespace(), obj.GetName(), ToolGroupLabel)
}

// ForwardsIdentity reports whether spec has muster send the person's
// identity, or one of muster's own, to the server: the fields muster's
// admission policy (mcpserver-installation-rules) allows in muster's
// namespace only. A Public connector with any of them is located there.
func ForwardsIdentity(spec Spec) bool {
	if spec["family"] != nil {
		return true
	}
	auth, _ := spec["auth"].(map[string]any)
	if auth == nil {
		return false
	}
	audiences, _ := auth["requiredAudiences"].([]any)
	return len(audiences) > 0 ||
		auth["forwardToken"] == true ||
		auth["forwardIdentity"] == true ||
		auth["tokenExchange"] != nil ||
		auth["type"] == "sigv4"
}
