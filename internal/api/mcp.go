package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	brandmcpgo "github.com/giantswarm/mcp-toolkit/brand/mcpgo"
	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	problems "github.com/giantswarm/mcp-toolkit/problem"
	tooldescmcpgo "github.com/giantswarm/mcp-toolkit/tooldesc/mcpgo"
	"github.com/giantswarm/mcp-toolkit/toolpolicy"
	policymcpgo "github.com/giantswarm/mcp-toolkit/toolpolicy/mcpgo"
	"github.com/giantswarm/muster/v5/pkg/toolapproval"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/buildinfo"
	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/gitops"
	"github.com/giantswarm/connector-manager/internal/service"
)

// MCP tool names. Through muster they appear as x_<server>_<tool>.
const (
	ToolListConnectors    = "list_connectors"
	ToolGetConnector      = "get_connector"
	ToolCreateConnector   = "create_connector"
	ToolUpdateConnector   = "update_connector"
	ToolReplaceCredential = service.ReplaceCredentialTool
	ToolDeleteConnector   = "delete_connector"
	ToolSuspendConnector  = "suspend_connector"
	ToolRestartConnector  = "restart_connector"

	ToolSetConnectorApproval = "set_connector_approval"
)

// ToolNames lists every tool the MCP server registers.
func ToolNames() []string {
	return []string{
		ToolListConnectors, ToolGetConnector, ToolCreateConnector, ToolUpdateConnector,
		ToolReplaceCredential,
		ToolSetConnectorApproval, ToolDeleteConnector, ToolSuspendConnector, ToolRestartConnector,
	}
}

const (
	argName        = "name"
	argSpec        = "spec"
	argDryRun      = "dryRun"
	argMode        = "mode"
	argSuspended   = "suspended"
	argPreset      = "preset"
	argApproval    = "approval"
	argTools       = "tools"
	argETag        = "etag"
	argDisplayName = "displayName"
	argTags        = "tags"
	argIfMatch     = "ifMatch"
)

// specDescription is the spec argument's description.
const specDescription = "A muster MCPServer spec: type (streamable-http or sse), url, description, toolPrefix, timeout, headers, headersFrom, auth"

// permissionsDescription tells get_connector and list_connectors's callers
// what a connector's permissions are.
const permissionsDescription = "A connector's permissions: updateConnector (update, suspend, restart, set approval) and deleteConnector, " +
	"each a Kubernetes access review as you; left out when not known. A hint: the write still checks as you."

// specKinds are the connector kinds create and update take, in their
// descriptions.
const specKinds = "Kinds: no auth; per-person OAuth (auth.type oauth), the default; a Secret's key: headersFrom (API key) or auth.authorizationServer.clientCredentialsSecretRef (OAuth client). " +
	"A reference without a Secret name (keep valueFrom.key) asks a person for a new key on credential-api's page (URL elicitation); repeat the call after the save. " +
	"Plain header credentials are refused."

// Option configures the MCP server.
type Option func(*tools)

// WithToolPolicy supplies resolved tool limits, audit identity and telemetry.
func WithToolPolicy(options toolpolicy.Options) Option {
	return func(target *tools) { target.policy = options }
}

type tools struct {
	policy      toolpolicy.Options
	svc         *service.Service
	credentials *credentialTools
}

// readOnly annotates a tool that changes nothing; mcp-go defaults every tool
// to destructive and not idempotent.
func readOnly() mcp.ToolOption {
	return func(t *mcp.Tool) {
		mcp.WithReadOnlyHintAnnotation(true)(t)
		mcp.WithDestructiveHintAnnotation(false)(t)
		mcp.WithIdempotentHintAnnotation(true)(t)
		mcp.WithOpenWorldHintAnnotation(false)(t)
	}
}

// write annotates a write tool.
func write(destructive, idempotent bool) mcp.ToolOption {
	return func(t *mcp.Tool) {
		mcp.WithReadOnlyHintAnnotation(false)(t)
		mcp.WithDestructiveHintAnnotation(destructive)(t)
		mcp.WithIdempotentHintAnnotation(idempotent)(t)
		mcp.WithOpenWorldHintAnnotation(false)(t)
	}
}

// argNamespace is the argument no tool takes any more: a call that still
// sends it is refused, never acted on as the platform's Public connectors.
const argNamespace = "namespace"

// ownerArgs are the organization and public arguments of every tool.
func ownerArgs() mcp.ToolOption {
	return func(t *mcp.Tool) {
		mcp.WithString(organization.ArgOrganization, mcp.Description(organization.OrganizationDescription+" Without it: the platform's Public connectors."))(t)
		mcp.WithBoolean(organization.ArgPublic, mcp.Description(organization.PublicDescription))(t)
	}
}

