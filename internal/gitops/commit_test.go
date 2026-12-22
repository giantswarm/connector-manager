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
	"strings"
	"testing"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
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
	committer := newCommitter(t, func(string) (gitops.Remote, error) { return remote, nil })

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
	committer := newCommitter(t, func(string) (gitops.Remote, error) { return remote, nil })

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
	vanishing := &vanishingFile{Remote: remote, path: existingFile}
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
	racing := &addedMeanwhile{Remote: remote, path: docsFile, content: meanwhile}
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
	committer := newCommitter(t, func(string) (gitops.Remote, error) { return remote, nil })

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
	*forgetest.Remote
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
	return a.Remote.Head(ctx, repo, branch)
}

// vanishingFile is a remote whose file at path is read once, then is gone: a
// commit removed it from the base between two reads.
type vanishingFile struct {
	*forgetest.Remote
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
	return v.Remote.ReadFile(ctx, repo, ref, path)
}

func seededRemote(files map[string][]byte) *forgetest.Remote {
	remote := forgetest.NewRemote()
	remote.AddBranch(labGitops, "main", files)
	return remote
}

// TestCommitToARepositoryTheAppDoesNotReachIsRefused: GitHub answers 404 for
// a repository the person's App grant cannot read, so the commit is refused
// as a conflict, naming the repository and the App to install,
// before any pull request is opened.
func TestCommitToARepositoryTheAppDoesNotReachIsRefused(t *testing.T) {
	remote := seededRemote(map[string][]byte{parentFile: []byte("resources:\n  - connector-manager\n")})
	remote.UnreadableRepositories = []forge.Repository{labGitops}
	committer := newCommitter(t, func(string) (gitops.Remote, error) { return remote, nil })

	_, err := committer.Commit(t.Context(), gitops.Request{
		Namespace: namespace, Write: mcpServer("docs"),
		Verb: "create", Summary: "Create connector agent-platform/docs", Tool: "create_connector",
	})
	require.ErrorIs(t, err, apperr.ErrConflict)
	assert.Contains(t, err.Error(), "the GitHub App you granted in muster as github-app does not reach giantswarm/lab-gitops")
	assert.Empty(t, remote.PullRequests())
}

// TestACommitWithoutAGitHubTokenNamesTheGrant: the person grants the App; a
// new access token of theirs would change nothing.
func TestACommitWithoutAGitHubTokenNamesTheGrant(t *testing.T) {
	remote := seededRemote(map[string][]byte{parentFile: []byte("resources: []\n")})
	committer := gitops.NewCommitter(func(string) (gitops.Remote, error) { return remote, nil }, "github-app",
		func(context.Context) (*gitops.GitHubUserAccessToken, error) { return nil, nil }, fluxCluster(nil))
	req := gitops.Request{
		Namespace: namespace, Write: mcpServer("docs"),
		Verb: "create", Summary: "Create connector agent-platform/docs", Tool: "create_connector",
	}

	_, commit := committer.Commit(t.Context(), req)
	_, recipients := committer.Recipients(t.Context(), req, "docs-credential")
	_, target := committer.CredentialTarget(t.Context(), namespace, "docs-credential", []string{"authorization"})
	for name, err := range map[string]error{"commit": commit, "recipients": recipients, "credential target": target} {
		var grant *gitops.GrantRequiredError
		require.ErrorAs(t, err, &grant, name)
		assert.Equal(t, "github-app", grant.App, name)
		require.NotErrorIs(t, err, apperr.ErrInvalidToken, name)
	}
}

