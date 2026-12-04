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

connector-manager's own ServiceAccount reads namespaces, Flux Kustomizations and GitRepositories. It
writes no connector and has no access to Secrets.

A token that carries an actor (an RFC 8693 `act` claim) is refused on every endpoint: an agent
reaches connector-manager only through muster, which asks the person before an agent's write.

## Namespaces

Every tool takes an optional `namespace`; without it the call acts in muster's namespace. Another
namespace must be one muster serves (the chart's `namespaces.selector`, equal to muster's
`mcpServerNamespaceSelector`). Each call first asks the API server whether the person may use the
call's verbs on `mcpservers` in the namespace, so a person without them gets the same refusal for an
existing connector, a missing one and a missing namespace. Then a namespace muster does not serve, or
that does not exist, is refused before anything is written.

`get_info` lists the namespaces muster serves that the person may list connectors in, and whether
they may create connectors there.

## Connector kinds and Secrets

A connector has no authentication, a per-person OAuth sign-in, or a reference to an existing Secret:
an API-key header (`headersFrom`), an OAuth client
(`auth.authorizationServer.clientCredentialsSecretRef`) or token exchange
(`auth.tokenExchange.clientCredentialsSecretRef`). muster's admission policy checks that the person
may `get` every Secret named. connector-manager never creates, reads or deletes a Secret: deleting a
connector leaves the Secrets it named. A credential typed into a plain header value is refused, and
`get` and `list` show every header value as `(hidden)`; an update that sends `(hidden)` back keeps the
stored value.

`update_connector` replaces the spec and keeps the stored approval settings, `suspended` and
`restartRequestedAt`. `suspend_connector` writes `spec.suspended`, `restart_connector`
`spec.restartRequestedAt`. The approval writes come later (`set_connector_approval`,
giantswarm/giantswarm#39602).

## Apply and commit

Every write takes `dryRun` and `mode`.

- `apply` writes live. A connector Flux applies from git is refused with `gitops_owned`, pointing at
  mode commit. A connector that a HelmRelease renders is refused too.
- `commit` runs the same dry run as the person against the live namespace, then opens a pull request
  as the person with gitops-commit, in the repository of the Kustomization that applies the
  connector, or, for a new one or one that no Kustomization applies, its namespace. The target comes
  from Flux only; the caller cannot name a repository. A Kustomization whose `spec.targetNamespace`
  would move the connector out of its namespace is refused with `invalid_request`. The person's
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
  mode commit has no file to change, and Flux would revert a live change.

## Listeners

The REST API (`/api/v1`) and the health endpoints listen on one port, the MCP endpoint on another.
The network policy opens the MCP port to muster's pods alone and the REST port to the gateway; the
HTTPRoute exposes `/api/v1/` only.

## Audit

Every write, refused or not, is logged with the person (issuer and subject), the tool, the namespace,
the connector, the mode and whether it was a dry run. No part of the spec is logged.
