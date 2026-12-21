# The tools

Generated from the registered tools (`make tools-doc`); through muster every tool is `x_<server>_<name>`.

| Tool | Kind |
|---|---|
| `create_connector` | write |
| `delete_connector` | write, destructive |
| `get_connector` | read-only |
| `list_connectors` | read-only |
| `replace_connector_credential` | write, destructive |
| `restart_connector` | write |
| `set_connector_approval` | write, destructive |
| `suspend_connector` | write, destructive |
| `update_connector` | write, destructive |

## `create_connector`

```text
Create a connector: a muster MCPServer, written as you.

Needs preset or approval. spec.autoStart is true when left out; false waits for restart_connector. Kinds: no auth; per-person OAuth (auth.type oauth), the default; a Secret's key: headersFrom (API key) or auth.authorizationServer.clientCredentialsSecretRef (OAuth client). A reference without a Secret name (keep valueFrom.key) asks a person for a new key on credential-api's page (URL elicitation); repeat the call after the save. Plain header credentials are refused.
```

```json
{
  "properties": {
    "approval": {
      "additionalProperties": false,
      "description": "Explicit settings {rule, tools: {<tool>: setting}}: rule covers every tool without an entry, new ones too; not with preset",
      "properties": {
        "rule": {
          "enum": [
            "Allow",
            "Ask",
            "Block"
          ],
          "type": "string"
        },
        "tools": {
          "additionalProperties": {
            "enum": [
              "Allow",
              "Ask",
              "Block"
            ],
            "type": "string"
          },
          "type": "object"
        }
      },
      "type": "object"
    },
    "displayName": {
      "description": "The name people see in place of name",
      "type": "string"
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
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Without it: the platform's Public connectors.",
      "type": "string"
    },
    "preset": {
      "description": "A preset: recommended, allow-all, ask-all; a new connector lists no tools, so only its rule is written; not with approval",
      "enum": [
        "recommended",
        "allow-all",
        "ask-all"
      ],
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
    },
    "requestId": {
      "description": "Any new value starts a new key entry after one was cancelled; the call repeated after a save keeps the same arguments",
      "type": "string"
    },
    "spec": {
      "additionalProperties": true,
      "description": "A muster MCPServer spec: type (streamable-http or sse), url, description, toolPrefix, timeout, headers, headersFrom, auth",
      "properties": {},
      "type": "object"
    },
    "tags": {
      "description": "Words UIs filter and group the connector by",
      "items": {
        "maxLength": 63,
        "pattern": "^[a-z0-9]+(-[a-z0-9]+)*$",
        "type": "string"
      },
      "maxItems": 50,
      "type": "array",
      "uniqueItems": true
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

A Secret the connector names stays.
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
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Without it: the platform's Public connectors.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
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

Header values are hidden; update_connector keeps a header sent back as (hidden). A connector's permissions: updateConnector (update, suspend, restart, set approval) and deleteConnector, each a Kubernetes access review as you; left out when not known. A hint: the write still checks as you.
```

```json
{
  "properties": {
    "name": {
      "description": "Name of the connector (the MCPServer)",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Without it: the platform's Public connectors.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `list_connectors`

```text
List an organization's connectors, or the platform's Public connectors, with their configuration and muster's status.

Header values are hidden. kustomization names the Flux Kustomization (namespace/name) that applies a connector from git. A connector's permissions: updateConnector (update, suspend, restart, set approval) and deleteConnector, each a Kubernetes access review as you; left out when not known. A hint: the write still checks as you. permissions.createConnectors: where create_connector puts a new one of this owner.
```

```json
{
  "properties": {
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Without it: the platform's Public connectors.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
    }
  },
  "required": [],
  "type": "object"
}
```

## `replace_connector_credential`

```text
Replace an existing shared connector credential.

Name the Secret in name. Enter the replacement through credential-api. In commit mode the pull request changes the encrypted Secret only.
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
      "description": "Existing connector credential Secret name",
      "type": "string"
    },
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Without it: the platform's Public connectors.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
    },
    "requestId": {
      "description": "Any new value starts a new key entry after one was cancelled; the call repeated after a save keeps the same arguments",
      "type": "string"
    }
  },
  "required": [
    "name"
  ],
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
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Without it: the platform's Public connectors.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```

