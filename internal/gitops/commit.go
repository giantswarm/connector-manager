package gitops

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/layout"
	"github.com/giantswarm/gitops-commit/provenance"
	"github.com/giantswarm/gitops-commit/sopsenc"
	"github.com/giantswarm/gitops-commit/target"
	"github.com/giantswarm/gitops-commit/target/flux"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/connector"
)

// Directory is the directory connector-manager writes its files to, under the
// directory the Flux Kustomization builds from (gitops-commit's layout: its
// own kustomization.yaml, the parent's entry).
const Directory = "connector-manager"

// GrantRequiredError is a commit the person has not granted the GitHub App
// for: the call needs their grant of App, which muster keeps. The MCP answer
// names App so muster turns it into the App's sign-in.
type GrantRequiredError struct {
	// App is the provider App, by muster's name for it.
	App string
	// Reason says what the grant is for.
	Reason string
}

func (e *GrantRequiredError) Error() string { return e.Reason }

// GitHubUserAccessToken is a GitHub App user access token for one commit,
// obtained through muster's broker, with the login GET /user answered for it.
type GitHubUserAccessToken struct {
	Login string
	Token string
}

// GitHubUser fetches the person's GitHub App user access token for one
// commit.
type GitHubUser func(context.Context) (*GitHubUserAccessToken, error)

// RemoteFor builds the remote from the person's App user token.
type RemoteFor func(token string) (Remote, error)

// Committer lands a connector change in the repository Flux applies it, or
// its namespace, from, as one pull request opened as the person.
type Committer struct {
	remote   RemoteFor
	user     GitHubUser
	grantApp string
	// dyn is connector-manager's own client: gitops-commit's Flux resolver
	// reads namespaces, Kustomizations and GitRepositories with it, nothing
	// else.
	dyn dynamic.Interface
	// fluxNamespaces are the namespaces whose Kustomizations a namespace
	// without Flux labels is followed to by spec.targetNamespace
	// (flux.WithKustomizationNamespaces).
	fluxNamespaces []string
}

// NewCommitter builds a Committer. user fetches the person's user access
// token for each commit; app is muster's name for the provider App the grant
// is of, named in refusals. dyn is connector-manager's own client.
// fluxNamespaces hold the Kustomizations that apply into namespaces Flux does
// not create, such as agent-platform-operator's of the organization
// namespaces.
func NewCommitter(remote RemoteFor, app string, user GitHubUser, dyn dynamic.Interface, fluxNamespaces ...string) *Committer {
	return &Committer{remote: remote, grantApp: app, user: user, dyn: dyn, fluxNamespaces: fluxNamespaces}
}

// Result is the pull request a commit opened, or, on a dry run, would open.
type Result struct {
	Repository string `json:"repository"`
	Base       string `json:"base"`
	Directory  string `json:"directory"`
	// Kustomization is the Flux Kustomization (namespace/name) that applies
	// the files after the merge.
	Kustomization string `json:"kustomization"`
	Branch        string `json:"branch"`
	Files         []File `json:"files"`
	// PullRequest is the URL of the pull request opened as the person, empty
	// on a dry run and when the repository already carries the change.
	PullRequest string `json:"pullRequest,omitempty"`
	Number      int    `json:"number,omitempty"`
	// Author is the GitHub login the pull request is opened as.
	Author string `json:"author"`
	// LiveSteps are what the merge alone does not do on the installation.
	LiveSteps []string `json:"liveSteps,omitempty"`
}

// File is one file of a commit; Content is shown on a dry run.
type File struct {
	Path    string `json:"path"`
	Action  string `json:"action"`
	Content string `json:"content,omitempty"`
}

