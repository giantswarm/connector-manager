// Package api exposes the service twice: REST/JSON under /api/v1 for the
// portal, and MCP tools for muster. Both call the same service methods and
// answer the same shapes, so they cannot drift apart.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/giantswarm/mcp-oauth/handler"
	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	"github.com/giantswarm/mcp-toolkit/openapi"
	"github.com/giantswarm/muster/v5/pkg/toolapproval"

	spec "github.com/giantswarm/connector-manager/api"
	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/gitops"
	"github.com/giantswarm/connector-manager/internal/service"
)

// Prefix is the REST base path.
const Prefix = "/api/v1"

const maxBodyBytes = 1 << 20

// REST serves the JSON API through mcp-toolkit's openapi (huma): the Go types
// below are the contract, and api/openapi.yaml is generated from them.
type REST struct {
	svc *service.Service
	log *slog.Logger
}

// NewREST builds the REST handler set.
func NewREST(svc *service.Service, log *slog.Logger) *REST {
	if log == nil {
		log = slog.Default()
	}
	return &REST{svc: svc, log: log}
}

// Register mounts the routes on mux.
func (h *REST) Register(mux *http.ServeMux) {
	h.mount(mux)
	mux.HandleFunc("GET "+Prefix+"/openapi.yaml", h.getOpenAPI)
}

// mount registers the operations on mux and answers the API they make up,
// whose document api/openapi.yaml is.
func (h *REST) mount(mux *http.ServeMux) huma.API {
	config := openapi.Config("connector-manager API", "1.0.0")
	config.Info.Description = apiDescription
	config.Servers = []*huma.Server{{URL: "/"}}
	config.Components.Schemas = huma.NewMapRegistry("#/components/schemas/", schemaName)
	api := humago.New(jsonBodies{mux}, config)
	api.OpenAPI().AddOperation(&huma.Operation{
		OperationID: "getOpenAPI", Method: http.MethodGet, Path: Prefix + "/openapi.yaml", Summary: "This document",
		Responses: map[string]*huma.Response{"200": {Description: "The OpenAPI document", Content: map[string]*huma.MediaType{"application/yaml": {}}}},
	})

	huma.Register(api, operation(http.MethodGet, "listConnectors", ToolListConnectors, "/connectors",
		"List an organization's connectors, or the platform's Public connectors", "Header values are hidden. Without `organization`: the Public connectors of each namespace you may list them in."), h.list)
	huma.Register(api, writeOperation(api, http.MethodPost, "createConnector", ToolCreateConnector, "/connectors", http.StatusCreated,
		"Create a connector", "The body needs `preset` or `approval`, the connector's approval settings: a new connector lists no tools yet, so a preset writes its `rule` only. "+
			"A spec that leaves out `autoStart` (or sets it to null) is written with `autoStart: true`: muster connects the connector at once. "+
			"An explicit `false` stays, and muster then waits for a restart (`POST /api/v1/connectors/{name}/restart`)."), h.create)
	huma.Register(api, operation(http.MethodGet, "getConnector", ToolGetConnector, "/connectors/{name}",
		"Get one connector", "Header values are hidden. The `ETag` header carries the connector's `etag` as an entity tag, for `If-Match`."), h.get)
	huma.Register(api, writeOperation(api, http.MethodPatch, "updateConnector", ToolUpdateConnector, "/connectors/{name}", http.StatusOK,
		"Change the spec fields, display name or tags sent", "The body sends `spec`, `displayName` or `tags`; what it leaves out keeps its stored value. `\"\"`, `[]` or `null` removes `displayName` or `tags`. "+
			"Only the fields of `spec` that the body sends change; a field left out keeps its stored value. "+
			"A field sent replaces its whole value, an object or a list too; `\"\"`, `[]` or `{}` clears it, and `null` removes it (JSON Merge Patch, RFC 7396). "+
			"A null `autoStart` counts as left out, as on create, and keeps its stored value (`true` when none is stored). "+
			"The approval settings, `suspended` and `restartRequestedAt` keep their stored values; a header sent as `(hidden)` keeps its stored value. "+
			"Other approval settings, or `null` for one of these fields, are refused: `PUT /api/v1/connectors/{name}/approval` changes the approval settings. "+
			ifMatchDoc), h.update)
	huma.Register(api, operation(http.MethodPut, "setConnectorApproval", ToolSetConnectorApproval, "/connectors/{name}/approval",
		"Set a connector's approval settings (spec.approval)", "muster enforces them: `Allow` runs a tool, `Ask` asks a person first, `Block` hides it. "+
			"The body takes `approval`, written as sent, or a `preset` that expands, once, from `tools`: the connector's tools as muster's catalogue lists them, each with its own name. "+
			"Without `tools` only the preset's `rule` is written, and `note` says so. In mode commit only `spec.approval` changes, in the connector's file in git when one holds it. "+
			ifMatchDoc), h.setApproval)
	huma.Register(api, operation(http.MethodDelete, "deleteConnector", ToolDeleteConnector, "/connectors/{name}",
		"Delete a connector; a Secret it names stays", ""), h.deleteConnector)
	huma.Register(api, operation(http.MethodPost, "suspendConnector", ToolSuspendConnector, "/connectors/{name}/suspend",
		"Suspend a connector (spec.suspended), or resume it", ""), h.suspend)
	huma.Register(api, operation(http.MethodPost, "restartConnector", ToolRestartConnector, "/connectors/{name}/restart",
		"Ask muster to reconnect a connector (spec.restartRequestedAt)", ""), h.restart)
	return api
}

