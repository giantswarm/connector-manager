// Package service is connector-manager's one implementation of its tools,
// which the REST API and the MCP server both call. Every connector read and
// write is made as the caller; connector-manager's own identity reads
// Organizations, namespaces and Flux objects only.
//
// A call names an organization, and with public its public namespace, or no
// organization for the platform's Public connectors (namespace.go). An
// organization is resolved first, and answers not found to a caller not
// admitted to it (organization.go). Then the caller's permission is checked
// with self-subject access reviews, so that a caller without the call's
// verbs is refused whether or not the connector exists, and the call acts
// as the caller.
package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	"github.com/giantswarm/mcp-oauth/handler"
	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
	"golang.org/x/sync/errgroup"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/gitops"
	"github.com/giantswarm/connector-manager/internal/idtoken"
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
	// MusterNamespace is muster's namespace, the platform's release
	// namespace: a namespace of the platform's Public connectors, which muster
	// always serves.
	MusterNamespace string
	// PublicNamespace is the Platform public namespace, where new Public
	// connectors go once the installation's Change-over is on. Empty: they
	// go to muster's namespace.
	PublicNamespace string
	// NamespaceSelector is muster's mcpServerNamespaceSelector: the
	// organizations' namespaces whose connectors muster serves. nil: none.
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

// Write identifies one write: the connector, how it lands and whether it is
// only checked.
type Write struct {
	organization.Owner
	// Namespace is where the write acts: the service sets it from Owner.
	Namespace string
	Name      string
	Mode      string
	DryRun    bool
	// ETag is the etag the caller read the connector with: the write is
	// refused as a conflict when the connector has changed since. Empty: no
	// check.
	ETag string
	// IfMatch is ETag's older name, kept for one release: a stale one is
	// refused as precondition_failed. Ignored when ETag is set. Empty: no
	// precondition.
	IfMatch string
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
	// Credential is the new key of a write whose spec names a Secret
	// reference without a name.
	Credential *CredentialResult `json:"credential,omitempty"`
	// Pending reports a write that waits for a person to enter the new key's
	// value: nothing was written yet.
	Pending bool `json:"pending,omitempty"`
	// Commit is the pull request of mode commit.
	Commit *gitops.Result `json:"commit,omitempty"`
	// Note tells what the caller may not expect: a preset with no tools to
	// expand to wrote only its rule.
	Note string `json:"note,omitempty"`
	// Next says what follows.
	Next string `json:"next"`
}

// Listing is list_connectors's answer.
type Listing struct {
	Connectors []connector.Connector `json:"connectors"`
	// Permissions is what the caller may do in the namespace the call names.
	Permissions ListPermissions `json:"permissions"`
}

// ListPermissions is what the caller may do in the namespace a list_connectors
// call names, a SelfSubjectAccessReview asked with the caller's own token, as
// connector.Permissions are.
type ListPermissions struct {
	// CreateConnectors: create on connectors (mcpservers) where
	// create_connector puts a new one of the call's owner: the organization's
	// namespace, or its public namespace with public; for the platform's
	// Public connectors the Platform public namespace once the Change-over is
	// on, else muster's namespace. nil, and left out, when its review failed:
	// not known.
	CreateConnectors *bool `json:"createConnectors,omitempty" doc:"You may create connectors where createConnector puts a new one of this list's owner (create on mcpservers there): the organization's namespace, or its public namespace with public; without organization the Platform public namespace once the Change-over is on, else muster's namespace (one that forwards the person's identity always goes to muster's namespace). False when the review is denied, left out when it failed (not known)"`
}

// reviewConcurrency bounds the access reviews a list asks at once.
const reviewConcurrency = 8