// Request is one commit: the connector written or removed, in Namespace,
// and who applies the stored connector from git now (Applying; the zero
// value for a new one). A connector nothing applies goes where its namespace
// comes from.
type Request struct {
	Namespace string
	Write     *unstructured.Unstructured
	Remove    *unstructured.Unstructured
	Applied   Applied
	// Verb makes the branch (connector-manager/<verb>-<namespace>-<name>)
	// and the title; Summary opens the body; Tool names the tool in it.
	Verb, Summary, Tool string
	DryRun              bool
	// Secrets are SOPS-encrypted v1 Secrets credential-api made, by Secret
	// name: each lands as given in its secret file of the directory
	// (layout.Encrypted), replacing the base's.
	Secrets map[string][]byte
	// Revision is the commit of the base branch that InGit read the
	// connector's file at, which Write changes: Commit reads and plans at it
	// (layout.AtRevision), refuses with ErrConflict when the base moved on
	// before the pull request is written, and the pull request's branch
	// starts there, so a change the base gets meanwhile is a conflict in the
	// pull request, never reverted by it. Empty: the base branch's head.
	Revision string
}

func (r Request) object() *unstructured.Unstructured {
	if r.Write != nil {
		return r.Write
	}
	return r.Remove
}

// owner is the Flux object that applies the stored connector, nil when none.
func (r Request) owner() *Owner { return r.Applied.Owner }

// location is where the commit goes.
type location struct {
	provenance.Location
	kustomization string
	prune         bool
	// targetNamespace is the Kustomization's spec.targetNamespace: empty, or
	// the connector's namespace (locate refuses another).
	targetNamespace string
}

func (l location) directory() layout.Directory {
	return layout.Directory{Location: l.Location, Name: Directory}
}

// file is the path of the file of req's connector in the directory. It is
// named after the namespace and the name: a Kustomization may apply
// connectors of several namespaces.
func (l location) file(req Request) string {
	return l.directory().ObjectFile(req.object().GetKind(), req.Namespace+"."+req.object().GetName())
}

