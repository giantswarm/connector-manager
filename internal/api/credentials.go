package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/service"
)

// argRequestID starts a new credential operation after one was cancelled or
// ended uncertain.
const argRequestID = "requestId"

// credentialInput names credential-api's page in inputRequests. The
// requestState is sealed for the person, the tool and its arguments, which
// carry requestId, so one key serves every operation.
const credentialInput = "credential" // #nosec G101 -- an input request key, not a credential

// requestIDArg is the requestId argument of create_connector and
// update_connector.
func requestIDArg() mcp.ToolOption {
	return mcp.WithString(argRequestID, mcp.Description("Any new value starts a new key entry after one was cancelled; the call repeated after a save keeps the same arguments"))
}

// Elicitor asks a caller to open credential-api's page: mcp-toolkit's URL
// mode elicitation, its requestState sealed for the validated person.
type Elicitor = mcpgo.Elicitor[*providers.UserInfo]

// WithElicitor asks callers to open credential-api's page through e. Without
// one, a write that waits for a new key's value fails.
func WithElicitor(e *Elicitor) Option {
	return func(target *tools) { target.credentials.elicitor = e }
}

// credentialTools answers the writes that may need a person to enter a
// credential's value on credential-api's page.
type credentialTools struct {
	svc      *service.Service
	elicitor *Elicitor
}

// run answers a write that may wait for a credential's value: fn opens, or
// finds again, the credential-api operation of the call, bound to the
// person, the OAuth client, the tool and its arguments, never to the MCP
// session. The elicitor answers a pending operation for the caller's
// protocol revision: an input request with a sealed requestState from
// 2026-07-28, -32042 URLElicitationRequiredError before, and for a client
// without URL mode elicitation a refusal without the page's URL, which would
// pass through the model (mcp-toolkit's URLElicitationRequiredMiddleware). Either way the client repeats the call once the
// value is saved, the operation is found again from the server's own
// records, and the write lands; no notifications/elicitation/complete is
// sent. A 2026-07-28 retry that answers decline or cancel ends the call
// before fn runs: nothing is written, also when the value is saved or the
// requestState lapsed (refusedCredential).
func (c *credentialTools) run(fn func(context.Context, mcp.CallToolRequest) (*service.Result, error)) mcpserver.ToolHandlerFunc {
	write := func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if refusedCredential(req) {
			return mcp.NewToolResultError("You declined or cancelled the credential page, so nothing was written. Do not retry unless the person asks to."), nil
		}
		if value, present := req.GetArguments()[argRequestID]; present {
			requestID, valid := value.(string)
			if !valid || requestID == "" || len(requestID) > 128 {
				return errResult(fmt.Errorf("%w: requestId must be a string of 1 to 128 characters", apperr.ErrInvalid)), nil
			}
		}
		user, _ := handler.UserInfoFromContext(ctx)
		arguments, err := json.Marshal(req.GetArguments())
		if err != nil {
			return errResult(fmt.Errorf("%w: the arguments cannot be read", apperr.ErrInvalid)), nil
		}
		clientID := ""
		if user != nil {
			clientID = user.ClientID
		}
		ctx = service.ContextWithRequest(ctx, req.Params.Name, string(arguments), clientID)
		res, err := fn(ctx, req)
		if err != nil {
			return errResult(err), nil
		}
		pending := pendingElicitation(res)
		if pending == nil {
			return jsonResult(res)
		}
		if c.elicitor == nil {
			return errResult(errors.New("no URL elicitation is configured to open credential-api's page")), nil
		}
		if user == nil {
			return errResult(errors.New("credential-api's page needs a signed-in person to ask")), nil
		}
		// The redirect URI an OAuth client registers first stays in the
		// message, so a caller without URL mode still learns it.
		message := pending.Message
		if redirectURI := res.Credential.RedirectURI; redirectURI != "" {
			message += " First register " + redirectURI + " as the client's redirect URI at the authorization server."
		}
		return nil, &errCredentialInputRequired{message: message, url: pending.URL}
	}
	return mcpgo.URLElicitationRequiredMiddleware(c.elicitor, credentialInput, handler.UserInfoFromContext,
		func(err error) (string, string, bool) {
			required, ok := errors.AsType[*errCredentialInputRequired](err)
			if !ok {
				return "", "", false
			}
			return required.message, required.url, true
		})(write)
}

// refusedCredential reports whether req answers credential-api's page with
// decline or cancel. The middleware ends a retry whose requestState it can
// open, and runs one whose state lapsed as a first call, without its answer. A
// refusal can only stop the write, so it counts without a valid state.
func refusedCredential(req mcp.CallToolRequest) bool {
	response, ok := req.Params.InputResponses[credentialInput]
	if !ok || response.DecodeFor(mcp.MethodElicitationCreate) != nil || response.Elicitation == nil {
		return false
	}
	action := response.Elicitation.Action
	return action == mcp.ElicitationResponseActionDecline || action == mcp.ElicitationResponseActionCancel
}

// errCredentialInputRequired is a write whose credential waits on
// credential-api's page. Its text leaves the page's URL out.
type errCredentialInputRequired struct {
	message, url string
}

func (e *errCredentialInputRequired) Error() string {
	return "the credential waits on credential-api's page"
}

// pendingElicitation is the elicitation res waits on, nil when it waits on
// none.
func pendingElicitation(res *service.Result) *service.Elicitation {
	if res == nil || !res.Pending || res.Credential == nil {
		return nil
	}
	return res.Credential.Elicitation
}