// metadataArgs are displayName and tags. A create takes at most
// k8s.MaxTags tags; an update may send back or shorten a stored list past
// the limit, so its schema leaves maxItems out.
func metadataArgs(update bool) mcp.ToolOption {
	name, tags := "The name people see in place of name", "Words UIs filter and group the connector by"
	items := []mcp.PropertyOption{mcp.Description(tags), mcp.UniqueItems(true), mcp.WithStringItems(mcp.Pattern(toolkitk8s.TagPattern), mcp.MaxLength(toolkitk8s.MaxTagLength))}
	if update {
		name += `; "" or null removes it, left out keeps it`
		items[0] = mcp.Description(tags + "; replaces the stored list, [] or null removes it, left out keeps it")
	} else {
		items = append(items, mcp.MaxItems(toolkitk8s.MaxTags))
	}
	return func(t *mcp.Tool) {
		mcp.WithString(argDisplayName, mcp.Description(name))(t)
		mcp.WithArray(argTags, items...)(t)
	}
}

// metadataOf reads displayName and tags: a nil field was left out, and null
// removes, as "" and [] do.
func metadataOf(req mcp.CallToolRequest) (m connector.Metadata, err error) {
	args := req.GetArguments()
	if v, ok := args[argDisplayName]; ok {
		name, ok := v.(string)
		if !ok && v != nil {
			return m, fmt.Errorf("%w: %s must be a string", apperr.ErrInvalid, argDisplayName)
		}
		m.DisplayName = &name
	}
	if v, ok := args[argTags]; ok {
		list, ok := v.([]any)
		if !ok && v != nil {
			return m, fmt.Errorf("%w: %s must be a list of strings", apperr.ErrInvalid, argTags)
		}
		tags := make([]string, len(list))
		for i, item := range list {
			if tags[i], ok = item.(string); !ok {
				return m, fmt.Errorf("%w: %s must be a list of strings", apperr.ErrInvalid, argTags)
			}
		}
		m.Tags = &tags
	}
	return m, nil
}

func nameArg() mcp.ToolOption {
	return mcp.WithString(argName, mcp.Required(), mcp.Description("Name of the connector (the MCPServer)"))
}

// The JSON Schema words of the approval arguments.
const (
	schemaType   = "type"
	schemaObject = "object"
)

// presets names muster's approval presets.
func presets() string { return strings.Join(toolapproval.ApprovalPresets(), ", ") }

// approvalArgs are the preset and approval arguments of create_connector and
// set_connector_approval.
func approvalArgs(presetUse string) mcp.ToolOption {
	setting := map[string]any{schemaType: "string", "enum": []string{toolapproval.ApprovalAllow, toolapproval.ApprovalAsk, toolapproval.ApprovalBlock}}
	return func(t *mcp.Tool) {
		mcp.WithString(argPreset, mcp.Enum(toolapproval.ApprovalPresets()...), mcp.Description(presetUse+"; not with approval"))(t)
		mcp.WithObject(argApproval, mcp.Description("Explicit settings {rule, tools: {<tool>: setting}}: rule covers every tool without an entry, new ones too; not with preset"),
			mcp.Properties(map[string]any{"rule": setting, "tools": map[string]any{schemaType: schemaObject, "additionalProperties": setting}}),
			mcp.AdditionalProperties(false))(t)
	}
}

// etagArgs are the stale-write check of update_connector and
// set_connector_approval: etag, and ifMatch, its older name, which a later
// release removes.
func etagArgs() mcp.ToolOption {
	return func(t *mcp.Tool) {
		mcp.WithString(argETag, mcp.Description("The etag get_connector or list_connectors answered: refused (conflict) when the connector changed since; read it again with get_connector"))(t)
		mcp.WithString(argIfMatch, mcp.Description("Renamed to etag; this name will be removed. Refused (precondition_failed) when the connector changed since; ignored with etag"))(t)
	}
}

// etagOf reads etag and ifMatch into w.
func etagOf(req mcp.CallToolRequest, w *service.Write) (err error) {
	if w.ETag, err = stringArg(req, argETag); err != nil {
		return err
	}
	w.IfMatch, err = stringArg(req, argIfMatch)
	return err
}