// Commit plans the request against the base branch, at req.Revision when
// set, and opens the pull request as the person (or, on a dry run, answers
// what it would open). Every refusal is decided before anything is written;
// the target's, from the cluster alone, before GitHub is reached. The
// connector's namespace is req.Namespace: its file may leave it out
// (holding).
func (c *Committer) Commit(ctx context.Context, req Request) (*Result, error) {
	obj, namespace := req.object(), req.Namespace
	loc, remote, gh, err := c.reach(ctx, req)
	if err != nil {
		return nil, err
	}
	dir := loc.directory()
	file := loc.file(req)
	if _, err := c.inDirectory(ctx, remote, loc, req, cmp.Or(req.Revision, loc.Branch), file); err != nil {
		return nil, err
	}
	write := map[string][]byte{}
	var remove, encrypted []string
	if req.Write != nil {
		raw, err := sigsyaml.Marshal(req.Write.Object)
		if err != nil {
			return nil, fmt.Errorf("render connector %s: %w", obj.GetName(), err)
		}
		write[file] = raw
	} else {
		remove = append(remove, file)
	}
	for name, content := range req.Secrets {
		path := dir.ObjectFile("Secret", name)
		write[path] = content
		encrypted = append(encrypted, path)
	}
	var opts []layout.Option
	if len(encrypted) > 0 {
		opts = append(opts, layout.Encrypted(encrypted...), layout.ReplaceSecrets(encrypted...))
	}
	if req.Revision != "" {
		opts = append(opts, layout.AtRevision(req.Revision))
	}
	plan, err := layout.Build(ctx, remote, dir, write, remove, opts...)
	switch {
	case errors.Is(err, layout.ErrEncryptedFile):
		return nil, fmt.Errorf("%w: connector %s/%s: credential-api's encrypted Secret does not fit %s: %w; nothing was written", apperr.ErrConflict, namespace, obj.GetName(), loc.Repository, err)
	case errors.Is(err, layout.ErrNotSecret):
		// gitops-commit takes the connector's file for a secret file, where
		// only v1 Secrets may go.
		if req.owner() != nil {
			// Mode apply refuses a connector Flux applies, and it keeps its
			// name: the way out is a delete in mode commit (layout.Build
			// checks only the written files), then a create at a path that
			// is no secret file, or an edit of the file in git.
			return nil, fmt.Errorf(`%w: connector %s/%s goes to %s in %s, and gitops-commit takes that path for a secret file: its name holds "secret" or "credential" (from the connector's name or its namespace), or a path_regex of the repository's .sops.yaml matches it. Only v1 Secrets may be written to a secret file, so nothing is written and no pull request opens. %s applies the connector from git, so it keeps its name: delete it in mode commit (a delete is not refused), then create it again under a name and namespace without those words, at a path that no .sops.yaml rule matches; or edit %s in %s by hand`,
				apperr.ErrInvalid, namespace, obj.GetName(), file, loc.Repository, req.owner(), file, loc.Repository)
		}
		return nil, fmt.Errorf(`%w: connector %s/%s goes to %s in %s, and gitops-commit takes that path for a secret file: its name holds "secret" or "credential" (from the connector's name or its namespace), or a path_regex of the repository's .sops.yaml matches it. Only v1 Secrets may be written to a secret file, so nothing is written and no pull request opens: choose a connector or namespace name without those words, change the .sops.yaml rule so that it does not match the path, or use mode apply`,
			apperr.ErrInvalid, namespace, obj.GetName(), file, loc.Repository)
	case errors.Is(err, layout.ErrMultipleKustomizationFiles):
		// Kustomize refuses a directory with two kustomization files, and
		// gitops-commit cannot tell which one to edit. Its message names the
		// directory and the files.
		return nil, fmt.Errorf("%w: connector %s/%s: %w; keep one kustomization file there", apperr.ErrConflict, namespace, obj.GetName(), err)
	case err != nil:
		return nil, c.commitError(err)
	}
	branch := fmt.Sprintf("connector-manager/%s-%s-%s", req.Verb, namespace, obj.GetName())
	res := &Result{
		Repository: loc.Repository.String(), Base: loc.Branch, Directory: dir.Path(),
		Kustomization: loc.kustomization, Branch: branch, Author: gh.Login,
	}
	for _, f := range plan.Files {
		if f.Action == layout.Missing {
			// A removal of a file the base no longer carries changes
			// nothing: inDirectory read it, and it went before the plan.
			continue
		}
		shown := File{Path: f.Path, Action: string(f.Action)}
		if req.DryRun {
			shown.Content = string(f.Content)
			// The connector's file is shown with its header values hidden,
			// as get shows them.
			if f.Path == file && req.Write != nil && len(f.Content) > 0 {
				raw, err := sigsyaml.Marshal(connector.WithHeadersHidden(req.Write).Object)
				if err != nil {
					return nil, fmt.Errorf("render connector %s: %w", obj.GetName(), err)
				}
				shown.Content = string(raw)
			}
		}
		res.Files = append(res.Files, shown)
	}
	if req.Remove != nil && !loc.prune {
		res.LiveSteps = append(res.LiveSteps, fmt.Sprintf("Flux does not prune Kustomization %s (spec.prune false): after the merge the connector stays on the installation; delete it then with mode apply", loc.kustomization))
	}
	if req.DryRun || !plan.Changed() {
		return res, nil
	}
	if req.Revision != "" {
		// The pull request's branch may exist from an earlier call, cut from
		// a later head of the base: the files planned at Revision would
		// revert on it what the base changed since. While the base is still
		// at Revision, no branch holds a later commit of it.
		head, err := remote.Head(ctx, loc.Repository, loc.Branch)
		if err != nil {
			return nil, c.commitError(err)
		}
		if head != req.Revision {
			return nil, fmt.Errorf("%w: connector %s/%s: %s of %s moved from %s to %s since connector-manager read the connector's file; nothing was written: call again",
				apperr.ErrConflict, namespace, obj.GetName(), loc.Branch, loc.Repository, req.Revision, head)
		}
	}
	title := fmt.Sprintf("feat(connector-manager): %s connector %s/%s", req.Verb, namespace, obj.GetName())
	prs, err := forge.Open(ctx, remote, forge.Request{Branch: branch, Title: title, Body: body(req, gh.Login, res)}, []forge.Change{plan.Change()})
	switch {
	case errors.Is(err, forge.ErrFileExists):
		// A file the plan adds landed on the base after the plan read it;
		// forge.Open refuses it before it writes anything.
		return nil, fmt.Errorf("%w: connector %s/%s: the file was added on the base meanwhile (%w); call again", apperr.ErrConflict, namespace, obj.GetName(), err)
	case err != nil:
		return nil, c.commitError(err)
	}
	for _, pr := range prs {
		if pr.Repository.String() == res.Repository {
			res.PullRequest, res.Number = pr.URL, pr.Number
		}
	}
	return res, nil
}

