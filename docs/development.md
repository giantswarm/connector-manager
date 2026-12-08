# Developing on connector-manager

## Layout

connector-manager starts from [model-manager](https://github.com/giantswarm/model-manager)'s
layout, without its backends, cache agent, jobs and registry. It moves onto the managers' shared
library before the connector cutover (giantswarm/giantswarm#39412).

| Package | Holds |
|---|---|
| `cmd` | the `serve` command and its flags |
| `internal/api` | the MCP tools and the REST API, one answer for both; the public error codes |
| `internal/service` | the one implementation of the tools: access check, served namespace, writes as the caller, credential-api operations for new keys |
| `internal/connector` | the connector in muster's API types; the manager's own rules (no credential in a plain header, hidden header values on reads, the fields other tools own); the Secret reference of a spec that asks for a new key |
| `internal/gitops` | whether Flux applies a connector from git, and commit mode's pull request |
| `internal/kube` | the manager's own Kubernetes clients and the caller's |
| `internal/server` | the two listeners (REST and MCP), mcp-oauth, the GitHub token exchange at muster's broker |
| `api/openapi.yaml` | the REST contract, served at `/api/v1/openapi.yaml` |

## Tests

- `make test` runs the unit tests.
- `make test-envtest` runs the tools against a real kube-apiserver (envtest): muster's `MCPServer`
  CRD (`internal/api/testdata/crds`, from giantswarm/muster's `helm/muster/crds`), muster's
  Secret-reference and installation-rules admission policies (`internal/api/testdata/policies`,
  rendered with `helm template` for the organization namespaces), a fake of credential-api's manager
  API, and RBAC for an outsider, a viewer, an editor, organization admins and editors and
  connector-manager's own identity. Update the fixtures when muster changes them.
- `make tools-doc` regenerates [tools.md](tools.md).

## Running locally

Without `--enable-oauth` every call acts with the kubeconfig's identity, which only a local
development setup may do:

```sh
go run . serve --namespace agent-platform --kube-context <context>
```

The REST API listens on `:8080`, the MCP endpoint on `:8081/mcp`.
