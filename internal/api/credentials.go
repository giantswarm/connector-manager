package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-toolkit/urlelicitation"
	"github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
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
// pass through the model. Either way the client repeats the call once the
// value is saved, the operation is found again from the server's own
// records, and the write lands; no notifications/elicitation/complete is
// sent. A 2026-07-28 retry that answers decline or cancel ends the call
// before fn runs: nothing is written, also when the value is saved.
func (c *credentialTools) run(fn func(context.Context, mcp.CallToolRequest) (*service.Result, error)) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if value, present := req.GetArguments()[argRequestID]; present {
			requestID, valid := value.(string)
			if !valid || requestID == "" || len(requestID) > 128 {
				return errResult(fmt.Errorf("%w: requestId must be a string of 1 to 128 characters", apperr.ErrInvalid)), nil
			}
		}
		user, _ := handler.UserInfoFromContext(ctx)
		var answer *mcpgo.Result
		if c.elicitor != nil {
			var err error
			// A retry's requestState must be sealed for this person and this
			// call before anything runs.
			if answer, err = c.elicitor.Result(ctx, req, user); err != nil {
				return nil, err
			}
		}
		// A declined or cancelled page ends the call before the write, also
		// when the person saved the value before: the requestState is sealed
		// for this person, tool and arguments, so the answer is to this call's
		// own elicitation.
		if answer != nil && answer.Action != mcp.ElicitationResponseActionAccept {
			return mcp.NewToolResultError(fmt.Sprintf("The credential's entry was %s; connector-manager wrote nothing (a value already saved on credential-api's page stays saved). Do not retry unless the person asks to.", answer.Action)), nil
		}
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
		key := credentialInputPrefix + pending.ElicitationID
		if c.elicitor == nil {
			return errResult(errors.New("no URL elicitation is configured to open credential-api's page")), nil
		}
		// An accepted elicitation whose value is still pending is asked again:
		// accept means the person agreed to open the page, not that they saved.
		// The redirect URI an OAuth client registers first stays in the
		// message, so a caller the library refuses still learns it.
		message := pending.Message
		if redirectURI := res.Credential.RedirectURI; redirectURI != "" {
			message += " First register " + redirectURI + " as the client's redirect URI at the authorization server."
		}
		answered, err := c.elicitor.Elicit(ctx, req, user, urlelicitation.URLParams{Key: key, Message: message, URL: pending.URL}, nil)
		if err != nil {
			if _, required := errors.AsType[mcp.URLElicitationRequiredError](err); required {
				return nil, err
			}
			// Any other error is the server's (a page URL the library
			// refuses, a state it cannot seal), and its text can carry the
			// page's URL: the caller gets the generic failure, the log the
			// error.
			return errResult(err), nil
		}
		return answered, nil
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
