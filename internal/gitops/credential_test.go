package gitops_test

import (
	"context"
	"testing"

	"filippo.io/age"
	"github.com/giantswarm/gitops-commit/sopsenc"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/gitops"
)

func TestCommitRotationChangesOnlyTheEncryptedSecret(t *testing.T) {
	const (
		namespace  = "agents-acme"
		name       = connector.CredentialPrefix + "wiki-example"
		filename   = name + "-secret.enc.yaml"
		secretPath = "orgs/acme/connector-manager/" + filename
		subdirPath = "orgs/acme/connector-manager/kustomization.yaml"
		parentPath = "orgs/acme/kustomization.yaml"
	)
	identity, err := age.GenerateHybridIdentity()
	require.NoError(t, err)
	recipients := []string{identity.Recipient().String()}
	file := func(value string) []byte {
		t.Helper()
		encrypted, err := sopsenc.EncryptSecret(sopsenc.Secret{
			Name: name, Namespace: namespace, Data: map[string][]byte{"authorization": []byte(value)},
		}, recipients)
		require.NoError(t, err)
		return encrypted
	}
	initial := file("synthetic original")
	replacement := file("synthetic replacement")
	remote := seededRemote(map[string][]byte{
		".sops.yaml": []byte("creation_rules:\n  - path_regex: .*\n    age: " + recipients[0] + "\n"),
		parentPath:   []byte("resources:\n  - connector-manager\n"),
		subdirPath:   []byte("resources:\n  - " + filename + "\n"),
		secretPath:   initial,
	})
	ctx := t.Context()
	revision, err := remote.Head(ctx, labGitops, "main")
	require.NoError(t, err)
	dyn := organizationCluster()
	resource := dyn.Resource(gitops.KustomizationGVR).Namespace("flux-giantswarm")
	kustomization, err := resource.Get(ctx, namespace, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(kustomization.Object, "main@sha1:"+revision, "status", "lastAppliedRevision"))
	require.NoError(t, unstructured.SetNestedSlice(kustomization.Object, []any{
		map[string]any{"id": namespace + "_" + name + "__Secret", "v": "v1"},
	}, "status", "inventory", "entries"))
	_, err = resource.Update(ctx, kustomization, metav1.UpdateOptions{})
	require.NoError(t, err)
	committer := gitops.NewCommitter(func(string) (gitops.Remote, error) { return remote, nil }, "github-app", func(context.Context) (*gitops.GitHubUserAccessToken, error) {
		return &gitops.GitHubUserAccessToken{Login: "jane", Token: "ghu_test"}, nil
	}, dyn, "flux-giantswarm")

	_, err = committer.CredentialTarget(ctx, namespace, name, []string{"wrong-key"})
	require.ErrorIs(t, err, apperr.ErrConflict)
	target, err := committer.CredentialTarget(ctx, namespace, name, []string{"authorization"})
	require.NoError(t, err)
	require.Equal(t, recipients, target.Recipients)

	result, err := committer.ReplaceCredential(ctx, target, name, "operation-one", replacement)
	require.NoError(t, err)
	require.NotEmpty(t, result.PullRequest)
	require.Equal(t, []gitops.File{{Path: secretPath, Action: "modified"}}, result.Files)

	retried, err := committer.ReplaceCredential(ctx, target, name, "operation-one", replacement)
	require.NoError(t, err)
	require.Equal(t, result.PullRequest, retried.PullRequest)
	require.Len(t, remote.PullRequests(), 1)
	require.Equal(t, replacement, remote.Files(labGitops, result.Branch)[secretPath])
	require.Equal(t, initial, remote.Files(labGitops, "main")[secretPath])

	require.NoError(t, remote.Commit(ctx, labGitops, "main", "advance base", map[string][]byte{"README.md": []byte("changed")}))
	_, err = committer.ReplaceCredential(ctx, target, name, "operation-two", replacement)
	require.ErrorIs(t, err, apperr.ErrConflict)
}
