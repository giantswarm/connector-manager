// Package gitops tells a connector Flux applies from git from one written
// live, and lands a change of a connector in the repository Flux applies it
// from, as a pull request opened as the person (commit mode).
//
// Both answers come from gitops-commit's Flux resolver (flux.NewResolver),
// which reads with connector-manager's own client. Flux's labels name the
// object that applies an object, but whoever may write the object may write
// its labels too. So a Kustomization's labels count only when its recorded
// inventory lists the object and it applies to this cluster (no
// spec.kubeConfig); a HelmRelease, which records no inventory, counts as a
// refusal of a live edit only and never as a commit target.
package gitops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/giantswarm/gitops-commit/provenance"
	"github.com/giantswarm/gitops-commit/target"
	"github.com/giantswarm/gitops-commit/target/flux"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/connector"
)

// The labels Flux sets on every object it applies.
const (
	LabelKustomizeName      = flux.LabelName
	LabelKustomizeNamespace = flux.LabelNamespace
	LabelHelmName           = flux.LabelHelmReleaseName
	LabelHelmNamespace      = flux.LabelHelmReleaseNamespace
)

// The kinds of Flux object that apply an object.
const (
	KindKustomization = "Kustomization"
	KindHelmRelease   = "HelmRelease"
)

// The objects the Flux resolver reads.
var (
	KustomizationGVR = flux.KustomizationGVR
	GitRepositoryGVR = flux.GitRepositoryGVR
	NamespaceGVR     = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
)

// Owner is the Flux object that applies an object from git.
type Owner struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// Unconfirmed says why the Kustomization the object's labels name, which
	// exists, cannot confirm that it applies the object: it has recorded no
	// inventory yet, or the object's inventory id is ambiguous. Flux may
	// still apply the object, so neither mode writes it. Empty when the
	// Kustomization's inventory lists the object.
	Unconfirmed string `json:"unconfirmed,omitempty"`
}

// String is "Kustomization flux-giantswarm/flux".
func (o Owner) String() string { return fmt.Sprintf("%s %s/%s", o.Kind, o.Namespace, o.Name) }

// labelled is the Flux object the labels name, nil when none. A
// Kustomization's labels win over a HelmRelease's: the Kustomization is where
// the file lives.
func labelled(labels map[string]string) *Owner {
	if name := labels[LabelKustomizeName]; name != "" {
		return &Owner{Kind: KindKustomization, Namespace: labels[LabelKustomizeNamespace], Name: name}
	}
	if name := labels[LabelHelmName]; name != "" {
		return &Owner{Kind: KindHelmRelease, Namespace: labels[LabelHelmNamespace], Name: name}
	}
	return nil
}

// Applied is the Flux resolver's answer for a stored connector: who applies
// it from git, and where its file lives.
type Applied struct {
	// Owner is the Flux object that applies the connector from git, or that
	// may still apply it (Owner.Unconfirmed); nil when none does.
	Owner *Owner
	// target is where the connector's file lives, for a Kustomization that
	// lists it; its Controller is that Kustomization as the resolver read it.
	target target.Target
	// noTarget is why a Kustomization that lists the connector gives no
	// commit target: its source is no branch of a GitHub repository
	// (sourceError).
	noTarget error
}

// Applying is who applies obj, a stored connector, from git, as
// gitops-commit's Flux resolver answers it; dyn is connector-manager's own
// client, which reads the Kustomization and its GitRepository. A
// Kustomization the labels name applies obj when its recorded inventory
// (status.inventory) lists obj and it applies to this cluster: labels it does
// not list are forged or left behind, one with spec.kubeConfig applies to
// another cluster, and one that is gone applies nothing, so a live write
// fights none of them. One that exists and cannot confirm the labels yet may
// still apply obj: its Owner says why (Unconfirmed). A HelmRelease the labels
// name counts as is.
func Applying(ctx context.Context, dyn dynamic.Interface, obj *unstructured.Unstructured) (Applied, error) {
	owner := labelled(obj.GetLabels())
	if owner == nil || owner.Kind != KindKustomization {
		return Applied{Owner: owner}, nil
	}
	t, err := flux.NewResolver(dyn).ForObject(ctx, obj)
	switch {
	case err == nil:
		return Applied{Owner: owner, target: t}, nil
	case errors.Is(err, target.ErrControllerNotFound):
		// The Kustomization is gone: its left-over labels name nothing that
		// applies obj again.
		return Applied{}, nil
	case errors.Is(err, target.ErrUnconfirmed):
		owner.Unconfirmed = reason(err)
		return Applied{Owner: owner}, nil
	case errors.Is(err, target.ErrNotApplied):
		return Applied{}, nil
	case sourceError(err):
		// The inventory lists obj; its source gives no commit target.
		return Applied{Owner: owner, noTarget: err}, nil
	}
	return Applied{}, fmt.Errorf("%w: read the Flux provenance of %s: %v", apperr.ErrUnavailable, describe(obj), err)
}

