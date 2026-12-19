# Developing on connector-manager

## Layout

connector-manager starts from [model-manager](https://github.com/giantswarm/model-manager)'s
layout, without its backends, cache agent, jobs and registry. It is on the managers' shared
libraries (giantswarm/giantswarm#39412): mcp-oauth (`oauthconfig`, the caller's
`providers.UserInfo`, the requestState key), mcp-toolkit (`httpx`, `health`, `telemetry`, the `k8s`
user clients and access reviews, `openapi` for the REST API, `urlelicitation` for the credential
page), gitops-commit (the pull request, and the repository check of commit mode) and, in its chart,
helm-mcp-lib: its `oauth` layout, and the Service, Deployment, MCPServer and NetworkPolicy, to which
the chart adds what it computes (the server's arguments and files, the registration's namespace,
labels and `auth`, the peers of each port and the egress).

| Package | Holds |
|---|---|
| `cmd` | the `serve` command and its flags |
| `internal/api` | the MCP tools and the REST API, one answer for both; the public error codes |
| `internal/service` | the one implementation of the tools: access check, served namespace, writes as the caller, credential-api operations for new keys |
| `internal/connector` | the connector in muster's API types; the manager's own rules (no credential in a plain header, hidden header values on reads, the fields other tools own); the Secret reference of a spec that asks for a new key |
| `internal/gitops` | whether Flux applies a connector from git, and commit mode's pull request |
| `internal/kube` | the manager's own Kubernetes clients and the caller's |
| `internal/server` | the two listeners (REST and MCP), mcp-oauth, the GitHub token exchange at muster's broker |
| `api/openapi.yaml` | the REST contract, served at `/api/v1/openapi.yaml`, generated from the REST operations' Go types (huma, through mcp-toolkit's `openapi`) |

## Tests

- `make test` runs the unit tests.
- `make test-envtest` runs the tools against a real kube-apiserver (envtest): muster's `MCPServer`
  CRD (`internal/api/testdata/crds`, from giantswarm/muster's `helm/muster/crds`), muster's
  Secret-reference and installation-rules admission policies (`internal/api/testdata/policies`,
  rendered with `helm template` for the organization namespaces), a fake of credential-api's manager
  API, and RBAC for an outsider, a viewer, an editor, organization admins and editors and
  connector-manager's own identity. Update the fixtures when muster changes them.
- `make tools-doc` regenerates [tools.md](tools.md), and `make openapi` regenerates
  `api/openapi.yaml`; a test fails while either is out of date.
- `internal/chart` renders the chart with `helm template` and checks the objects (skipped without
  `helm` on the PATH); it fetches helm-mcp-lib at the version of `Chart.lock` first.
- `make helm-test` runs the chart's unit tests (`helm/connector-manager/tests`). `helm dependency
  build helm/connector-manager` fetches helm-mcp-lib for a local `helm template`.

## Running locally

Without `--enable-oauth` every call acts with the kubeconfig's identity, which only a local
development setup may do:

```sh
go run . serve --namespace agent-platform --kube-context <context>
```

The REST API listens on `:8080`, the MCP endpoint on `:8081/mcp`. With `--credential-api-url` the
server also needs its own key in `OAUTH_ENCRYPTION_KEY` (or `OAUTH_ENCRYPTION_KEY_FILE`; 32 bytes,
`openssl rand -hex 32`), from which mcp-oauth derives the key that seals the credential page's
`requestState`: without it the server refuses to start. It also refuses to start when mcp-oauth's
deprecated requestState key, `OAUTH_REQUEST_STATE_KEY` or `OAUTH_REQUEST_STATE_KEY_FILE`, is set:
that key would seal in place of the server's own, and a new `OAUTH_ENCRYPTION_KEY` would then not
invalidate the state in flight.