// jsonBodies is the mux the operations register on: it reads every request
// body as JSON, whatever its Content-Type, so a body sent as curl -d sends it
// (application/x-www-form-urlencoded) is read as the API has always read it,
// not refused 415 for a type huma has no format for.
type jsonBodies struct{ *http.ServeMux }

func (m jsonBodies) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	m.ServeMux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		r = r.Clone(r.Context())
		r.Header.Del("Content-Type")
		handler(w, r)
	})
}

// schemaName names the document's schemas after their Go types; a commit's
// types are named apart from the write's Result.
func schemaName(t reflect.Type, hint string) string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t {
	case reflect.TypeFor[gitops.Result]():
		return "Commit"
	case reflect.TypeFor[gitops.File]():
		return "CommitFile"
	}
	return huma.DefaultSchemaNamer(t, hint)
}

// operation is the REST operation of tool, with x-mcp-tool naming the tool.
func operation(method, id, tool, path, summary, description string) huma.Operation {
	return huma.Operation{
		OperationID: id, Method: method, Path: Prefix + path, Summary: summary, Description: description,
		MaxBodyBytes: maxBodyBytes,
		Extensions:   map[string]any{"x-mcp-tool": tool},
	}
}

// writeOperation is the operation of a write that may wait for a new key:
// status once applied, 200 for a dry run or a commit, 202 while the key's
// value is pending.
func writeOperation(api huma.API, method, id, tool, path string, status int, summary, description string) huma.Operation {
	op := operation(method, id, tool, path, summary, description)
	op.DefaultStatus = status
	result := &huma.MediaType{Schema: api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[service.Result](), true, "")}
	op.Responses = map[string]*huma.Response{
		"202": {Description: "Nothing was written: a person enters the new key's value on credential-api's page, `credential.elicitation.url`, signed in as themselves. " +
			"The same request, repeated once the value is saved, writes the connector.", Content: map[string]*huma.MediaType{"application/json": result}},
	}
	if status != http.StatusOK {
		op.Responses["200"] = &huma.Response{Description: "A dry run, or mode commit", Content: map[string]*huma.MediaType{"application/json": result}}
	}
	// huma adds the error response to an operation of one response only.
	op.Responses["default"] = &huma.Response{Description: "Error", Content: map[string]*huma.MediaType{
		"application/problem+json": {Schema: api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[problem](), true, "")},
	}}
	return op
}

// The inputs.

