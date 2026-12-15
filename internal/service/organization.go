package service

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apiserver/pkg/authorization/authorizer"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/kube"
)

// An organization is resolved as agent-manager resolves it
// (giantswarm/agent-manager internal/organizations, Resolve), copied here: that
// package is internal to agent-manager, and its module pins
// organization-operator's API types, which connector-manager reads
// unstructured instead.

// OrganizationGVR is organization-operator's Organization, cluster-scoped.
var OrganizationGVR = schema.GroupVersionResource{Group: "security.giantswarm.io", Version: "v1alpha1", Resource: "organizations"}

// The labels agent-platform-operator puts on an organization's namespaces:
// its Organization's name and UID, and SpaceLabel set to SpacePublic on its
// public namespace only.
const (
	OrganizationLabel    = "agent-platform.giantswarm.io/organization"
	OrganizationUIDLabel = "agent-platform.giantswarm.io/organization-uid"
	SpaceLabel           = "agent-platform.giantswarm.io/space"
	SpacePublic          = "public"
)

// capabilityAgentPlatform is the capability of the organization namespace's
// entry in an Organization's status.namespaces.
const capabilityAgentPlatform = "agentPlatform"

// Owner names whose connectors a call acts on.
type Owner struct {
	// Organization is the name of an Organization: its connectors, in the
	// namespace its status reports. Empty: the platform's Public connectors.
	Organization string
	// Public, with Organization, is the organization's public namespace in
	// place of its own.
	Public bool
}

// check refuses public without an organization.
func (o Owner) check() error {
	if o.Public && o.Organization == "" {
		return fmt.Errorf("%w: public needs organization: it chooses that organization's public namespace; without organization the call acts on the platform's Public connectors", apperr.ErrInvalid)
	}
	return nil
}

func (o Owner) space() string {
	if o.Public {
		return "public namespace"
	}
	return "namespace"
}

// errOrganizationNotFound answers an organization that does not exist and
// one the caller is not admitted to alike: the answer never tells a caller
// that an organization it may not see exists.
func errOrganizationNotFound(name string) error {
	return fmt.Errorf("%w: organization %s not found", apperr.ErrNotFound, name)
}

// organizationNamespace is the namespace of the organization o names, the
// one its Organization reports: the agentPlatform entry of status.namespaces,
// or with Public status.capabilities.agentPlatform.publicNamespace.
// connector-manager's own identity reads the Organization and the namespace;
// the caller must be admitted to that namespace (admitted). An Organization
// that does not exist and one the caller is not admitted to answer not found;
// one with the Agent Platform off, one whose namespace is not reported yet,
// and one whose namespace does not carry its labels answer a conflict.
func (s *Service) organizationNamespace(ctx context.Context, caller *kube.Clients, o Owner) (*corev1.Namespace, error) {
	name := o.Organization
	if msgs := validation.IsDNS1123Subdomain(name); len(msgs) > 0 {
		return nil, fmt.Errorf("%w: organization %q is not the name of an Organization", apperr.ErrInvalid, name)
	}
	org, err := s.clients.Own().Dynamic.Resource(OrganizationGVR).Get(ctx, name, metav1.GetOptions{})
	// Without the Organization CRD the API server answers not found too:
	// an installation without organizations has none to find.
	if apierrors.IsNotFound(err) {
		return nil, errOrganizationNotFound(name)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: read Organization %s: %v", apperr.ErrUnavailable, name, err)
	}
	reported := namespaceIn(org, o.Public)
	admitted, err := s.admitted(ctx, caller, name, reported)
	if err != nil {
		return nil, err
	}
	if !admitted {
		return nil, errOrganizationNotFound(name)
	}
	if enabled, _, _ := unstructured.NestedBool(org.Object, "spec", "capabilities", "agentPlatform", "enabled"); !enabled {
		return nil, fmt.Errorf("%w: the Agent Platform is not enabled for organization %s (its Organization's spec.capabilities.agentPlatform.enabled is not true); nothing was read or written", apperr.ErrConflict, name)
	}
	notReady := fmt.Errorf("%w: organization %s is not ready yet: agent-platform-operator has not reported its %s, or it does not carry the organization's labels; nothing was read or written, try again shortly", apperr.ErrConflict, name, o.space())
	// A platform namespace is never an organization's.
	if reported == "" || reported == s.cfg.MusterNamespace || reported == s.cfg.PublicNamespace {
		return nil, notReady
	}
	ns, err := s.clients.Own().Clientset.CoreV1().Namespaces().Get(ctx, reported, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, notReady
	}
	if err != nil {
		return nil, fmt.Errorf("%w: read namespace %s: %v", apperr.ErrUnavailable, reported, err)
	}
	// The namespace must be the one the operator keeps for this very
	// Organization: one of an earlier organization of the same name, of
	// another one, or of the other space is not acted in.
	if !keptFor(ns, org, o.Public) {
		return nil, notReady
	}
	return ns, nil
}

// namespaceIn is org's namespace of the space public chooses as its status
// reports it, empty until agent-platform-operator did.
func namespaceIn(org *unstructured.Unstructured, public bool) string {
	if public {
		ns, _, _ := unstructured.NestedString(org.Object, "status", "capabilities", "agentPlatform", "publicNamespace")
		return ns
	}
	entries, _, _ := unstructured.NestedSlice(org.Object, "status", "namespaces")
	for _, e := range entries {
		entry, _ := e.(map[string]any)
		if entry["capability"] == capabilityAgentPlatform {
			ns, _ := entry["name"].(string)
			return ns
		}
	}
	return ""
}

// keptFor reports whether ns carries the labels agent-platform-operator puts
// on org's namespace of the space public chooses: org's name, its UID, and
// SpaceLabel set to SpacePublic on the public namespace and absent on the
// organization namespace. A namespace being deleted is none. Unlike
// agent-manager's resolver, a namespace without the UID label is not kept:
// the operator writes only namespaces that carry its Organization's UID, and
// the Organization CRD says a missing label means not ready, so a namespace
// left by an earlier Organization of the name is never one.
func keptFor(ns *corev1.Namespace, org *unstructured.Unstructured, public bool) bool {
	if ns.DeletionTimestamp != nil || ns.Status.Phase == corev1.NamespaceTerminating {
		return false
	}
	labels := ns.Labels
	if name, ok := labels[OrganizationLabel]; !ok || name != org.GetName() {
		return false
	}
	if uid := labels[OrganizationUIDLabel]; uid == "" || uid != string(org.GetUID()) {
		return false
	}
	space, spaced := labels[SpaceLabel]
	if public {
		return space == SpacePublic
	}
	return !spaced
}

// admitted reports whether the caller is admitted to the organization's
// namespace reported: it may list connectors there, or it may update the
// Organization. Both are asked as the caller, so a person who reads the
// connectors of a public namespace needs no right on the cluster-scoped
// Organization.
func (s *Service) admitted(ctx context.Context, caller *kube.Clients, organization, reported string) (bool, error) {
	if reported != "" {
		member, err := s.allowed(ctx, caller, authorizer.AttributesRecord{
			Namespace: reported, Verb: "list", APIGroup: connector.GVR.Group, Resource: connector.GVR.Resource, ResourceRequest: true,
		})
		if err != nil || member {
			return member, err
		}
	}
	return s.allowed(ctx, caller, authorizer.AttributesRecord{
		Verb: "update", APIGroup: OrganizationGVR.Group, Resource: OrganizationGVR.Resource, Name: organization, ResourceRequest: true,
	})
}
