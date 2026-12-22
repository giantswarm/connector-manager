# How connector-manager works

A connector is a muster `MCPServer`. connector-manager is the author of connectors on an
installation that has cut over to it: the portal, the CLI and agents create, change, suspend,
restart and delete connectors through it, and muster runs them.

## Acting as the person

muster forwards the person's ID token (the registration's `auth.forwardToken`), and the portal sends
it through the gateway. connector-manager validates it with mcp-oauth and presents it at the
Kubernetes API for every connector read and write, so the person's RBAC and the cluster's admission
policies decide. Validation is a server-side dry run as the person; connector-manager imports muster's
API types and copies none of muster's rules.

connector-manager's own ServiceAccount reads Organizations, namespaces, Flux Kustomizations and
GitRepositories, and opens credential-api operations. It writes no connector and has no access to Secrets: every
Secret write, dry run and delete is the person's.

A token that carries an actor (an RFC 8693 `act` claim) is refused on every endpoint: an agent
reaches connector-manager only through muster, which asks the person before an agent's write.

## Organizations and Public connectors

Every tool takes `organization` and `public`, as agent-manager's tools do; no tool takes a
`namespace`, and a call that still sends one is refused. Every connector in an answer carries its
`namespace`.

- **An organization's connectors.** `organization` names an Organization. connector-manager resolves
  it as agent-manager does: its ServiceAccount reads the Organization and the namespace its status
  reports, the `agentPlatform` entry of `status.namespaces`, or with `public`
  `status.capabilities.agentPlatform.publicNamespace`. The person must be admitted to that namespace,
  asked as the person: they may list connectors there, or they may update the Organization. An
  organization they are not authorized for answers `not_found`, as one that does not exist does, so a
  person who reads the connectors of a public namespace needs no right on the Organization. The
  namespace must carry the Organization's labels (its name, its UID, and the public label exactly on
  the public one) and be one muster serves (the chart's `namespaces.selector`, equal to muster's
  `mcpServerNamespaceSelector`). An Organization with the Agent Platform off, or whose namespace is
  not reported or labelled yet, answers `conflict`.
- **The platform's Public connectors.** Without `organization` a call acts on the platform's Public
  connectors. They have two namespaces: muster's namespace, and, once the installation's Change-over is
  on, the Platform public namespace (the chart's `namespaces.public`, `public-agents`). A new one goes
  to the Platform public namespace then, and to muster's namespace before. One that forwards the
  person's identity (`family`, `auth.requiredAudiences`, `auth.forwardToken`, `auth.forwardIdentity`,
  `auth.tokenExchange` or `auth.type: sigv4`, which muster's admission allows in its own namespace
  only) goes to muster's namespace in both cases. An existing one is found where it is, in either
  namespace, and `list_connectors` reads both: each namespace the person may list connectors in. A call on
  one name needs `get` in both namespaces, so that no namespace the person cannot read hides the name there.
  A create under a name the platform already uses, in either namespace, is refused, naming what uses it;
  one name in both namespaces refuses every call on it, and neither object changes, until one is renamed
  in Git.
- **Platform servers.** An `MCPServer` with the label `agent-platform.giantswarm.io/tool-group` is a
  Platform server, not a connector: `list_connectors` and `get_connector` leave it out, and every
  write refuses it.

Each call asks the API server, as the person, whether they may use the call's verbs on
`mcpservers`, so a person without them gets `forbidden`, not `not_found`, for an existing connector
and a missing one alike; the refusal names the verbs and a namespace. In an organization's namespace the verbs are
checked before the connector is read. For a Public connector `get` is checked in both namespaces before
it is read, then the call's other verbs where it is found; a name in neither namespace answers
`not_found` only to a person who may use those verbs in one of them. A write to an existing
connector carries the UID and `resourceVersion` of the object it read, so a change made in between,
or a connector deleted and created again under the name, is a conflict and changes nothing.