// OwnerParams are the organization and public query parameters. The
// inputs' parts are exported: huma reads the members of an exported embedded
// struct only.
type OwnerParams struct {
	Organization string `query:"organization" doc:"The organization's name: its connectors, in the namespace its Organization reports. Omit for the platform's Public connectors"`
	Public       bool   `query:"public" doc:"With organization: its public namespace, shared with every person, in place of its own"`
	// Namespace is the parameter of an earlier release, refused: a client
	// that still sends it must not act on the platform's Public connectors.
	Namespace string `query:"namespace" hidden:"true"`
}

func (p OwnerParams) owner() (organization.Owner, error) {
	if p.Namespace != "" {
		return organization.Owner{}, errNamespaceArgument
	}
	return organization.Owner{Organization: p.Organization, Public: p.Public}, nil
}

// NameParams name a connector.
type NameParams struct {
	Name string `path:"name" doc:"The connector's name (the MCPServer)"`
	OwnerParams
}

type deleteInput struct {
	NameParams
	DryRun bool   `query:"dryRun" doc:"Write nothing; the API server checks the delete as you, and mode commit shows the pull request it would open"`
	Mode   string `query:"mode" doc:"apply (the default) or commit"`
}

// WriteFields are the members of every write's body.
type WriteFields struct {
	Organization string `json:"organization,omitempty" doc:"The organization's name: its connectors, in the namespace its Organization reports. Omit for the platform's Public connectors"`
	Public       bool   `json:"public,omitempty" doc:"With organization: its public namespace, shared with every person, in place of its own"`
	DryRun       bool   `json:"dryRun,omitempty" doc:"Write nothing; the API server checks the write as you, and mode commit shows the pull request it would open"`
	Mode         string `json:"mode,omitempty" doc:"apply (the default) writes live, as you. commit checks the write as you, then opens a pull request as you in the repository Flux applies the connector, or its namespace, from"`
}

func (f WriteFields) write(name string) service.Write {
	return service.Write{Owner: organization.Owner{Organization: f.Organization, Public: f.Public}, Name: name, Mode: f.Mode, DryRun: f.DryRun}
}

// specObject is the spec member of a create or an update: a JSON object the
// API server validates.
type specObject map[string]any

// Schema is the spec's schema: any object.
func (specObject) Schema(huma.Registry) *huma.Schema {
	return &huma.Schema{Type: huma.TypeObject, AdditionalProperties: true, Description: specDoc}
}

// specDoc is the spec member's description.
const specDoc = "A muster MCPServer spec (muster's API types; the API server's CRD and admission policies validate it). " +
	"Connector kinds: no authentication; per-person OAuth sign-in (`auth.type: oauth`); a key muster sends from a Secret: an API-key header (`headersFrom`), " +
	"an OAuth client (`auth.authorizationServer.clientCredentialsSecretRef`) or token exchange (`auth.tokenExchange.clientCredentialsSecretRef`). " +
	"A reference with a Secret name uses that Secret; muster's admission decides which you may name. " +
	"A `headersFrom` entry or an authorization server `clientCredentialsSecretRef` without a name asks for a new key, one per request: " +
	"a person enters its value on credential-api's page (`202`), and the repeated request writes the connector naming the new Secret, " +
	"`tenant-credential-connector-<name>-` and five generated characters. Only the Secret's name may be left out: `valueFrom.key` stays required, " +
	"and a missing `clientIdKey` and `clientSecretKey` read muster's defaults, `client-id` and `client-secret`. " +
	"A credential in a plain `headers` value is refused. `approval` (the body's own `preset` or `approval` on a create) and `restartRequestedAt` are refused here."

type createBody struct {
	Name        string     `json:"name" doc:"The connector's name (the MCPServer)"`
	Spec        specObject `json:"spec"`
	DisplayName string     `json:"displayName,omitempty" doc:"The name people see in place of name"`
	Tags        tagList    `json:"tags,omitempty"`
	ApprovalFields
	WriteFields
	RequestID string `json:"requestId,omitempty" maxLength:"128" doc:"Any new value starts a new key entry after one was cancelled or ended uncertain"`
}

// tagsDoc describes the tags member.
const tagsDoc = "Words UIs filter and group the connector by: lowercase letters and digits joined by single hyphens, unique"

// tagList is a create's tags: at most k8s.MaxTags.
type tagList []string

