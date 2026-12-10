package api

import (
	"net/http"
	"testing"

	"github.com/giantswarm/mcp-toolkit/openapi/openapitest"

	"github.com/giantswarm/connector-manager/internal/buildinfo"
	"github.com/giantswarm/connector-manager/internal/service"
)

// TestOpenAPIDocumentIsCurrent keeps api/openapi.yaml, which the server
// serves, equal to the document the REST operations generate.
// OPENAPI_UPDATE=1 rewrites the file (`make openapi`).
func TestOpenAPIDocumentIsCurrent(t *testing.T) {
	svc := service.New(nil, service.Config{}, nil)
	openapitest.AssertDocument(t, NewREST(svc, buildinfo.Info{Version: "docs"}, nil).mount(http.NewServeMux()), "../../api/openapi.yaml")
}
