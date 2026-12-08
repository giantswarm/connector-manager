// Package service is connector-manager's one implementation of its tools,
// which the REST API and the MCP server both call. Every connector read and
// write is made as the caller; connector-manager's own identity reads
// namespaces and Flux objects only.
//
// Each call checks the caller's permission first, with a self-subject access
// review that does not depend on whether the namespace or the connector
// exists: a caller without it gets the same refusal for an existing
// connector, a missing one and a missing namespace. Then the namespace must be
// one muster serves, then the call acts as the caller.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/mcp-oauth/handler"
	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/gitops"
	"github.com/giantswarm/connector-manager/internal/kube"
)

// The modes of a write.
const (
	ModeApply  = "apply"
	ModeCommit = "commit"
)

// fieldManager is the field manager of every write.
const fieldManager = "connector-manager"

// Clients hands out the manager's own clients and the caller's.
type Clients interface {
	Own() *kube.Clients
	Caller(ctx context.Context) (*kube.Clients, error)
}

// Config is what the service knows of its installation.
type Config struct {
	// DefaultNamespace is muster's namespace, the platform's release
	// namespace: a call that names no namespace acts there, and muster
	// always serves it.
	DefaultNamespace string
	// NamespaceSelector is muster's mcpServerNamespaceSelector: the other
	// namespaces whose connectors muster serves. nil: none.
	NamespaceSelector labels.Selector
}

// Service implements the tools.
type Service struct {
	clients     Clients
	cfg         Config
	committer   *gitops.Committer
	credentials CredentialConfig
	log         *slog.Logger
	now         func() time.Time
}

// New builds the service.
func New(clients Clients, cfg Config, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{clients: clients, cfg: cfg, log: log, now: time.Now}
}

// WithCommitter turns commit mode on.
func (s *Service) WithCommitter(c *gitops.Committer) *Service {
	s.committer = c
	return s
}

// CommitEnabled reports whether commit mode is on.
func (s *Service) CommitEnabled() bool { return s.committer != nil }

// DefaultNamespace is the namespace a call that names none acts in.
func (s *Service) DefaultNamespace() string { return s.cfg.DefaultNamespace }

// Write identifies one write: the connector, how it lands and whether it is
// only checked.
type Write struct {
	Namespace string
	Name      string
	Mode      string
	DryRun    bool
	// Credential is the stored key create and update give the connector;
	// nil leaves its Secret references as the spec has them.
	Credential *connector.Credential
}

// Result is a write's answer.
type Result struct {
	Mode   string `json:"mode"`
	DryRun bool   `json:"dryRun"`
	// Connector is the connector as written (mode apply) or as the API
	// server admitted it on the dry run, header values hidden.
	Connector *connector.Connector `json:"connector,omitempty"`
	// Deleted reports a delete in mode apply that took place.
	Deleted bool `json:"deleted,omitempty"`
	// DeletedSecrets are the Secrets a delete in mode apply deleted with the
	// connector (or, on a dry run, would delete).
	DeletedSecrets []string `json:"deletedSecrets,omitempty"`
	// Credential is the connector's stored key, when the write gave one.
	Credential *CredentialResult `json:"credential,omitempty"`
	// Pending reports a write that waits for a person to enter the
	// credential's value: nothing was written yet.
	Pending bool `json:"pending,omitempty"`
	// Commit is the pull request of mode commit.
	Commit *gitops.Result `json:"commit,omitempty"`
	// Next says what follows.
	Next string `json:"next"`
}

// NamespaceAccess is a namespace the caller may read connectors in, and
// whether they may write them there.
type NamespaceAccess struct {
	Name  string `json:"name"`
	Write bool   `json:"write"`
}