`get_connector` and `list_connectors` tell the person what they may do: each connector carries
`permissions` with `updateConnector` (for `update_connector`, `suspend_connector`,
`restart_connector` and `set_connector_approval`) and `deleteConnector`, and a list carries
`permissions.createConnectors` for the namespace where `create_connector` puts a new connector of the
call's owner (an organization's namespace, its public namespace, or where a new Public connector
goes). Each is one access review of that verb on `mcpservers`, asked as the person with the
attributes the write's own check uses: `false` when it is denied, left out when the review failed
(not known). It is a hint: the write also needs `get` on the connector, and for a Public connector
`get` on its name in both namespaces, which a list does not ask, and every write is still checked as
the person, admission included. muster's approval prompts are not permissions.

The build is in the MCP `serverInfo`. Without commit mode the write tools' `mode` offers `apply`
only.

## Connector kinds and Secrets

A connector has no authentication, a per-person OAuth sign-in through muster (`auth.type: oauth`,
with muster's Client ID Metadata Document or a dynamic registration), or a key muster sends from a
Secret. Per-person OAuth is the default; a key is for a server that takes no sign-in. The spec
names it with muster's own fields:

- an API key: a `spec.headersFrom` entry, `valueFrom.type: Secret`, whose `valueFrom.key` muster
  sends as the header;
- an OAuth client for an authorization server without Client ID Metadata Documents or dynamic
  registration: `spec.auth.authorizationServer.clientCredentialsSecretRef`, with `auth.type: oauth`.

A reference with a Secret name uses that Secret: no page opens, and muster's
`mcpserver-secret-references` admission policy decides whether the writer may name it. Outside
muster's namespace the connector's namespace is the trust boundary, as for a kagent ModelConfig:
whoever may write a connector there may name its Secrets. connector-manager copies none of that
rule; the write as the person asks it.

### Entering a new key

A reference without a Secret name asks for a new key, one per call, as `generateName` does for an
object: only the name is left out. `valueFrom.key` stays required, as muster requires it; a missing
`clientIdKey` and `clientSecretKey` read muster's defaults, `client-id` and `client-secret`, which
the API server fills in. A value is entered only on credential-api's page, never in a call:

1. connector-manager dry-runs, as the person, the create of a Secret with `generateName`
   `tenant-credential-connector-<connector>-` and the connector's write: a person who may not
   create Secrets in the namespace is refused (`forbidden`, "needs an organization admin") before
   any page opens;
2. it opens a credential-api `create` operation for the person, bound to the person, the OAuth
   client, the tool and its arguments (never the MCP session), and asks the person to open its page
   through mcp-toolkit's URL elicitation (`urlelicitation`): from MCP 2026-07-28 an
   `elicitation/create` input request of the tool result, without `elicitationId`, with a
   `requestState` sealed for the person and the OAuth client by the key mcp-oauth derives from this
   server's own `OAUTH_ENCRYPTION_KEY`. The client sends that `requestState` back with its answer
   on the repeated call; a declined or cancelled page ends the call without a write, also when
   the person saved the value or the `requestState` lapsed: no connector is written and no pull
   request opens. The page must be an https URL. A 2025-11-25 client that
   declared URL elicitation gets `-32042 URLElicitationRequiredError` with a random `elicitationId`.
   No `notifications/elicitation/complete` is sent (a MAY in 2025-11-25, removed in 2026-07-28):
   the client repeats the call once the person is done. Any other client gets the library's
   refusal, without the page's URL, which would pass through the model: what to enter (and, for an
   OAuth client, the redirect URI to register first), and to retry from an MCP client that supports
   URL mode elicitation. REST answers `202` with `credential.elicitation`, for the portal to open;
3. on the repeated call, once the operation's `Complete` condition is `True`, the reference names
   the Secret credential-api generated (`credential.secretName`): in mode apply credential-api wrote
   it as the person, and the connector is written; in mode commit the pull request carries the
   connector and the SOPS-encrypted Secret from the operation's status, checked first
   (`sopsenc.InspectSecret`): its name, namespace, keys and recipients must be the operation's, or
   the write is refused with `conflict`. The recipients are those the repository's `.sops.yaml`
   names for the Secret's file, `<directory>/<secret>-secret.enc.yaml`.

`dryRun` runs step 1 and opens no page. A cancelled operation (`Denied`) or one whose outcome is
uncertain is answered with `conflict`; a new `requestId` starts over.

