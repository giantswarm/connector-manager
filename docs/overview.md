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
  mode commit. A Flux label counts only when the Kustomization it names lists the connector in its
  inventory: whoever may write a connector may write its labels.
- `commit` runs the same dry run as the person against the live namespace, then opens a pull request
  as the person with gitops-commit, in the repository of the Kustomization that applies the
  connector, or, for a new one, its namespace. The target comes from Flux only; the caller cannot
  name a repository. The person's GitHub App user access token comes from muster's token broker by
  RFC 8693 token exchange (`github.tokenExchange` in the chart). The files go under
  `<kustomization path>/connector-manager/<namespace>.<name>.yaml`. gitops-commit takes that path
  for a secret file when its name holds `secret` or `credential`, or when a `path_regex` of the
  repository's `.sops.yaml` matches it, and only v1 Secrets go in a secret file: such a write, and
  its dry run, are refused with `invalid_request` before anything is written. For a new connector,
  or one that no Kustomization applies, the way out is another connector or namespace name, a
  `.sops.yaml` rule that does not match the path, or mode apply. A connector that a Kustomization
  applies keeps its name, and mode apply refuses it: the way out is a delete in mode commit (a
  delete is not refused), then a create under a name and namespace whose path is no secret file; a
  change of the `.sops.yaml` rule where the rule, not the name, makes the path a secret file; or an
  edit of its file in git by hand.

## Listeners

The REST API (`/api/v1`) and the health endpoints listen on one port, the MCP endpoint on another.
The network policy opens the MCP port to muster's pods alone and the REST port to the gateway; the
HTTPRoute exposes `/api/v1/` only.

## Audit

Every write, refused or not, is logged with the person (issuer and subject), the tool, the namespace,
the connector, the mode and whether it was a dry run. No part of the spec is logged.
