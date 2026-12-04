package gitops_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/gitops"
)

// The repository of the tests: the Kustomization flux-system/flux applies
// ./platform of lab-gitops, and with it the namespace agent-platform.
const (
	namespace       = "agent-platform"
	parentFile      = "platform/kustomization.yaml"
	directoryFile   = "platform/connector-manager/kustomization.yaml"
	existingFile    = "platform/connector-manager/agent-platform.existing.yaml"
	existingContent = "apiVersion: muster.giantswarm.io/v1alpha1\nkind: MCPServer\nmetadata:\n  name: existing\n  namespace: agent-platform\nspec:\n  type: streamable-http\n  url: https://existing.example.com/mcp\n"
)

var labGitops = forge.Repository{Owner: "giantswarm", Name: "lab-gitops"}

// TestCommitKeepsAParentThatListsTheDirectoryUnderBases: a parent
// kustomization.yaml that lists connector-manager's directory under the
// deprecated bases key lists it for Kustomize, so a write that keeps a file
// there leaves the parent as it is. A second entry under resources would make
// Kustomize refuse the whole target path.
func TestCommitKeepsAParentThatListsTheDirectoryUnderBases(t *testing.T) {
	parent := []byte("bases:\n  - connector-manager\n")
	remote := seededRemote(map[string][]byte{
		parentFile:    parent,
		directoryFile: []byte("resources:\n  - agent-platform.existing.yaml\n"),
		existingFile:  []byte(existingContent),
	})
	committer := newCommitter(t, func(string) (gitops.Remote, error) { return gitops.FakeRemote{Remote: remote}, nil })

	res, err := committer.Commit(t.Context(), gitops.Request{
		Namespace: namespace, Write: mcpServer("docs"),
		Verb: "create", Summary: "Create connector agent-platform/docs", Tool: "create_connector",
	})
	require.NoError(t, err)
	require.NotEmpty(t, res.PullRequest)
	for _, f := range res.Files {
		assert.NotEqual(t, parentFile, f.Path, "the parent is planned as %s", f.Action)
	}
	prs := remote.PullRequests()
	require.Len(t, prs, 1)
	head := remote.Files(labGitops, prs[0].Head)
	assert.Equal(t, string(parent), string(head[parentFile]), "the parent on the pull request's head")

	t.Run("kustomize builds the pull request's head with each connector once", func(t *testing.T) {
		assert.Equal(t, []string{"docs", "existing"}, kustomizeBuild(t, head, "platform"))
	})
}

// TestCommitListsTheDirectoryInAParentKustomizationYml: Kustomize reads a
// parent kustomization.yml as it reads a kustomization.yaml, so a create
// lists connector-manager's directory in it and writes no second
// kustomization file next to it (giantswarm/connector-manager#2, item 3).
func TestCommitListsTheDirectoryInAParentKustomizationYml(t *testing.T) {
	const parentYml = "platform/kustomization.yml"
	remote := seededRemote(map[string][]byte{
		parentYml:             []byte("resources:\n  - other.yaml\n"),
		"platform/other.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: other\n  namespace: agent-platform\n"),
	})
	committer := newCommitter(t, func(string) (gitops.Remote, error) { return gitops.FakeRemote{Remote: remote}, nil })

	res, err := committer.Commit(t.Context(), gitops.Request{
		Namespace: namespace, Write: mcpServer("docs"),
		Verb: "create", Summary: "Create connector agent-platform/docs", Tool: "create_connector",
	})
	require.NoError(t, err)
	require.NotEmpty(t, res.PullRequest)
	prs := remote.PullRequests()
	require.Len(t, prs, 1)
	head := remote.Files(labGitops, prs[0].Head)
	assert.NotContains(t, head, parentFile, "no kustomization.yaml next to the parent's kustomization.yml")
	var parent struct {
		Resources []string `json:"resources"`
	}
	require.NoError(t, sigsyaml.Unmarshal(head[parentYml], &parent))
	assert.Equal(t, []string{"other.yaml", "connector-manager"}, parent.Resources)

	t.Run("kustomize builds the pull request's head with the new connector", func(t *testing.T) {
		assert.Equal(t, []string{"docs", "other"}, kustomizeBuild(t, head, "platform"))
	})
}