For an OAuth client, the answer (`credential.redirectURI`) and the page name the redirect URI
(RFC 6749 section 3.1.2) to register with the client:
muster's OAuth proxy callback, `<muster url>/oauth/proxy/callback` (muster's
`oauth.mcpClient.callbackPath`) for a connector of muster's namespace, and
`<muster url>/oauth/ns/<namespace>/callback` for one of another namespace.

A new value of an existing key is entered on the keys page of the Dev Portal
(giantswarm/giantswarm#39767), not here. `delete_connector` leaves every Secret the connector named,
as kagent does with a ModelConfig's.

muster's own admission keeps organization connectors from muster's identities: outside muster's
namespace, `family`, `auth.forwardToken`, `auth.forwardIdentity`, `auth.tokenExchange`,
`auth.requiredAudiences`, `auth.type: sigv4` and an unlisted `auth.principalAudience` are refused.

A credential typed into a plain header value is refused, and `get` and `list` show every header
value as `(hidden)`; an update that sends `(hidden)` back keeps the stored value.

`create_connector` writes `spec.autoStart: true` when the spec leaves it out (or sets it to null), so
muster connects the new connector at once; the CRD's own default, `false`, would leave its tools
unserved until `restart_connector`. An explicit `false` stays.

`update_connector` (REST `PATCH /api/v1/connectors/{name}`) changes only the spec fields it sends
(and the [display name and tags](#display-name-and-tags) it sends);
a field it leaves out keeps its stored value, so two writers that change different fields do not
erase each other's change. The rules follow agent-manager's `update_agent` where it has one, and
JSON Merge Patch (RFC 7396) where it has none:

- A field sent replaces its whole value: an object (`auth`, `headers`) or a list (`headersFrom`)
  too, nested objects do not merge (`update_agent`).
- `""`, `[]` or `{}` clears a field (`update_agent`); `null` removes it (RFC 7396), also a number
  or a boolean.
- `autoStart` left out or `null` keeps its stored value, or gets `true`, the create default, when
  none is stored: as on create, `null` counts as left out.
- The approval settings, `suspended` and `restartRequestedAt` keep their stored values: a spec may
  leave them out or repeat them unchanged. Anything else, `null` included, is refused, other
  approval settings with a pointer to `set_connector_approval`.

`suspend_connector` writes `spec.suspended`, `restart_connector` `spec.restartRequestedAt`.

## Display name and tags

A connector's `displayName` is the name people see in place of its `name`, the standard field of
[AIP-148](https://google.aip.dev/148); its `tags` are the words UIs filter and group connectors by.
They are not in the spec: mcp-toolkit's `k8s` package keeps them in the annotations that the
developer portal and muster share, `ui.giantswarm.io/display-name` and `ui.giantswarm.io/tags`, and
`get_connector` and `list_connectors` read them back. `create_connector` and `update_connector`
(REST: `displayName` and `tags` in the body) take both:

- A display name is trimmed. A tag is lowercase letters and digits joined by single hyphens, at
  most 63 characters, and appears once. A write adds up to 50 tags; a list already past 50, set in
  git, can be sent back or shortened.
- On an update, a display name or tags left out keep their stored value; `""`, `[]` or `null`
  removes them (JSON Merge Patch, RFC 7396), and anything else replaces them. An update may send
  them without `spec`, and then leaves the spec as stored.
- In mode commit they go into the file in git with the rest of the object.

## Approval settings

A connector's approval settings, `spec.approval`, say per tool whether a call runs (`Allow`), asks
a person first (`Ask`) or is hidden (`Block`), and give a `rule` for every tool without an entry.
muster enforces them; connector-manager only writes them, as the person, so whoever may update
`mcpservers` in the namespace (the connector admins) may set them, and Kubernetes RBAC refuses
everyone else.

`create_connector` requires `preset` or `approval` and fails without them, listing the presets;
`spec.approval` itself is refused there. `set_connector_approval` (REST
`PUT /api/v1/connectors/{name}/approval`) writes the settings of an existing connector from
exactly one of the two:

- `approval`: `{rule, tools}`, written as sent. An empty object, a key other than `rule` and
  `tools`, and a value other than `Allow`, `Ask` and `Block` are refused.
- `preset`: `recommended` (rule `Ask`, a tool annotated `readOnlyHint: true` `Allow`, every other
  tool `Ask`), `allow-all` or `ask-all`, which expands once into explicit settings. The values, the
  preset names and the expansion are muster's own (`github.com/giantswarm/muster/v5/pkg/toolapproval`),
  imported, not copied. The expansion needs the connector's tools, which only muster's catalogue
  lists: the caller sends them as `tools`, each with its own name (the key `spec.approval` uses,
  without muster's prefix) and its annotations. connector-manager does not call muster. Without
  `tools`, as on every create, only the preset's rule is written, and the answer's `note` says so.

Both refuse what muster's own connector write tools refused: both arguments, neither, an unknown
preset. In mode commit `set_connector_approval` changes only `spec.approval`, in the connector's
file in git when one holds it, as a suspension or restart does. In mode apply, a connector that the
API server answers without the settings sent fails the call: an MCPServer CRD older than tool
approval does not keep `spec.approval` (with strict field validation it refuses the field, and the
answer says that muster must be upgraded first).

## Concurrent writes

`get_connector` and `list_connectors` answer an opaque, weak (`W/`) `etag` for each connector, as
[AIP-154](https://google.aip.dev/154) describes. mcp-toolkit's `k8s` module builds and checks it
(`k8s.ETag`, `k8s.CheckETagValue`) from the connector's uid and generation and its display name and
tags as get answers them, which do not raise the generation: muster's status updates do not change
it, a rename does, and a connector deleted and created again under its name gets another. A
connector without a display name or tags has the etag of its uid and generation alone. Callers read
nothing into it.

`update_connector` and `set_connector_approval` take an optional `etag`, the one `get_connector`
or `list_connectors` answered: when it is not the connector's etag now, the call is refused with
`conflict` and nothing is written; read the connector again with `get_connector`.
`update_connector` changes only the fields it sends, so an update needs `etag` only when its change
depends on the values it read.

`ifMatch` is the older name of `etag` and is removed in a later release. Until then it works as
before: a stale one is refused with `precondition_failed` and nothing is written. A call that sends
both is checked against `etag` only.

REST follows RFC 9110 conditional requests: `GET /api/v1/connectors/{name}` answers the etag in an
`ETag` header, the etag in double quotes (`"W/…"`), and the two writes take that header value back
unchanged in an `If-Match` header; a stale one is refused with `412 precondition_failed`. The `W/`
is part of the opaque value, inside the quotes: it is not RFC 9110's weak form `W/"…"`, which
`If-Match` refuses with `400`.

Every change of a stored connector writes the object it read, with that read's
`resourceVersion`, so a write made by someone else in between is refused with `conflict`, never
overwritten. A new status is no such write: muster reports it at any time, so while nothing else
changed the write is made again at the new `resourceVersion`.

## Apply and commit

Every write takes `dryRun` and `mode`.

- `apply` writes live. A connector Flux applies from git is refused with `gitops_owned`, pointing at
  mode commit. A connector that a HelmRelease renders is refused too.
- `commit` runs the same dry run as the person against the live namespace, then opens a pull request
  as the person with gitops-commit, in the repository of the Kustomization that applies the
  connector, or, for a new one or one that no Kustomization applies, its namespace. A namespace
  that Flux did not create, such as an organization namespace, which agent-platform-operator creates,
  is the one Kustomization of the Flux namespace (`namespaces.flux` in the chart) whose
  `spec.targetNamespace` names it; connector-manager lists Kustomizations there only, so one in any
  other namespace never counts, two there are refused with `conflict`, and without `namespaces.flux`
  such a namespace has no target. The target comes from Flux only; the caller cannot name a
  repository. The base branch is the branch Flux checks out
  of the Kustomization's GitRepository: its `spec.ref.branch`, or `<branch>` of a `spec.ref.name`
  `refs/heads/<branch>`. A suspension, restart or approval change of a connector
  that has a file in git (`suspend_connector`, `restart_connector`, `set_connector_approval`) starts
  from that file, as the head of the base branch holds it, not from the live object: the pull
  request changes only `spec.suspended`, `spec.restartRequestedAt` or `spec.approval`, and every
  other field stays as git has it. If the
  base moves on before the pull request is written, the call is refused with `conflict`: call
  again. The branch starts at the commit that was read, so a change the base gets after that check
  is a conflict in the pull request, never reverted. The dry run checks the file's connector with
  the change; a spec in git that holds `${...}`, which Flux fills in from the Kustomization's
  `spec.postBuild.substitute`, is checked with the change on the live connector instead, and the
  file keeps the `${...}`. Such a change of a connector whose file does not hold it alone
  (one `MCPServer` of its namespace and name; the namespace may be left out when the
  Kustomization's `spec.targetNamespace` sets it) is refused with `conflict`. A connector without a
  file, written live, goes to git as the live object holds it. `update_connector` writes the live
  connector with the fields it sends changed to git, and replaces the whole file. A Kustomization whose
  `spec.targetNamespace` would move the connector out of its namespace is refused with
  `invalid_request`. A write, and its dry run, into the directory of a Kustomization that sets
  `spec.postBuild.substituteFrom` is
  refused with `invalid_request` before anything is written: Flux fills each `${...}` in the files
  with values from ConfigMaps or Secrets that the person may not read, and muster sends the result
  to the connector's server. Inline `spec.postBuild.substitute` values are allowed, and a delete is
  not refused. The way out is to remove `substituteFrom` from that Kustomization or to write the
  connector where another Kustomization applies it; for a new connector, mode apply too. The person's
  GitHub App user access token comes from muster's token broker by RFC 8693 token exchange
  (`github.tokenExchange` in the chart). The files go under
  `<kustomization path>/connector-manager/<namespace>.<name>.yaml`. gitops-commit takes that path
  for a secret file when its name holds `secret` or `credential`, or when a `path_regex` of the
  repository's `.sops.yaml` matches it, and only v1 Secrets go in a secret file: such a write, and
  its dry run, are refused with `invalid_request` before anything is written. For a new connector,
  or one that no Kustomization applies, the way out is another connector or namespace name, a
  `.sops.yaml` rule that does not match the path, or mode apply. A connector that a Kustomization
  applies keeps its name, and mode apply refuses it: the way out is a delete in mode commit (a
  delete is not refused), then a create under a name and namespace whose path is no secret file, or
  an edit of its file in git by hand.

Both modes ask gitops-commit's Flux resolver, with connector-manager's own ServiceAccount, who
applies a connector and where its file lives. A Kustomization's labels count only when the
Kustomization lists the connector, or its namespace, in its inventory and applies to this cluster
(no `spec.kubeConfig`): whoever may write a connector may write its labels. So:

- Labels that the Kustomization does not list, labels of a Kustomization that applies to another
  cluster, and labels of a Kustomization that is gone apply nothing: mode apply writes the connector
  live, and mode commit sends it where its namespace comes from.
- Labels of a Kustomization that has recorded no inventory yet cannot be confirmed, and Flux may
  still apply the connector: mode apply refuses it with `gitops_owned`, mode commit with `conflict`,
  until Flux applied that Kustomization. `get` and `list` name no Kustomization for it.
- A connector that a Kustomization applies from a source that is not git (an OCIRepository, a
  Bucket) is refused in both modes, naming that source: change it there. A new connector in a
  namespace that such a Kustomization applies is refused in mode commit, naming that source; mode
  apply writes it.
- A connector that a Kustomization lists from a GitRepository that gives no commit target (it
  follows no branch, it is not on GitHub, or it is gone) is refused in both modes, naming the cause:
  mode commit has no file to change, and Flux would revert a live change. A new connector in a
  namespace that such a Kustomization applies is refused in mode commit, naming the cause; mode
  apply writes it. A GitRepository follows no branch when its `spec.ref` sets nothing, or when Flux
  checks it out at a `spec.ref.commit`, a `semver` range, a `tag` or a `name` other than
  `refs/heads/<branch>`, also when `spec.ref.branch` is set too: Flux checks those out before the
  branch, so a merge into the branch would not change what it applies.

## Listeners

The REST API (`/api/v1`) and the health endpoints listen on one port, the MCP endpoint on another.
The network policy opens the MCP port to muster's pods alone and the REST port to the gateway; the
HTTPRoute exposes `/api/v1/` only.

## Audit

Every write, refused or not, is logged with the person (issuer and subject), the tool, the
organization and `public`, the namespace (empty when the call was refused before one was found), the
connector, the mode and whether it was a dry run. No part of the spec is logged, and no
credential value reaches connector-manager.