// writeArgs are the dryRun and mode arguments of every write. The mode enum
// offers commit only where commit mode is on.
func writeArgs(commit bool) mcp.ToolOption {
	return func(t *mcp.Tool) {
		if !commit {
			mcp.WithBoolean(argDryRun, mcp.Description("Write nothing: the API server checks the write as you"))(t)
			mcp.WithString(argMode, mcp.Enum(service.ModeApply), mcp.Description("apply (default): write live as you; commit mode is off here"))(t)
			return
		}
		mcp.WithBoolean(argDryRun, mcp.Description("Write nothing: the API server checks the write as you; mode commit shows the pull request"))(t)
		mcp.WithString(argMode, mcp.Enum(service.ModeApply, service.ModeCommit), mcp.Description("apply (default): write live as you. commit: check as you, then open a pull request as you where Flux applies it from"))(t)
	}
}

// NewMCPServer builds the MCP server: the same operations as the REST API,
// with the same answers. The build is the server's serverInfo.
func NewMCPServer(svc *service.Service, build buildinfo.Info, opts ...Option) *mcpserver.MCPServer {
	commit := svc.CommitEnabled()
	t := &tools{svc: svc, policy: toolpolicy.Options{MaxResultBytes: 128 * 1024}, credentials: &credentialTools{svc: svc}}
	for _, option := range opts {
		option(t)
	}
	s := mcpserver.NewMCPServer("connector-manager", build.Version, append(tracingOptions(),
		policymcpgo.New(t.policy),
		brandmcpgo.WithGiantSwarmIcon(),
		mcpserver.WithToolCapabilities(false),
		mcpserver.WithOutputSchemaValidation(),
		mcpserver.WithInstructions("Create, change, suspend, restart and remove the connectors muster serves (muster MCPServers), as you: your Kubernetes permissions decide. "+
			"Name an organization (organization, and public for its public namespace) for its connectors, or leave both out for the platform's Public connectors. "+
			"A connector managed in git is changed with mode commit, which opens a pull request as you. "+
			"Credentials are never sent as arguments: a connector names an existing Secret, or a Secret reference without a name has a person enter a new key on credential-api's page."),
	)...)

	s.AddTool(mcp.NewTool(ToolListConnectors,
		tooldescmcpgo.Describe("List an organization's connectors, or the platform's Public connectors, with their configuration and muster's status.",
			"Header values are hidden. kustomization names the Flux Kustomization (namespace/name) that applies a connector from git. "+permissionsDescription+
				" permissions.createConnectors: where create_connector puts a new one of this owner."),
		ownerArgs(),
		readOnly(),
		mcp.WithOutputSchema[service.Listing](),
	), t.list)

	s.AddTool(mcp.NewTool(ToolGetConnector,
		tooldescmcpgo.Describe("Get one connector's configuration and muster's status.",
			"Header values are hidden; update_connector keeps a header sent back as (hidden). "+permissionsDescription),
		nameArg(), ownerArgs(),
		readOnly(),
		mcp.WithOutputSchema[connector.Connector](),
	), t.get)

	s.AddTool(mcp.NewTool(ToolCreateConnector,
		tooldescmcpgo.Describe("Create a connector: a muster MCPServer, written as you.",
			"Needs preset or approval. spec.autoStart is true when left out; false waits for restart_connector. "+specKinds),
		nameArg(), ownerArgs(),
		mcp.WithObject(argSpec, mcp.Required(), mcp.Description(specDescription), mcp.AdditionalProperties(true)),
		metadataArgs(false),
		approvalArgs("A preset: "+presets()+"; a new connector lists no tools, so only its rule is written"),
		requestIDArg(),
		writeArgs(commit),
		write(false, false),
		writeOutput(),
	), t.credentials.run(t.create))

	s.AddTool(mcp.NewTool(ToolUpdateConnector,
		tooldescmcpgo.Describe("Change spec fields, displayName or tags sent, as you; others stay.",
			"A spec field replaces its whole value; \"\", [] or {} clears it, null removes it (not autoStart). "+
				"Approval, suspension, restart and a header sent as (hidden) stay. "+specKinds),
		nameArg(), ownerArgs(),
		mcp.WithObject(argSpec, mcp.Description(specDescription+"; only the fields passed"), mcp.AdditionalProperties(true)),
		metadataArgs(true),
		etagArgs(),
		requestIDArg(),
		writeArgs(commit),
		write(true, true),
		writeOutput(),
	), t.credentials.run(t.update))

	s.AddTool(mcp.NewTool(ToolReplaceCredential,
		tooldescmcpgo.Describe("Replace an existing shared connector credential.",
			"Name the Secret in name. Enter the replacement through credential-api. In commit mode the pull request changes the encrypted Secret only."),
		mcp.WithString(argName, mcp.Required(), mcp.Description("Existing connector credential Secret name")),
		ownerArgs(), requestIDArg(), writeArgs(commit), write(true, true), writeOutput(),
	), t.credentials.run(t.replaceCredential))

	s.AddTool(mcp.NewTool(ToolSetConnectorApproval,
		tooldescmcpgo.Describe("Set a connector's approval settings (spec.approval), as you: per tool Allow, Ask or Block, and a rule for the rest.",
			"muster enforces them: Allow runs, Ask asks a person first, Block hides the tool. Pass approval, or a preset that expands, once, from tools: "+
				"the connector's tools as muster's catalogue lists them. Without tools only the preset's rule is written."),
		nameArg(), ownerArgs(),
		approvalArgs("A preset: "+presets()),
		mcp.WithArray(argTools, mcp.Description("With preset: the connector's tools from muster's catalogue, each {name, annotations}, name without muster's prefix"),
			mcp.Items(map[string]any{schemaType: schemaObject, "required": []string{argName}, "properties": map[string]any{
				argName: map[string]any{schemaType: "string"}, "annotations": map[string]any{schemaType: schemaObject},
			}})),
		etagArgs(),
		writeArgs(commit),
		write(true, true),
		writeOutput(),
	), t.setApproval)

	s.AddTool(mcp.NewTool(ToolDeleteConnector,
		tooldescmcpgo.Describe("Delete a connector, as you.", "A Secret the connector names stays."),
		nameArg(), ownerArgs(),
		writeArgs(commit),
		write(true, true),
		writeOutput(),
	), t.deleteConnector)

	s.AddTool(mcp.NewTool(ToolSuspendConnector,
		tooldescmcpgo.Describe("Suspend a connector (spec.suspended), or resume it with suspended false.",
			"muster disconnects a suspended connector."),
		nameArg(), ownerArgs(),
		mcp.WithBoolean(argSuspended, mcp.DefaultBool(true), mcp.Description("true (default) suspends, false resumes")),
		writeArgs(commit),
		write(true, true),
		writeOutput(),
	), t.suspend)

	s.AddTool(mcp.NewTool(ToolRestartConnector,
		tooldescmcpgo.Describe("Ask muster to reconnect a connector (spec.restartRequestedAt).", ""),
		nameArg(), ownerArgs(),
		writeArgs(commit),
		write(false, false),
		writeOutput(),
	), t.restart)

	return s
}

