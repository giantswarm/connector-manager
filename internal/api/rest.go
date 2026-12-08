// Package api exposes the service twice: REST/JSON under /api/v1 for the
// portal, and MCP tools for muster. Both call the same service methods and
// answer the same shapes, so they cannot drift apart.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-toolkit/httpx"

	spec "github.com/giantswarm/connector-manager/api"
	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/buildinfo"
	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/gitops"
	"github.com/giantswarm/connector-manager/internal/service"
)

// Prefix is the REST base path.
const Prefix = "/api/v1"

const maxBodyBytes = 1 << 20

// REST serves the JSON API.
type REST struct {
	svc   *service.Service
	build buildinfo.Info
	log   *slog.Logger
}

// NewREST builds the REST handler set.
func NewREST(svc *service.Service, build buildinfo.Info, log *slog.Logger) *REST {
	if log == nil {
		log = slog.Default()
	}
	return &REST{svc: svc, build: build, log: log}
}

// Register mounts the routes on mux.
func (h *REST) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+Prefix+"/openapi.yaml", h.getOpenAPI)
	mux.HandleFunc("GET "+Prefix+"/info", h.getInfo)
	mux.HandleFunc("GET "+Prefix+"/connectors", h.list)
	mux.HandleFunc("POST "+Prefix+"/connectors", h.create)
	mux.HandleFunc("GET "+Prefix+"/connectors/{name}", h.get)
	mux.HandleFunc("PUT "+Prefix+"/connectors/{name}", h.update)
	mux.HandleFunc("DELETE "+Prefix+"/connectors/{name}", h.deleteConnector)
	mux.HandleFunc("POST "+Prefix+"/connectors/{name}/suspend", h.suspend)
	mux.HandleFunc("POST "+Prefix+"/connectors/{name}/restart", h.restart)
}

// writeRequest is the body of the write routes. Name is create's; the
// other routes take it from the path.
type writeRequest struct {
	Name      string          `json:"name,omitempty"`
	Namespace string          `json:"namespace,omitempty"`
	Spec      json.RawMessage `json:"spec,omitempty"`
	DryRun    bool            `json:"dryRun,omitempty"`
	Mode      string          `json:"mode,omitempty"`
	// Suspended is suspend's: true (the default) suspends, false resumes.
	Suspended *bool `json:"suspended,omitempty"`
}

// headerIdempotencyKey is the HTTP Idempotency-Key header
// (draft-ietf-httpapi-idempotency-key-header) of create and update: the
// repeated request with the same key and body finds the same credential
// operation, and a new key starts a new one after one was cancelled or ended
// uncertain.
const headerIdempotencyKey = "Idempotency-Key"

func (r writeRequest) write(name string) service.Write {
	return service.Write{Namespace: r.Namespace, Name: name, Mode: r.Mode, DryRun: r.DryRun}
}

// credentialWrite is the write of create and update, with the credential
// operation it may open bound to the person, the OAuth client, the route, the
// body and the Idempotency-Key header.
func (r writeRequest) credentialWrite(ctx context.Context, name, route string, body []byte, idempotencyKey string) (context.Context, service.Write, error) {
	w := r.write(name)
	if len(idempotencyKey) > maxIdempotencyKeyLength {
		return ctx, w, fmt.Errorf("%w: %s must be at most %d characters", apperr.ErrInvalid, headerIdempotencyKey, maxIdempotencyKeyLength)
	}
	clientID := ""
	if user, ok := handler.UserInfoFromContext(ctx); ok && user != nil {
		clientID = user.ClientID
	}
	bound, err := json.Marshal([]string{string(body), idempotencyKey})
	if err != nil {
		return ctx, w, fmt.Errorf("%w: the request cannot be bound to a credential operation", apperr.ErrInvalid)
	}
	return service.ContextWithRequest(ctx, route, string(bound), clientID), w, nil
}

func (r writeRequest) spec() (connector.Spec, error) {
	if len(bytes.TrimSpace(r.Spec)) == 0 || bytes.Equal(bytes.TrimSpace(r.Spec), []byte("null")) {
		return nil, fmt.Errorf("%w: spec is required", apperr.ErrInvalid)
	}
	return connector.DecodeSpec(r.Spec)
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Apps are the provider Apps (muster's names) the person must grant,
	// with code grant_required.
	Apps []string `json:"apps,omitempty"`
}

func (h *REST) getOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = w.Write(spec.OpenAPI)
}

