package service

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/connector-manager/internal/connector"
)

func TestRedirectURIIsMustersCallbackOfTheConnectorsNamespace(t *testing.T) {
	oauthClient := connector.NewSecret{Keys: []string{connector.DefaultClientIDKey, connector.DefaultClientSecretKey}}
	s := New(nil, Config{MusterNamespace: "agent-platform", PublicNamespace: "public-agents"}, nil).WithCredentials(CredentialConfig{MusterURL: "https://muster.example.test/"})
	require.Equal(t, "https://muster.example.test/oauth/proxy/callback", s.redirectURI("agent-platform", oauthClient))
	require.Equal(t, "https://muster.example.test/oauth/ns/org-acme/callback", s.redirectURI("org-acme", oauthClient))
	require.Equal(t, "https://muster.example.test/oauth/ns/public-agents/callback", s.redirectURI("public-agents", oauthClient), "muster keys a server of the Platform public namespace by its namespace too")
	require.Empty(t, s.redirectURI("org-acme", connector.NewSecret{Header: "X-API-Key"}), "an API key registers nothing")

	s.WithCredentials(CredentialConfig{MusterURL: "https://muster.example.test", CallbackPath: "/oauth/upstream/callback"})
	require.Equal(t, "https://muster.example.test/oauth/upstream/callback", s.redirectURI("agent-platform", oauthClient))
	s.WithCredentials(CredentialConfig{})
	require.Empty(t, s.redirectURI("agent-platform", oauthClient), "without muster's URL no redirect URI is named")
}

func TestGeneratedNameIsGeneratedFromGenerateName(t *testing.T) {
	// #nosec G101 -- Secret names, no values
	generateName := connector.GenerateName("search")
	require.NoError(t, generatedName(generateName, generateName+"x7k2q"))
	require.Error(t, generatedName(generateName, generateName+"other-x7k2q"))
	require.Error(t, generatedName(generateName, generateName))
	require.Error(t, generatedName(generateName, "shared-key"))

	long := connector.GenerateName(strings.Repeat("a", 60))
	require.NoError(t, generatedName(long, long[:maxGeneratedNameLength]+"x7k2q"), "the base is cut like the API server's")
	require.Error(t, generatedName(long, long+"x7k2q"))
}
