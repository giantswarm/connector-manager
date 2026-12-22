// Package connector is what connector-manager knows of a connector: a muster
// MCPServer, named by muster's own API group. It holds the manager's own
// rules only (no credential in a plain header value, header values hidden on
// reads, the fields other tools own). Every rule of the MCPServer itself is
// the API server's: the spec goes to it as sent, with strict field validation,
// and a server-side dry run checks it. The spec is kept as the object holds
// it, so a field the CRD has and muster's Go types of this release do not is
// neither dropped nor refused.
package connector

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/giantswarm/connector-manager/internal/apperr"
)

// GVR is muster's MCPServer resource.
var GVR = musterv1alpha1.GroupVersion.WithResource("mcpservers")

// GVK is muster's MCPServer kind.
var GVK = musterv1alpha1.GroupVersion.WithKind(Kind)

// Kind is the MCPServer kind.
const Kind = "MCPServer"

// Hidden is the value get and list show for every header. An update that
// sends it back for a header keeps the header's stored value.
const Hidden = "(hidden)"

// ManagedByLabel marks a connector connector-manager created.
const ManagedByLabel = "app.kubernetes.io/managed-by"

// ManagedBy is ManagedByLabel's value.
const ManagedBy = "connector-manager"

// Spec is an MCPServer spec as JSON holds it (muster's MCPServerSpec and
// whatever fields the installed CRD adds).
type Spec = map[string]any

// Connector is a connector as get and list answer it: its configuration
// with header values hidden, muster's status, and the Flux object that
// applies it from git, if any.
type Connector struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	// DisplayName is the name people see in place of Name.
	DisplayName string `json:"displayName,omitempty" doc:"The name people see in place of name; left out when none is set"`
	// Tags are the words UIs filter and group connectors by.
	Tags                 []string              `json:"tags,omitempty" doc:"The words UIs filter and group the connector by; left out when none is set"`
	Spec                 Spec                  `json:"spec"`
	Status               map[string]any        `json:"status,omitempty"`
	CredentialReferences []CredentialReference `json:"credentialReferences,omitempty"`
	// Kustomization names the Flux Kustomization ("namespace/name") that
	// applies the connector from git: a live edit is refused, mode commit
	// changes it there.
	Kustomization string `json:"kustomization,omitempty"`
	// ETag is an opaque, weak version of the connector as it was read: an
	// update or set_connector_approval that sends it back as etag is refused
	// with a conflict when the connector has changed since (as ifMatch, the
	// older name, with precondition_failed). Callers read nothing into it.
	ETag string `json:"etag,omitempty"`
	// Permissions is what the caller may do with the connector: get and list
	// answer it, a write's answer leaves it out.
	Permissions *Permissions `json:"permissions,omitempty" doc:"What you may do with the connector, on get and list. Each is the answer of one Kubernetes access review asked as you, for the write's own verb on the connector: false when it is denied, left out when the review failed (not known). A hint only: the write also needs get on the connector (for a Public connector, on its name in both namespaces), and every write is still checked as you, admission included"`
}

// Permissions is what the caller may do with a connector. Each is the answer
// of one SelfSubjectAccessReview asked with the caller's own token, for the
// write's own verb with the attributes authorize asks it with; nil, and left
// out of the answer, when its review failed: not known. The write also needs
// get on the connector, and for a Public connector get on its name in each
// namespace, which a hint does not ask: get_connector has checked them, a list
// has not.
type Permissions struct {
	// UpdateConnector: update on this connector (mcpservers, its namespace
	// and name), which update_connector, suspend_connector, restart_connector
	// and set_connector_approval need.
	UpdateConnector *bool `json:"updateConnector,omitempty" doc:"You may update the connector (update on mcpservers, its namespace and name): updateConnector, setConnectorApproval, suspendConnector and restartConnector"`
	// DeleteConnector: delete on this connector, which delete_connector
	// needs.
	DeleteConnector *bool `json:"deleteConnector,omitempty" doc:"You may delete the connector (delete on mcpservers, its namespace and name): deleteConnector"`
}

// FromObject is the connector an MCPServer object holds, header values
// hidden. Its etag is mcp-toolkit's (k8s.ETag): weak, built from the
// object's uid and generation and its display name and tags, so muster's status
// updates do not change it, and a connector deleted and created again under
// its name gets another.
func FromObject(obj *unstructured.Unstructured) *Connector {
	c := &Connector{Name: obj.GetName(), Namespace: obj.GetNamespace(), DisplayName: toolkitk8s.DisplayName(obj), Tags: toolkitk8s.Tags(obj), Spec: Spec{}, ETag: ETag(obj)}
	if spec, _, _ := unstructured.NestedMap(obj.Object, "spec"); spec != nil {
		c.Spec = spec
	}
	if headers, ok := c.Spec["headers"].(map[string]any); ok {
		for k := range headers {
			headers[k] = Hidden
		}
	}
	if status, _, _ := unstructured.NestedMap(obj.Object, "status"); len(status) > 0 {
		c.Status = status
	}
	return c
}