// Schema is the tag rules of mcp-toolkit's k8s package.
func (tagList) Schema(huma.Registry) *huma.Schema {
	schema := tagsSchema(tagsDoc)
	schema.MaxItems = new(toolkitk8s.MaxTags)
	return schema
}

func tagsSchema(doc string) *huma.Schema {
	return &huma.Schema{Type: huma.TypeArray, UniqueItems: true, Description: doc,
		Items: &huma.Schema{Type: huma.TypeString, Pattern: toolkitk8s.TagPattern, MaxLength: new(toolkitk8s.MaxTagLength)}}
}

// mergePatchMember is a member of an update body as JSON Merge Patch (RFC
// 7396) reads it: left out, null, or a value.
type mergePatchMember[T any] struct {
	sent  bool
	value *T
}

// UnmarshalJSON records that the body sends the member; null leaves value
// nil.
func (m *mergePatchMember[T]) UnmarshalJSON(raw []byte) error {
	m.sent = true
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	return json.Unmarshal(raw, &m.value)
}

// change is the member as connector.Metadata takes it: nil when left out,
// the zero value, which removes, when null.
func (m mergePatchMember[T]) change() *T {
	switch {
	case !m.sent:
		return nil
	case m.value == nil:
		return new(T)
	}
	return m.value
}

// displayNamePatch is an update's displayName.
type displayNamePatch struct{ mergePatchMember[string] }

// Schema is a string or null.
func (displayNamePatch) Schema(huma.Registry) *huma.Schema {
	return &huma.Schema{Type: huma.TypeString, Nullable: true,
		Description: "The name people see in place of name; `\"\"` or `null` removes it, left out keeps it"}
}

// tagsPatch is an update's tags. A list already past k8s.MaxTags may be
// sent back or shortened, so its schema has no maxItems.
type tagsPatch struct{ mergePatchMember[[]string] }

// Schema is the tag rules, without the limit, or null.
func (tagsPatch) Schema(huma.Registry) *huma.Schema {
	schema := tagsSchema(tagsDoc + "; replaces the stored list, `[]` or `null` removes it, left out keeps it")
	schema.Nullable = true
	return schema
}

// presetName is the name of one of muster's approval presets.
type presetName string

// Schema lists muster's presets.
func (presetName) Schema(huma.Registry) *huma.Schema {
	return &huma.Schema{Type: huma.TypeString, Enum: anys(toolapproval.ApprovalPresets()...),
		Description: "A preset muster expands into explicit settings; not with `approval`"}
}

// approvalObject is explicit approval settings, as spec.approval holds them.
type approvalObject map[string]any

// Schema is spec.approval's: a rule and per-tool settings.
func (approvalObject) Schema(huma.Registry) *huma.Schema {
	setting := &huma.Schema{Type: huma.TypeString, Enum: anys(toolapproval.ApprovalAllow, toolapproval.ApprovalAsk, toolapproval.ApprovalBlock)}
	return &huma.Schema{Type: huma.TypeObject, AdditionalProperties: false, Description: "Explicit settings, written as sent: `rule` covers every tool without an entry in `tools`, " +
		"new ones too; `tools` maps a tool's own name to its setting. Not with `preset`",
		Properties: map[string]*huma.Schema{"rule": setting, "tools": {Type: huma.TypeObject, AdditionalProperties: setting}}}
}

// toolObject is a tool of muster's catalogue a preset expands from.
type toolObject map[string]any

// Schema is a catalogue entry's: its own name and its annotations; other
// members are left alone.
func (toolObject) Schema(huma.Registry) *huma.Schema {
	return &huma.Schema{Type: huma.TypeObject, AdditionalProperties: true, Required: []string{argName},
		Properties: map[string]*huma.Schema{
			argName:       {Type: huma.TypeString, Description: "The tool's own name, as `spec.approval` keys it: without muster's prefix"},
			"annotations": {Type: huma.TypeObject, AdditionalProperties: true, Description: "The tool's MCP annotations; `recommended` allows a tool whose `readOnlyHint` is true"},
		}}
}