// Recipients are the age recipients the repository's .sops.yaml names for
// the file of Secret secret beside the connector of req: those
// credential-api encrypts the Secret for.
func (c *Committer) Recipients(ctx context.Context, req Request, secret string) ([]string, error) {
	loc, err := c.locate(ctx, req)
	if err != nil {
		return nil, err
	}
	gh, err := c.user(ctx)
	if err != nil {
		return nil, err
	}
	if gh == nil || gh.Token == "" {
		return nil, c.grantMissing()
	}
	remote, err := c.remote(gh.Token)
	if err != nil {
		return nil, c.commitError(err)
	}
	path := loc.directory().ObjectFile("Secret", secret)
	config, err := remote.ReadFile(ctx, loc.Repository, loc.Branch, layout.SOPSConfigFile)
	switch {
	case errors.Is(err, forge.ErrFileNotFound) || (err == nil && config == nil):
		return nil, fmt.Errorf("%w: %s has no %s, so a credential cannot be committed there encrypted: use mode apply", apperr.ErrConflict, loc.Repository, layout.SOPSConfigFile)
	case err != nil:
		return nil, c.commitError(err)
	}
	encryptor, err := sopsenc.New(config)
	if err != nil {
		return nil, fmt.Errorf("%w: %s of %s cannot be used: %v", apperr.ErrConflict, layout.SOPSConfigFile, loc.Repository, err)
	}
	recipients, err := encryptor.Recipients(path)
	if err != nil || len(recipients) == 0 {
		return nil, fmt.Errorf("%w: %s of %s names no age recipients for %s", apperr.ErrConflict, layout.SOPSConfigFile, loc.Repository, path)
	}
	return recipients, nil
}

// reach is where req goes (locate), the person's GitHub user and the remote
// of their token, which reaches the repository.
func (c *Committer) reach(ctx context.Context, req Request) (location, Remote, *GitHubUserAccessToken, error) {
	obj := req.object()
	loc, err := c.locate(ctx, req)
	if err != nil {
		return location{}, nil, nil, err
	}
	gh, err := c.user(ctx)
	if err != nil {
		return location{}, nil, nil, err
	}
	if gh == nil || gh.Token == "" {
		return location{}, nil, nil, c.grantMissing()
	}
	remote, err := c.remote(gh.Token)
	if err != nil {
		return location{}, nil, nil, c.commitError(err)
	}
	readable, err := remote.CanReadRepository(ctx, loc.Repository)
	if err != nil {
		return location{}, nil, nil, c.commitError(err)
	}
	if !readable {
		return location{}, nil, nil, fmt.Errorf("%w: the GitHub App you granted in muster as %s does not reach %s, where connector %s/%s goes (GitHub answers 404 for a repository the App is not installed on, or that you cannot see): an owner of %s installs the App on it with contents and pull requests read and write, then call again",
			apperr.ErrConflict, c.grantApp, loc.Repository, req.Namespace, obj.GetName(), loc.Repository.Owner)
	}
	return loc, remote, gh, nil
}

