# Errors

A REST error is an RFC 9457 problem with a `code`; an MCP tool error starts with `<code>: `. The codes that servers share are documented in [mcp-toolkit](https://github.com/giantswarm/mcp-toolkit/blob/main/docs/problems.md). connector-manager adds these.

## namespace_not_served

422. muster does not serve the organization's namespace: its `mcpServerNamespaceSelector` does not select it.

## Problems without a type of their own

| Status | `code` | Meaning |
|---|---|---|
| 412 | `precondition_failed` | The connector has changed since `If-Match` was read. Read it again. |
| 500 | `internal_error` | connector-manager failed. Its log has the details. |
| 504 | `timeout` | The call took too long. |