// List lists the connectors of an organization, or the platform's Public
// connectors in each namespace the caller may list them, each with what the
// caller may do with it, and whether the caller may create one in the namespace
// the call names. Platform servers are left out.
func (s *Service) List(ctx context.Context, o organization.Owner) (*Listing, error) {
	if err := o.Validate(); err != nil {
		return nil, err
	}
	caller, err := s.clients.Caller(ctx)
	if err != nil {
		return nil, err
	}
	namespaces, err := s.listNamespaces(ctx, caller, o)
	if err != nil {
		return nil, err
	}
	out := &Listing{Connectors: []connector.Connector{}}
	for _, namespace := range namespaces {
		list, err := caller.Dynamic.Resource(connector.GVR).Namespace(namespace).List(ctx, metav1.ListOptions{LabelSelector: connector.NotPlatformServer})
		if err != nil {
			return nil, kubeError(ctx, err, "list connectors in "+namespace)
		}
		for i := range list.Items {
			c, err := s.view(ctx, &list.Items[i])
			if err != nil {
				return nil, err
			}
			out.Connectors = append(out.Connectors, *c)
		}
	}
	// A new connector of an organization goes to the namespace listed; a new
	// Public connector to its namespace by its spec, which a list has none of.
	create := s.newPublicNamespace(nil)
	if o.Organization != "" {
		create = namespaces[0]
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(reviewConcurrency)
	g.Go(func() (err error) {
		out.Permissions.CreateConnectors, err = s.may(gctx, caller, create, "", "create")
		return err
	})
	for i := range out.Connectors {
		g.Go(func() error { return s.permit(gctx, caller, &out.Connectors[i]) })
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

// Get reads one connector of an organization, or one of the platform's
// Public connectors where it is, with what the caller may do with it.
func (s *Service) Get(ctx context.Context, o organization.Owner, name string) (*connector.Connector, error) {
	if name == "" {
		return nil, fmt.Errorf("%w: name is required", apperr.ErrInvalid)
	}
	if err := o.Validate(); err != nil {
		return nil, err
	}
	caller, err := s.clients.Caller(ctx)
	if err != nil {
		return nil, err
	}
	obj, err := s.existing(ctx, caller, &Write{Owner: o, Name: name})
	if err != nil {
		return nil, err
	}
	c, err := s.view(ctx, obj)
	if err != nil {
		return nil, err
	}
	return c, s.permit(ctx, caller, c)
}

// permit sets what the caller may do with c: update, which update_connector,
// suspend_connector, restart_connector and set_connector_approval need, and
// delete, each asked as the write's own check asks it (may).
func (s *Service) permit(ctx context.Context, caller *kube.Clients, c *connector.Connector) error {
	update, err := s.may(ctx, caller, c.Namespace, c.Name, "update")
	if err != nil {
		return err
	}
	remove, err := s.may(ctx, caller, c.Namespace, c.Name, "delete")
	if err != nil {
		return err
	}
	c.Permissions = &connector.Permissions{UpdateConnector: update, DeleteConnector: remove}
	return nil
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
		c.Kustomization = owner.String()
	}
	c.CredentialReferences = connector.CredentialReferences(obj)
	gitops.MarkAppliedCredentials(ctx, s.clients.Own().Dynamic, applied, c)
	return c, nil
}

// Create creates a connector with the approval settings the caller sent: a
// preset expands from no tools, so only its rule is written. A spec that
// leaves out autoStart gets true.
func (s *Service) Create(ctx context.Context, w Write, spec connector.Spec, m connector.Metadata, approvalArgs connector.ApprovalArgs) (res *Result, err error) {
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
	approvalArgs.Tools = nil
	approval, note, err := approvalArgs.Settings("create_connector")
	if err != nil {
		return nil, err
	}
	caller, err := s.clients.Caller(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.newNamespace(ctx, caller, &w, spec); err != nil {
		return nil, err
	}
	// The CRD defaults autoStart to false, and muster serves no tool of such
	// a connector until restart_connector: a new connector starts unless its
	// spec says otherwise. null counts as left out, as the API server reads
	// it. The caller's spec stays as sent.
	if spec["autoStart"] == nil {
		spec = maps.Clone(spec)
		spec["autoStart"] = true
	}
	obj, err := connector.WithApproval(connector.Object(w.Namespace, w.Name, spec), approval)
	if err != nil {
		return nil, err
	}
	if err := m.Apply(obj); err != nil {
		return nil, err
	}
	request := gitops.Request{Namespace: w.Namespace, Verb: "create", Tool: "create_connector",
		Summary: fmt.Sprintf("Create connector %s/%s", w.Namespace, w.Name)}
	stop, credential, err := s.newSecret(ctx, caller, w, obj, true, &request)
	if stop != nil || err != nil {
		return stop, err
	}
	written, err := caller.Dynamic.Resource(connector.GVR).Namespace(w.Namespace).Create(ctx, obj, metav1.CreateOptions{DryRun: s.dryRun(w), FieldManager: fieldManager, FieldValidation: metav1.FieldValidationStrict})
	if err != nil {
		return nil, kubeError(ctx, err, "create connector "+w.Namespace+"/"+w.Name)
	}
	if w.Mode == ModeCommit {
		request.Write = connector.ForGit(obj)
		res, err = s.commit(ctx, w, request)
		return withNote(withCredential(res, credential), note), err
	}
	if err := approvalStored(w, written.Object["spec"], approval); err != nil {
		return nil, err
	}
	res, err = s.applied(w, written)
	return withNote(withCredential(res, credential), note), err
}

// SetApproval writes a connector's approval settings, spec.approval, from a
// preset or explicit settings; a preset expands from the tools the caller
// sent. In mode commit it changes spec.approval only, in the connector's
// file in git when one holds it.
func (s *Service) SetApproval(ctx context.Context, w Write, approvalArgs connector.ApprovalArgs) (res *Result, err error) {
	defer func() { s.audit(ctx, "set_connector_approval", w, err) }()
	approval, note, err := approvalArgs.Settings("set_connector_approval")
	if err != nil {
		return nil, err
	}
	res, err = s.modify(ctx, &w, "set_connector_approval", "set-approval", "Set the approval settings of", func(stored *unstructured.Unstructured) (*unstructured.Unstructured, []string, error) {
		out, err := connector.WithApproval(stored, approval)
		return out, storedHeaders(stored), err
	})
	if err != nil {
		return nil, err
	}
	if w.Mode == ModeApply {
		if err := approvalStored(w, res.Connector.Spec, approval); err != nil {
			return nil, err
		}
	}
	return withNote(res, note), nil
}

// approvalStored refuses a write in mode apply whose connector, as the API
// server answered it, does not hold the approval settings sent: a CRD that
// does not know spec.approval drops it.
func approvalStored(w Write, spec any, approval *musterv1alpha1.MCPServerApproval) error {
	asMap, _ := spec.(map[string]any)
	if connector.HoldsApproval(asMap, approval) {
		return nil
	}
	written := "the connector was written without them"
	if w.DryRun {
		written = "nothing was written"
	}
	return fmt.Errorf("%w: connector %s/%s does not hold the approval settings sent: this installation's MCPServer CRD does not keep spec.approval (muster before tool approval), so %s; muster must be upgraded first",
		apperr.ErrUnsupported, w.Namespace, w.Name, written)
}

// withNote adds a note to a write's answer.
func withNote(res *Result, note string) *Result {
	if res != nil && note != "" {
		res.Note = note
	}
	return res
}

// newSecret lands the new key of obj's spec, when a Secret reference of it
// names no Secret (landNewSecret); stop and credential are nil otherwise.
func (s *Service) newSecret(ctx context.Context, caller *kube.Clients, w Write, obj *unstructured.Unstructured, create bool, req *gitops.Request) (stop *Result, credential *CredentialResult, err error) {
	spec, _, _ := unstructured.NestedMap(obj.Object, "spec")
	ref, err := connector.FindNewSecret(spec)
	if err != nil || ref == nil {
		return nil, nil, err
	}
	obj.Object["spec"] = spec
	return s.landNewSecret(ctx, caller, w, ref, obj, create, req)
}

// withCredential adds a write's new key to its answer.
func withCredential(res *Result, credential *CredentialResult) *Result {
	if res != nil {
		res.Credential = credential
	}
	return res
}

// Update changes the fields of a connector's spec that spec sends
// (connector.Merge), and its display name and tags as m sends them: a field left
// out keeps its stored value; the approval settings, the suspension and the
// restart request keep theirs. A nil spec leaves the spec as stored.
func (s *Service) Update(ctx context.Context, w Write, spec connector.Spec, m connector.Metadata) (res *Result, err error) {
	defer func() { s.audit(ctx, "update_connector", w, err) }()
	if spec == nil && m.IsZero() {
		return nil, fmt.Errorf("%w: send spec, displayName or tags", apperr.ErrInvalid)
	}
	return s.modify(ctx, &w, "update_connector", "update", "Update", func(stored *unstructured.Unstructured) (*unstructured.Unstructured, []string, error) {
		out, kept := stored.DeepCopy(), storedHeaders(stored)
		if spec != nil {
			var err error
			if out, kept, err = connector.Merge(stored, spec); err != nil {
				return nil, nil, err
			}
		}
		return out, kept, m.Apply(out)
	})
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

// Delete deletes a connector. A Secret it names stays: connector-manager
// neither reads nor deletes Secrets.
func (s *Service) Delete(ctx context.Context, w Write) (res *Result, err error) {
	defer func() { s.audit(ctx, "delete_connector", w, err) }()
	return s.modify(ctx, &w, "delete_connector", "delete", "Delete", nil)
}

// modify is a change of a stored connector: change makes the new object and
// names the stored headers it keeps unchanged; nil deletes it. In mode commit
// a suspension or restart changes the connector as its file in git holds it,
// when one does. tool names the tool in the pull request, verb the change in
// its branch, title in its summary.
func (s *Service) modify(ctx context.Context, w *Write, tool, verb, title string, change func(*unstructured.Unstructured) (*unstructured.Unstructured, []string, error)) (*Result, error) {
	prepared, err := s.prepare(*w)
	if err != nil {
		return nil, err
	}
	*w = prepared
	access := "update"
	if change == nil {
		access = "delete"
	}
	caller, err := s.clients.Caller(ctx)
	if err != nil {
		return nil, err
	}
	stored, err := s.existing(ctx, caller, w, access)
	if err != nil {
		return nil, err
	}
	// The write below is the object of this read, its uid and
	// resourceVersion, and a delete carries both as preconditions: a change
	// made after it, a Platform server's label among them, is a conflict,
	// and a connector deleted and created again under the name in between
	// is not changed. A new status alone is no conflict
	// (retryStatusConflict). etag (or ifMatch, its older name) also refuses a
	// change made since the caller's own read.
	if err := checkETag(*w, stored); err != nil {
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
		uid := stored.GetUID()
		if err := retryStatusConflict(ctx, resource, stored, func(version string) error {
			return resource.Delete(ctx, w.Name, metav1.DeleteOptions{DryRun: s.dryRun(*w), Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version}})
		}); err != nil {
			return nil, kubeError(ctx, err, "delete connector "+w.Namespace+"/"+w.Name)
		}
		if w.Mode == ModeCommit {
			request.Remove = connector.ForGit(stored)
			return s.commit(ctx, *w, request)
		}
		res := &Result{Mode: ModeApply, DryRun: w.DryRun, Deleted: !w.DryRun, Next: "muster disconnects the connector; a Secret it named stays"}
		if w.DryRun {
			res.Next = "re-run without dryRun to delete the connector; a Secret it names stays"
		}
		return res, nil
	}
	// In mode commit a suspension or restart changes the connector that its
	// file in git holds, at the commit it was read at: a field that the live
	// object holds otherwise stays as git has it. An update writes the stored
	// connector with the caller's spec.
	base := stored
	var inGit *unstructured.Unstructured
	if w.Mode == ModeCommit && tool != "update_connector" {
		read := request
		read.Write = stored
		if inGit, request.Revision, err = s.committer.InGit(ctx, read); err != nil {
			return nil, err
		}
		if inGit != nil {
			base = withSpec(stored, inGit)
		}
	}
	desired, kept, err := change(base)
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
	if tool == "update_connector" {
		var stop *Result
		if stop, credential, err = s.newSecret(ctx, caller, *w, desired, false, &request); stop != nil || err != nil {
			return stop, err
		}
	}
	// The dry run checks the connector of the file in git, changed, at the
	// stored object's version. A spec in git that still holds ${...} is not
	// what Flux applies: Flux fills it in from its Kustomization's
	// spec.postBuild.substitute, and the stored object is the connector it
	// filled in, so the change is checked on that.
	check, what := desired, verb+" connector "+w.Namespace+"/"+w.Name
	switch {
	case inGit != nil && substitutesVariables(desired):
		if check, _, err = change(stored); err != nil {
			return nil, err
		}
	case inGit != nil:
		what += " as its file in git holds it"
	}
	var written *unstructured.Unstructured
	if err := retryStatusConflict(ctx, resource, stored, func(version string) (err error) {
		check.SetResourceVersion(version)
		written, err = resource.Update(ctx, check, metav1.UpdateOptions{DryRun: s.dryRun(*w), FieldManager: fieldManager, FieldValidation: metav1.FieldValidationStrict})
		return err
	}); err != nil {
		return nil, kubeError(ctx, err, what)
	}
	if w.Mode == ModeCommit {
		request.Write = connector.ForGit(desired)
		if inGit != nil {
			request.Write = withSpec(inGit, desired)
		}
		res, err := s.commit(ctx, *w, request)
		return withCredential(res, credential), err
	}
	res, err := s.applied(*w, written)
	return withCredential(res, credential), err
}

// retryStatusConflict calls write, a write of the connector read as stored,
// with the resourceVersion it is made at. muster reports a connector's status
// at any time, which moves the resourceVersion: on a conflict the connector is
// read again and, while nothing but the status changed, write is called at the
// new version. Every check made on stored holds for it. Any other change stays
// the conflict.
func retryStatusConflict(ctx context.Context, resource dynamic.ResourceInterface, stored *unstructured.Unstructured, write func(resourceVersion string) error) error {
	version, statusChanged := stored.GetResourceVersion(), false
	return retry.OnError(retry.DefaultRetry, func(error) bool { return statusChanged }, func() error {
		statusChanged = false
		err := write(version)
		if !apierrors.IsConflict(err) {
			return err
		}
		current, readErr := resource.Get(ctx, stored.GetName(), metav1.GetOptions{})
		if readErr == nil && connector.EqualExceptStatus(stored, current) {
			version, statusChanged = current.GetResourceVersion(), true
		}
		return err
	})
}

// substitutesVariables reports whether obj's spec holds a variable, ${...},
// which Flux's post-build variable substitution fills in.
func substitutesVariables(obj *unstructured.Unstructured) bool {
	raw, err := json.Marshal(obj.Object["spec"])
	return err == nil && bytes.Contains(raw, []byte("${"))
}

// withSpec is obj with the spec of from.
func withSpec(obj, from *unstructured.Unstructured) *unstructured.Unstructured {
	out := obj.DeepCopy()
	delete(out.Object, "spec")
	if spec, ok := from.Object["spec"]; ok {
		out.Object["spec"] = runtime.DeepCopyJSONValue(spec)
	}
	return out
}

// applied is a write's answer in mode apply.
func (s *Service) applied(w Write, written *unstructured.Unstructured) (*Result, error) {
	res := &Result{Mode: ModeApply, DryRun: w.DryRun, Connector: connector.FromObject(written), Next: "muster reconciles the connector; its status shows in get_connector"}
	if w.DryRun {
		res.Next = "the API server admitted the change as you; re-run without dryRun to write it"
		res.Connector = dryRunView(written)
	}
	return res, nil
}

// dryRunView is the connector a dry run admitted, without an etag: its
// version is that of a write that did not take place, which another write
// may take next.
func dryRunView(admitted *unstructured.Unstructured) *connector.Connector {
	c := connector.FromObject(admitted)
	c.ETag = ""
	return c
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

// prepare fills in the default mode and refuses a write it cannot make.
func (s *Service) prepare(w Write) (Write, error) {
	w.Namespace = ""
	if w.Mode == "" {
		w.Mode = ModeApply
	}
	if err := w.Validate(); err != nil {
		return w, err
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

// authorize checks that the caller may use verbs on connectors in namespace
// (name, when given), before anything is read there. The refusal names the
// verbs and the namespace only, so it is the same whether or not the
// connector exists.
func (s *Service) authorize(ctx context.Context, caller *kube.Clients, namespace, name string, verbs ...string) error {
	for _, verb := range verbs {
		allowed, err := s.allowed(ctx, caller, connectorAccess(namespace, name, verb))
		if err != nil {
			return err
		}
		if !allowed {
			return refusal(namespace, verbs)
		}
	}
	return nil
}

// connectorAccess is the request of verb on connectors in namespace (name,
// when given) that authorize and may ask the API server about.
func connectorAccess(namespace, name, verb string) authorizer.AttributesRecord {
	return authorizer.AttributesRecord{
		Namespace: namespace, Verb: verb, APIGroup: connector.GVR.Group, Resource: connector.GVR.Resource, Name: name, ResourceRequest: true,
	}
}

// may answers whether the caller may use verb on connectors in namespace
// (name, when given), with the review of that verb authorize asks, as a hint
// for the caller: nil when the review failed, not known. The get a write also
// asks is not asked here. A refused token fails the call: no review answers,
// as agent-manager's do.
func (s *Service) may(ctx context.Context, caller *kube.Clients, namespace, name, verb string) (*bool, error) {
	allowed, err := s.allowed(ctx, caller, connectorAccess(namespace, name, verb))
	if errors.Is(err, apperr.ErrInvalidToken) {
		return nil, err
	}
	if err != nil {
		s.log.DebugContext(ctx, "access review failed", "namespace", namespace, "connector", name, "verb", verb, "error", err)
		return nil, nil
	}
	return &allowed, nil
}

// refusal is authorize's answer to a caller who may not use verbs on
// connectors in namespace.
func refusal(namespace string, verbs []string) error {
	return fmt.Errorf("%w: you may not %s connectors (mcpservers.%s) in namespace %s", apperr.ErrForbidden, strings.Join(verbs, " and "), connector.GVR.Group, namespace)
}

// isForbidden reports whether err is authorize's refusal.
func isForbidden(err error) bool { return errors.Is(err, apperr.ErrForbidden) }

// allowed asks the API server whether the caller may make the request attrs.
func (s *Service) allowed(ctx context.Context, caller *kube.Clients, attrs authorizer.AttributesRecord) (bool, error) {
	err := toolkitk8s.RequireAllowed(ctx, caller.Authorizer(), attrs)
	if apierrors.IsForbidden(err) {
		return false, nil
	}
	if err != nil {
		return false, kubeError(ctx, err, "review your access")
	}
	return true, nil
}

// read gets a stored connector as the caller.
func (s *Service) read(ctx context.Context, caller *kube.Clients, namespace, name string) (*unstructured.Unstructured, error) {
	obj, err := caller.Dynamic.Resource(connector.GVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: connector %s/%s does not exist", apperr.ErrNotFound, namespace, name)
	}
	if err != nil {
		return nil, kubeError(ctx, err, "read connector "+namespace+"/"+name)
	}
	return obj, nil
}

// audit logs a write: the person, the tool, the owner, the namespace the
// write acted in (empty when it was refused before one was found), the
// connector, the mode and the outcome. It logs no part of the spec, so no header value.
func (s *Service) audit(ctx context.Context, tool string, w Write, err error) {
	user, _ := handler.UserInfoFromContext(ctx)
	attrs := []any{slog.Any("person", user), "tool", tool, "organization", w.Organization, "public", w.Public, "namespace", w.Namespace, "connector", w.Name, "mode", w.Mode, "dryRun", w.DryRun}
	if err != nil {
		s.log.WarnContext(ctx, "connector write refused", append(attrs, "error", err)...)
		return
	}
	s.log.InfoContext(ctx, "connector write", attrs...)
}

// checkETag checks the etag a write sent against stored, the connector its
// own read found, with mcp-toolkit's helper: a stale etag is a conflict. When
// the write sends no etag, ifMatch, its older name, is checked as before: a
// stale one is a failed precondition. Neither: no check.
func checkETag(w Write, stored *unstructured.Unstructured) error {
	const changed = "connector %s/%s has changed since you read it (%s is not its etag now): read it again with get_connector and make your change on what it holds now"
	if w.ETag != "" {
		if err := toolkitk8s.CheckETagValue(connector.GVR.GroupResource(), w.Name, connector.ETag(stored), w.ETag); err != nil {
			return fmt.Errorf("%w: "+changed, apperr.ErrConflict, w.Namespace, w.Name, "etag")
		}
		return nil
	}
	if err := toolkitk8s.CheckETagValue(connector.GVR.GroupResource(), w.Name, connector.ETag(stored), w.IfMatch); err != nil {
		return fmt.Errorf("%w: "+changed, apperr.ErrPreconditionFailed, w.Namespace, w.Name, "ifMatch")
	}
	return nil
}

// kubeError classifies an API server's answer to a call made as the caller.
// Its message stays: it is about the caller's own request. A refused token is
// the caller's only when the call carries their ID token; else it is
// connector-manager's own.
func kubeError(ctx context.Context, err error, what string) error {
	var class error
	switch {
	case apierrors.IsUnauthorized(err):
		if _, asCaller := idtoken.FromContext(ctx); !asCaller {
			return fmt.Errorf("%w: %s: the API server refused connector-manager's own token: %v", apperr.ErrUnavailable, what, err)
		}
		class = apperr.ErrInvalidToken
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
		message := status.Status().Message
		if strings.Contains(message, `unknown field "spec.approval"`) {
			message += ": this installation's MCPServer CRD does not know spec.approval (muster before tool approval); muster must be upgraded first"
		}
		return fmt.Errorf("%w: %s: %s", class, what, message)
	}
	return fmt.Errorf("%w: %s: %v", class, what, err)
}