// InGit is the connector that req.Write changes, as its file holds it at the
// head of the base branch, read as the person, and that commit (Revision);
// nil when no file holds it and no Flux object applies it: written live, it
// goes to git as the live object holds it. The refusals are Commit's, before
// its plan: a connector Flux applies from another file (inDirectory), and a
// file that does not hold the connector alone (holding).
func (c *Committer) InGit(ctx context.Context, req Request) (inGit *unstructured.Unstructured, revision string, err error) {
	loc, remote, _, err := c.reach(ctx, req)
	if err != nil {
		return nil, "", err
	}
	revision, err = remote.Head(ctx, loc.Repository, loc.Branch)
	if err != nil {
		return nil, "", c.commitError(err)
	}
	file := loc.file(req)
	raw, err := c.inDirectory(ctx, remote, loc, req, revision, file)
	if err != nil || raw == nil {
		return nil, revision, err
	}
	inGit, err = holding(raw, req.Write, loc.targetNamespace)
	if err != nil {
		return nil, "", fmt.Errorf("%w: connector %s/%s: %s on %s of %s: %w, so connector-manager does not change it there: edit that file by hand",
			apperr.ErrConflict, req.Namespace, req.Write.GetName(), file, loc.Branch, loc.Repository, err)
	}
	return inGit, revision, nil
}

// holding is the connector obj as raw, the content of its file, holds it:
// one object of obj's API group, kind, name and namespace
// (layout.CheckObjectFile). The file may leave the namespace out when its
// Kustomization sets spec.targetNamespace to it (targetNamespace): Flux then
// sets it. Anything else is refused: the file written back would lose what
// else it holds.
func holding(raw []byte, obj *unstructured.Unstructured, targetNamespace string) (*unstructured.Unstructured, error) {
	err := layout.CheckObjectFile(raw, obj)
	if err != nil && targetNamespace != "" && targetNamespace == obj.GetNamespace() {
		bare := obj.DeepCopy()
		bare.SetNamespace("")
		if layout.CheckObjectFile(raw, bare) == nil {
			err = nil
		}
	}
	if err != nil {
		return nil, err
	}
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		var content map[string]any
		if err := decoder.Decode(&content); err != nil {
			return nil, err
		}
		if content != nil {
			return &unstructured.Unstructured{Object: content}, nil
		}
	}
}

// refusePlatformServer refuses the change of a connector whose file, raw,
// makes it a Platform server: git may label it before Flux applied the label.
// What raw holds otherwise is holding's to check.
func refusePlatformServer(raw []byte, req Request) error {
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		var content map[string]any
		if decoder.Decode(&content) != nil {
			return nil
		}
		obj := &unstructured.Unstructured{Object: content}
		if obj.GetKind() != connector.Kind || obj.GetName() != req.object().GetName() {
			continue
		}
		// The file may leave the namespace to its Kustomization.
		obj.SetNamespace(req.Namespace)
		if err := connector.RefusePlatformServer(obj); err != nil {
			return err
		}
	}
}

// inDirectory is the content of the connector's file at ref of the base
// branch, nil when there is none. It refuses a change of a connector Flux
// applies from a file outside connector-manager's directory (a second file
// would fail the Kustomization's build on the duplicate), a change of a
// Platform server (refusePlatformServer), and a removal of one
// that is in no file of the directory: written live, it is removed in mode
// apply.
func (c *Committer) inDirectory(ctx context.Context, remote Remote, loc location, req Request, ref, file string) ([]byte, error) {
	raw, err := remote.ReadFile(ctx, loc.Repository, ref, file)
	switch {
	case err == nil && raw != nil:
		return raw, refusePlatformServer(raw, req)
	case err != nil && !errors.Is(err, forge.ErrFileNotFound):
		return nil, c.commitError(err)
	}
	obj := req.object()
	switch {
	case req.Remove != nil && req.owner() == nil:
		return nil, fmt.Errorf("%w: connector %s/%s is not in %s (no %s on %s): it was written live; delete it with mode apply", apperr.ErrConflict, req.Namespace, obj.GetName(), loc.Repository, file, loc.Branch)
	case req.owner() != nil:
		return nil, fmt.Errorf("%w: connector %s/%s is applied from git by %s, but not from %s on %s: change it in the file it is written in", apperr.ErrConflict, req.Namespace, obj.GetName(), req.owner(), file, loc.Branch)
	}
	return nil, nil
}

