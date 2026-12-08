package api

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/service"
)

// argRequestID starts a new credential operation after one was cancelled or
// ended uncertain.
const argRequestID = "requestId"

// credentialInputPrefix starts the key of a credential's input request.
const credentialInputPrefix = "credential_" // #nosec G101 -- an input request key prefix, not a credential

// requestIDArg is the requestId argument of create_connector and
// update_connector.
func requestIDArg() mcp.ToolOption {
	return mcp.WithString(argRequestID, mcp.Description("Any new value starts a new key entry after one was cancelled; the call repeated after a save keeps the same arguments"))
}

// credentialTools answers the writes that may need a person to enter a
// credential's value on credential-api's page.
type credentialTools struct {
	svc *service.Service
}

// run answers a write that may wait for a credential's value: fn opens, or
// finds again, the credential-api operation of the call, bound to the
// person, the OAuth client, the tool and its arguments, never to the MCP
// session. A client that declared URL elicitation gets the operation's page
// as one: from protocol 2026-07-28 as an input request of the tool result,
// whose URL mode params carry no elicitationId; before as -32042
// URLElicitationRequiredError, whose elicitations must carry one. Either way
// the client repeats the call once the value is saved, the operation is found
// again from the server's own records, and the write lands; no
// notifications/elicitation/complete is sent (a MAY in 2025-11-25, removed in
// 2026-07-28). Any other client is refused without the page's URL, which
// would pass through the model: the person uses a client with URL
// elicitation or the Dev Portal.
func (c *credentialTools) run(fn func(context.Context, mcp.CallToolRequest) (*service.Result, error)) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if value, present := req.GetArguments()[argRequestID]; present {
			requestID, valid := value.(string)
			if !valid || requestID == "" || len(requestID) > 128 {
				return errResult(fmt.Errorf("%w: requestId must be a string of 1 to 128 characters", apperr.ErrInvalid)), nil
			}
		}
		arguments, err := json.Marshal(req.GetArguments())
		if err != nil {
			return errResult(fmt.Errorf("%w: the arguments cannot be read", apperr.ErrInvalid)), nil
		}
		clientID := ""
		if user, ok := handler.UserInfoFromContext(ctx); ok && user != nil {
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
		if response, ok := req.Params.InputResponses[credentialInputPrefix+pending.ElicitationID]; ok {
			if response.DecodeFor(mcp.MethodElicitationCreate) != nil {
				return errResult(fmt.Errorf("%w: the answer to the credential's elicitation cannot be read", apperr.ErrInvalid)), nil
			}
			if response.Elicitation != nil && response.Elicitation.Action != mcp.ElicitationResponseActionAccept {
				return mcp.NewToolResultError(fmt.Sprintf("The credential's entry was %s; nothing was written. Do not retry unless the person asks to.", response.Elicitation.Action)), nil
			}
		}
		if !clientSupportsURLElicitation(ctx) {
			refusal := "url_elicitation_required: " + res.Credential.Elicitation.Message
			if redirectURI := res.Credential.RedirectURI; redirectURI != "" {
				refusal += " First register " + redirectURI + " as the client's redirect URI at the authorization server."
			}
			return mcp.NewToolResultError(refusal + " This client declared no URL elicitation, so it cannot open credential-api's page for you; nothing was written. " +
				"Repeat the call from a client with URL elicitation support, or make the change in the Dev Portal."), nil
		}
		elicitation := mcp.ElicitationParams{Mode: mcp.ElicitationModeURL, Message: pending.Message, URL: pending.URL}
		if mcp.IsModernProtocol(mcpserver.RequestProtocolVersion(ctx)) {
			return mcpserver.NewInputRequestBuilder("").Elicit(credentialInputPrefix+pending.ElicitationID, elicitation).ToolResult(), nil
		}
		elicitation.ElicitationID = pending.ElicitationID
		return nil, mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{elicitation}}
	}
}

// pendingElicitation is the elicitation res waits on, nil when it waits on
// none.
func pendingElicitation(res *service.Result) *service.Elicitation {
	if res == nil || !res.Pending || res.Credential == nil {
		return nil
	}
	return res.Credential.Elicitation
}

// clientSupportsURLElicitation reports whether the client declared URL mode
// elicitation: in the request's capabilities from protocol 2026-07-28, at
// initialize before.
func clientSupportsURLElicitation(ctx context.Context) bool {
	var capabilities *mcp.ClientCapabilities
	if info := mcpserver.RequestProtocolInfoFromContext(ctx); info != nil && info.Modern {
		capabilities = info.ClientCapabilities
	} else if session, ok := mcpserver.ClientSessionFromContext(ctx).(mcpserver.SessionWithClientInfo); ok {
		declared := session.GetClientCapabilities()
		capabilities = &declared
	}
	return capabilities != nil && capabilities.Elicitation != nil && capabilities.Elicitation.URL != nil
}