// Namespaces lists the namespaces muster serves that the caller may list
// connectors in, the default first, and whether the caller may create
// connectors in each. It names no other namespace.
func (s *Service) Namespaces(ctx context.Context) ([]NamespaceAccess, error) {
	caller, err := s.clients.Caller(ctx)
	if err != nil {
		return nil, err
	}
	names := []string{s.cfg.DefaultNamespace}
	if s.cfg.NamespaceSelector != nil {
		list, err := s.clients.Own().Clientset.CoreV1().Namespaces().List(ctx, metav1.ListOptions{LabelSelector: s.cfg.NamespaceSelector.String()})
		if err != nil {
			return nil, fmt.Errorf("%w: list the namespaces muster serves: %v", apperr.ErrUnavailable, err)
		}
		var selected []string
		for _, ns := range list.Items {
			if ns.Name != s.cfg.DefaultNamespace {
				selected = append(selected, ns.Name)
			}
		}
		slices.Sort(selected)
		names = append(names, selected...)
	}
	out := []NamespaceAccess{}
	for _, ns := range names {
		read, err := s.review(ctx, caller, ns, "", "list")
		if err != nil {
			return nil, err
		}
		if !read {
			continue
		}
		write, err := s.review(ctx, caller, ns, "", "create")
		if err != nil {
			return nil, err
		}
		out = append(out, NamespaceAccess{Name: ns, Write: write})
	}
	return out, nil
}

