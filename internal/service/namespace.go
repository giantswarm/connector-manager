package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	"k8s.io/apiserver/pkg/authorization/authorizer"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/kube"
)

// The platform's Public connectors have two namespaces: muster's namespace, and,
// once the installation's Change-over is on, the Platform public namespace
// (Config.PublicNamespace). A new one goes to the Platform public namespace
// then, and to muster's namespace before; one that forwards the person's
// identity goes to muster's namespace in both cases. An existing one is
// found where it is. A name in both namespaces is refused on every call: muster
// serves one server per name.

// publicNamespaces are the namespaces of the platform's Public connectors.
func (s *Service) publicNamespaces() []string {
	namespaces := []string{s.cfg.MusterNamespace}
	if s.cfg.PublicNamespace != "" && s.cfg.PublicNamespace != s.cfg.MusterNamespace {
		namespaces = append(namespaces, s.cfg.PublicNamespace)
	}
	return namespaces
}

// newPublicNamespace is where a new Public connector of spec goes.
func (s *Service) newPublicNamespace(spec connector.Spec) string {
	if s.cfg.PublicNamespace == "" || connector.ForwardsIdentity(spec) {
		return s.cfg.MusterNamespace
	}
	return s.cfg.PublicNamespace
}

// ownerNamespace is the namespace of the organization o names, as
// organization.Resolver finds it with connector-manager's own identity: the
// caller is authorized when it may list connectors there or update the
// Organization, and muster's namespace and the Platform public namespace are
// never an organization's. muster must serve it: its
// mcpServerNamespaceSelector selects it.
func (s *Service) ownerNamespace(ctx context.Context, caller *kube.Clients, o organization.Owner) (string, error) {
	own := s.clients.Own()
	resolver := organization.Resolver{
		Dynamic:            own.Dynamic,
		Clientset:          own.Clientset,
		MemberResource:     connector.GVR.GroupResource(),
		ReservedNamespaces: []string{s.cfg.MusterNamespace, s.cfg.PublicNamespace},
	}
	ns, err := resolver.Resolve(ctx, caller.Authorizer(), o)
	if err != nil {
		return "", err
	}
	if s.cfg.NamespaceSelector == nil || !s.cfg.NamespaceSelector.Matches(labels.Set(ns.Labels)) {
		return "", fmt.Errorf("%w: muster does not serve namespace %s of organization %s: muster's mcpServerNamespaceSelector does not select it", apperr.ErrNotServed, ns.Name, o.Organization)
	}
	return ns.Name, nil
}

// listNamespaces are the namespaces list_connectors reads for o: the
// organization's, or the namespaces of the Public connectors the caller may
// list connectors in. A caller who may list in none is refused.
func (s *Service) listNamespaces(ctx context.Context, caller *kube.Clients, o organization.Owner) ([]string, error) {
	if o.Organization != "" {
		namespace, err := s.ownerNamespace(ctx, caller, o)
		if err != nil {
			return nil, err
		}
		return []string{namespace}, s.authorize(ctx, caller, namespace, "", "list")
	}
	namespaces := s.publicNamespaces()
	var readable []string
	for _, namespace := range namespaces {
		if err := s.authorize(ctx, caller, namespace, "", "list"); err == nil {
			readable = append(readable, namespace)
		} else if !isForbidden(err) {
			return nil, err
		}
	}
	if len(readable) == 0 {
		return nil, fmt.Errorf("%w: you may not list connectors (mcpservers.%s) in namespace %s", apperr.ErrForbidden, connector.GVR.Group, strings.Join(namespaces, " or "))
	}
	return readable, nil
}

// existing finds the stored connector a call on w acts on, as the caller,
// and sets w.Namespace to its namespace. The caller must hold get and verbs
// on connectors there; for a Public connector, get in every namespace, since a
// namespace it may not read would hide the same name there. A Platform server is
// not a connector.
func (s *Service) existing(ctx context.Context, caller *kube.Clients, w *Write, verbs ...string) (*unstructured.Unstructured, error) {
	verbs = append([]string{"get"}, verbs...)
	if w.Organization != "" {
		namespace, err := s.ownerNamespace(ctx, caller, w.Owner)
		if err != nil {
			return nil, err
		}
		w.Namespace = namespace
		if err := s.authorize(ctx, caller, namespace, w.Name, verbs...); err != nil {
			return nil, err
		}
		stored, err := s.read(ctx, caller, namespace, w.Name)
		if err != nil {
			return nil, err
		}
		if connector.IsPlatformServer(stored) {
			return nil, notConnector(stored)
		}
		return stored, nil
	}
	found, err := s.findPublic(ctx, caller, w, verbs...)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, s.missingPublic(ctx, caller, w, verbs...)
	}
	stored := found[0]
	w.Namespace = stored.GetNamespace()
	if connector.IsPlatformServer(stored) {
		return nil, notConnector(stored)
	}
	return stored, s.authorize(ctx, caller, w.Namespace, w.Name, verbs...)
}