func (t *tools) list(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	owner, err := ownerOf(req)
	if err != nil {
		return errResult(err), nil
	}
	listing, err := t.svc.List(ctx, owner)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(listing)
}

func (t *tools) get(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	w, err := writeOf(req)
	if err != nil {
		return errResult(err), nil
	}
	c, err := t.svc.Get(ctx, w.Owner, w.Name)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(c)
}

func (t *tools) create(ctx context.Context, req mcp.CallToolRequest) (*service.Result, error) {
	w, spec, err := writeWithSpec(req)
	if err != nil {
		return nil, err
	}
	m, err := metadataOf(req)
	if err != nil {
		return nil, err
	}
	args := req.GetArguments()
	return t.svc.Create(ctx, w, spec, m, connector.ApprovalArgs{Preset: args[argPreset], Approval: args[argApproval]})
}

func (t *tools) update(ctx context.Context, req mcp.CallToolRequest) (*service.Result, error) {
	w, err := writeOf(req)
	if err != nil {
		return nil, err
	}
	var spec connector.Spec
	if v, ok := req.GetArguments()[argSpec]; ok {
		if spec, ok = v.(map[string]any); !ok {
			return nil, fmt.Errorf("%w: spec must be a JSON object (a muster MCPServer spec)", apperr.ErrInvalid)
		}
	}
	m, err := metadataOf(req)
	if err != nil {
		return nil, err
	}
	if err = etagOf(req, &w); err != nil {
		return nil, err
	}
	return t.svc.Update(ctx, w, spec, m)
}

func (t *tools) replaceCredential(ctx context.Context, req mcp.CallToolRequest) (*service.Result, error) {
	write, err := writeOf(req)
	if err != nil {
		return nil, err
	}
	return t.svc.ReplaceCredential(ctx, write)
}