func anys(values ...string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

// ApprovalFields are the approval settings of a create and of setting them.
type ApprovalFields struct {
	Preset   presetName     `json:"preset,omitempty"`
	Approval approvalObject `json:"approval,omitempty"`
}

func (f ApprovalFields) args(tools []toolObject) connector.ApprovalArgs {
	var out connector.ApprovalArgs
	if f.Preset != "" {
		out.Preset = string(f.Preset)
	}
	if f.Approval != nil {
		out.Approval = map[string]any(f.Approval)
	}
	if tools != nil {
		list := make([]any, len(tools))
		for i, tool := range tools {
			list[i] = map[string]any(tool)
		}
		out.Tools = list
	}
	return out
}

type approvalBody struct {
	ApprovalFields
	Tools []toolObject `json:"tools,omitempty" doc:"With preset: the connector's tools as muster's catalogue lists them"`
	WriteFields
}

type approvalInput struct {
	Name    string `path:"name" doc:"The connector's name (the MCPServer)"`
	IfMatch string `header:"If-Match" doc:"The ETag of getConnector, or a listed connector's etag in double quotes: refused 412 precondition_failed when the connector changed since"`
	Body    approvalBody
}

type updateBody struct {
	Spec        specObject       `json:"spec,omitempty"`
	DisplayName displayNamePatch `json:"displayName,omitempty"`
	Tags        tagsPatch        `json:"tags,omitempty"`
	WriteFields
	RequestID string `json:"requestId,omitempty" maxLength:"128" doc:"Any new value starts a new key entry after one was cancelled or ended uncertain"`
}

type suspendBody struct {
	WriteFields
	Suspended *bool `json:"suspended,omitempty" doc:"true (the default) suspends, false resumes"`
}

type createInput struct {
	Body createBody
	// RawBody is the body as sent: the credential operation a create opens is
	// bound to it.
	RawBody []byte
}

type updateInput struct {
	Name    string `path:"name" doc:"The connector's name (the MCPServer)"`
	IfMatch string `header:"If-Match" doc:"The ETag of getConnector, or a listed connector's etag in double quotes: refused 412 precondition_failed when the connector changed since"`
	Body    updateBody
	// RawBody is the body as sent: the credential operation an update opens
	// is bound to it.
	RawBody []byte
}

// suspendInput and restartInput take an empty body as an empty request.
type suspendInput struct {
	Name string       `path:"name" doc:"The connector's name (the MCPServer)"`
	Body *suspendBody `required:"false"`
}

type restartInput struct {
	Name string       `path:"name" doc:"The connector's name (the MCPServer)"`
	Body *WriteFields `required:"false"`
}

// The outputs.

type connectorsOutput struct {
	Body struct {
		Connectors  []connector.Connector   `json:"connectors" doc:"The connectors, header values hidden, each with its permissions"`
		Permissions service.ListPermissions `json:"permissions" doc:"What you may do for the owner this list names"`
	}
}

type connectorOutput struct {
	ETag string `header:"ETag" doc:"The connector's etag as an entity tag, for If-Match"`
	Body *connector.Connector
}

// resultOutput is a write's answer: 202 while a new key's value is pending,
// 200 for a dry run or a commit, else the operation's own status.
type resultOutput struct {
	Status int
	Body   *service.Result
}

func respond(res *service.Result, applied int) *resultOutput {
	switch {
	case res.Pending:
		return &resultOutput{Status: http.StatusAccepted, Body: res}
	case res.DryRun || res.Mode == service.ModeCommit:
		return &resultOutput{Status: http.StatusOK, Body: res}
	default:
		return &resultOutput{Status: applied, Body: res}
	}
}

func (h *REST) list(ctx context.Context, in *OwnerParams) (*connectorsOutput, error) {
	owner, err := in.owner()
	if err != nil {
		return nil, h.problem(ctx, err)
	}
	listing, err := h.svc.List(ctx, owner)
	if err != nil {
		return nil, h.problem(ctx, err)
	}
	out := &connectorsOutput{}
	out.Body.Connectors, out.Body.Permissions = listing.Connectors, listing.Permissions
	return out, nil
}

func (h *REST) get(ctx context.Context, in *NameParams) (*connectorOutput, error) {
	owner, err := in.owner()
	if err != nil {
		return nil, h.problem(ctx, err)
	}
	c, err := h.svc.Get(ctx, owner, in.Name)
	if err != nil {
		return nil, h.problem(ctx, err)
	}
	return &connectorOutput{ETag: `"` + c.ETag + `"`, Body: c}, nil
}

func (h *REST) create(ctx context.Context, in *createInput) (*resultOutput, error) {
	ctx = withRequest(ctx, ToolCreateConnector, in.RawBody)
	res, err := h.svc.Create(ctx, in.Body.write(in.Body.Name), connector.Spec(in.Body.Spec), connector.Metadata{DisplayName: &in.Body.DisplayName, Tags: (*[]string)(&in.Body.Tags)}, in.Body.args(nil))
	if err != nil {
		return nil, h.problem(ctx, err)
	}
	return respond(res, http.StatusCreated), nil
}

func (h *REST) update(ctx context.Context, in *updateInput) (*resultOutput, error) {
	ctx = withRequest(ctx, ToolUpdateConnector+"/"+in.Name, in.RawBody)
	w := in.Body.write(in.Name)
	var err error
	if w.IfMatch, err = entityTag(in.IfMatch); err != nil {
		return nil, h.problem(ctx, err)
	}
	res, err := h.svc.Update(ctx, w, connector.Spec(in.Body.Spec), connector.Metadata{DisplayName: in.Body.DisplayName.change(), Tags: in.Body.Tags.change()})
	if err != nil {
		return nil, h.problem(ctx, err)
	}
	return respond(res, http.StatusOK), nil
}

func (h *REST) setApproval(ctx context.Context, in *approvalInput) (*resultOutput, error) {
	w := in.Body.write(in.Name)
	var err error
	if w.IfMatch, err = entityTag(in.IfMatch); err != nil {
		return nil, h.problem(ctx, err)
	}
	res, err := h.svc.SetApproval(ctx, w, in.Body.args(in.Body.Tools))
	if err != nil {
		return nil, h.problem(ctx, err)
	}
	return respond(res, http.StatusOK), nil
}

// ifMatchDoc describes If-Match.
const ifMatchDoc = "An `If-Match` header with the connector's entity tag (`getConnector`'s `ETag`) refuses the write with `412 precondition_failed` when the connector has changed since it was read."

// entityTag reads an If-Match header: one strong entity tag, the etag in
// double quotes (RFC 9110 section 8.8.3), as getConnector's ETag gives it.
// None: no precondition.
func entityTag(header string) (string, error) {
	if header == "" {
		return "", nil
	}
	if len(header) < 3 || header[0] != '"' || header[len(header)-1] != '"' || strings.Contains(header[1:len(header)-1], `"`) {
		return "", fmt.Errorf("%w: If-Match must be one entity tag in double quotes, as getConnector's ETag header gives it", apperr.ErrInvalid)
	}
	return header[1 : len(header)-1], nil
}

func (h *REST) deleteConnector(ctx context.Context, in *deleteInput) (*resultOutput, error) {
	owner, err := in.owner()
	if err != nil {
		return nil, h.problem(ctx, err)
	}
	res, err := h.svc.Delete(ctx, service.Write{Owner: owner, Name: in.Name, Mode: in.Mode, DryRun: in.DryRun})
	if err != nil {
		return nil, h.problem(ctx, err)
	}
	return respond(res, http.StatusOK), nil
}

func (h *REST) suspend(ctx context.Context, in *suspendInput) (*resultOutput, error) {
	body := in.Body
	if body == nil {
		body = &suspendBody{}
	}
	suspended := body.Suspended == nil || *body.Suspended
	res, err := h.svc.Suspend(ctx, body.write(in.Name), suspended)
	if err != nil {
		return nil, h.problem(ctx, err)
	}
	return respond(res, http.StatusOK), nil
}

func (h *REST) restart(ctx context.Context, in *restartInput) (*resultOutput, error) {
	body := in.Body
	if body == nil {
		body = &WriteFields{}
	}
	res, err := h.svc.Restart(ctx, body.write(in.Name))
	if err != nil {
		return nil, h.problem(ctx, err)
	}
	return respond(res, http.StatusOK), nil
}

// withRequest binds the credential operation a create or an update may open
// to the person, the OAuth client, the route and the body as sent.
func withRequest(ctx context.Context, route string, body []byte) context.Context {
	clientID := ""
	if user, ok := handler.UserInfoFromContext(ctx); ok && user != nil {
		clientID = user.ClientID
	}
	return service.ContextWithRequest(ctx, route, string(body), clientID)
}

func (h *REST) getOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = w.Write(spec.OpenAPI)
}

