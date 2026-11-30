// Package connector is what connector-manager knows of a connector: a muster
// MCPServer, in muster's own API types. It holds the manager's own rules only
// (no credential in a plain header value, header values hidden on reads, the
// fields other tools own); every rule of the MCPServer itself is the API
// server's, checked by a server-side dry run.
package connector

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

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

// Spec is an MCPServer spec, in muster's types.
type Spec = musterv1alpha1.MCPServerSpec

// Status is an MCPServer status, in muster's types.
type Status = musterv1alpha1.MCPServerStatus

// Connector is a connector as get and list answer it: its configuration
// with header values hidden, muster's status, and the Flux object that
// applies it from git, if any.
type Connector struct {
	Name      string  `json:"name"`
	Namespace string  `json:"namespace"`
	Spec      Spec    `json:"spec"`
	Status    *Status `json:"status,omitempty"`
	// ManagedInGit names the Flux Kustomization that applies the connector
	// from git: a live edit is refused, mode commit changes it there.
	ManagedInGit string `json:"managedInGit,omitempty"`
}

// DecodeSpec reads a spec from JSON, refusing a field muster's types do not
// have, and the approval settings, which these tools do not write.
func DecodeSpec(raw []byte) (*Spec, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("%w: spec: %v", apperr.ErrInvalid, err)
	}
	if _, ok := fields["approval"]; ok {
		return nil, fmt.Errorf("%w: spec.approval: %s", apperr.ErrInvalid, ownedElsewhere["approval"])
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var spec Spec
	if err := dec.Decode(&spec); err != nil {
		return nil, fmt.Errorf("%w: spec: %v", apperr.ErrInvalid, err)
	}
	return &spec, nil
}

// FromObject is the connector an MCPServer object holds, header values
// hidden.
func FromObject(obj *unstructured.Unstructured) (*Connector, error) {
	var server musterv1alpha1.MCPServer
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &server); err != nil {
		return nil, fmt.Errorf("read MCPServer %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
	}
	c := &Connector{Name: server.Name, Namespace: server.Namespace, Spec: server.Spec}
	for k := range c.Spec.Headers {
		c.Spec.Headers[k] = Hidden
	}
	if !reflect.DeepEqual(server.Status, Status{}) {
		status := server.Status
		c.Status = &status
	}
	return c, nil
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
// value belongs in a Secret the connector names in headersFrom.
func RefusePlainCredentials(spec *Spec) error {
	for _, name := range slices.Sorted(maps.Keys(spec.Headers)) {
		lower := strings.ToLower(name)
		value := strings.ToLower(strings.TrimSpace(spec.Headers[name]))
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
func Object(namespace, name string, spec *Spec) (*unstructured.Unstructured, error) {
	content, err := specMap(spec)
	if err != nil {
		return nil, err
	}
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": content}}
	obj.SetGroupVersionKind(GVK)
	obj.SetNamespace(namespace)
	obj.SetName(name)
	obj.SetLabels(map[string]string{ManagedByLabel: ManagedBy})
	return obj, nil
}

// specMap is spec as the object's spec field.
func specMap(spec *Spec) (map[string]any, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("encode spec: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("encode spec: %w", err)
	}
	return out, nil
}

// The fields of the stored spec that create_connector and update_connector
// do not write: approval is the approval tools' (set_connector_approval, to
// come; muster's types of this release do not carry it, so it is kept as
// stored), suspended and restartRequestedAt are suspend_connector's and
// restart_connector's.
var ownedElsewhere = map[string]string{
	"approval":           "the approval settings are not written by create_connector or update_connector",
	"suspended":          "suspend or resume the connector with suspend_connector",
	"restartRequestedAt": "restart the connector with restart_connector",
}

// RefuseOwnedOnCreate refuses a restart request on a new connector; it may
// be created suspended. DecodeSpec already refused the approval settings.
func RefuseOwnedOnCreate(spec *Spec) error {
	if spec.RestartRequestedAt != nil {
		return fmt.Errorf("%w: spec.restartRequestedAt: %s", apperr.ErrInvalid, ownedElsewhere["restartRequestedAt"])
	}
	return nil
}

// Replace is stored with its spec replaced by spec: the fields other tools
// write keep their stored values (spec may repeat them unchanged, as a get
// answers them), and a header spec sends back as Hidden keeps its stored
// value. Metadata stays as stored.
func Replace(stored *unstructured.Unstructured, spec *Spec) (*unstructured.Unstructured, error) {
	content, err := specMap(spec)
	if err != nil {
		return nil, err
	}
	old, _, _ := unstructured.NestedMap(stored.Object, "spec")
	for field, why := range ownedElsewhere {
		want, sent := content[field]
		have, kept := old[field]
		if sent && (!kept || !reflect.DeepEqual(normalize(want), normalize(have))) {
			return nil, fmt.Errorf("%w: spec.%s: %s; send it unchanged or leave it out", apperr.ErrInvalid, field, why)
		}
		delete(content, field)
		if kept {
			content[field] = have
		}
	}
	if headers, ok := content["headers"].(map[string]any); ok {
		oldHeaders, _, _ := unstructured.NestedStringMap(old, "headers")
		for name, value := range headers {
			if value != Hidden {
				continue
			}
			kept, ok := oldHeaders[name]
			if !ok {
				return nil, fmt.Errorf("%w: header %s is sent as %s, but the connector stores no such header: give its value", apperr.ErrInvalid, name, Hidden)
			}
			headers[name] = kept
		}
	}
	out := stored.DeepCopy()
	out.Object["spec"] = content
	return out, nil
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

// SpecOf is the spec an object holds, in muster's types.
func SpecOf(obj *unstructured.Unstructured) (*Spec, error) {
	content, _, _ := unstructured.NestedMap(obj.Object, "spec")
	var spec Spec
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(content, &spec); err != nil {
		return nil, fmt.Errorf("read spec of MCPServer %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
	}
	return &spec, nil
}

// ForGit is obj as a file in git holds it: kind, identity, the labels and
// annotations a person set, and the spec. The status, the server-set
// metadata and the labels Flux sets are left out.
func ForGit(obj *unstructured.Unstructured) *unstructured.Unstructured {
	out := &unstructured.Unstructured{Object: map[string]any{}}
	out.SetGroupVersionKind(schema.GroupVersionKind{Group: GVK.Group, Version: GVK.Version, Kind: Kind})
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
		out.Object["spec"] = spec
	}
	return out
}
