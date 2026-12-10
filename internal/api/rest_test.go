package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/buildinfo"
	"github.com/giantswarm/connector-manager/internal/kube"
	"github.com/giantswarm/connector-manager/internal/service"
)

// unauthenticated answers every caller as one without credentials: a request
// the REST layer accepts reaches the service, which refuses it with 401.
type unauthenticated struct{}

func (unauthenticated) Own() *kube.Clients { return nil }

func (unauthenticated) Caller(context.Context) (*kube.Clients, error) {
	return nil, apperr.ErrAuthRequired
}

// TestRESTRefusals pins the statuses of the requests the REST API refuses
// before the service: every refusal 400 invalid_request, except a body member
// the route does not take (422) and a body over the limit (413). A request
// the layer accepts reaches the service (401 here), a body sent with a
// Content-Type other than JSON included. Every refusal is a problem whose
// error member carries the code, and none repeats a value the request
// carried.
func TestRESTRefusals(t *testing.T) {
	mux := http.NewServeMux()
	NewREST(service.New(unauthenticated{}, service.Config{DefaultNamespace: "agent-platform"}, nil), buildinfo.Info{Version: "test"}, nil).Register(mux)
	const sentinel = "SENTINEL-VALUE"
	for name, tc := range map[string]struct {
		method, path, body string
		contentType        string
		status             int
		code               string
	}{
		"a create reaches the service":            {http.MethodPost, "/api/v1/connectors", `{"name":"docs","spec":{},"preset":"ask-all"}`, "application/json", http.StatusUnauthorized, "auth_required"},
		"a create sent as a form is read as JSON": {http.MethodPost, "/api/v1/connectors", `{"name":"docs","spec":{},"preset":"ask-all"}`, "application/x-www-form-urlencoded", http.StatusUnauthorized, "auth_required"},
		"data after the JSON value":               {http.MethodPost, "/api/v1/connectors", `{"name":"docs","spec":{}} ` + sentinel, "application/json", http.StatusBadRequest, "invalid_request"},
		"an unknown member":                       {http.MethodPost, "/api/v1/connectors", `{"name":"docs","spec":{},"token":"` + sentinel + `"}`, "", http.StatusUnprocessableEntity, "invalid_request"},
		"a requestId on a suspend":                {http.MethodPost, "/api/v1/connectors/docs/suspend", `{"requestId":"` + sentinel + `"}`, "", http.StatusUnprocessableEntity, "invalid_request"},
		"a name on an update":                     {http.MethodPatch, "/api/v1/connectors/docs", `{"name":"other","spec":{}}`, "", http.StatusUnprocessableEntity, "invalid_request"},
		"no name":                                 {http.MethodPost, "/api/v1/connectors", `{"spec":{}}`, "", http.StatusBadRequest, "invalid_request"},
		"no spec":                                 {http.MethodPost, "/api/v1/connectors", `{"name":"docs"}`, "", http.StatusBadRequest, "invalid_request"},
		"a null spec":                             {http.MethodPatch, "/api/v1/connectors/docs", `{"spec":null}`, "", http.StatusBadRequest, "invalid_request"},
		"a spec that is no object":                {http.MethodPost, "/api/v1/connectors", `{"name":"docs","spec":"` + sentinel + `"}`, "", http.StatusBadRequest, "invalid_request"},
		"a dryRun that is no boolean":             {http.MethodPost, "/api/v1/connectors", `{"name":"docs","spec":{},"dryRun":"yes"}`, "", http.StatusBadRequest, "invalid_request"},
		"a requestId over 128 characters":         {http.MethodPost, "/api/v1/connectors", `{"name":"docs","spec":{},"requestId":"` + strings.Repeat("r", 129) + `"}`, "", http.StatusBadRequest, "invalid_request"},
		"a delete's dryRun that is no boolean":    {http.MethodDelete, "/api/v1/connectors/docs?dryRun=maybe", "", "", http.StatusBadRequest, "invalid_request"},
		"no JSON":                                 {http.MethodPost, "/api/v1/connectors", `{"name":`, "", http.StatusBadRequest, "invalid_request"},
		"an empty create":                         {http.MethodPost, "/api/v1/connectors", "", "", http.StatusBadRequest, "invalid_request"},
		"a body over the limit":                   {http.MethodPost, "/api/v1/connectors", `{"name":"` + strings.Repeat("n", maxBodyBytes) + `","spec":{}}`, "", http.StatusRequestEntityTooLarge, "request_too_large"},
		"an empty suspend reaches the service":    {http.MethodPost, "/api/v1/connectors/docs/suspend", "", "", http.StatusUnauthorized, "auth_required"},
		"an empty restart reaches the service":    {http.MethodPost, "/api/v1/connectors/docs/restart", "", "", http.StatusUnauthorized, "auth_required"},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, strings.NewReader(tc.body))
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
			var answer struct {
				Status int `json:"status"`
				Error  struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer), rec.Body.String())
			assert.Equal(t, tc.status, answer.Status)
			assert.Equal(t, tc.code, answer.Error.Code)
			assert.NotEmpty(t, answer.Error.Message)
			assert.NotContains(t, rec.Body.String(), sentinel)
		})
	}
}
