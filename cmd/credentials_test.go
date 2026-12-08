package cmd

import (
	"testing"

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