// TestCommitOfARemovalWhoseFileWentBeforeThePlanChangesNothing: a delete in
// mode commit whose file leaves the base between the check that it is there
// and the plan answers no file and opens no pull request.
func TestCommitOfARemovalWhoseFileWentBeforeThePlanChangesNothing(t *testing.T) {
	remote := seededRemote(map[string][]byte{
		parentFile:    []byte("resources:\n  - connector-manager\n"),
		directoryFile: []byte("resources:\n  - agent-platform.existing.yaml\n"),
		existingFile:  []byte(existingContent),
	})
	vanishing := &vanishingFile{FakeRemote: gitops.FakeRemote{Remote: remote}, path: existingFile}
	committer := newCommitter(t, func(string) (gitops.Remote, error) { return vanishing, nil })

	res, err := committer.Commit(t.Context(), gitops.Request{
		Namespace: namespace, Remove: mcpServer("existing"),
		Verb: "delete", Summary: "Delete connector agent-platform/existing", Tool: "delete_connector",
	})
	require.NoError(t, err, "the check found the file")
	assert.Empty(t, res.Files)
	assert.Empty(t, res.PullRequest)
	assert.Empty(t, remote.PullRequests())
}

// TestCommitOfAFileAddedOnTheBaseMeanwhileIsAConflict: a create whose file
// lands on the base between the plan and the pull request is refused as a
// conflict to call again, and the file on the base stays as it is.
func TestCommitOfAFileAddedOnTheBaseMeanwhileIsAConflict(t *testing.T) {
	remote := seededRemote(map[string][]byte{
		parentFile:    []byte("resources:\n  - connector-manager\n"),
		directoryFile: []byte("resources:\n  - agent-platform.existing.yaml\n"),
		existingFile:  []byte(existingContent),
	})
	docsFile := "platform/connector-manager/agent-platform.docs.yaml"
	meanwhile := []byte("added by another writer\n")
	racing := &addedMeanwhile{FakeRemote: gitops.FakeRemote{Remote: remote}, path: docsFile, content: meanwhile}
	committer := newCommitter(t, func(string) (gitops.Remote, error) { return racing, nil })

	_, err := committer.Commit(t.Context(), gitops.Request{
		Namespace: namespace, Write: mcpServer("docs"),
		Verb: "create", Summary: "Create connector agent-platform/docs", Tool: "create_connector",
	})
	require.ErrorIs(t, err, apperr.ErrConflict)
	assert.Contains(t, err.Error(), docsFile)
	assert.Contains(t, err.Error(), "the file was added on the base meanwhile")
	assert.Contains(t, err.Error(), "call again")
	assert.Empty(t, remote.PullRequests())
	assert.Equal(t, string(meanwhile), string(remote.Files(labGitops, "main")[docsFile]))
}

// TestCommitIntoADirectoryWithTwoKustomizationFilesIsAConflict: Kustomize
// refuses a directory with two kustomization files, so a commit there is
// refused as a conflict that names the directory and the files, on its dry
// run too, and opens no pull request.
func TestCommitIntoADirectoryWithTwoKustomizationFilesIsAConflict(t *testing.T) {
	remote := seededRemote(map[string][]byte{
		parentFile:                   []byte("resources:\n  - connector-manager\n"),
		"platform/kustomization.yml": []byte("resources:\n  - connector-manager\n"),
		directoryFile:                []byte("resources:\n  - agent-platform.existing.yaml\n"),
		existingFile:                 []byte(existingContent),
	})
	committer := newCommitter(t, func(string) (gitops.Remote, error) { return gitops.FakeRemote{Remote: remote}, nil })

	for _, dryRun := range []bool{true, false} {
		_, err := committer.Commit(t.Context(), gitops.Request{
			Namespace: namespace, Write: mcpServer("docs"), DryRun: dryRun,
			Verb: "create", Summary: "Create connector agent-platform/docs", Tool: "create_connector",
		})
		require.ErrorIs(t, err, apperr.ErrConflict, "dry run %v", dryRun)
		for _, want := range []string{`directory "platform"`, parentFile, "platform/kustomization.yml", "keep one kustomization file there"} {
			assert.Contains(t, err.Error(), want, "dry run %v", dryRun)
		}
	}
	assert.Empty(t, remote.PullRequests())
}

// addedMeanwhile is a remote on whose base a file lands at path when the
// base's head is first read: after the plan, before the pull request.
type addedMeanwhile struct {
	gitops.FakeRemote
	path    string
	content []byte
	landed  bool
}