// ETag is obj's etag, as get and list answer it and a write checks it: its
// uid and generation, which track the spec, and the display name and tags
// people may change, which do not raise the generation. A connector with
// neither has k8s.ETag's etag of its uid and generation alone.
func ETag(obj *unstructured.Unstructured) string {
	name, tags := toolkitk8s.DisplayName(obj), strings.Join(toolkitk8s.Tags(obj), ",")
	if name == "" && tags == "" {
		return toolkitk8s.ETag(obj)
	}
	return toolkitk8s.ETag(obj, name, tags)
}

// Metadata is the display name and tags a write sets. A nil field keeps the
// stored value; a blank name or an empty tag list removes it.
type Metadata struct {
	DisplayName *string
	Tags        *[]string
}

// IsZero reports whether m changes nothing.
func (m Metadata) IsZero() bool { return m.DisplayName == nil && m.Tags == nil }

// Apply sets m on obj. Tags are checked against those obj holds: a list
// already past k8s.MaxTags may be sent back or shortened. A refusal is
// apperr.ErrInvalid and leaves obj unchanged.
func (m Metadata) Apply(obj *unstructured.Unstructured) error {
	if err := toolkitk8s.SetTags(obj, m.Tags); err != nil {
		return fmt.Errorf("%w: %w", apperr.ErrInvalid, err)
	}
	toolkitk8s.SetDisplayName(obj, m.DisplayName)
	return nil
}

// Headers are a spec's plain headers; a value that is no string is left to
// the API server to refuse.
func Headers(spec Spec) map[string]string {
	raw, _ := spec["headers"].(map[string]any)
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

// credentialHeaders are header names whose value is a credential whatever
// it holds.
var credentialHeaders = []string{"authorization", "proxy-authorization", "cookie", "set-cookie"}

// credentialWords mark a header name whose value is a credential.
var credentialWords = []string{"token", "secret", "key", "password", "passwd", "auth", "credential", "session", "signature", "cookie"}

// credentialSchemes start a header value that is a credential.
var credentialSchemes = []string{"bearer ", "basic ", "token ", "digest ", "negotiate "}

// RefusePlainCredentials refuses a header whose plain value is a credential:
// a header named like one, or a value with an authentication scheme. Such a
// value belongs in a Secret the connector names in headersFrom. The headers
// in skip are not checked: stored values an update keeps.
func RefusePlainCredentials(headers map[string]string, skip []string) error {
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		if slices.Contains(skip, name) {
			continue
		}
		lower := strings.ToLower(name)
		value := strings.ToLower(strings.TrimSpace(headers[name]))
		credential := slices.Contains(credentialHeaders, lower)
		for _, word := range credentialWords {
			credential = credential || strings.Contains(lower, word)
		}
		for _, scheme := range credentialSchemes {
			credential = credential || strings.HasPrefix(value, scheme)
		}
		if credential {
			return fmt.Errorf("%w: header %s looks like a credential, and connector-manager writes no credential in a plain header value: put the value in a Secret and name it in spec.headersFrom (a platform engineer adds the Secret in git)", apperr.ErrInvalid, name)
		}
	}
	return nil
}

// Object is a new MCPServer of spec.
func Object(namespace, name string, spec Spec) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": runtime.DeepCopyJSONValue(map[string]any(spec))}}
	obj.SetGroupVersionKind(GVK)
	obj.SetNamespace(namespace)
	obj.SetName(name)
	obj.SetLabels(map[string]string{ManagedByLabel: ManagedBy})
	return obj
}

// The fields of the stored spec that update_connector does not write:
// approval is set_connector_approval's, suspended and restartRequestedAt are
// suspend_connector's and restart_connector's.
var ownedElsewhere = map[string]string{
	"approval":           "change the approval settings with set_connector_approval",
	"suspended":          "suspend or resume the connector with suspend_connector",
	"restartRequestedAt": "restart the connector with restart_connector",
}

// RefuseOwnedOnCreate refuses in a new connector's spec the approval
// settings, which create_connector takes as its own argument, and a restart
// request; it may be created suspended.
func RefuseOwnedOnCreate(spec Spec) error {
	if _, ok := spec["approval"]; ok {
		return fmt.Errorf("%w: spec.approval: pass the approval settings as create_connector's preset or approval, not in the spec", apperr.ErrInvalid)
	}
	if _, ok := spec["restartRequestedAt"]; ok {
		return fmt.Errorf("%w: spec.restartRequestedAt: %s", apperr.ErrInvalid, ownedElsewhere["restartRequestedAt"])
	}
	return nil
}

