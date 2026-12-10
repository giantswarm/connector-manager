package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	brandmcpgo "github.com/giantswarm/mcp-toolkit/brand/mcpgo"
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
	ToolGetInfo          = "get_info"
	ToolListConnectors   = "list_connectors"
	ToolGetConnector     = "get_connector"
	ToolCreateConnector  = "create_connector"
	ToolUpdateConnector  = "update_connector"
	ToolDeleteConnector  = "delete_connector"
	ToolSuspendConnector = "suspend_connector"
	ToolRestartConnector = "restart_connector"

	ToolSetConnectorApproval = "set_connector_approval"
)

// ToolNames lists every tool the MCP server registers.
func ToolNames() []string {
	return []string{
		ToolGetInfo, ToolListConnectors, ToolGetConnector, ToolCreateConnector, ToolUpdateConnector,
		ToolSetConnectorApproval, ToolDeleteConnector, ToolSuspendConnector, ToolRestartConnector,
	}
}

const (
	argNamespace = "namespace"
	argName      = "name"
	argSpec      = "spec"
	argDryRun    = "dryRun"
	argMode      = "mode"
	argSuspended = "suspended"
	argPreset    = "preset"
	argApproval  = "approval"
	argTools     = "tools"
	argIfMatch   = "ifMatch"
)

// specDescription is the spec argument's description.
const specDescription = "A muster MCPServer spec: type (streamable-http or sse), url, description, toolPrefix, timeout, headers, headersFrom, auth"

// specKinds are the connector kinds create and update take, in their
// descriptions.
const specKinds = "Kinds: no auth; per-person OAuth (auth.type oauth), the default; a Secret's key: headersFrom (API key) or auth.authorizationServer.clientCredentialsSecretRef (OAuth client). " +
	"A reference without a Secret name (keep valueFrom.key) asks a person for a new key on credential-api's page (URL elicitation); repeat the call after the save. " +
	"Plain header credentials are refused."

// Info is get_info's answer.
type Info struct {
	Version string   `json:"version"`
	Commit  string   `json:"commit"`
	Built   string   `json:"built"`
	Tools   []string `json:"tools"`
	// DefaultNamespace is where a call that names no namespace acts:
	// muster's own namespace.
	DefaultNamespace string `json:"defaultNamespace"`
	// Namespaces are the namespaces muster serves that you may read
	// connectors in, and whether you may write them there.
	Namespaces []service.NamespaceAccess `json:"namespaces"`
	// CommitMode reports whether writes take mode commit here.
	CommitMode bool `json:"commitMode"`
}

// Option configures the MCP server.
type Option func(*tools)

// WithToolPolicy supplies resolved tool limits, audit identity and telemetry.
func WithToolPolicy(options toolpolicy.Options) Option {
	return func(target *tools) { target.policy = options }
}