## `set_connector_approval`

```text
Set a connector's approval settings (spec.approval), as you: per tool Allow, Ask or Block, and a rule for the rest.

muster enforces them: Allow runs, Ask asks a person first, Block hides the tool. Pass approval, or a preset that expands, once, from tools: the connector's tools as muster's catalogue lists them. Without tools only the preset's rule is written.
```

```json
{
  "properties": {
    "approval": {
      "additionalProperties": false,
      "description": "Explicit settings {rule, tools: {<tool>: setting}}: rule covers every tool without an entry, new ones too; not with preset",
      "properties": {
        "rule": {
          "enum": [
            "Allow",
            "Ask",
            "Block"
          ],
          "type": "string"
        },
        "tools": {
          "additionalProperties": {
            "enum": [
              "Allow",
              "Ask",
              "Block"
            ],
            "type": "string"
          },
          "type": "object"
        }
      },
      "type": "object"
    },
    "dryRun": {
      "description": "Write nothing: the API server checks the write as you; mode commit shows the pull request",
      "type": "boolean"
    },
    "etag": {
      "description": "The etag get_connector or list_connectors answered: refused (conflict) when the connector changed since; read it again with get_connector",
      "type": "string"
    },
    "ifMatch": {
      "description": "Renamed to etag; this name will be removed. Refused (precondition_failed) when the connector changed since; ignored with etag",
      "type": "string"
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
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Without it: the platform's Public connectors.",
      "type": "string"
    },
    "preset": {
      "description": "A preset: recommended, allow-all, ask-all; not with approval",
      "enum": [
        "recommended",
        "allow-all",
        "ask-all"
      ],
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
    },
    "tools": {
      "description": "With preset: the connector's tools from muster's catalogue, each {name, annotations}, name without muster's prefix",
      "items": {
        "properties": {
          "annotations": {
            "type": "object"
          },
          "name": {
            "type": "string"
          }
        },
        "required": [
          "name"
        ],
        "type": "object"
      },
      "type": "array"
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
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Without it: the platform's Public connectors.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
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
Change spec fields, displayName or tags sent, as you; others stay.

A spec field replaces its whole value; "", [] or {} clears it, null removes it (not autoStart). Approval, suspension, restart and a header sent as (hidden) stay. Kinds: no auth; per-person OAuth (auth.type oauth), the default; a Secret's key: headersFrom (API key) or auth.authorizationServer.clientCredentialsSecretRef (OAuth client). A reference without a Secret name (keep valueFrom.key) asks a person for a new key on credential-api's page (URL elicitation); repeat the call after the save. Plain header credentials are refused.
```

```json
{
  "properties": {
    "displayName": {
      "description": "The name people see in place of name; \"\" or null removes it, left out keeps it",
      "type": "string"
    },
    "dryRun": {
      "description": "Write nothing: the API server checks the write as you; mode commit shows the pull request",
      "type": "boolean"
    },
    "etag": {
      "description": "The etag get_connector or list_connectors answered: refused (conflict) when the connector changed since; read it again with get_connector",
      "type": "string"
    },
    "ifMatch": {
      "description": "Renamed to etag; this name will be removed. Refused (precondition_failed) when the connector changed since; ignored with etag",
      "type": "string"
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
    "organization": {
      "description": "The organization's name (its Organization). Omit for the platform. Without it: the platform's Public connectors.",
      "type": "string"
    },
    "public": {
      "description": "With organization: its public namespace, shared with every person on the installation, in place of its own (default false).",
      "type": "boolean"
    },
    "requestId": {
      "description": "Any new value starts a new key entry after one was cancelled; the call repeated after a save keeps the same arguments",
      "type": "string"
    },
    "spec": {
      "additionalProperties": true,
      "description": "A muster MCPServer spec: type (streamable-http or sse), url, description, toolPrefix, timeout, headers, headersFrom, auth; only the fields passed",
      "properties": {},
      "type": "object"
    },
    "tags": {
      "description": "Words UIs filter and group the connector by; replaces the stored list, [] or null removes it, left out keeps it",
      "items": {
        "maxLength": 63,
        "pattern": "^[a-z0-9]+(-[a-z0-9]+)*$",
        "type": "string"
      },
      "type": "array",
      "uniqueItems": true
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
```