func (h *REST) getInfo(w http.ResponseWriter, r *http.Request) {
	namespaces, err := h.svc.Namespaces(r.Context())
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, Info{
		Version: h.build.Version, Commit: h.build.Commit, Built: h.build.Date, Tools: ToolNames(),
		DefaultNamespace: h.svc.DefaultNamespace(), Namespaces: namespaces, CommitMode: h.svc.CommitEnabled(),
	})
}

func (h *REST) list(w http.ResponseWriter, r *http.Request) {
	connectors, err := h.svc.List(r.Context(), r.URL.Query().Get(argNamespace))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"connectors": connectors})
}

func (h *REST) get(w http.ResponseWriter, r *http.Request) {
	c, err := h.svc.Get(r.Context(), r.URL.Query().Get(argNamespace), r.PathValue(argName))
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *REST) create(w http.ResponseWriter, r *http.Request) {
	req, body, ok := h.decodeBody(w, r)
	if !ok {
		return
	}
	s, err := req.spec()
	if err != nil {
		h.writeError(w, err)
		return
	}
	ctx, write, err := req.credentialWrite(r.Context(), req.Name, ToolCreateConnector, body, r.Header.Get(headerIdempotencyKey))
	if err != nil {
		h.writeError(w, err)
		return
	}
	res, err := h.svc.Create(ctx, write, s)
	h.writeResult(w, res, err, http.StatusCreated)
}

func (h *REST) update(w http.ResponseWriter, r *http.Request) {
	req, body, ok := h.decodeBody(w, r)
	if !ok {
		return
	}
	s, err := req.spec()
	if err != nil {
		h.writeError(w, err)
		return
	}
	name := r.PathValue(argName)
	ctx, write, err := req.credentialWrite(r.Context(), name, ToolUpdateConnector+"/"+name, body, r.Header.Get(headerIdempotencyKey))
	if err != nil {
		h.writeError(w, err)
		return
	}
	res, err := h.svc.Update(ctx, write, s)
	h.writeResult(w, res, err, http.StatusOK)
}

func (h *REST) deleteConnector(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	dryRun := false
	if raw := query.Get(argDryRun); raw != "" {
		var err error
		if dryRun, err = strconv.ParseBool(raw); err != nil {
			h.writeError(w, fmt.Errorf("%w: dryRun %q: true or false", apperr.ErrInvalid, raw))
			return
		}
	}
	res, err := h.svc.Delete(r.Context(), service.Write{Namespace: query.Get(argNamespace), Name: r.PathValue(argName), Mode: query.Get(argMode), DryRun: dryRun})
	h.writeResult(w, res, err, http.StatusOK)
}

func (h *REST) suspend(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decode(w, r)
	if !ok {
		return
	}
	suspended := req.Suspended == nil || *req.Suspended
	res, err := h.svc.Suspend(r.Context(), req.write(r.PathValue(argName)), suspended)
	h.writeResult(w, res, err, http.StatusOK)
}

func (h *REST) restart(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decode(w, r)
	if !ok {
		return
	}
	res, err := h.svc.Restart(r.Context(), req.write(r.PathValue(argName)))
	h.writeResult(w, res, err, http.StatusOK)
}

// decode reads a write's JSON body; an empty body is an empty request.
func (h *REST) decode(w http.ResponseWriter, r *http.Request) (writeRequest, bool) {
	req, _, ok := h.decodeBody(w, r)
	return req, ok
}

// decodeBody reads a write's JSON body, and answers it as read.
func (h *REST) decodeBody(w http.ResponseWriter, r *http.Request) (writeRequest, []byte, bool) {
	var req writeRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		h.writeError(w, fmt.Errorf("%w: read body: %w", apperr.ErrInvalid, err))
		return req, nil, false
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return req, body, true
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		h.writeError(w, fmt.Errorf("%w: invalid JSON: %v", apperr.ErrInvalid, err))
		return req, nil, false
	}
	return req, body, true
}

func (h *REST) writeResult(w http.ResponseWriter, res *service.Result, err error, status int) {
	if err != nil {
		h.writeError(w, err)
		return
	}
	switch {
	case res.Pending:
		status = http.StatusAccepted
	case res.DryRun || res.Mode == service.ModeCommit:
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

func (h *REST) writeError(w http.ResponseWriter, err error) {
	status, code := statusFor(err)
	detail := errorBody{Code: code, Message: publicMessage(err, status, code)}
	if grant, ok := errors.AsType[*gitops.ErrGrantRequired](err); ok {
		detail.Apps = []string{grant.App}
	}
	httpx.WriteProblem(w, httpx.Problem{Status: status, Detail: detail.Message, Extensions: map[string]any{"error": detail}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