type tools struct {
	policy      toolpolicy.Options
	svc         *service.Service
	build       buildinfo.Info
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

func namespaceArg() mcp.ToolOption {
	return mcp.WithString(argNamespace, mcp.Description("Namespace of the connector; default: muster's namespace (get_info names it and the others you may use)"))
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

// ifMatchArg is the precondition of update_connector and
// set_connector_approval.
func ifMatchArg() mcp.ToolOption {
	return mcp.WithString(argIfMatch, mcp.Description("The etag get_connector or list_connectors answered: refused (precondition_failed) when the connector changed since"))
}

// writeArgs are the dryRun and mode arguments of every write.
func writeArgs() mcp.ToolOption {
	return func(t *mcp.Tool) {
		mcp.WithBoolean(argDryRun, mcp.Description("Write nothing: the API server checks the write as you; mode commit shows the pull request"))(t)
		mcp.WithString(argMode, mcp.Enum(service.ModeApply, service.ModeCommit), mcp.Description("apply (default): write live as you. commit: check as you, then open a pull request as you where Flux applies it from"))(t)
	}
}

// NewMCPServer builds the MCP server: the same operations as the REST API,
// with the same answers.
func NewMCPServer(svc *service.Service, build buildinfo.Info, opts ...Option) *mcpserver.MCPServer {
	t := &tools{svc: svc, build: build, policy: toolpolicy.Options{MaxResultBytes: 128 * 1024}, credentials: &credentialTools{svc: svc}}
	for _, option := range opts {
		option(t)
	}
	s := mcpserver.NewMCPServer("connector-manager", build.Version, append(tracingOptions(),
		policymcpgo.New(t.policy),
		brandmcpgo.WithGiantSwarmIcon(),
		mcpserver.WithToolCapabilities(false),
		mcpserver.WithInstructions("Create, change, suspend, restart and remove the connectors muster serves (muster MCPServers), as you: your Kubernetes permissions decide. "+
			"Call get_info first for the namespaces you may use. A connector managed in git is changed with mode commit, which opens a pull request as you. "+
			"Credentials are never sent as arguments: a connector names an existing Secret, or a Secret reference without a name has a person enter a new key on credential-api's page."),
	)...)

	s.AddTool(mcp.NewTool(ToolGetInfo,
		tooldescmcpgo.Describe("Report this server's build and tools, the namespaces you may read connectors in and those you may write.", ""),
		readOnly(),
	), t.getInfo)

	s.AddTool(mcp.NewTool(ToolListConnectors,
		tooldescmcpgo.Describe("List the connectors of a namespace, with their configuration and muster's status.",
			"Header values are hidden. managedInGit names the Flux Kustomization of a connector managed in git."),
		namespaceArg(),
		readOnly(),
	), t.list)

	s.AddTool(mcp.NewTool(ToolGetConnector,
		tooldescmcpgo.Describe("Get one connector's configuration and muster's status.",
			"Header values are hidden; update_connector keeps a header sent back as (hidden)."),
		nameArg(), namespaceArg(),
		readOnly(),
	), t.get)

	s.AddTool(mcp.NewTool(ToolCreateConnector,
		tooldescmcpgo.Describe("Create a connector: a muster MCPServer, written as you.",
			"Needs preset or approval. spec.autoStart is true when left out; false waits for restart_connector. "+specKinds),
		nameArg(), namespaceArg(),
		mcp.WithObject(argSpec, mcp.Required(), mcp.Description(specDescription), mcp.AdditionalProperties(true)),
		approvalArgs("A preset: "+presets()+"; a new connector lists no tools, so only its rule is written"),
		requestIDArg(),
		writeArgs(),
		write(false, false),
	), t.credentials.run(t.create))

	s.AddTool(mcp.NewTool(ToolUpdateConnector,
		tooldescmcpgo.Describe("Change a connector's spec fields passed, as you; others stay.",
			"A field passed replaces its whole value; \"\", [] or {} clears it, null removes it (autoStart: true). "+
				"Approval, suspension, restart and a header sent as (hidden) stay. "+specKinds),
		nameArg(), namespaceArg(),
		mcp.WithObject(argSpec, mcp.Required(), mcp.Description(specDescription+"; only the fields passed"), mcp.AdditionalProperties(true)),
		ifMatchArg(),
		requestIDArg(),
		writeArgs(),
		write(true, true),
	), t.credentials.run(t.update))

	s.AddTool(mcp.NewTool(ToolSetConnectorApproval,
		tooldescmcpgo.Describe("Set a connector's approval settings (spec.approval), as you: per tool Allow, Ask or Block, and a rule for the rest.",
			"muster enforces them: Allow runs, Ask asks a person first, Block hides the tool. Pass approval, or a preset that expands, once, from tools: "+
				"the connector's tools as muster's catalogue lists them. Without tools only the preset's rule is written."),
		nameArg(), namespaceArg(),
		approvalArgs("A preset: "+presets()),
		mcp.WithArray(argTools, mcp.Description("With preset: the connector's tools from muster's catalogue, each {name, annotations}, name without muster's prefix"),
			mcp.Items(map[string]any{schemaType: schemaObject, "required": []string{argName}, "properties": map[string]any{
				argName: map[string]any{schemaType: "string"}, "annotations": map[string]any{schemaType: schemaObject},
			}})),
		ifMatchArg(),
		writeArgs(),
		write(true, true),
	), t.setApproval)

	s.AddTool(mcp.NewTool(ToolDeleteConnector,
		tooldescmcpgo.Describe("Delete a connector, as you.", "A Secret the connector names stays."),
		nameArg(), namespaceArg(),
		writeArgs(),
		write(true, true),
	), t.deleteConnector)

	s.AddTool(mcp.NewTool(ToolSuspendConnector,
		tooldescmcpgo.Describe("Suspend a connector (spec.suspended), or resume it with suspended false.",
			"muster disconnects a suspended connector."),
		nameArg(), namespaceArg(),
		mcp.WithBoolean(argSuspended, mcp.DefaultBool(true), mcp.Description("true (default) suspends, false resumes")),
		writeArgs(),
		write(true, true),
	), t.suspend)

	s.AddTool(mcp.NewTool(ToolRestartConnector,
		tooldescmcpgo.Describe("Ask muster to reconnect a connector (spec.restartRequestedAt).", ""),
		nameArg(), namespaceArg(),
		writeArgs(),
		write(false, false),
	), t.restart)

	return s
}

func (t *tools) getInfo(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	namespaces, err := t.svc.Namespaces(ctx)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(Info{
		Version: t.build.Version, Commit: t.build.Commit, Built: t.build.Date, Tools: ToolNames(),
		DefaultNamespace: t.svc.DefaultNamespace(), Namespaces: namespaces, CommitMode: t.svc.CommitEnabled(),
	})
}

func (t *tools) list(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	namespace, err := stringArg(req, argNamespace)
	if err != nil {
		return errResult(err), nil
	}
	connectors, err := t.svc.List(ctx, namespace)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(map[string]any{"connectors": connectors})
}

func (t *tools) get(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	w, err := writeOf(req)
	if err != nil {
		return errResult(err), nil
	}
	c, err := t.svc.Get(ctx, w.Namespace, w.Name)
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
	args := req.GetArguments()
	return t.svc.Create(ctx, w, spec, connector.ApprovalArgs{Preset: args[argPreset], Approval: args[argApproval]})
}

func (t *tools) update(ctx context.Context, req mcp.CallToolRequest) (*service.Result, error) {
	w, spec, err := writeWithSpec(req)
	if err != nil {
		return nil, err
	}
	if w.IfMatch, err = stringArg(req, argIfMatch); err != nil {
		return nil, err
	}
	return t.svc.Update(ctx, w, spec)
}

func (t *tools) setApproval(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	w, err := writeOf(req)
	if err != nil {
		return errResult(err), nil
	}
	if w.IfMatch, err = stringArg(req, argIfMatch); err != nil {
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
	if w.Namespace, err = stringArg(req, argNamespace); err != nil {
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

func jsonResult(v any) (*mcp.CallToolResult, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return mcp.NewToolResultError("encode result failed"), nil
	}
	return mcp.NewToolResultText(string(data)), nil
}

// errResult answers "<code>: <message>". A missing provider App grant also
// carries {"status": "grant_required", "apps": [<app>]} as structured
// content, which muster answers with the App's sign-in.
func errResult(err error) *mcp.CallToolResult {
	if grant, ok := errors.AsType[*gitops.ErrGrantRequired](err); ok {
		structured := map[string]any{"status": statusGrantRequired, "apps": []string{grant.App}, "message": grant.Reason}
		res := mcp.NewToolResultError(statusGrantRequired + ": " + grant.Reason)
		if data, err := json.Marshal(structured); err == nil {
			res.Content = append(res.Content, mcp.NewTextContent(string(data)))
		}
		res.StructuredContent = structured
		return res
	}
	status, code := statusFor(err)
	return mcp.NewToolResultError(code + ": " + publicMessage(err, status, code))
}
