package gitops

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/layout"
	"github.com/giantswarm/gitops-commit/sopsenc"
	"github.com/giantswarm/gitops-commit/target/flux"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/connector"
)

func MarkAppliedCredentials(ctx context.Context, dyn dynamic.Interface, applied Applied, resource *connector.Connector) {
	owner := applied.Owner
	if len(resource.CredentialReferences) == 0 || owner == nil || owner.Kind != KindKustomization || owner.Unconfirmed != "" {
		return
	}
	inventory, err := flux.NewResolver(dyn).Inventory(ctx, owner.Namespace, owner.Name)
	if err != nil {
		return
	}
	for i := range resource.CredentialReferences {
		reference := &resource.CredentialReferences[i]
		if reference.Status == connector.CredentialStatusUnconfirmed && inventoryHasSecret(inventory, resource.Namespace, reference.Secret) {
			reference.Status = connector.CredentialStatusApplied
		}
	}
}

func inventoryHasSecret(objects []*unstructured.Unstructured, namespace, secret string) bool {
	return slices.ContainsFunc(objects, func(obj *unstructured.Unstructured) bool {
		return obj.GetAPIVersion() == "v1" && obj.GetKind() == "Secret" && obj.GetNamespace() == namespace && obj.GetName() == secret
	})
}

// CredentialTarget pins the Secret and its Flux source to one Git revision.
type CredentialTarget struct {
	Revision   string
	Recipients []string
	location   location
	remote     Remote
	login      string
	file       string
}

func (c *Committer) CredentialTarget(ctx context.Context, namespace, secret string, keys []string) (*CredentialTarget, error) {
	target, err := c.namespaceTarget(ctx, namespace)
	if err != nil {
		return nil, err
	}
	loc := targetLocation(target)
	if substitutesFrom(target.Controller.Object) {
		return nil, fmt.Errorf("%w: %s substitutes values from cluster objects", apperr.ErrConflict, loc.kustomization)
	}
	observed := nested(target.Controller.Object, "status", "lastAppliedRevision")
	_, appliedSHA, _ := strings.Cut(observed, "@sha1:")
	user, err := c.user(ctx)
	if err != nil {
		return nil, err
	}
	if user == nil || user.Token == "" {
		return nil, fmt.Errorf("%w: commit mode requires your GitHub authorization", apperr.ErrAuthRequired)
	}
	remote, err := c.remote(user.Token)
	if err != nil {
		return nil, c.commitError(err)
	}
	revision, err := remote.Head(ctx, loc.Repository, loc.Branch)
	if err != nil {
		return nil, c.commitError(err)
	}
	if appliedSHA != revision || appliedSHA == "" {
		return nil, fmt.Errorf("%w: wait for %s to apply the current Git revision before rotating a credential", apperr.ErrConflict, loc.kustomization)
	}
	objects, err := flux.NewResolver(c.dyn).Inventory(ctx, target.Controller.Object.GetNamespace(), target.Controller.Object.GetName())
	if err != nil {
		return nil, fmt.Errorf("%w: read %s inventory: %v", apperr.ErrUnavailable, loc.kustomization, err)
	}
	if !inventoryHasSecret(objects, namespace, secret) {
		return nil, fmt.Errorf("%w: %s has not applied credential Secret %s/%s", apperr.ErrConflict, loc.kustomization, namespace, secret)
	}
	file := loc.directory().ObjectFile("Secret", secret)
	original, err := remote.ReadFile(ctx, loc.Repository, revision, file)
	if err != nil {
		return nil, c.commitError(err)
	}
	metadata, err := sopsenc.InspectSecret(original)
	if err != nil || metadata.Name != secret || metadata.Namespace != namespace || !slices.Equal(metadata.Keys, keys) {
		return nil, fmt.Errorf("%w: %s must contain an encrypted Secret with exactly the keys used by its connectors", apperr.ErrConflict, file)
	}
	var manifest struct {
		Metadata  map[string]any `json:"metadata"`
		Kind      string         `json:"type"`
		Immutable bool           `json:"immutable"`
	}
	if err := yaml.Unmarshal(original, &manifest); err != nil || len(manifest.Metadata) != 2 ||
		(manifest.Kind != "" && manifest.Kind != "Opaque") || manifest.Immutable {
		return nil, fmt.Errorf("%w: %s has custom Secret metadata, a specialized type, or is immutable; rotate it in Git", apperr.ErrConflict, file)
	}
	config, err := remote.ReadFile(ctx, loc.Repository, revision, ".sops.yaml")
	if err != nil {
		return nil, c.commitError(err)
	}
	encryptor, err := sopsenc.New(config)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid repository SOPS configuration: %v", apperr.ErrConflict, err)
	}
	recipients, err := encryptor.Recipients(file)
	if err != nil || len(recipients) == 0 {
		return nil, fmt.Errorf("%w: the repository has no age recipients for %s", apperr.ErrConflict, file)
	}
	return &CredentialTarget{Revision: revision, Recipients: recipients, location: loc, remote: remote, login: user.Login, file: file}, nil
}

func (c *Committer) ReplaceCredential(ctx context.Context, target *CredentialTarget, secret, operationID string, encrypted []byte) (*Result, error) {
	loc, remote := target.location, target.remote
	head, err := remote.Head(ctx, loc.Repository, loc.Branch)
	if err != nil {
		return nil, c.commitError(err)
	}
	if head != target.Revision {
		return nil, fmt.Errorf("%w: the branch changed while the credential was being rotated; restart the operation", apperr.ErrConflict)
	}
	branch := "connector-manager/rotate-" + secret + "-" + operationID
	pr, found, err := remote.FindPullRequest(ctx, loc.Repository, branch)
	if err != nil {
		return nil, c.commitError(err)
	}
	if found {
		file, err := remote.ReadFile(ctx, loc.Repository, branch, target.file)
		if err != nil {
			return nil, c.commitError(err)
		}
		if !bytes.Equal(file, encrypted) {
			return nil, fmt.Errorf("%w: the existing pull request for this rotation has changed", apperr.ErrConflict)
		}
	} else {
		plan, err := layout.Build(ctx, remote, loc.directory(), map[string][]byte{target.file: encrypted}, nil,
			layout.AtRevision(target.Revision), layout.Encrypted(target.file), layout.ReplaceSecrets(target.file))
		if err != nil {
			return nil, c.commitError(err)
		}
		change := plan.Change()
		if len(change.Files) != 1 || change.Files[target.file] == nil {
			return nil, fmt.Errorf("%w: %s is not listed as an existing credential in %s", apperr.ErrConflict, target.file, loc.kustomization)
		}
		title := "chore(connectors): rotate credential " + secret
		prs, err := forge.Open(ctx, remote, forge.Request{
			Branch: branch, Title: title,
			Body: fmt.Sprintf("Replace the SOPS-encrypted credential used by connectors. Flux Kustomization `%s` applies the merged change.", loc.kustomization),
		}, []forge.Change{change})
		if err != nil {
			return nil, c.commitError(err)
		}
		pr = prs[0]
	}
	return &Result{
		Repository: pr.Repository.String(), Base: loc.Branch, Directory: loc.directory().Path(), Kustomization: loc.kustomization,
		Branch: branch, PullRequest: pr.URL, Number: pr.Number, Author: target.login, Files: []File{{Path: target.file, Action: "modified"}},
	}, nil
}