// Merge is stored with the fields spec sends written over its spec. A field
// spec leaves out keeps its stored value. A field sent replaces the whole
// value, an object or a list too, as update_agent's fields do; "", [] and {}
// clear it, as in update_agent, and null removes it, as in JSON Merge Patch
// (RFC 7396). The fields other tools write keep their stored values: spec may
// repeat them unchanged, as a get answers them, and anything else, null
// included, is refused. A header sent back as Hidden keeps its stored value;
// kept names the headers whose stored values stay. A null autoStart counts
// as left out, as on create, and keeps its stored value; a merged spec
// without autoStart gets true, create_connector's default: the CRD's default,
// false, would leave the connector's tools unserved after muster's next
// start. Metadata stays as stored.
func Merge(stored *unstructured.Unstructured, spec Spec) (out *unstructured.Unstructured, kept []string, err error) {
	sent, _ := runtime.DeepCopyJSONValue(normalize(map[string]any(spec))).(map[string]any)
	content, _, _ := unstructured.NestedMap(stored.Object, "spec")
	if content == nil {
		content = map[string]any{}
	}
	for field, why := range ownedElsewhere {
		want, ok := sent[field]
		if !ok {
			continue
		}
		have, stays := content[field]
		if !stays || !reflect.DeepEqual(want, normalize(have)) {
			return nil, nil, fmt.Errorf("%w: spec.%s: %s; send it unchanged or leave it out", apperr.ErrInvalid, field, why)
		}
		delete(sent, field)
	}
	if v, ok := sent["autoStart"]; ok && v == nil {
		delete(sent, "autoStart")
	}
	oldHeaders, _, _ := unstructured.NestedStringMap(content, "headers")
	if _, ok := sent["headers"]; !ok {
		kept = slices.Sorted(maps.Keys(oldHeaders))
	}
	for field, value := range sent {
		if cleared(value) {
			delete(content, field)
			continue
		}
		content[field] = value
	}
	if content["autoStart"] == nil {
		content["autoStart"] = true
	}
	if headers, ok := sent["headers"].(map[string]any); ok {
		for name, value := range headers {
			if value != Hidden {
				continue
			}
			value, ok := oldHeaders[name]
			if !ok {
				return nil, nil, fmt.Errorf("%w: header %s is sent as %s, but the connector stores no such header: give its value", apperr.ErrInvalid, name, Hidden)
			}
			headers[name] = value
			kept = append(kept, name)
		}
	}
	out = stored.DeepCopy()
	out.Object["spec"] = content
	return out, kept, nil
}

// cleared reports whether an update's value of a field removes it: null, "",
// [] or {}.
func cleared(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	}
	return false
}

// normalize round-trips v through JSON, so a value read from the API and one
// decoded from a request compare alike.
func normalize(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	_ = json.Unmarshal(raw, &out)
	return out
}

// WithHeadersHidden is obj with every plain header value hidden, as get
// shows it.
func WithHeadersHidden(obj *unstructured.Unstructured) *unstructured.Unstructured {
	out := obj.DeepCopy()
	if headers, ok, _ := unstructured.NestedMap(out.Object, "spec", "headers"); ok {
		for k := range headers {
			headers[k] = Hidden
		}
		_ = unstructured.SetNestedMap(out.Object, headers, "spec", "headers")
	}
	return out
}

// EqualExceptStatus reports whether a and b, two reads of a connector, hold
// the same but for the status and what the API server sets with every write.
func EqualExceptStatus(a, b *unstructured.Unstructured) bool {
	written := func(obj *unstructured.Unstructured) map[string]any {
		out := obj.DeepCopy()
		delete(out.Object, "status")
		out.SetResourceVersion("")
		out.SetManagedFields(nil)
		return out.Object
	}
	return equality.Semantic.DeepEqual(written(a), written(b))
}

// ForGit is obj as a file in git holds it: kind, identity, the labels and
// annotations a person set, and the spec. The status, the server-set
// metadata and the labels Flux sets are left out.
func ForGit(obj *unstructured.Unstructured) *unstructured.Unstructured {
	out := &unstructured.Unstructured{Object: map[string]any{}}
	out.SetGroupVersionKind(GVK)
	out.SetNamespace(obj.GetNamespace())
	out.SetName(obj.GetName())
	labels := map[string]string{}
	for k, v := range obj.GetLabels() {
		if !strings.HasSuffix(strings.SplitN(k, "/", 2)[0], "toolkit.fluxcd.io") {
			labels[k] = v
		}
	}
	if len(labels) > 0 {
		out.SetLabels(labels)
	}
	annotations := map[string]string{}
	for k, v := range obj.GetAnnotations() {
		if k != "kubectl.kubernetes.io/last-applied-configuration" {
			annotations[k] = v
		}
	}
	if len(annotations) > 0 {
		out.SetAnnotations(annotations)
	}
	if spec, ok := obj.Object["spec"]; ok {
		out.Object["spec"] = runtime.DeepCopyJSONValue(spec)
	}
	return out
}