// TestCommitIntoAKustomizationThatSubstitutesFromConfigMapsOrSecretsIsRefused:
// Flux fills each ${...} in the files of a Kustomization with
// spec.postBuild.substituteFrom from ConfigMaps or Secrets that the person may
// not read, and muster sends the result to the connector's server. So a write
// of a new connector, or of one that Kustomization applies, is refused on its
// dry run, its commit and its credential's recipients, before GitHub is
// reached, for the person's user too (giantswarm/connector-manager#22, item
// 3).
func TestCommitIntoAKustomizationThatSubstitutesFromConfigMapsOrSecretsIsRefused(t *testing.T) {
	for name, substituteFrom := range map[string]any{
		"a list": []any{map[string]any{"kind": "Secret", "name": "cluster-values"}},
	} {
		dyn := fluxCluster(map[string]any{"substituteFrom": substituteFrom})
		for _, row := range []struct {
			connector string
			req       gitops.Request
			// modeApply: mode apply writes a new connector; it refuses one
			// that a Kustomization applies, so the answer does not offer it.
			modeApply bool
		}{
			{"new", gitops.Request{Namespace: namespace, Write: mcpServer("docs"), Verb: "create", Summary: "Create connector agent-platform/docs", Tool: "create_connector"}, true},
			{"existing", gitops.Request{Namespace: namespace, Write: mcpServer("existing"), Applied: appliedExisting(t, dyn), Verb: "update", Summary: "Update connector agent-platform/existing", Tool: "update_connector"}, false},
		} {
			t.Run(name+"/"+row.connector, func(t *testing.T) {
				committer := offlineCommitter(t, dyn)
				var errs []error
				for _, dryRun := range []bool{true, false} {
					req := row.req
					req.DryRun = dryRun
					_, err := committer.Commit(t.Context(), req)
					errs = append(errs, err)
				}
				_, err := committer.Recipients(t.Context(), row.req, "docs-credential")
				errs = append(errs, err)
				for i, err := range errs {
					require.ErrorIs(t, err, apperr.ErrInvalid, "call %d", i)
					for _, want := range []string{"Kustomization flux-system/flux", "spec.postBuild.substituteFrom", "ConfigMaps or Secrets", "nothing was written"} {
						assert.Contains(t, err.Error(), want, "call %d", i)
					}
					if row.modeApply {
						assert.Contains(t, err.Error(), "mode apply", "call %d", i)
					} else {
						assert.NotContains(t, err.Error(), "mode apply", "call %d", i)
					}
				}
			})
		}
	}
}

// TestCommitIntoAKustomizationWhoseSubstituteFromIsNoListFails: the
// Kustomization does not decode, so the write fails before GitHub is reached.
func TestCommitIntoAKustomizationWhoseSubstituteFromIsNoListFails(t *testing.T) {
	dyn := fluxCluster(map[string]any{"substituteFrom": map[string]any{"kind": "Secret", "name": "cluster-values"}})
	const want = "decode Kustomization flux-system/flux"
	for _, dryRun := range []bool{true, false} {
		_, err := offlineCommitter(t, dyn).Commit(t.Context(), gitops.Request{
			Namespace: namespace, Write: mcpServer("docs"), DryRun: dryRun,
			Verb: "create", Summary: "Create connector agent-platform/docs", Tool: "create_connector",
		})
		require.ErrorContains(t, err, want)
	}

	stored := mcpServer("existing")
	stored.SetLabels(map[string]string{gitops.LabelKustomizeName: "flux", gitops.LabelKustomizeNamespace: "flux-system"})
	_, err := gitops.Applying(t.Context(), dyn, stored)
	require.ErrorContains(t, err, want)
}

// TestCommitIntoAKustomizationThatSubstitutesNothingFromConfigMapsOrSecretsOpensThePullRequest:
// inline spec.postBuild.substitute values are the Kustomization's own, and an
// empty substituteFrom reads nothing, so a create where they apply is not
// refused.
func TestCommitIntoAKustomizationThatSubstitutesNothingFromConfigMapsOrSecretsOpensThePullRequest(t *testing.T) {
	for name, postBuild := range map[string]map[string]any{
		"inline substitute":       {"substitute": map[string]any{"cluster": "lab"}},
		"an empty substituteFrom": {"substitute": map[string]any{"cluster": "lab"}, "substituteFrom": []any{}},
	} {
		t.Run(name, func(t *testing.T) {
			remote := seededRemote(map[string][]byte{
				parentFile:    []byte("resources:\n  - connector-manager\n"),
				directoryFile: []byte("resources:\n  - agent-platform.existing.yaml\n"),
				existingFile:  []byte(existingContent),
			})
			committer := committerOn(fluxCluster(postBuild), func(string) (gitops.Remote, error) { return remote, nil })

			res, err := committer.Commit(t.Context(), gitops.Request{
				Namespace: namespace, Write: mcpServer("docs"),
				Verb: "create", Summary: "Create connector agent-platform/docs", Tool: "create_connector",
			})
			require.NoError(t, err)
			assert.NotEmpty(t, res.PullRequest)
		})
	}
}

