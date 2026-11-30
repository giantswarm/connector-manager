# connector-manager

The author of the connectors muster serves (muster MCPServers), as the person who calls, live or through a pull request.

**Homepage:** <https://github.com/giantswarm/connector-manager>

## Source Code

* <https://github.com/giantswarm/connector-manager>

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| image.name | string | `"giantswarm/connector-manager"` |  |
| image.tag | string | `""` | Image tag; empty is the chart's appVersion. |
| image.pullPolicy | string | `"IfNotPresent"` |  |
| registry.domain | string | `"gsoci.azurecr.io"` |  |
| replicaCount | int | `1` |  |
| logging.verbose | bool | `false` | Debug logging. |
| service.type | string | `"ClusterIP"` |  |
| service.port | int | `8080` | Port of the REST API (the portal, through the gateway) and the health endpoints. |
| service.mcpPort | int | `8081` | Port of the MCP endpoint, a listener of its own that the network policy opens to muster alone. |
| mcp.path | string | `"/mcp"` | Path of the MCP endpoint. |
| namespaces.default | string | `""` | muster's namespace, where a call that names no namespace acts and where the registration goes. Empty is the release namespace. |
| namespaces.selector | string | `nil` | muster's `mcpServerNamespaceSelector`: the other namespaces whose connectors muster serves, as a label selector (matchLabels, matchExpressions). null: none (organizations off); `{}`: every namespace. Keep it equal to muster's, or the two disagree on what is served. |
| oauth.enabled | bool | `true` | Require the person's ID token on both listeners and act as the person at the Kubernetes API. Off, calls act with the ServiceAccount, which may write no connector: for a local development setup only. |
| oauth.issuer | string | `""` | Public base URL of this server (`OAUTH_ISSUER`); empty derives `https://<fullname>.<global.domain>`. |
| oauth.idp.issuer | string | `""` | Issuer of the OpenID Provider people sign in with (Dex); empty is `global.identity.issuerUrl`. |
| oauth.idp.audiences | list | `[]` | Audiences of the ID tokens accepted besides `muster.mcpServer.auth.requiredAudiences`; empty is `global.identity.clientId`, the portal's client. |
| oauth.idp.caSecret.name | string | `""` | Secret with the CA bundle of a provider with a private certificate. |
| oauth.idp.caSecret.key | string | `"ca.crt"` |  |
| github.apiURL | string | `"https://api.github.com"` | GitHub REST API base URL for commit mode. |
| github.tokenExchange.tokenEndpoint | string | `""` | RFC 8693 endpoint of muster's token broker that releases the person's GitHub App user access token. Empty: commit mode is off. |
| github.tokenExchange.audience | string | `""` | The provider App (muster's name) whose grant the broker releases. |
| github.tokenExchange.clientID | string | `""` | The exchange client's ID; empty reads `client-id` of existingSecret. |
| github.tokenExchange.existingSecret | string | `""` | Secret with the exchange client's `client-secret` (and `client-id`). |
| github.tokenExchange.caSecretName | string | `""` | Secret with a CA bundle (`ca.crt`) for the broker. |
| muster.mcpServer.enabled | bool | `true` | Register connector-manager in muster (its MCPServer in muster's namespace), so muster offers its tools. |
| muster.mcpServer.name | string | `"connector-manager"` |  |
| muster.mcpServer.autoStart | bool | `true` |  |
| muster.mcpServer.description | string | `"Create, change, suspend, restart and remove the connectors muster serves"` |  |
| muster.mcpServer.displayName | string | `"Connectors"` | `ui.giantswarm.io/display-name` of the registration. |
| muster.mcpServer.labels | object | `{}` | Further labels of the registration. |
| muster.mcpServer.auth.forwardToken | bool | `true` | muster forwards the session's ID token, which connector-manager presents at the Kubernetes API. |
| muster.mcpServer.auth.requiredAudiences | list | `[]` | Audiences muster requests at login for the Kubernetes API server; empty is `global.identity.kubernetes.audiences`. |
| muster.mcpServer.approval | object | `{"rule":"Ask","tools":{"create_connector":"Ask","delete_connector":"Ask","get_connector":"Allow","get_info":"Allow","list_connectors":"Allow","restart_connector":"Ask","suspend_connector":"Ask","update_connector":"Ask"}}` | The registration's tool approval (`spec.approval`). Every tool is listed: reads Allow, writes Ask, since a write can point muster's traffic somewhere else. `null` renders none. |
| rbac.create | bool | `true` | The ServiceAccount's ClusterRole: read namespaces and Flux Kustomizations and GitRepositories. Nothing else: no connector, no Secret. |
| serviceAccount.create | bool | `true` |  |
| serviceAccount.name | string | `""` | Name; empty is the release's full name. |
| networkPolicy.enabled | bool | `true` |  |
| networkPolicy.musterPeers | list | `[{"podSelector":{"matchLabels":{"app.kubernetes.io/name":"muster"}}}]` | Peers admitted to the MCP port: muster's pods. |
| networkPolicy.gatewayPeers | list | `[]` | Peers admitted to the REST port: the gateway in front of the HTTPRoute. |
| networkPolicy.allowEgressHTTPS | bool | `true` | Egress to the Kubernetes API, the OpenID Provider's JWKS, muster's broker and GitHub (TCP 443 and 6443). |
| httpRoute.enabled | bool | `false` | Expose the REST API (`/api/v1` only) through a Gateway API HTTPRoute. The MCP endpoint is never exposed. |
| httpRoute.parentRefs | list | `[]` |  |
| httpRoute.hostnames | list | `[]` |  |
| podSecurityContext.runAsNonRoot | bool | `true` |  |
| podSecurityContext.seccompProfile.type | string | `"RuntimeDefault"` |  |
| securityContext.readOnlyRootFilesystem | bool | `true` |  |
| securityContext.allowPrivilegeEscalation | bool | `false` |  |
| securityContext.runAsNonRoot | bool | `true` |  |
| securityContext.runAsUser | int | `1000` |  |
| securityContext.runAsGroup | int | `1000` |  |
| securityContext.capabilities.drop[0] | string | `"ALL"` |  |
| securityContext.seccompProfile.type | string | `"RuntimeDefault"` |  |
| resources.requests.cpu | string | `"20m"` |  |
| resources.requests.memory | string | `"64Mi"` |  |
| resources.limits.cpu | string | `"500m"` |  |
| resources.limits.memory | string | `"256Mi"` |  |

## CI values

`ci/ci-values.yaml` holds the values the CI render (`helm template` in app-build-suite) needs beyond the defaults, such as a `required` value without a default.