// List lists the connectors of a namespace.
func (s *Service) List(ctx context.Context, namespace string) ([]connector.Connector, error) {
	namespace = s.namespace(namespace)
	caller, err := s.authorize(ctx, namespace, "", "list")
	if err != nil {
		return nil, err
	}
	if err := s.served(ctx, namespace); err != nil {
		return nil, err
	}
	list, err := caller.Dynamic.Resource(connector.GVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, kubeError(err, "list connectors in "+namespace)
	}
	out := make([]connector.Connector, 0, len(list.Items))
	for i := range list.Items {
		c, err := s.view(ctx, &list.Items[i])
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, nil
}

// Get reads one connector.
func (s *Service) Get(ctx context.Context, namespace, name string) (*connector.Connector, error) {
	if name == "" {
		return nil, fmt.Errorf("%w: name is required", apperr.ErrInvalid)
	}
	namespace = s.namespace(namespace)
	caller, err := s.authorize(ctx, namespace, name, "get")
	if err != nil {
		return nil, err
	}
	if err := s.served(ctx, namespace); err != nil {
		return nil, err
	}
	obj, err := s.read(ctx, caller, namespace, name)
	if err != nil {
		return nil, err
	}
	return s.view(ctx, obj)
}

// view is a stored connector as get and list answer it. Labels a
// Kustomization cannot confirm yet name no Kustomization that applies it.
func (s *Service) view(ctx context.Context, obj *unstructured.Unstructured) (*connector.Connector, error) {
	c := connector.FromObject(obj)
	applied, err := gitops.Applying(ctx, s.clients.Own().Dynamic, obj)
	if err != nil {
		return nil, err
	}
	if owner := applied.Owner; owner != nil && owner.Unconfirmed == "" {
		c.ManagedInGit = owner.String()
	}
	return c, nil
}

// Create creates a connector.
func (s *Service) Create(ctx context.Context, w Write, spec connector.Spec) (res *Result, err error) {
	defer func() { s.audit(ctx, "create_connector", w, err) }()
	if w, err = s.prepare(w); err != nil {
		return nil, err
	}
	if spec == nil {
		return nil, fmt.Errorf("%w: spec is required", apperr.ErrInvalid)
	}
	if err := connector.RefuseOwnedOnCreate(spec); err != nil {
		return nil, err
	}
	if err := connector.RefusePlainCredentials(connector.Headers(spec), nil); err != nil {
		return nil, err
	}
	caller, err := s.authorize(ctx, w.Namespace, "", "create")
	if err != nil {
		return nil, err
	}
	if err := s.served(ctx, w.Namespace); err != nil {
		return nil, err
	}
	obj := connector.Object(w.Namespace, w.Name, spec)
	request := gitops.Request{Namespace: w.Namespace, Verb: "create", Tool: "create_connector",
		Summary: fmt.Sprintf("Create connector %s/%s", w.Namespace, w.Name)}
	var credential *CredentialResult
	if w.Credential != nil {
		plan, err := s.planCredential(ctx, caller, w, *w.Credential, nil)
		if err != nil {
			return nil, err
		}
		stop, view, err := s.landCredential(ctx, caller, w, plan, obj, true, &request)
		if stop != nil || err != nil {
			return stop, err
		}
		credential = view
	}
	written, err := caller.Dynamic.Resource(connector.GVR).Namespace(w.Namespace).Create(ctx, obj, metav1.CreateOptions{DryRun: s.dryRun(w), FieldManager: fieldManager, FieldValidation: metav1.FieldValidationStrict})
	if err != nil {
		return nil, kubeError(err, "create connector "+w.Namespace+"/"+w.Name)
	}
	if w.Mode == ModeCommit {
		request.Write = connector.ForGit(obj)
		res, err = s.commit(ctx, w, request)
		return withCredential(res, credential), err
	}
	res, err = s.applied(w, written)
	return withCredential(res, credential), err
}

// withCredential adds a write's stored key to its answer.
func withCredential(res *Result, credential *CredentialResult) *Result {
	if res != nil {
		res.Credential = credential
	}
	return res
}

// Update replaces a connector's spec; the approval settings, the suspension
// and the restart request keep their stored values.
func (s *Service) Update(ctx context.Context, w Write, spec connector.Spec) (res *Result, err error) {
	defer func() { s.audit(ctx, "update_connector", w, err) }()
	if spec == nil {
		return nil, fmt.Errorf("%w: spec is required", apperr.ErrInvalid)
	}
	return s.modify(ctx, &w, "update_connector", "update", "Update", func(stored *unstructured.Unstructured) (*unstructured.Unstructured, []string, error) {
		return connector.Replace(stored, spec)
	})
}

// refuseCredential refuses a credential on a write that takes none.
func refuseCredential(w Write, tool string) error {
	if w.Credential != nil {
		return fmt.Errorf("%w: %s takes no credential: create_connector and update_connector do", apperr.ErrInvalid, tool)
	}
	return nil
}

// Suspend sets a connector's spec.suspended: muster disconnects a suspended
// connector and connects it again once it is resumed.
func (s *Service) Suspend(ctx context.Context, w Write, suspended bool) (res *Result, err error) {
	defer func() { s.audit(ctx, "suspend_connector", w, err) }()
	verb := "Suspend"
	if !suspended {
		verb = "Resume"
	}
	return s.modify(ctx, &w, "suspend_connector", strings.ToLower(verb), verb, func(stored *unstructured.Unstructured) (*unstructured.Unstructured, []string, error) {
		out := stored.DeepCopy()
		if suspended {
			return out, storedHeaders(stored), unstructured.SetNestedField(out.Object, true, "spec", "suspended")
		}
		unstructured.RemoveNestedField(out.Object, "spec", "suspended")
		return out, storedHeaders(stored), nil
	})
}

// Restart sets a connector's spec.restartRequestedAt to now: muster
// reconnects it.
func (s *Service) Restart(ctx context.Context, w Write) (res *Result, err error) {
	defer func() { s.audit(ctx, "restart_connector", w, err) }()
	return s.modify(ctx, &w, "restart_connector", "restart", "Restart", func(stored *unstructured.Unstructured) (*unstructured.Unstructured, []string, error) {
		out := stored.DeepCopy()
		return out, storedHeaders(stored), unstructured.SetNestedField(out.Object, s.now().UTC().Format(time.RFC3339), "spec", "restartRequestedAt")
	})
}

// storedHeaders names the plain headers a connector stores.
func storedHeaders(obj *unstructured.Unstructured) []string {
	headers, _, _ := unstructured.NestedMap(obj.Object, "spec", "headers")
	return slices.Collect(maps.Keys(headers))
}

// Delete deletes a connector, and, as the caller, each Secret of its
// namespace it names that credential-api wrote for a connector and that no
// other connector of the namespace names.
func (s *Service) Delete(ctx context.Context, w Write) (res *Result, err error) {
	defer func() { s.audit(ctx, "delete_connector", w, err) }()
	return s.modify(ctx, &w, "delete_connector", "delete", "Delete", nil)
}

// modify is a change of a stored connector: change makes the new object and
// names the stored headers it keeps unchanged; nil deletes it. tool names the tool in the pull request, verb the change in
// its branch, title in its summary.
func (s *Service) modify(ctx context.Context, w *Write, tool, verb, title string, change func(*unstructured.Unstructured) (*unstructured.Unstructured, []string, error)) (*Result, error) {
	prepared, err := s.prepare(*w)
	if err != nil {
		return nil, err
	}
	*w = prepared
	if tool != "update_connector" {
		if err := refuseCredential(*w, tool); err != nil {
			return nil, err
		}
	}
	access := "update"
	if change == nil {
		access = "delete"
	}
	caller, err := s.authorize(ctx, w.Namespace, w.Name, "get", access)
	if err != nil {
		return nil, err
	}
	if err := s.served(ctx, w.Namespace); err != nil {
		return nil, err
	}
	stored, err := s.read(ctx, caller, w.Namespace, w.Name)
	if err != nil {
		return nil, err
	}
	own := s.clients.Own().Dynamic
	applied, err := gitops.Applying(ctx, own, stored)
	if err != nil {
		return nil, err
	}
	if w.Mode == ModeApply && applied.Owner != nil {
		return nil, gitops.LiveRefusal(ctx, own, applied, w.Namespace, w.Name)
	}
	resource := caller.Dynamic.Resource(connector.GVR).Namespace(w.Namespace)
	request := gitops.Request{Namespace: w.Namespace, Applied: applied, Verb: verb, Tool: tool,
		Summary: fmt.Sprintf("%s connector %s/%s", title, w.Namespace, w.Name)}
	if change == nil {
		return s.deleteConnector(ctx, *w, caller, stored, request)
	}
	desired, kept, err := change(stored)
	if err != nil {
		return nil, err
	}
	// A header kept as stored is the store's already, live. Mode commit puts
	// every header into a file in git, so there every value is checked.
	if w.Mode == ModeCommit {
		kept = nil
	}
	spec, _, _ := unstructured.NestedMap(desired.Object, "spec")
	if err := connector.RefusePlainCredentials(connector.Headers(spec), kept); err != nil {
		return nil, err
	}
	var credential *CredentialResult
	if w.Credential != nil {
		plan, err := s.planCredential(ctx, caller, *w, *w.Credential, stored)
		if err != nil {
			return nil, err
		}
		stop, view, err := s.landCredential(ctx, caller, *w, plan, desired, false, &request)
		if stop != nil || err != nil {
			return stop, err
		}
		credential = view
	}
	written, err := resource.Update(ctx, desired, metav1.UpdateOptions{DryRun: s.dryRun(*w), FieldManager: fieldManager, FieldValidation: metav1.FieldValidationStrict})
	if err != nil {
		return nil, kubeError(err, verb+" connector "+w.Namespace+"/"+w.Name)
	}
	if w.Mode == ModeCommit {
		request.Write = connector.ForGit(desired)
		res, err := s.commit(ctx, *w, request)
		return withCredential(res, credential), err
	}
	res, err := s.applied(*w, written)
	return withCredential(res, credential), err
}

// deleteConnector deletes stored, and the Secrets that go with it
// (deletedSecrets): in mode apply as the caller, the Secrets' deletes checked
// as dry runs before anything is deleted; in mode commit their files of the
// pull request's directory go with the connector's.
func (s *Service) deleteConnector(ctx context.Context, w Write, caller *kube.Clients, stored *unstructured.Unstructured, request gitops.Request) (*Result, error) {
	secrets, kept, err := s.deletedSecrets(ctx, caller, stored)
	if err != nil {
		return nil, err
	}
	if w.Mode == ModeApply {
		if secrets, err = deleteSecrets(ctx, caller, w.Namespace, secrets, []string{metav1.DryRunAll}); err != nil {
			return nil, err
		}
	}
	uid := stored.GetUID()
	if err := caller.Dynamic.Resource(connector.GVR).Namespace(w.Namespace).Delete(ctx, w.Name, metav1.DeleteOptions{DryRun: s.dryRun(w), Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil {
		return nil, kubeError(err, "delete connector "+w.Namespace+"/"+w.Name)
	}
	if w.Mode == ModeCommit {
		request.Remove = connector.ForGit(stored)
		request.RemoveSecrets = secrets
		res, err := s.commit(ctx, w, request)
		if res != nil {
			res.Next = strings.TrimSpace(res.Next + "; " + secretsWords(secrets, kept, "the pull request removes the files of Secrets %s where the repository carries them"))
		}
		return res, err
	}
	res := &Result{Mode: ModeApply, DryRun: w.DryRun, Deleted: !w.DryRun, DeletedSecrets: secrets,
		Next: "muster disconnects the connector; " + secretsWords(secrets, kept, "Secrets %s went with it")}
	if w.DryRun {
		res.Next = "re-run without dryRun to delete the connector; " + secretsWords(secrets, kept, "Secrets %s go with it")
		return res, nil
	}
	if res.DeletedSecrets, err = deleteSecrets(ctx, caller, w.Namespace, secrets, nil); err != nil {
		return nil, err
	}
	return res, nil
}

// secretsWords says what happens to the Secrets of a deleted connector.
func secretsWords(secrets []string, kept, deleted string) string {
	switch {
	case kept != "":
		return kept
	case len(secrets) == 0:
		return "a Secret another connector names, or that credential-api did not write for a connector, stays"
	}
	return fmt.Sprintf(deleted, strings.Join(secrets, ", ")) + "; a Secret another connector names stays"
}

// applied is a write's answer in mode apply.
func (s *Service) applied(w Write, written *unstructured.Unstructured) (*Result, error) {
	res := &Result{Mode: ModeApply, DryRun: w.DryRun, Connector: connector.FromObject(written), Next: "muster reconciles the connector; its status shows in get_connector"}
	if w.DryRun {
		res.Next = "the API server admitted the change as you; re-run without dryRun to write it"
	}
	return res, nil
}

// commit opens the pull request of a write in mode commit, after the dry run
// as the person passed.
func (s *Service) commit(ctx context.Context, w Write, req gitops.Request) (*Result, error) {
	req.DryRun = w.DryRun
	c, err := s.committer.Commit(ctx, req)
	if err != nil {
		return nil, err
	}
	res := &Result{Mode: ModeCommit, DryRun: w.DryRun, Commit: c}
	switch {
	case w.DryRun:
		res.Next = "re-run without dryRun to open the pull request as " + c.Author + " in " + c.Repository
	case c.PullRequest == "":
		res.Next = c.Repository + " already carries the change: nothing to commit"
	default:
		res.Next = "review and merge " + c.PullRequest + "; Flux applies it after the merge"
	}
	return res, nil
}

// prepare fills in the default namespace and refuses a write it cannot make.
func (s *Service) prepare(w Write) (Write, error) {
	w.Namespace = s.namespace(w.Namespace)
	if w.Mode == "" {
		w.Mode = ModeApply
	}
	switch {
	case w.Name == "":
		return w, fmt.Errorf("%w: name is required", apperr.ErrInvalid)
	case w.Mode != ModeApply && w.Mode != ModeCommit:
		return w, fmt.Errorf("%w: mode %q: apply or commit", apperr.ErrInvalid, w.Mode)
	case w.Mode == ModeCommit && s.committer == nil:
		return w, fmt.Errorf("%w: mode commit is off on this installation: it needs the GitHub token exchange (github.tokenExchange in the chart)", apperr.ErrUnsupported)
	}
	return w, nil
}

// dryRun is the dry-run option of a write's API call: a write in mode commit
// is only checked as the person, Flux writes it after the merge.
func (s *Service) dryRun(w Write) []string {
	if w.DryRun || w.Mode == ModeCommit {
		return []string{metav1.DryRunAll}
	}
	return nil
}

func (s *Service) namespace(namespace string) string {
	if namespace == "" {
		return s.cfg.DefaultNamespace
	}
	return namespace
}

// authorize checks that the caller may use verbs on connectors in namespace
// (name, when given), before anything is read. The refusal names the verbs and
// the namespace only, so it is the same whether or not either exists.
func (s *Service) authorize(ctx context.Context, namespace, name string, verbs ...string) (*kube.Clients, error) {
	caller, err := s.clients.Caller(ctx)
	if err != nil {
		return nil, err
	}
	for _, verb := range verbs {
		allowed, err := s.review(ctx, caller, namespace, name, verb)
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, fmt.Errorf("%w: you may not %s connectors (mcpservers.%s) in namespace %s", apperr.ErrForbidden, strings.Join(verbs, " and "), connector.GVR.Group, namespace)
		}
	}
	return caller, nil
}

// review asks the API server whether the caller may use verb on connectors in
// namespace.
func (s *Service) review(ctx context.Context, caller *kube.Clients, namespace, name, verb string) (bool, error) {
	allowed, err := toolkitk8s.ReviewAccess(ctx, caller.Clientset, authorizationv1.ResourceAttributes{
		Namespace: namespace, Verb: verb, Group: connector.GVR.Group, Resource: connector.GVR.Resource, Name: name,
	})
	if err != nil {
		return false, kubeError(err, "review your access")
	}
	return allowed, nil
}

// served refuses a namespace muster does not serve, or that does not exist.
func (s *Service) served(ctx context.Context, namespace string) error {
	notServed := fmt.Errorf("%w: muster does not serve namespace %s: it is missing, or not selected by muster's mcpServerNamespaceSelector", apperr.ErrNotServed, namespace)
	ns, err := s.clients.Own().Clientset.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return notServed
	}
	if err != nil {
		return fmt.Errorf("%w: read namespace %s: %v", apperr.ErrUnavailable, namespace, err)
	}
	if namespace == s.cfg.DefaultNamespace {
		return nil
	}
	if s.cfg.NamespaceSelector == nil || !s.cfg.NamespaceSelector.Matches(labels.Set(ns.Labels)) {
		return notServed
	}
	return nil
}

// read gets a stored connector as the caller.
func (s *Service) read(ctx context.Context, caller *kube.Clients, namespace, name string) (*unstructured.Unstructured, error) {
	obj, err := caller.Dynamic.Resource(connector.GVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: connector %s/%s does not exist", apperr.ErrNotFound, namespace, name)
	}
	if err != nil {
		return nil, kubeError(err, "read connector "+namespace+"/"+name)
	}
	return obj, nil
}

// audit logs a write: the person, the tool, the connector, the mode and the
// outcome. It logs no part of the spec, so no header value.
func (s *Service) audit(ctx context.Context, tool string, w Write, err error) {
	user, _ := handler.UserInfoFromContext(ctx)
	attrs := []any{slog.Any("person", user), "tool", tool, "namespace", s.namespace(w.Namespace), "connector", w.Name, "mode", w.Mode, "dryRun", w.DryRun}
	if err != nil {
		s.log.WarnContext(ctx, "connector write refused", append(attrs, "error", err)...)
		return
	}
	s.log.InfoContext(ctx, "connector write", attrs...)
}

// kubeError classifies an API server's answer to a call made as the caller.
// Its message stays: it is about the caller's own request.
func kubeError(err error, what string) error {
	var class error
	switch {
	case apierrors.IsUnauthorized(err):
		class = apperr.ErrAuthRequired
	case apierrors.IsForbidden(err):
		class = apperr.ErrForbidden
	case apierrors.IsNotFound(err):
		class = apperr.ErrNotFound
	case apierrors.IsAlreadyExists(err), apierrors.IsConflict(err):
		class = apperr.ErrConflict
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		class = apperr.ErrInvalid
	default:
		return fmt.Errorf("%w: %s: %v", apperr.ErrUnavailable, what, err)
	}
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return fmt.Errorf("%w: %s: %s", class, what, status.Status().Message)
	}
	return fmt.Errorf("%w: %s: %v", class, what, err)
}