// TestCommitOfARemovalFromAKustomizationThatSubstitutesFromOpensThePullRequest:
// a removal writes no text of the person into git, and a refusal would keep
// the connector there, so a delete in mode commit is not refused.
func TestCommitOfARemovalFromAKustomizationThatSubstitutesFromOpensThePullRequest(t *testing.T) {
	remote := seededRemote(map[string][]byte{
		parentFile:    []byte("resources:\n  - connector-manager\n"),
		directoryFile: []byte("resources:\n  - agent-platform.existing.yaml\n"),
		existingFile:  []byte(existingContent),
	})
	dyn := fluxCluster(map[string]any{"substituteFrom": []any{map[string]any{"kind": "Secret", "name": "cluster-values"}}})
	committer := committerOn(dyn, func(string) (gitops.Remote, error) { return remote, nil })

	res, err := committer.Commit(t.Context(), gitops.Request{
		Namespace: namespace, Remove: mcpServer("existing"), Applied: appliedExisting(t, dyn),
		Verb: "delete", Summary: "Delete connector agent-platform/existing", Tool: "delete_connector",
	})
	require.NoError(t, err)
	require.NotEmpty(t, res.PullRequest)
	prs := remote.PullRequests()
	require.Len(t, prs, 1)
	assert.NotContains(t, remote.Files(labGitops, prs[0].Head), existingFile)
}

// TestCommitFromAGitRepositoryThatFluxChecksOutAtACommitOrATagIsRefused: Flux
// checks a GitRepository out at spec.ref.commit or spec.ref.tag before
// spec.ref.branch, so a merge into the branch would not change what Flux
// applies. A write of a new connector, or of one the Kustomization applies, is
// refused as a source that gives no commit target, naming the field Flux checks
// out, before GitHub is reached (giantswarm/connector-manager#2, item 2).
func TestCommitFromAGitRepositoryThatFluxChecksOutAtACommitOrATagIsRefused(t *testing.T) {
	for name, pinned := range map[string]struct {
		ref   map[string]any
		field string
	}{
		"a branch and a commit": {map[string]any{"branch": "main", "commit": "0123456789abcdef0123456789abcdef01234567"}, "spec.ref.commit"},
		"a branch and a tag":    {map[string]any{"branch": "main", "tag": "v1.0.0"}, "spec.ref.tag"},
	} {
		dyn := fluxClusterAt(pinned.ref, nil)
		for _, row := range []struct {
			connector string
			req       gitops.Request
		}{
			{"new", gitops.Request{Namespace: namespace, Write: mcpServer("docs"), Verb: "create", Summary: "Create connector agent-platform/docs", Tool: "create_connector"}},
			{"existing", gitops.Request{Namespace: namespace, Write: mcpServer("existing"), Applied: appliedExisting(t, dyn), Verb: "update", Summary: "Update connector agent-platform/existing", Tool: "update_connector"}},
		} {
			t.Run(name+"/"+row.connector, func(t *testing.T) {
				_, err := offlineCommitter(t, dyn).Commit(t.Context(), row.req)
				require.ErrorIs(t, err, apperr.ErrInvalid)
				assert.Contains(t, err.Error(), "no commit target")
				assert.Contains(t, err.Error(), "gitrepository flux-system/lab-gitops checks out "+pinned.field)
			})
		}
	}
}

