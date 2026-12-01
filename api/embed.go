// Package api publishes the connector-manager API contract. The server
// serves it at /api/v1/openapi.yaml.
package api

import _ "embed"

// OpenAPI is the REST contract.
//
//go:embed openapi.yaml
var OpenAPI []byte