func (t *tools) setApproval(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	w, err := writeOf(req)
	if err != nil {
		return errResult(err), nil
	}
	if err = etagOf(req, &w); err != nil {
		return errResult(err), nil
	}
	args := req.GetArguments()
	return writeResult(t.svc.SetApproval(ctx, w, connector.ApprovalArgs{Preset: args[argPreset], Approval: args[argApproval], Tools: args[argTools]}))
}

func (t *tools) deleteConnector(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	w, err := writeOf(req)
	if err != nil {
		return errResult(err), nil
	}
	return writeResult(t.svc.Delete(ctx, w))
}

func (t *tools) suspend(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	w, err := writeOf(req)
	if err != nil {
		return errResult(err), nil
	}
	suspended, err := boolArg(req, argSuspended, true)
	if err != nil {
		return errResult(err), nil
	}
	return writeResult(t.svc.Suspend(ctx, w, suspended))
}

func (t *tools) restart(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	w, err := writeOf(req)
	if err != nil {
		return errResult(err), nil
	}
	return writeResult(t.svc.Restart(ctx, w))
}

// writeOf reads a call's connector, mode and dryRun. An argument of the
// wrong type, null included, is refused, never read as its default: a dryRun
// of "yes" or null must not become a live write.
func writeOf(req mcp.CallToolRequest) (service.Write, error) {
	var w service.Write
	var err error
	if w.Owner, err = ownerOf(req); err != nil {
		return w, err
	}
	if w.Name, err = stringArg(req, argName); err != nil {
		return w, err
	}
	if w.Mode, err = stringArg(req, argMode); err != nil {
		return w, err
	}
	w.DryRun, err = boolArg(req, argDryRun, false)
	return w, err
}

// ownerOf reads a call's organization and public. A call that sends
// namespace, which no tool takes any more, is refused.
func ownerOf(req mcp.CallToolRequest) (organization.Owner, error) {
	if _, ok := req.GetArguments()[argNamespace]; ok {
		return organization.Owner{}, errNamespaceArgument
	}
	return organization.OwnerFromArguments(req.GetArguments())
}

// errNamespaceArgument refuses the namespace argument of a client of an
// earlier release.
var errNamespaceArgument = fmt.Errorf("%w: namespace is not taken: name the organization (organization, and public for its public namespace), or leave both out for the platform's Public connectors", apperr.ErrInvalid)

func writeWithSpec(req mcp.CallToolRequest) (service.Write, connector.Spec, error) {
	w, err := writeOf(req)
	if err != nil {
		return w, nil, err
	}
	spec, ok := req.GetArguments()[argSpec].(map[string]any)
	if !ok {
		return w, nil, fmt.Errorf("%w: spec is required, a JSON object (a muster MCPServer spec)", apperr.ErrInvalid)
	}
	return w, spec, nil
}

func stringArg(req mcp.CallToolRequest, name string) (string, error) {
	v, ok := req.GetArguments()[name]
	if !ok {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%w: %s must be a string", apperr.ErrInvalid, name)
	}
	return s, nil
}

func boolArg(req mcp.CallToolRequest, name string, def bool) (bool, error) {
	v, ok := req.GetArguments()[name]
	if !ok {
		return def, nil
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("%w: %s must be true or false", apperr.ErrInvalid, name)
	}
	return b, nil
}

func writeResult(res *service.Result, err error) (*mcp.CallToolResult, error) {
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(res)
}

// writeOutput declares a write's answer, service.Result, as the tool's
// output schema.
func writeOutput() mcp.ToolOption {
	return mcp.WithOutputSchema[service.Result]()
}

// jsonResult answers v as structured content, with the same JSON as a text
// block for clients that read only text.
func jsonResult(v any) (*mcp.CallToolResult, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return mcp.NewToolResultError("encode result failed"), nil
	}
	return mcp.NewToolResultStructured(v, string(data)), nil
}

// errResult answers "<code>: <message>". A missing provider App grant also
// carries {"status": "grant_required", "apps": [<app>]} as structured
// content, which muster answers with the App's sign-in.
func errResult(err error) *mcp.CallToolResult {
	if grant, ok := errors.AsType[*gitops.GrantRequiredError](err); ok {
		structured := map[string]any{"status": problems.GrantRequired.Code, "apps": []string{grant.App}, "message": grant.Reason}
		res := mcp.NewToolResultError(problems.GrantRequired.Code + ": " + grant.Reason)
		if data, err := json.Marshal(structured); err == nil {
			res.Content = append(res.Content, mcp.NewTextContent(string(data)))
		}
		res.StructuredContent = structured
		return res
	}
	t := classify(err)
	return mcp.NewToolResultError(t.Code + ": " + publicMessage(err, t))
}