// TestCommitToAGitRepositoryWhoseRefNameIsABranchOpensThePullRequestOnThatBranch:
// Flux checks out a spec.ref.name refs/heads/<branch> as that branch, so the
// pull request goes to it.
func TestCommitToAGitRepositoryWhoseRefNameIsABranchOpensThePullRequestOnThatBranch(t *testing.T) {
	remote := seededRemote(map[string][]byte{
		parentFile:    []byte("resources:\n  - connector-manager\n"),
		directoryFile: []byte("resources:\n  - agent-platform.existing.yaml\n"),
		existingFile:  []byte(existingContent),
	})
	dyn := fluxClusterAt(map[string]any{"name": "refs/heads/main"}, nil)
	committer := committerOn(dyn, func(string) (gitops.Remote, error) { return remote, nil })

	res, err := committer.Commit(t.Context(), gitops.Request{
		Namespace: namespace, Write: mcpServer("docs"),
		Verb: "create", Summary: "Create connector agent-platform/docs", Tool: "create_connector",
	})
	require.NoError(t, err)
	assert.Equal(t, "main", res.Base)
	prs := remote.PullRequests()
	require.Len(t, prs, 1)
	assert.Equal(t, "main", prs[0].Base)
}

// movedURL is existingContent as the base holds it after a change of its URL.
var movedURL = []byte(strings.Replace(existingContent, "existing.example.com", "moved.example.com", 1))

// TestCommitOfAChangeStartsAtTheCommitInGitRead: a change of the connector
// that InGit read starts its pull request at the commit InGit read the file
// at, so a change the base gets while the pull request is written is a
// conflict in the pull request, never reverted by it.
func TestCommitOfAChangeStartsAtTheCommitInGitRead(t *testing.T) {
	remote := seededRemote(map[string][]byte{
		parentFile:    []byte("resources:\n  - connector-manager\n"),
		directoryFile: []byte("resources:\n  - agent-platform.existing.yaml\n"),
		// A first document that holds only a comment.
		existingFile: []byte("# kept by hand\n---\n" + existingContent),
	})
	dyn := fluxCluster(nil)
	racing := &changedAtBranch{Remote: remote, path: existingFile, content: movedURL}
	committer := committerOn(dyn, func(string) (gitops.Remote, error) { return racing, nil })
	req := suspendExisting(t, dyn)

	inGit, revision, err := committer.InGit(t.Context(), req)
	require.NoError(t, err)
	require.NotNil(t, inGit)
	assert.Equal(t, "https://existing.example.com/mcp", inGit.Object["spec"].(map[string]any)["url"])

	inGit.Object["spec"].(map[string]any)["suspended"] = true
	req.Write, req.Revision = inGit, revision
	res, err := committer.Commit(t.Context(), req)
	require.NoError(t, err)
	require.NotEmpty(t, res.PullRequest)
	require.True(t, racing.landed, "the base moved while the pull request was written")
	prs := remote.PullRequests()
	require.Len(t, prs, 1)
	commits := remote.Commits(labGitops, prs[0].Head)
	require.NotEmpty(t, commits)
	assert.Equal(t, revision, commits[len(commits)-1].Parent, "the pull request starts at the commit InGit read")
}

// TestCommitOfAChangeAfterTheBaseMovedIsAConflict: a change planned at the
// commit InGit read is refused once the base moved on, also when another call
// cut the pull request's branch from the later commit, and that branch keeps
// the base's change.
func TestCommitOfAChangeAfterTheBaseMovedIsAConflict(t *testing.T) {
	remote := seededRemote(map[string][]byte{
		parentFile:    []byte("resources:\n  - connector-manager\n"),
		directoryFile: []byte("resources:\n  - agent-platform.existing.yaml\n"),
		existingFile:  []byte(existingContent),
	})
	dyn := fluxCluster(nil)
	committer := committerOn(dyn, func(string) (gitops.Remote, error) { return remote, nil })
	suspend := func(req gitops.Request) gitops.Request {
		t.Helper()
		inGit, revision, err := committer.InGit(t.Context(), req)
		require.NoError(t, err)
		require.NotNil(t, inGit)
		inGit.Object["spec"].(map[string]any)["suspended"] = true
		req.Write, req.Revision = inGit, revision
		return req
	}

	first := suspend(suspendExisting(t, dyn))
	require.NoError(t, remote.Commit(t.Context(), labGitops, "main", "move the URL", map[string][]byte{existingFile: movedURL}))
	_, err := committer.Commit(t.Context(), suspend(suspendExisting(t, dyn)))
	require.NoError(t, err, "a call that read the moved base")
	prs := remote.PullRequests()
	require.Len(t, prs, 1)

	_, err = committer.Commit(t.Context(), first)
	require.ErrorIs(t, err, apperr.ErrConflict)
	assert.Contains(t, err.Error(), "call again")
	assert.Contains(t, string(remote.Files(labGitops, prs[0].Head)[existingFile]), "https://moved.example.com/mcp", "the branch keeps the base's change")
}