// LiveRefusal is the ErrGitOpsOwned refusal of a live write on the
// connector namespace/name, which a.Owner applies from git, or may still
// apply. dyn reads the Kustomization again to name a source that is not git.
func LiveRefusal(ctx context.Context, dyn dynamic.Interface, a Applied, namespace, name string) error {
	owner := a.Owner
	switch {
	case owner.Kind == KindHelmRelease:
		return fmt.Errorf("%w: connector %s/%s is rendered by %s: a live change would be reverted by Flux; change the release's values in git", apperr.ErrGitOpsOwned, namespace, name, owner)
	case owner.Unconfirmed != "":
		return fmt.Errorf("%w: %s: connector-manager cannot confirm the labels, and Flux may still apply connector %s/%s and revert a live change; call again once Flux applied %s", apperr.ErrGitOpsOwned, owner.Unconfirmed, namespace, name, owner)
	}
	if source, ok := nonGitSource(ctx, dyn, describeConnector(namespace, name), owner, a.noTarget); ok {
		return fmt.Errorf("%w: %s: a live write would be undone on the next reconciliation. Change it in that source", apperr.ErrGitOpsOwned, source)
	}
	if a.noTarget != nil {
		// Mode commit refuses it too (sourceRefusal), so the answer does not
		// point at it.
		return fmt.Errorf("%w: connector %s/%s is managed in git, applied by %s, whose source gives no commit target (%s): a live change would be reverted by Flux, and mode commit has no file to change; change it where Flux applies it from", apperr.ErrGitOpsOwned, namespace, name, owner, sourceCause(a.noTarget))
	}
	return fmt.Errorf("%w: connector %s/%s is managed in git, applied by %s: a live change would be reverted by Flux; use mode commit to change it in its repository", apperr.ErrGitOpsOwned, namespace, name, owner)
}

// reason is why the resolver finds no target: its answer err without the
// text of the answer's class.
func reason(err error) string {
	msg := err.Error()
	for _, class := range []error{target.ErrControllerNotFound, target.ErrUnconfirmed, target.ErrNotPruned, target.ErrRendered, target.ErrNotApplied, target.ErrTargetNamespace} {
		msg = strings.TrimPrefix(msg, class.Error()+": ")
	}
	return msg
}

// sourceErrors are the resolver's answers for a Kustomization whose source
// gives no commit target: its GitRepository is gone, it is not a
// GitRepository, it follows no branch, it is not on GitHub, or the path
// leaves the repository. A GitRepository that Flux checks out at a commit, a
// tag, a semver range or a reference other than a branch, also with
// spec.ref.branch set, follows no branch: flux.ErrNotBranch is a
// provenance.ErrNoBranch.
var sourceErrors = []error{flux.ErrNotFound, flux.ErrNotGit, provenance.ErrNoBranch, provenance.ErrNotGitHub, provenance.ErrInvalidPath, flux.ErrUnknownObject}

// sourceError reports whether err is the resolver's answer that a
// Kustomization's source gives no commit target. The resolver answers it only
// after the inventory listed the object.
func sourceError(err error) bool {
	return slices.ContainsFunc(sourceErrors, func(sentinel error) bool { return errors.Is(err, sentinel) })
}

// sourceRefusal refuses a write in mode commit of what, an object the
// Kustomization owner lists, where err, the resolver's answer, says that its
// source gives no commit target (sourceError). A source that is not git is
// named (nonGitSource).
func sourceRefusal(ctx context.Context, dyn dynamic.Interface, what string, owner *Owner, err error) error {
	if source, ok := nonGitSource(ctx, dyn, what, owner, err); ok {
		return fmt.Errorf("%w: %s: Flux applies it from there, so a file in a GitHub repository would not be applied. Change it in that source; nothing was written", apperr.ErrInvalid, source)
	}
	return fmt.Errorf("%w: no commit target: %s", apperr.ErrInvalid, sourceCause(err))
}

// sourceCause is err, the resolver's answer that a source gives no commit
// target (sourceError), as a refusal may show it to the caller and the log.
// provenance quotes a GitRepository's URL in ErrNotGitHub, and a URL may carry
// a credential (https://user:token@host/...) that the caller may not read: of
// that answer only what precedes the URL stays, the GitRepository it names,
// with the class's text.
func sourceCause(err error) string {
	msg := err.Error()
	if !errors.Is(err, provenance.ErrNotGitHub) {
		return msg
	}
	before, _, found := strings.Cut(msg, provenance.ErrNotGitHub.Error())
	if !found {
		return provenance.ErrNotGitHub.Error()
	}
	return before + provenance.ErrNotGitHub.Error()
}

// nonGitSource says where Flux applies what from, where err, the resolver's
// answer, says that the Kustomization owner, which lists what, builds from a
// source that is not a GitRepository (flux.ErrNotGit), such as an
// OCIRepository or a Bucket: the Kustomization and the source's kind,
// namespace and name, which dyn reads again on the Kustomization. ok is false
// for another err, and where the Kustomization cannot be read again or names
// no such source.
func nonGitSource(ctx context.Context, dyn dynamic.Interface, what string, owner *Owner, err error) (string, bool) {
	if owner == nil || owner.Kind != KindKustomization || !errors.Is(err, flux.ErrNotGit) {
		return "", false
	}
	ks, readErr := dyn.Resource(KustomizationGVR).Namespace(owner.Namespace).Get(ctx, owner.Name, metav1.GetOptions{})
	if readErr != nil {
		return "", false
	}
	kind, name := nested(ks, "spec", "sourceRef", "kind"), nested(ks, "spec", "sourceRef", "name")
	if kind == "" || name == "" || kind == flux.KindGitRepository {
		return "", false
	}
	return fmt.Sprintf("%s is applied by the Flux Kustomization %s/%s from the %s %s/%s, which is not a git source", what, owner.Namespace, owner.Name, kind, cmp.Or(nested(ks, "spec", "sourceRef", "namespace"), owner.Namespace), name), true
}

// describe names an object in a message: "Kind namespace/name", or "Kind
// name" for a cluster-scoped one.
func describe(obj *unstructured.Unstructured) string {
	if obj.GetNamespace() == "" {
		return obj.GetKind() + " " + obj.GetName()
	}
	return obj.GetKind() + " " + obj.GetNamespace() + "/" + obj.GetName()
}

// describeConnector names the connector namespace/name as describe does.
func describeConnector(namespace, name string) string {
	return connector.Kind + " " + namespace + "/" + name
}
