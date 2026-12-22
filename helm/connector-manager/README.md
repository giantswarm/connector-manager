# connector-manager

The author of the connectors muster serves (muster MCPServers), as the person who calls, live or through a pull request.

**Homepage:** <https://github.com/giantswarm/connector-manager>

## Source Code

* <https://github.com/giantswarm/connector-manager>

## Requirements

| Repository | Name | Version |
|------------|------|---------|
| oci://gsoci.azurecr.io/charts/giantswarm | helm-mcp-lib | 0.14.2 |

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| image.registry | string | `"gsoci.azurecr.io"` | Registry of the image (formerly `registry.domain`). |
| image.repository | string | `"giantswarm/connector-manager"` | Repository of the image (formerly `image.name`). |
| image.tag | string | `""` | Image tag; empty is the chart's appVersion. |
| image.pullPolicy | string | `"IfNotPresent"` |  |
| replicaCount | int | `1` |  |
| logging.verbose | bool | `false` | Debug logging. |
| service.type | string | `"ClusterIP"` |  |
| service.port | int | `8080` | Port of the REST API (the portal, through the gateway) and the health endpoints. |
| service.mcpPort | int | `8081` | Port of the MCP endpoint, a listener of its own that the network policy opens to muster alone. |
| mcp | object | `{"allowedHosts":[],"allowedOrigins":[],"path":"/mcp"}` | The MCP endpoint's path, and the hosts and browser origins both listeners accept, rendered into MCP_ALLOWED_HOSTS and MCP_ALLOWED_ORIGINS by helm-mcp-lib. The schema is the library's `mcp` schema at the tag of the helm-mcp-lib version Chart.yaml depends on: keep the two equal. |
| mcp.path | string | `"/mcp"` | Path of the MCP endpoint. |
| mcp.allowedHosts | list | `[]` | Host header values both listeners are reached by (MCP_ALLOWED_HOSTS). Empty: only a request on a loopback listener has its Host checked. With any listed, every request's Host must be one of them or a loopback host, the Service names muster and the gateway call included. |
| mcp.allowedOrigins | list | `[]` | Browser origins both listeners trust for cross-origin requests (MCP_ALLOWED_ORIGINS), each scheme://host[:port]. A request with no Origin header, such as the portal backend's or muster's, is not affected. |
| namespaces.default | string | `""` | muster's namespace, a namespace of the platform's Public connectors (the tools without `organization`), and where the registration goes. Empty is the release namespace. |
| namespaces.public | string | `""` | The Platform public namespace (`public-agents`) once the installation's Change-over is on: new Public connectors go there, except one that forwards the person's identity, which goes to muster's namespace. Public connectors are found in either namespace. Empty: new Public connectors go to muster's namespace. |
| namespaces.selector | string | `nil` | muster's `mcpServerNamespaceSelector`: the organizations' namespaces whose connectors muster serves, as a label selector (matchLabels, matchExpressions). null: none (organizations off); `{}`: every namespace. Keep it equal to muster's, or the two disagree on what is served. |
| namespaces.flux | string | `""` | The namespace whose Flux Kustomizations commit mode follows into a namespace that Flux did not create, by `spec.targetNamespace`: agent-platform-operator's Kustomizations of the organization namespaces (the agent-platform chart's `agentPlatformOrganizations.fluxNamespace`). Only Kustomizations there are read: the chart grants `list` on them there only. Name one that only the platform writes. Empty: such a namespace has no commit target. |
| oauth | object | `{"authorizationServer":{"enabled":false},"enabled":true,"encryptionKey":{"secretKeyRef":{"key":"encryption-key","name":""}},"resourceServer":{"authorizationServers":[],"requireResourceAccessTokens":false,"trustedIssuers":[]}}` | mcp-oauth's settings in helm-mcp-lib's layout (`oauth.authorizationServer.openIDProvider`, `oauth.resourceServer`, `oauth.encryptionKey`; see helm-mcp-lib's `oauth` schema), rendered into the `OAUTH_*` environment by the library. connector-manager is a resource server only: it requires the person's ID token on both listeners, validates it against the OpenID Provider's keys and presents it at the Kubernetes API. It trusts only the issuers `oauth.resourceServer.trustedIssuers` lists: required with oauth.enabled. Off, calls act with the ServiceAccount, which may write no connector: for a local development setup only. With no `oauth.encryptionKey.secretKeyRef.name`, the chart generates this server's own key in `<fullname>-oauth-encryption-key` and mounts it; an offline render (`helm template`) carries no key, so name a Secret of your own where manifests are rendered offline. The schema is the library's `oauth` schema at the tag of the helm-mcp-lib version Chart.yaml depends on: keep the two equal. |
| helm-mcp-lib | object | `{}` | The key Helm adds for the helm-mcp-lib dependency; the library reads the chart's own values, not this. |
| github.apiURL | string | `"https://api.github.com"` | GitHub REST API base URL for commit mode. |
| github.tokenExchange.tokenEndpoint | string | `""` | RFC 8693 endpoint of muster's token broker that releases the person's GitHub App user access token. Empty: commit mode is off. |
| github.tokenExchange.audience | string | `""` | The provider App (muster's name) whose grant the broker releases. |
| github.tokenExchange.clientID | string | `""` | The exchange client's ID; empty reads `client-id` of existingSecret. |
| github.tokenExchange.existingSecret | string | `""` | Secret with the exchange client's `client-secret` (and `client-id`). |
| github.tokenExchange.caSecretName | string | `""` | Secret with a CA bundle (`ca.crt`) for the broker. |
| credentials.apiURL | string | `""` | Base URL of credential-api's manager API, normally its in-cluster Service: where a person enters a connector's key (an API key, or an OAuth client's ID and secret) on credential-api's own page. Empty: a connector names an existing Secret only. Needs `oauth.enabled`, whose `oauth.encryptionKey` (generated unless a Secret is named) seals the page's requestState, and connector-manager's ServiceAccount bound to credential-api's `credential-api:manager` ClusterRole by a RoleBinding in each namespace it writes connectors' keys in. |
| credentials.audience | string | `"credential-api"` | Audience of the projected ServiceAccount token connector-manager sends to credential-api: credential-api's `audience`. |
| credentials.expirationSeconds | int | `3600` | Lifetime of that token, in seconds; the kubelet renews it before it expires. |
| muster.url | string | `""` | muster's public URL (its `oauth.mcpClient.publicUrl`): the redirect URI an OAuth client registers starts with it. Empty: answers name no redirect URI. |
| muster.oauthCallbackPath | string | `"/oauth/proxy/callback"` | muster's `oauth.mcpClient.callbackPath`: the callback of the connectors of muster's namespace. A connector of another namespace signs in through `/oauth/ns/<namespace>/callback`. |
| muster.mcpServer.enabled | bool | `true` | Register connector-manager in muster (its MCPServer in muster's namespace), so muster offers its tools. |
| muster.mcpServer.name | string | `"connector-manager"` |  |
| muster.mcpServer.autoStart | bool | `true` |  |
| muster.mcpServer.description | string | `"Create, change, suspend, restart and remove the connectors muster serves"` |  |
| muster.mcpServer.displayName | string | `"Connectors"` | `ui.giantswarm.io/display-name` of the registration. |
| muster.mcpServer.labels | object | `{}` | Further labels of the registration. |
| muster.mcpServer.auth.forwardToken | bool | `true` | muster forwards the session's ID token, which connector-manager presents at the Kubernetes API. |
| muster.mcpServer.auth.requiredAudiences | list | `[]` | Audiences muster requests at login for the Kubernetes API server; empty is `global.identity.kubernetes.audiences`. The OpenID Provider's entry in `oauth.resourceServer.trustedIssuers` must list each in its `audiences`. |
| muster.mcpServer.approval | object | `{"rule":"Ask","tools":{"create_connector":"Ask","delete_connector":"Ask","get_connector":"Allow","list_connectors":"Allow","replace_connector_credential":"Ask","restart_connector":"Ask","set_connector_approval":"Ask","suspend_connector":"Ask","update_connector":"Ask"}}` | The registration's tool approval (`spec.approval`). Every tool is listed: reads Allow, writes Ask, since a write can point muster's traffic somewhere else. `null` renders none. |
| rbac.create | bool | `true` | The ServiceAccount's ClusterRole: read Organizations, namespaces and Flux Kustomizations and GitRepositories, and with `namespaces.flux` a Role there that lists Kustomizations. Nothing else: no connector, no Secret. |
| serviceAccount.create | bool | `true` |  |
| serviceAccount.name | string | `""` | Name; empty is the release's full name. |
| networkPolicy.enabled | bool | `true` |  |
| networkPolicy.ingress | list | `[{"from":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}},"podSelector":{"matchLabels":{"app.kubernetes.io/instance":"alloy-metrics","app.kubernetes.io/name":"alloy"}}}],"ports":[{"port":"metrics","protocol":"TCP"}]}]` | Further ingress rules (NetworkPolicyIngressRules), after the chart's own for `musterPeers` and `gatewayPeers`: by default Alloy's scrape of the metrics port. helm-mcp-lib's default rules never apply: an empty list or null adds none. |
| networkPolicy.musterPeers | list | `[{"podSelector":{"matchLabels":{"app.kubernetes.io/name":"muster"}}}]` | Peers admitted to the MCP port: muster's pods. |
| networkPolicy.gatewayPeers | list | `[]` | Peers admitted to the REST port: the gateway in front of the HTTPRoute. |
| networkPolicy.allowEgressHTTPS | bool | `true` | Egress to the Kubernetes API, the OpenID Provider's JWKS, muster's broker and GitHub (TCP 443 and 6443). |
| networkPolicy.credentialAPI.peers | list | `[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"agent-platform-credential-api"}},"podSelector":{"matchLabels":{"app.kubernetes.io/name":"credential-api"}}}]` | Peers of credential-api's pods, admitted for egress when `credentials.apiURL` is set: by default credential-api in its agent-platform namespace. |
| networkPolicy.credentialAPI.port | int | `8080` | credential-api's container port. |
| ciliumNetworkPolicy.enabled | bool | `false` | The chart renders no CiliumNetworkPolicy, also when the platform's cluster values turn this on: helm-mcp-lib's would admit muster from the release namespace only, and no gateway. |
| httpRoute.enabled | bool | `false` | Expose the REST API (`/api/v1` only) through a Gateway API HTTPRoute. The MCP endpoint is never exposed. |
| httpRoute.parentRefs | list | `[]` |  |
| httpRoute.hostnames | list | `[]` |  |
| podSecurityContext | object | `{"runAsNonRoot":true,"seccompProfile":{"type":"RuntimeDefault"}}` | The pod's securityContext over helm-mcp-lib's defaults, whose fsGroup lets the server read the 0440 files of the `oauth` volume. |
| securityContext.readOnlyRootFilesystem | bool | `true` |  |
| securityContext.allowPrivilegeEscalation | bool | `false` |  |
| securityContext.runAsNonRoot | bool | `true` |  |
| securityContext.runAsUser | int | `1000` |  |
| securityContext.runAsGroup | int | `1000` |  |
| securityContext.capabilities.drop[0] | string | `"ALL"` |  |
| securityContext.seccompProfile.type | string | `"RuntimeDefault"` |  |
| resources | object | `{"limits":{"cpu":"500m","ephemeral-storage":"256Mi","memory":"256Mi"},"requests":{"cpu":"20m","ephemeral-storage":"64Mi","memory":"64Mi"}}` | The server container's resources, as written: null removes a key. The memory limit also sets GOMEMLIMIT (85% of it). |

## Trusted issuer

With `oauth.enabled`, connector-manager accepts only the ID tokens of the
issuers `oauth.resourceServer.trustedIssuers` lists, and the render fails
without one. helm-mcp-lib no longer derives a trusted issuer from the OpenID
Provider (`global.identity`): the deployer lists the platform's OpenID
Provider with `openIDProvider: true` and the clients that forward ID tokens
as `audiences`, the portal's client and every audience muster requests for
the Kubernetes API (`muster.mcpServer.auth.requiredAudiences`, else
`global.identity.kubernetes.audiences`):

```yaml
oauth:
  resourceServer:
    authorizationServers: [https://dex.example.com]
    trustedIssuers:
      - issuer: https://dex.example.com
        jwksURI: https://dex.example.com/keys
        openIDProvider: true
        audiences: [agent-platform, dex-k8s-authenticator]
        # Required with openIDProvider: the typ of the provider's ID tokens
        # (Dex: JWT, or none). mcp-oauth refuses to start without it.
        acceptedTypHeaders: ["", JWT]
        # Where the provider's JWKS resolves to a private address, and its CA:
        allowPrivateIPJWKSHosts: [dex.example.com]
        certificateAuthority:
          secretKeyRef:
            name: dex-ca
            key: ca.crt
```

## Renamed values

The Deployment is helm-mcp-lib's, which reads the image from its own keys:

| Before | Now |
|--------|-----|
| `registry.domain` | `image.registry` |
| `image.name` | `image.repository` |

## CI values

`ci/ci-values.yaml` holds the values the CI render (`helm template` in app-build-suite) needs beyond the defaults, such as a `required` value without a default.