// suspendExisting is a suspension of the connector existing, which
// flux-system/flux of dyn applies.
func suspendExisting(t *testing.T, dyn dynamic.Interface) gitops.Request {
	t.Helper()
	return gitops.Request{
		Namespace: namespace, Write: mcpServer("existing"), Applied: appliedExisting(t, dyn),
		Verb: "suspend", Summary: "Suspend connector agent-platform/existing", Tool: "suspend_connector",
	}
}

// changedAtBranch is a remote whose base gets content at path when the pull
// request's branch is created: after every read of the plan.
type changedAtBranch struct {
	*forgetest.Remote
	path    string
	content []byte
	landed  bool
}

func (c *changedAtBranch) CreateBranch(ctx context.Context, repo forge.Repository, branch, base string) error {
	if !c.landed {
		c.landed = true
		if err := c.Commit(ctx, repo, "main", "change "+c.path, map[string][]byte{c.path: c.content}); err != nil {
			return err
		}
	}
	return c.Remote.CreateBranch(ctx, repo, branch, base)
}

// newCommitter is a Committer on the cluster objects that make flux-system/flux
// the Kustomization that applies the namespace from lab-gitops.
func newCommitter(t *testing.T, remote gitops.RemoteFor) *gitops.Committer {
	t.Helper()
	return committerOn(fluxCluster(nil), remote)
}

// committerOn is a Committer whose Flux resolver reads dyn.
func committerOn(dyn dynamic.Interface, remote gitops.RemoteFor) *gitops.Committer {
	return gitops.NewCommitter(remote, "github-app", func(context.Context) (*gitops.GitHubUserAccessToken, error) {
		return &gitops.GitHubUserAccessToken{Login: "jane", Token: "ghu_test"}, nil
	}, dyn)
}

// offlineCommitter is a Committer on dyn that fails the test when it reaches
// GitHub: the person's GitHub user (GET /user) or the repository.
func offlineCommitter(t *testing.T, dyn dynamic.Interface) *gitops.Committer {
	t.Helper()
	reached := errors.New("GitHub was reached")
	return gitops.NewCommitter(func(string) (gitops.Remote, error) {
		t.Error(reached)
		return nil, reached
	}, "github-app", func(context.Context) (*gitops.GitHubUserAccessToken, error) {
		t.Error(reached)
		return nil, reached
	}, dyn)
}

// fluxCluster is the cluster on which the Kustomization flux-system/flux
// applies the namespace and its connector existing from ./platform of
// lab-gitops, on its branch main; postBuild, when not nil, is its
// spec.postBuild.
func fluxCluster(postBuild map[string]any) dynamic.Interface {
	return fluxClusterAt(map[string]any{"branch": "main"}, postBuild)
}

// fluxClusterAt is fluxCluster whose GitRepository lab-gitops has ref as its
// spec.ref.
func fluxClusterAt(ref, postBuild map[string]any) dynamic.Interface {
	spec := map[string]any{"path": "./platform", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "lab-gitops"}}
	if postBuild != nil {
		spec["postBuild"] = postBuild
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gitops.NamespaceGVR:     "NamespaceList",
		gitops.KustomizationGVR: "KustomizationList",
		gitops.GitRepositoryGVR: "GitRepositoryList",
	},
		object(gitops.NamespaceGVR, "Namespace", "", namespace, map[string]any{
			"metadata": map[string]any{"labels": map[string]any{gitops.LabelKustomizeName: "flux", gitops.LabelKustomizeNamespace: "flux-system"}},
		}),
		object(gitops.KustomizationGVR, gitops.KindKustomization, "flux-system", "flux", map[string]any{
			"spec": spec,
			"status": map[string]any{"inventory": map[string]any{"entries": []any{
				map[string]any{"id": "_" + namespace + "__Namespace", "v": "v1"},
				map[string]any{"id": namespace + "_existing_muster.giantswarm.io_MCPServer", "v": "v1alpha1"},
			}}},
		}),
		object(gitops.GitRepositoryGVR, "GitRepository", "flux-system", "lab-gitops", map[string]any{
			"spec": map[string]any{"url": "https://github.com/giantswarm/lab-gitops", "ref": ref},
		}),
	)
}

