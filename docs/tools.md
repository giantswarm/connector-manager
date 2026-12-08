# The tools

Generated from the registered tools (`make tools-doc`); through muster every tool is `x_<server>_<name>`.

| Tool | Kind |
|---|---|
| `create_connector` | write |
| `delete_connector` | write, destructive |
| `get_connector` | read-only |
| `get_info` | read-only |
| `list_connectors` | read-only |
| `restart_connector` | write |
| `suspend_connector` | write, destructive |
| `update_connector` | write, destructive |

## `create_connector`

```text
Create a connector: a muster MCPServer, written as you.

Kinds: no auth; per-person OAuth through muster (auth.type oauth), the default; a stored key (credential): an API key sent as a header, or an OAuth client registered out of band. A person enters a key on credential-api's page, never in a call: the call answers with the page (URL elicitation) and lands when repeated after the save. Admission decides which Secrets a spec may name. A credential in a plain header value is refused.
```

```json
{
  "properties": {
    "credential": {
      "additionalProperties": false,
      "description": "A stored key: an apiKey header or an oauthClient (with the spec's auth.authorizationServer). Never pass a value",
      "properties": {
        "header": {
          "description": "apiKey: the header, for example X-API-Key or Authorization",
          "type": "string"
        },
        "rotate": {
          "description": "Enter a new value of the Secret the connector names (or of secret), for every connector naming it",
          "type": "boolean"
        },
        "secret": {
          "description": "Name an existing Secret of the namespace instead of entering a value (keys api_key, or client_id and client_secret)",
          "type": "string"
        },
        "type": {
          "description": "apiKey: muster sends the value as a header. oauthClient: a client for an authorization server without CIMD or dynamic registration",
          "enum": [
            "apiKey",
            "oauthClient"
          ],
          "type": "string"
        }
      },
      "type": "object"
    },
    "dryRun": {
      "description": "Write nothing: the API server checks the write as you; mode commit shows the pull request",
      "type": "boolean"
    },
    "mode": {
      "description": "apply (default): write live as you. commit: check as you, then open a pull request as you where Flux applies it from",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Name of the connector (the MCPServer)",
      "type": "string"
    },
    "namespace": {
      "description": "Namespace of the connector; default: muster's namespace (get_info names it and the others you may use)",
      "type": "string"
    },
    "requestId": {
      "description": "Any new value starts a new credential entry after one was cancelled; the call repeated after a save keeps the same arguments",
      "type": "string"
    },
    "spec": {
      "additionalProperties": true,
      "description": "A muster MCPServer spec: type (streamable-http or sse), url, description, toolPrefix, timeout, headers, headersFrom, auth",
      "properties": {},
      "type": "object"
    }
  },
  "required": [
    "name",
    "spec"
  ],
  "type": "object"
}
```

## `delete_connector`

```text
Delete a connector, as you.

A Secret credential-api wrote for a connector (tenant-credential-connector-...) that no other connector of the namespace names is deleted with it, as you; any other Secret stays.
```

```json
{
  "properties": {
    "dryRun": {
      "description": "Write nothing: the API server checks the write as you; mode commit shows the pull request",
      "type": "boolean"
    },
    "mode": {
      "description": "apply (default): write live as you. commit: check as you, then open a pull request as you where Flux applies it from",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Name of the connector (the MCPServer)",
      "type": "string"
    },
    "namespace": {
      "description": "Namespace of the connector; default: muster's namespace (get_info names it and the others you may use)",
      "type": "string"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `get_connector`

```text
Get one connector's configuration and muster's status.

