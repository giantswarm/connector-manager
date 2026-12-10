package cmd

import (
	"encoding/hex"
	"log/slog"
	"testing"

	"github.com/giantswarm/mcp-oauth/security"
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