// appliedExisting is who applies the connector existing of fluxCluster dyn:
// flux-system/flux, which lists it.
func appliedExisting(t *testing.T, dyn dynamic.Interface) gitops.Applied {
	t.Helper()
	stored := mcpServer("existing")
	stored.SetLabels(map[string]string{gitops.LabelKustomizeName: "flux", gitops.LabelKustomizeNamespace: "flux-system"})
	applied, err := gitops.Applying(t.Context(), dyn, stored)
	require.NoError(t, err)
	require.NotNil(t, applied.Owner)
	return applied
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

// organizationCluster is the cluster on which agent-platform-operator created
// the namespace agents-acme, without Flux labels, and the Kustomization
// flux-giantswarm/agents-acme that applies ./orgs/acme of lab-gitops into it;
// tenant/acme, outside the Flux namespace, also sets spec.targetNamespace
// agents-acme.
func organizationCluster() dynamic.Interface {
	into := func(ns, name, path string) *unstructured.Unstructured {
		return object(gitops.KustomizationGVR, gitops.KindKustomization, ns, name, map[string]any{
			"spec": map[string]any{"path": path, "prune": true, "targetNamespace": "agents-acme",
				"sourceRef": map[string]any{"kind": "GitRepository", "name": "lab-gitops"}},
			"status": map[string]any{"inventory": map[string]any{"entries": []any{}}},
		})
	}
	repository := func(ns string) *unstructured.Unstructured {
		return object(gitops.GitRepositoryGVR, "GitRepository", ns, "lab-gitops", map[string]any{
			"spec": map[string]any{"url": "https://github.com/giantswarm/lab-gitops", "ref": map[string]any{"branch": "main"}},
		})
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gitops.NamespaceGVR:     "NamespaceList",
		gitops.KustomizationGVR: "KustomizationList",
		gitops.GitRepositoryGVR: "GitRepositoryList",
	},
		object(gitops.NamespaceGVR, "Namespace", "", "agents-acme", map[string]any{}),
		into("flux-giantswarm", "agents-acme", "./orgs/acme"), repository("flux-giantswarm"),
		into("tenant", "acme", "./tenant/acme"), repository("tenant"),
	)
}

// TestCommitIntoAnOrganizationNamespaceGoesWhereItsKustomizationAppliesIntoIt:
// an organization namespace carries no Flux labels; its connectors go to the
// directory of the Kustomization of the Flux namespace that applies into it
// (spec.targetNamespace). A Kustomization of another namespace does not count,
// and without the Flux namespace there is no target.
func TestCommitIntoAnOrganizationNamespaceGoesWhereItsKustomizationAppliesIntoIt(t *testing.T) {
	docs := mcpServer("docs")
	docs.SetNamespace("agents-acme")
	request := gitops.Request{Namespace: "agents-acme", Write: docs, Verb: "create", Summary: "Create connector agents-acme/docs", Tool: "create_connector"}

	remote := seededRemote(map[string][]byte{"orgs/acme/kustomization.yaml": []byte("resources: []\n")})
	committer := gitops.NewCommitter(func(string) (gitops.Remote, error) { return remote, nil }, "github-app", func(context.Context) (*gitops.GitHubUserAccessToken, error) {
		return &gitops.GitHubUserAccessToken{Login: "jane", Token: "ghu_test"}, nil
	}, organizationCluster(), "flux-giantswarm")
	res, err := committer.Commit(t.Context(), request)
	require.NoError(t, err)
	require.NotEmpty(t, res.PullRequest)
	pulls := remote.PullRequests()
	require.Len(t, pulls, 1)
	assert.Contains(t, remote.Files(labGitops, pulls[0].Head), "orgs/acme/connector-manager/agents-acme.docs.yaml")

	_, err = offlineCommitter(t, organizationCluster()).Commit(t.Context(), request)
	require.ErrorIs(t, err, apperr.ErrInvalid)
	assert.Contains(t, err.Error(), "use mode apply")
}