// apiDescription is the document's info.description.
const apiDescription = "Connector management for the Giant Swarm Agent Platform. A connector is a muster `MCPServer`; " +
	"connector-manager creates, changes, suspends, restarts and deletes it as the person who calls, with the person's own ID token at the Kubernetes API, " +
	"so the person's RBAC and the cluster's admission policies decide. connector-manager's own identity reads Organizations, namespaces and Flux objects only; " +
	"it never reads, creates or deletes a Secret.\n\n" +
	"Every route takes `organization` and `public`. `organization` names an organization: its connectors, in the namespace its Organization reports, " +
	"or with `public` in its public namespace. An organization you are not authorized for (you may not list connectors in that namespace, nor update its Organization) " +
	"answers `404 not_found`, as one that does not exist does. Without `organization` a route acts on the platform's Public connectors: a new one goes to " +
	"the Platform public namespace once the installation's Change-over is on, else to muster's namespace, and one that forwards the person's identity always to muster's namespace; " +
	"an existing one is found where it is. `public` without `organization` is refused, and so is `namespace`. Results carry the connector's `namespace`. " +
	"An organization namespace muster does not serve (its `mcpServerNamespaceSelector`) answers `422 namespace_not_served`. " +
	"Your permission on the connectors is checked as you: without it a call answers `403 forbidden`, naming the verbs and the namespace, " +
	"whether or not the connector exists. Each connector that `getConnector` and `listConnectors` answer carries `permissions` (`updateConnector`, `deleteConnector`), " +
	"and a list carries `permissions.createConnectors` for the owner it names: each is the answer of one Kubernetes access review asked as you, for the write's own verb, " +
	"`false` when it is denied and left out when the review failed (not known). They are a hint: a write also needs `get` on the connector, and for a Public connector `get` on its name in both namespaces, " +
	"and every write is still checked as you, admission included. " +
	"A Platform server (an `MCPServer` with the label `agent-platform.giantswarm.io/tool-group`) is not a connector: " +
	"no route shows or changes it.\n\n" +
	"Every write takes `dryRun` and `mode`:\n" +
	"- `apply` (default) writes live, as you. A connector managed in git (a Flux Kustomization that applies to this cluster, with no `spec.kubeConfig`, " +
	"and whose inventory lists it) answers `409 gitops_owned`, pointing at mode commit. Labels of a Kustomization that has recorded no inventory yet " +
	"also answer `409 gitops_owned`: call again once Flux applied it. A connector that Flux applies from a source that gives no commit target " +
	"(one that is not git, or a GitRepository that follows no branch) answers `409 gitops_owned`, naming the cause.\n" +
	"- `commit` runs the same check as you (a server-side dry run), then opens a pull request as you in the repository Flux applies the connector, " +
	"or its namespace, from. The target comes from Flux only.\n\n" +
	"A refusal or a failure is an RFC 9457 problem with a stable `code`: `invalid_request` (400; 422 for a body member " +
	"the route does not take), `invalid_token` (401: only your own token, so get a new one), `forbidden` and `grant_required` (403), `not_found` (404), `gitops_owned` and `conflict` (409, also for a repository the GitHub App does not reach), " +
	"`precondition_failed` (412), `request_too_large` (413), `namespace_not_served` (422), `unsupported` (501), `unavailable` (503), " +
	"`timeout` (504), `internal_error` (500).\n\n" +
	"The same operations are MCP tools on a listener of their own (through muster, `x_<server>_<tool>`; tool names in `x-mcp-tool`). " +
	"The answers are the same JSON."