func (a *addedMeanwhile) Head(ctx context.Context, repo forge.Repository, branch string) (string, error) {
	if !a.landed {
		a.landed = true
		if err := a.Commit(ctx, repo, branch, "add "+a.path, map[string][]byte{a.path: a.content}); err != nil {
			return "", err
		}
	}
	return a.FakeRemote.Head(ctx, repo, branch)
}

// vanishingFile is a remote whose file at path is read once, then is gone: a
// commit removed it from the base between two reads.
type vanishingFile struct {
	gitops.FakeRemote
	path  string
	reads int
}

func (v *vanishingFile) ReadFile(ctx context.Context, repo forge.Repository, ref, path string) ([]byte, error) {
	if path == v.path {
		v.reads++
		if v.reads > 1 {
			return nil, forge.ErrFileNotFound
		}
	}
	return v.FakeRemote.ReadFile(ctx, repo, ref, path)
}

func seededRemote(files map[string][]byte) *forgetest.Remote {
	remote := forgetest.NewRemote()
	remote.AddBranch(labGitops, "main", files)
	return remote
}

// newCommitter is a Committer on the cluster objects that make flux-system/flux
// the Kustomization that applies the namespace from lab-gitops.
func newCommitter(t *testing.T, remote gitops.RemoteFor) *gitops.Committer {
	t.Helper()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gitops.NamespaceGVR:     "NamespaceList",
		gitops.KustomizationGVR: "KustomizationList",
		gitops.GitRepositoryGVR: "GitRepositoryList",
	},
		object(gitops.NamespaceGVR, "Namespace", "", namespace, map[string]any{
			"metadata": map[string]any{"labels": map[string]any{gitops.LabelKustomizeName: "flux", gitops.LabelKustomizeNamespace: "flux-system"}},
		}),
		object(gitops.KustomizationGVR, gitops.KindKustomization, "flux-system", "flux", map[string]any{
			"spec": map[string]any{"path": "./platform", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "lab-gitops"}},
			"status": map[string]any{"inventory": map[string]any{"entries": []any{
				map[string]any{"id": "_" + namespace + "__Namespace", "v": "v1"},
			}}},
		}),
		object(gitops.GitRepositoryGVR, "GitRepository", "flux-system", "lab-gitops", map[string]any{
			"spec": map[string]any{"url": "https://github.com/giantswarm/lab-gitops", "ref": map[string]any{"branch": "main"}},
		}),
	)
	return gitops.NewCommitter(remote, "github-app", func(context.Context) (*gitops.GitHubUserAccessToken, error) {
		return &gitops.GitHubUserAccessToken{Login: "jane", Token: "ghu_test"}, nil
	}, dyn)
}

func object(gvr schema.GroupVersionResource, kind, ns, name string, content map[string]any) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: content}
	obj.SetGroupVersionKind(gvr.GroupVersion().WithKind(kind))
	obj.SetNamespace(ns)
	obj.SetName(name)
	return obj
}

func mcpServer(name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"type": "streamable-http", "url": "https://" + name + ".example.com/mcp"}}}
	obj.SetAPIVersion("muster.giantswarm.io/v1alpha1")
	obj.SetKind("MCPServer")
	obj.SetNamespace(namespace)
	obj.SetName(name)
	return obj
}

// kustomizeBuild is the sorted names of the objects the kustomize CLI builds
// from dir of tree; the test is skipped where the CLI is not on PATH.
func kustomizeBuild(t *testing.T, tree map[string][]byte, dir string) []string {
	t.Helper()
	if _, err := exec.LookPath("kustomize"); err != nil {
		t.Skip("kustomize is not on PATH")
	}
	root := t.TempDir()
	for p, content := range tree {
		file := filepath.Join(root, filepath.FromSlash(p))
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
		require.NoError(t, os.WriteFile(file, content, 0o600))
	}
	// #nosec G204 -- the kustomize CLI builds the test's own temporary directory.
	out, err := exec.CommandContext(t.Context(), "kustomize", "build", filepath.Join(root, dir)).Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		t.Fatalf("kustomize build: %v\n%s", err, exit.Stderr)
	}
	require.NoError(t, err)
	var names []string
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		var obj unstructured.Unstructured
		err := decoder.Decode(&obj.Object)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		names = append(names, obj.GetName())
	}
	slices.Sort(names)
	return names
}
