package service

import (
	"testing"

	"github.com/giantswarm/credential-api/client"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/connector-manager/internal/connector"
)

func TestCallbackURLIsMustersCallbackOfTheConnectorsNamespace(t *testing.T) {
	oauthClient := connector.Credential{Type: connector.CredentialOAuthClient}
	s := New(nil, Config{DefaultNamespace: "agent-platform"}, nil).WithCredentials(CredentialConfig{MusterURL: "https://muster.example.test/"})
	require.Equal(t, "https://muster.example.test/oauth/proxy/callback", s.callbackURL("agent-platform", oauthClient))
	require.Equal(t, "https://muster.example.test/oauth/ns/org-acme/callback", s.callbackURL("org-acme", oauthClient))
	require.Empty(t, s.callbackURL("org-acme", connector.Credential{Type: connector.CredentialAPIKey}), "an API key registers nothing")

	s.WithCredentials(CredentialConfig{MusterURL: "https://muster.example.test", CallbackPath: "/oauth/upstream/callback"})
	require.Equal(t, "https://muster.example.test/oauth/upstream/callback", s.callbackURL("agent-platform", oauthClient))
	s.WithCredentials(CredentialConfig{})
	require.Empty(t, s.callbackURL("agent-platform", oauthClient), "without muster's URL no callback is named")
}

func TestSavedNameIsTheRequestedOne(t *testing.T) {
	// #nosec G101 -- Secret names, no values
	create := client.Request{Secret: "tenant-credential-connector-search", Verb: client.VerbCreate}
	saved := func(name string) client.Status { return client.Status{Secret: name} }
	require.NoError(t, savedName(create, saved(create.Secret+"-x7k2q")))
	require.Error(t, savedName(create, saved(create.Secret+"-other-x7k2q")))
	require.Error(t, savedName(create, saved(create.Secret)))
	update := client.Request{Secret: "shared-key", Verb: client.VerbUpdate}
	require.NoError(t, savedName(update, client.Status{Secret: "shared-key"}))
	require.Error(t, savedName(update, client.Status{Secret: "other-key"}))
}