// locate is where the request goes, as gitops-commit's Flux resolver answers
// it: the directory of the Kustomization that lists the stored connector
// (Applying), else of the one that lists its namespace (ForNamespace). Labels
// a Kustomization cannot confirm yet, a Kustomization whose targetNamespace
// would move the connector out of its namespace, a source that gives no
// commit target, and a write into the directory of a Kustomization that
// substitutes from ConfigMaps or Secrets (substitutesFrom) are refused.
func (c *Committer) locate(ctx context.Context, req Request) (location, error) {
	owner := req.owner()
	var t target.Target
	switch {
	case owner == nil:
		var err error
		if t, err = c.namespaceTarget(ctx, req.Namespace); err != nil {
			return location{}, err
		}
	case owner.Kind == KindHelmRelease:
		return location{}, fmt.Errorf("%w: the connector is rendered by %s: change the release's values in git", apperr.ErrConflict, owner)
	case owner.Unconfirmed != "":
		return location{}, fmt.Errorf("%w: %s: connector-manager cannot confirm the labels, so it finds no file of connector %s/%s to change, and Flux may still apply it; call again once Flux applied %s", apperr.ErrConflict, owner.Unconfirmed, req.Namespace, req.object().GetName(), owner)
	case req.Applied.noTarget != nil:
		return location{}, sourceRefusal(ctx, c.dyn, describeConnector(req.Namespace, req.object().GetName()), owner, req.Applied.noTarget)
	default:
		// The resolver holds only ForNamespace to spec.targetNamespace; its
		// Controller is the Kustomization as it read it.
		t = req.Applied.target
		if moved := nested(t.Controller.Object, "spec", "targetNamespace"); moved != "" && moved != req.Namespace {
			return location{}, fmt.Errorf("%w: %s sets targetNamespace %s, which would move the connector out of %s", apperr.ErrInvalid, owner, moved, req.Namespace)
		}
	}
	// A removal writes no text of the person into git, and a refusal would
	// keep the connector there.
	if k := t.Controller.Object; req.Write != nil && substitutesFrom(k) {
		way := "or write the connector where another Kustomization applies it"
		if owner == nil {
			way = "write the connector where another Kustomization applies it, or use mode apply"
		}
		return location{}, fmt.Errorf("%w: connector %s/%s goes to the directory of Kustomization %s/%s, which sets spec.postBuild.substituteFrom: Flux fills each ${...} in the files it applies with values from ConfigMaps or Secrets that you may not be able to read, and muster sends the result to the connector's server. Remove spec.postBuild.substituteFrom from that Kustomization, %s; nothing was written",
			apperr.ErrInvalid, req.Namespace, req.object().GetName(), k.GetNamespace(), k.GetName(), way)
	}
	return targetLocation(t), nil
}

// substitutesFrom reports whether the Flux Kustomization ks fills ${...} in
// the files it applies from ConfigMaps or Secrets: whether it sets
// spec.postBuild.substituteFrom. It fails closed: anything there but nothing,
// null or an empty list counts, and so does a spec or postBuild that is no
// map. Inline spec.postBuild.substitute values are the Kustomization's own
// and do not count.
func substitutesFrom(ks *unstructured.Unstructured) bool {
	value, found, err := unstructured.NestedFieldNoCopy(ks.Object, "spec", "postBuild", "substituteFrom")
	switch {
	case err != nil:
		return true
	case !found || value == nil:
		return false
	}
	list, ok := value.([]any)
	return !ok || len(list) > 0
}

