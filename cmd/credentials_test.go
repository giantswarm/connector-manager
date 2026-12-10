package cmd

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-oauth/requeststate"
	"github.com/giantswarm/mcp-oauth/security"
	"github.com/giantswarm/mcp-toolkit/urlelicitation"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateCredentialAPI(t *testing.T) {
	options := func(url, tokenFile string, oauth bool) *serveOptions {
		o := &serveOptions{oauthEnabled: oauth}
		o.credentialAPIURL, o.credentialAPITokenFile = url, tokenFile
		return o
	}
	const url = "http://credential-api:8080"
	require.NoError(t, validateCredentialAPI(options("", "", false)))
	require.NoError(t, validateCredentialAPI(options(url, "/token", true)))
	require.ErrorContains(t, validateCredentialAPI(options(url, "", true)), "--credential-api-token-file")
	require.ErrorContains(t, validateCredentialAPI(options(url, "/token", false)), "--enable-oauth")
	require.ErrorContains(t, validateCredentialAPI(options("", "/token", true)), "requires --credential-api-url")
}

// TestNewElicitorNeedsTheServersKey: the credential page's URL elicitation
// seals its requestState with the key mcp-oauth derives from this server's
// own OAUTH_ENCRYPTION_KEY, so a server that writes keys through
// credential-api refuses to start without one.
func TestNewElicitorNeedsTheServersKey(t *testing.T) {
	for _, name := range []string{"OAUTH_ENCRYPTION_KEY", "OAUTH_ENCRYPTION_KEY_FILE", "OAUTH_REQUEST_STATE_KEY", "OAUTH_REQUEST_STATE_KEY_FILE"} {
		t.Setenv(name, "")
	}
	log := slog.New(slog.DiscardHandler)
	_, err := newElicitor(log)
	require.ErrorContains(t, err, "OAUTH_ENCRYPTION_KEY")

	t.Setenv("OAUTH_ENCRYPTION_KEY", "not a key")
	_, err = newElicitor(log)
	require.ErrorContains(t, err, "OAUTH_ENCRYPTION_KEY")

	// mcp-oauth's deprecated requestState key alone is not the server's key.
	key, err := security.GenerateKey()
	require.NoError(t, err)
	t.Setenv("OAUTH_ENCRYPTION_KEY", "")
	t.Setenv("OAUTH_REQUEST_STATE_KEY", hex.EncodeToString(key))
	_, err = newElicitor(log)
	require.ErrorContains(t, err, "OAUTH_ENCRYPTION_KEY")
	t.Setenv("OAUTH_REQUEST_STATE_KEY", "")

	t.Setenv("OAUTH_ENCRYPTION_KEY", hex.EncodeToString(key))
	elicitor, err := newElicitor(log)
	require.NoError(t, err)
	require.NotNil(t, elicitor)
}

// TestNewElicitorSealsOnlyWithTheServersKey: mcp-oauth seals with its
// deprecated requestState key when one is set, and a new
// OAUTH_ENCRYPTION_KEY would then leave the state in flight valid, so the
// server refuses to start with it; with the server's key alone, a new key
// invalidates the earlier state.
func TestNewElicitorSealsOnlyWithTheServersKey(t *testing.T) {
	for _, name := range []string{"OAUTH_ENCRYPTION_KEY", "OAUTH_ENCRYPTION_KEY_FILE", "OAUTH_REQUEST_STATE_KEY", "OAUTH_REQUEST_STATE_KEY_FILE"} {
		t.Setenv(name, "")
	}
	log := slog.New(slog.DiscardHandler)
	newKey := func() string {
		key, err := security.GenerateKey()
		require.NoError(t, err)
		return hex.EncodeToString(key)
	}
	serverKey, deprecatedKey := newKey(), newKey()
	t.Setenv("OAUTH_ENCRYPTION_KEY", serverKey)

	deprecatedFile := filepath.Join(t.TempDir(), "request-state-key")
	require.NoError(t, os.WriteFile(deprecatedFile, []byte(deprecatedKey), 0o600))
	for name, value := range map[string]string{"OAUTH_REQUEST_STATE_KEY": deprecatedKey, "OAUTH_REQUEST_STATE_KEY_FILE": deprecatedFile} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			_, err := newElicitor(log)
			require.ErrorContains(t, err, "refuses "+name+",")
		})
	}

	elicitor, err := newElicitor(log)
	require.NoError(t, err)
	user := &providers.UserInfo{Issuer: "https://dex.example.test", ID: "jane", ClientID: "muster"}
	args := map[string]any{"name": "search"}
	ctx := mcpserver.WithRequestProtocolInfo(t.Context(), &mcpserver.RequestProtocolInfo{Modern: true,
		ClientCapabilities: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapability{URL: &struct{}{}}}})
	first := mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "create_connector", Arguments: args}}
	asked, err := elicitor.Elicit(ctx, first, user, urlelicitation.URLParams{Key: "credential_op-1", Message: "Enter the key.", URL: "https://credentials.example.test/op-1"}, nil)
	require.NoError(t, err)
	require.NotEmpty(t, asked.RequestState)

	var retry mcp.CallToolRequest
	require.NoError(t, json.Unmarshal(fmt.Appendf(nil, `{"name":"create_connector","arguments":{"name":"search"},"requestState":%q,"inputResponses":{"credential_op-1":{"action":"decline"}}}`, asked.RequestState), &retry.Params))
	restarted, err := newElicitor(log)
	require.NoError(t, err)
	answer, err := restarted.Result(ctx, retry, user)
	require.NoError(t, err, "the same key opens the state after a restart")
	require.NotNil(t, answer)
	assert.Equal(t, mcp.ElicitationResponseActionDecline, answer.Action)

	t.Setenv("OAUTH_ENCRYPTION_KEY", newKey())
	rotated, err := newElicitor(log)
	require.NoError(t, err)
	_, err = rotated.Result(ctx, retry, user)
	require.ErrorIs(t, err, requeststate.ErrInvalid, "a new OAUTH_ENCRYPTION_KEY invalidates the earlier state")
}
