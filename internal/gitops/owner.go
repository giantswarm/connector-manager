// Package gitops tells a connector Flux applies from git from one written
// live, and lands a change of a connector in the repository Flux applies it
// from, as a pull request opened as the person (commit mode).
//
// Flux's labels name the object that applies an object, but whoever may write
// the object may write its labels too. So a label counts only when what it
// names agrees: a Kustomization counts when its recorded inventory lists the
// object; a HelmRelease, which records no inventory, counts as a refusal of a
// live edit only and never as a commit target.
package gitops

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/giantswarm/connector-manager/internal/apperr"
)

// The labels Flux sets on every object it applies.
const (
	LabelKustomizeName      = "kustomize.toolkit.fluxcd.io/name"
	LabelKustomizeNamespace = "kustomize.toolkit.fluxcd.io/namespace"
	LabelHelmName           = "helm.toolkit.fluxcd.io/name"
	LabelHelmNamespace      = "helm.toolkit.fluxcd.io/namespace"
)

// The kinds of Flux object that apply an object.
const (
	KindKustomization = "Kustomization"
	KindHelmRelease   = "HelmRelease"
)

// The Flux objects commit mode reads.
var (
	KustomizationGVR = schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}
	GitRepositoryGVR = schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "gitrepositories"}
	NamespaceGVR     = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
)

// Owner is the Flux object that applies an object from git.
type Owner struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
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

// Applying is the Flux object that applies obj from git, nil when none
// does. A Kustomization the labels name counts only when its recorded
// inventory (status.inventory) lists obj: one that does not exist, has
// recorded no inventory or does not list obj applies nothing a live write
// would fight. A HelmRelease the labels name counts as is. dyn is
// connector-manager's own client, which reads Kustomizations.
func Applying(ctx context.Context, dyn dynamic.Interface, obj *unstructured.Unstructured) (*Owner, error) {
	owner := labelled(obj.GetLabels())
	if owner == nil || owner.Kind != KindKustomization {
		return owner, nil
	}
	ks, err := dyn.Resource(KustomizationGVR).Namespace(owner.Namespace).Get(ctx, owner.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: read %s for whether it applies %s %s: %v", apperr.ErrUnavailable, owner, obj.GetKind(), obj.GetName(), err)
	}
	entries, _, _ := unstructured.NestedSlice(ks.Object, "status", "inventory", "entries")
	id := inventoryID(obj)
	for _, e := range entries {
		if entry, _ := e.(map[string]any); entry["id"] == id {
			return owner, nil
		}
	}
	return nil, nil
}

// inventoryID is kustomize-controller's id of obj in an inventory:
// namespace_name_group_kind, the group empty for the core API.
func inventoryID(obj *unstructured.Unstructured) string {
	gvk := obj.GroupVersionKind()
	return strings.Join([]string{obj.GetNamespace(), obj.GetName(), gvk.Group, gvk.Kind}, "_")
}

// LiveRefusal is the ErrGitOpsOwned refusal of a live write on the
// connector namespace/name, which owner applies from git.
func LiveRefusal(owner *Owner, namespace, name string) error {
	if owner.Kind == KindHelmRelease {
		return fmt.Errorf("%w: connector %s/%s is rendered by %s: a live change would be reverted by Flux; change the release's values in git", apperr.ErrGitOpsOwned, namespace, name, owner)
	}
	return fmt.Errorf("%w: connector %s/%s is managed in git, applied by %s: a live change would be reverted by Flux; use mode commit to change it in its repository", apperr.ErrGitOpsOwned, namespace, name, owner)
}
