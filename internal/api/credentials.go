package api

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/service"
)

// argIdempotencyKey is the idempotency key of create_connector and
// update_connector, named as the HTTP Idempotency-Key header
// (draft-ietf-httpapi-idempotency-key-header): the repeated call with the
// same key and arguments finds the same credential operation, and a new key
// starts a new one after one was cancelled or ended uncertain.
const argIdempotencyKey = "idempotencyKey"

// maxIdempotencyKeyLength bounds an idempotency key.
const maxIdempotencyKeyLength = 128

// credentialInputPrefix starts the key of a credential's input request.
const credentialInputPrefix = "credential_" // #nosec G101 -- an input request key prefix, not a credential

// credentialWatchTimeout bounds how long a session waits for a person to save
// a credential-api operation before no completion is sent: an operation's
// lifetime.
const credentialWatchTimeout = 15 * time.Minute

// idempotencyKeyArg is the idempotencyKey argument of create_connector and
// update_connector.
func idempotencyKeyArg() mcp.ToolOption {
	return mcp.WithString(argIdempotencyKey, mcp.MaxLength(maxIdempotencyKeyLength),
		mcp.Description("Idempotency key: the call repeated with the same key and arguments finds the same key entry; a new key starts a new entry after one was cancelled"))
}

// credentialTools answers the writes that may need a person to enter a
// credential's value on credential-api's page.
type credentialTools struct {
	svc       *service.Service
	server    *mcpserver.MCPServer
	lifecycle context.Context
	// watches are the sessions and elicitation IDs whose completion a
	// goroutine awaits: a session that repeats the call gets its own.
	watches sync.Map
}

// run answers a write that may wait for a credential's value: fn opens, or
// finds again, the credential-api operation of the call, bound to the
// person, the OAuth client, the tool and its arguments, never to the MCP
// session. A client that declared URL elicitation gets the operation's page
// as one: from protocol 2026-07-28 as an input request of the tool result,
// before as -32042 URLElicitationRequiredError, followed by
// notifications/elicitation/complete once the person saved it. Any other
// client is refused without the page's URL, which would pass through the
// model: the person uses a client with URL elicitation or the Dev Portal. The client repeats
// the call once the value is saved, and the write lands.
func (c *credentialTools) run(fn func(context.Context, mcp.CallToolRequest) (*service.Result, error)) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if value, present := req.GetArguments()[argIdempotencyKey]; present {
			key, valid := value.(string)
			if !valid || key == "" || len(key) > maxIdempotencyKeyLength {
				return errResult(fmt.Errorf("%w: idempotencyKey must be a string of 1 to %d characters", apperr.ErrInvalid, maxIdempotencyKeyLength)), nil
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
		elicitation := mcp.ElicitationParams{Mode: mcp.ElicitationModeURL, Message: pending.Message, URL: pending.URL, ElicitationID: pending.ElicitationID}
		if mcp.IsModernProtocol(mcpserver.RequestProtocolVersion(ctx)) {
			return mcpserver.NewInputRequestBuilder("").Elicit(credentialInputPrefix+pending.ElicitationID, elicitation).ToolResult(), nil
		}
		c.notifyComplete(ctx, pending.ElicitationID)
		return nil, mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{elicitation}}
	}
}

// watchKey is a completion a session awaits.
type watchKey struct{ session, elicitationID string }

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

// notifyComplete sends notifications/elicitation/complete for elicitationID
// to the session in ctx, the one that received the URL elicitation, once the
// person saved credential-api's operation, so that the client may repeat the
// call (MCP 2025-11-25, client/elicitation).
func (c *credentialTools) notifyComplete(ctx context.Context, elicitationID string) {
	session := mcpserver.ClientSessionFromContext(ctx)
	if session == nil || c.server == nil {
		return
	}
	key := watchKey{session: session.SessionID(), elicitationID: elicitationID}
	if _, active := c.watches.LoadOrStore(key, struct{}{}); active {
		return
	}
	go func() {
		defer c.watches.Delete(key)
		watch, cancel := context.WithTimeout(c.lifecycle, credentialWatchTimeout)
		defer cancel()
		if c.svc.AwaitCredentialOperation(watch, elicitationID) {
			_ = c.server.SendElicitationComplete(watch, session, elicitationID)
		}
	}()
}