// missingPublic answers a call on a Public connector's name that is in no
// namespace: not found when the caller may use verbs in some namespace, otherwise
// the refusal of the first namespace, as for a connector there, so a caller
// without the call's verbs is refused whether or not the name exists.
func (s *Service) missingPublic(ctx context.Context, caller *kube.Clients, w *Write, verbs ...string) error {
	namespaces := s.publicNamespaces()
	for _, namespace := range namespaces {
		err := s.authorize(ctx, caller, namespace, w.Name, verbs...)
		if err == nil {
			return fmt.Errorf("%w: connector %s does not exist in namespace %s", apperr.ErrNotFound, w.Name, strings.Join(namespaces, " or "))
		}
		if !isForbidden(err) {
			return err
		}
	}
	w.Namespace = namespaces[0]
	return refusal(namespaces[0], verbs)
}

// notConnector answers a call on a Platform server.
func notConnector(obj *unstructured.Unstructured) error {
	return fmt.Errorf("%w: %s/%s is a Platform server (label %s), not a connector: connector-manager neither shows nor changes it",
		apperr.ErrNotFound, obj.GetNamespace(), obj.GetName(), connector.ToolGroupLabel)
}

// findPublic reads w's name in every namespace of the Public connectors, as the
// caller, who must hold get in each: the objects found, none or one. A
// refusal names verbs, the verbs of the call, and sets w.Namespace to the
// namespace refused. A name in both namespaces is refused, and neither object is
// changed.
func (s *Service) findPublic(ctx context.Context, caller *kube.Clients, w *Write, verbs ...string) ([]*unstructured.Unstructured, error) {
	name := w.Name
	namespaces := s.publicNamespaces()
	for _, namespace := range namespaces {
		allowed, err := s.allowed(ctx, caller, authorizer.AttributesRecord{
			Namespace: namespace, Verb: "get", APIGroup: connector.GVR.Group, Resource: connector.GVR.Resource, Name: name, ResourceRequest: true,
		})
		if err != nil {
			return nil, err
		}
		if !allowed {
			w.Namespace = namespace
			return nil, refusal(namespace, verbs)
		}
	}
	var found []*unstructured.Unstructured
	for _, namespace := range namespaces {
		obj, err := caller.Dynamic.Resource(connector.GVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, kubeError(err, "read connector "+namespace+"/"+name)
		}
		found = append(found, obj)
	}
	if len(found) > 1 {
		return nil, fmt.Errorf("%w: the name %s is used in both %s/%s and %s/%s, and muster serves one server per name: rename one of them in Git, where it is written; nothing was changed",
			apperr.ErrConflict, name, found[0].GetNamespace(), name, found[1].GetNamespace(), name)
	}
	return found, nil
}

// newNamespace is where a new connector of w goes, and sets w.Namespace to
// it: the organization's namespace, or for a Public connector its namespace by
// its spec (newPublicNamespace), under a name no namespace uses yet. The caller must
// hold create there.
func (s *Service) newNamespace(ctx context.Context, caller *kube.Clients, w *Write, spec connector.Spec) error {
	if w.Organization != "" {
		namespace, err := s.ownerNamespace(ctx, caller, w.Owner)
		if err != nil {
			return err
		}
		w.Namespace = namespace
		return s.authorize(ctx, caller, namespace, "", "create")
	}
	target := s.newPublicNamespace(spec)
	w.Namespace = target
	if err := s.authorize(ctx, caller, target, "", "create"); err != nil {
		return err
	}
	found, err := s.findPublic(ctx, caller, w, "get")
	if err != nil {
		return err
	}
	w.Namespace = target
	if len(found) > 0 {
		what := "connector"
		if connector.IsPlatformServer(found[0]) {
			what = "Platform server"
		}
		return fmt.Errorf("%w: the platform already uses the name %s: %s %s/%s; choose another name, nothing was written",
			apperr.ErrConflict, w.Name, what, found[0].GetNamespace(), w.Name)
	}
	return nil
}