Header values are hidden; update_connector keeps a header sent back as (hidden).
```

```json
{
  "properties": {
    "name": {
      "description": "Name of the connector (the MCPServer)",
      "type": "string"
    },
    "namespace": {
      "description": "Namespace of the connector; default: muster's namespace (get_info names it and the others you may use)",
      "type": "string"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `get_info`

```text
Report this server's build and tools, the namespaces you may read connectors in and those you may write.
```

```json
{
  "properties": {},
  "required": [],
  "type": "object"
}
```

## `list_connectors`

```text
List the connectors of a namespace, with their configuration and muster's status.

Header values are hidden. managedInGit names the Flux Kustomization of a connector managed in git.
```

```json
{
  "properties": {
    "namespace": {
      "description": "Namespace of the connector; default: muster's namespace (get_info names it and the others you may use)",
      "type": "string"
    }
  },
  "required": [],
  "type": "object"
}
```

## `restart_connector`

```text
Ask muster to reconnect a connector (spec.restartRequestedAt).
```

```json
{
  "properties": {
    "dryRun": {
      "description": "Write nothing: the API server checks the write as you; mode commit shows the pull request",
      "type": "boolean"
    },
    "mode": {
      "description": "apply (default): write live as you. commit: check as you, then open a pull request as you where Flux applies it from",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Name of the connector (the MCPServer)",
      "type": "string"
    },
    "namespace": {
      "description": "Namespace of the connector; default: muster's namespace (get_info names it and the others you may use)",
      "type": "string"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `suspend_connector`

```text
Suspend a connector (spec.suspended), or resume it with suspended false.

muster disconnects a suspended connector.
```

```json
{
  "properties": {
    "dryRun": {
      "description": "Write nothing: the API server checks the write as you; mode commit shows the pull request",
      "type": "boolean"
    },
    "mode": {
      "description": "apply (default): write live as you. commit: check as you, then open a pull request as you where Flux applies it from",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Name of the connector (the MCPServer)",
      "type": "string"
    },
    "namespace": {
      "description": "Namespace of the connector; default: muster's namespace (get_info names it and the others you may use)",
      "type": "string"
    },
    "suspended": {
      "default": true,
      "description": "true (default) suspends, false resumes",
      "type": "boolean"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `update_connector`

```text
Replace a connector's spec, as you.

The approval settings, the suspension and the restart request keep their stored values; a header sent as (hidden) keeps its value. Kinds: no auth; per-person OAuth through muster (auth.type oauth), the default; a stored key (credential): an API key sent as a header, or an OAuth client registered out of band. A person enters a key on credential-api's page, never in a call: the call answers with the page (URL elicitation) and lands when repeated after the save. Admission decides which Secrets a spec may name. A credential in a plain header value is refused.
```

```json
{
  "properties": {
    "credential": {
      "additionalProperties": false,
      "description": "A stored key: an apiKey header or an oauthClient (with the spec's auth.authorizationServer). Never pass a value",
      "properties": {
        "header": {
          "description": "apiKey: the header, for example X-API-Key or Authorization",
          "type": "string"
        },
        "rotate": {
          "description": "Enter a new value of the Secret the connector names (or of secret), for every connector naming it",
          "type": "boolean"
        },
        "secret": {
          "description": "Name an existing Secret of the namespace instead of entering a value (keys api_key, or client_id and client_secret)",
          "type": "string"
        },
        "type": {
          "description": "apiKey: muster sends the value as a header. oauthClient: a client for an authorization server without CIMD or dynamic registration",
          "enum": [
            "apiKey",
            "oauthClient"
          ],
          "type": "string"
        }
      },
      "type": "object"
    },
    "dryRun": {
      "description": "Write nothing: the API server checks the write as you; mode commit shows the pull request",
      "type": "boolean"
    },
    "mode": {
      "description": "apply (default): write live as you. commit: check as you, then open a pull request as you where Flux applies it from",
      "enum": [
        "apply",
        "commit"
      ],
      "type": "string"
    },
    "name": {
      "description": "Name of the connector (the MCPServer)",
      "type": "string"
    },
    "namespace": {
      "description": "Namespace of the connector; default: muster's namespace (get_info names it and the others you may use)",
      "type": "string"
    },
    "requestId": {
      "description": "Any new value starts a new credential entry after one was cancelled; the call repeated after a save keeps the same arguments",
      "type": "string"
    },
    "spec": {
      "additionalProperties": true,
      "description": "A muster MCPServer spec: type (streamable-http or sse), url, description, toolPrefix, timeout, headers, headersFrom, auth",
      "properties": {},
      "type": "object"
    }
  },
  "required": [
    "name",
    "spec"
  ],
  "type": "object"
}
```
