package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"
	corev1 "k8s.io/api/core/v1"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/kube"
)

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

// organizationNamespace is the namespace of the organization o names, as
// organization.Resolver finds it: connector-manager's own identity reads the
// Organization and the namespace, and the caller is admitted when it may
// list connectors there or update the Organization. muster's namespace and
// the Platform public namespace are never an organization's.
func (s *Service) organizationNamespace(ctx context.Context, caller *kube.Clients, o Owner) (*corev1.Namespace, error) {
	own := s.clients.Own()
	resolver := organization.Resolver{
		Dynamic:            own.Dynamic,
		Clientset:          own.Clientset,
		MemberResource:     connector.GVR.GroupResource(),
		ReservedNamespaces: []string{s.cfg.MusterNamespace, s.cfg.PublicNamespace},
	}
	ns, err := resolver.Resolve(ctx, caller.Authorizer(), o.Organization, o.Public)
	if err != nil {
		return nil, classify(err)
	}
	return ns, nil
}

// classes maps organization's error kinds to connector-manager's.
var classes = []struct{ kind, class error }{
	{organization.ErrInvalid, apperr.ErrInvalid},
	{organization.ErrNotFound, apperr.ErrNotFound},
	{organization.ErrConflict, apperr.ErrConflict},
	{organization.ErrUnavailable, apperr.ErrUnavailable},
}

// classify adds connector-manager's class to an organization error and keeps
// its text.
func classify(err error) error {
	for _, c := range classes {
		if errors.Is(err, c.kind) {
			return classified{class: c.class, err: err}
		}
	}
	return err
}

type classified struct{ class, err error }

func (c classified) Error() string   { return c.err.Error() }
func (c classified) Unwrap() []error { return []error{c.class, c.err} }