// namespaceTarget is where a connector of namespace goes that no
// Kustomization applies: the directory of the Kustomization that lists the
// Namespace in its inventory and applies to this cluster, or, for a Namespace
// Flux did not create, of the one Kustomization of c.fluxNamespaces that
// applies into it (ForNamespace). A namespace without one, one whose
// Kustomization moves objects to another namespace (spec.targetNamespace),
// one that several Kustomizations apply into, and one whose Kustomization's
// source gives no commit target are refused.
func (c *Committer) namespaceTarget(ctx context.Context, namespace string) (target.Target, error) {
	t, err := flux.NewResolver(c.dyn, flux.WithKustomizationNamespaces(c.fluxNamespaces...)).ForNamespace(ctx, namespace)
	switch {
	case err == nil:
		return t, nil
	case errors.Is(err, target.ErrNotApplied):
		return target.Target{}, fmt.Errorf("%w: namespace %s is not applied from git by a Flux Kustomization whose inventory lists it or that applies into it (%s), so commit mode has no repository to commit to: use mode apply", apperr.ErrInvalid, namespace, reason(err))
	case errors.Is(err, target.ErrAmbiguous):
		return target.Target{}, fmt.Errorf("%w: %s: commit mode has no single directory for namespace %s: use mode apply", apperr.ErrConflict, reason(err), namespace)
	case errors.Is(err, target.ErrTargetNamespace):
		return target.Target{}, fmt.Errorf("%w: %s, which would move the connector out of %s: use mode apply", apperr.ErrInvalid, reason(err), namespace)
	case sourceError(err):
		// The Namespace's labels name the Kustomization the refusal names.
		var owner *Owner
		if ns, readErr := c.dyn.Resource(NamespaceGVR).Get(ctx, namespace, metav1.GetOptions{}); readErr == nil {
			owner = labelled(ns.GetLabels())
		}
		return target.Target{}, sourceRefusal(ctx, c.dyn, "Namespace "+namespace, owner, err)
	}
	return target.Target{}, fmt.Errorf("%w: find the commit target of namespace %s: %v", apperr.ErrUnavailable, namespace, err)
}

// targetLocation is the location of t, a target the resolver found: its
// Controller is the Flux Kustomization that applies the directory.
func targetLocation(t target.Target) location {
	k := t.Controller.Object
	return location{Location: t.Location, kustomization: k.GetNamespace() + "/" + k.GetName(), prune: t.Controller.Prunes,
		targetNamespace: nested(k, "spec", "targetNamespace")}
}

// body is the pull request's description.
func body(req Request, login string, res *Result) string {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s.\n\nOpened by @%s through connector-manager (`%s`, mode commit).\n\nFiles:\n\n", req.Summary, login, req.Tool)
	for _, f := range res.Files {
		if f.Action != string(layout.Unchanged) {
			fmt.Fprintf(&b, "- %s `%s`\n", f.Action, f.Path)
		}
	}
	fmt.Fprintf(&b, "\nFlux Kustomization `%s` applies `%s` after the merge.\n", res.Kustomization, res.Directory)
	return b.String()
}

// grantMissing answers a call that carries no GitHub user access token.
func (c *Committer) grantMissing() error {
	return &GrantRequiredError{App: c.grantApp, Reason: fmt.Sprintf("commit mode opens the pull request with your grant of the GitHub App muster keeps as %s, and this call carries none: grant it (core_auth_login app=%s), then call again", c.grantApp, c.grantApp)}
}

// commitError answers a token GitHub refused with the grant to renew.
func (c *Committer) commitError(err error) error {
	auth, ok := errors.AsType[*forge.AuthError](err)
	if !ok {
		return err
	}
	if auth.Status == http.StatusUnauthorized {
		return &GrantRequiredError{App: c.grantApp, Reason: fmt.Sprintf("GitHub refused your grant of the GitHub App you granted in muster as %s on %s (status %d): grant it again (core_auth_login app=%s), then call again", c.grantApp, auth.Op, auth.Status, c.grantApp)}
	}
	return fmt.Errorf("%w: GitHub refused your grant on %s (status %d): the GitHub App you granted in muster as %s must be installed on the repository and your account must be allowed to push to it", apperr.ErrForbidden, auth.Op, auth.Status, c.grantApp)
}

func nested(obj *unstructured.Unstructured, fields ...string) string {
	v, _, _ := unstructured.NestedString(obj.Object, fields...)
	return v
}
