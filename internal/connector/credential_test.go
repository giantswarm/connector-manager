package connector

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSetSecretNamesTheSecretForTheCredentialsKind(t *testing.T) {
	spec := Spec{"headersFrom": []any{
		map[string]any{"name": "x-api-key", "valueFrom": map[string]any{"type": "Secret", "name": "old", "key": "token"}},
		map[string]any{"name": "X-Other", "valueFrom": map[string]any{"type": "Secret", "name": "other", "key": "token"}},
	}}
	apiKey := Credential{Type: CredentialAPIKey, Header: "X-API-Key"}
	require.NoError(t, SetSecret(spec, apiKey, "new"))
	require.Equal(t, []any{
		map[string]any{"name": "X-Other", "valueFrom": map[string]any{"type": "Secret", "name": "other", "key": "token"}},
		map[string]any{"name": "X-API-Key", "valueFrom": map[string]any{"type": "Secret", "name": "new", "key": KeyAPIKey}},
	}, spec["headersFrom"], "the header's entry is replaced, whatever its case")
	require.Equal(t, "new", NamedSecret(spec, apiKey))

	oauthClient := Credential{Type: CredentialOAuthClient}
	require.ErrorContains(t, SetSecret(Spec{"auth": map[string]any{"type": "oauth"}}, oauthClient, "client"), "spec.auth.authorizationServer")
	spec = Spec{"auth": map[string]any{"type": "oauth", "authorizationServer": map[string]any{"issuer": "https://auth.example.com"}}}
	require.NoError(t, SetSecret(spec, oauthClient, "client"))
	require.Equal(t, "client", NamedSecret(spec, oauthClient))
	require.Equal(t, []string{KeyClientID, KeyClientSecret}, SecretKeys(spec, "client"))
}

func TestReferencesAreTheSecretsOfTheConnectorsNamespace(t *testing.T) {
	spec := Spec{
		"headersFrom": []any{map[string]any{"name": "Authorization", "valueFrom": map[string]any{"type": "Secret", "name": "key", "key": "token"}}},
		"auth": map[string]any{
			"authorizationServer": map[string]any{"clientCredentialsSecretRef": map[string]any{"name": "client"}},
			"tokenExchange":       map[string]any{"clientCredentialsSecretRef": map[string]any{"name": "elsewhere", "namespace": "other"}},
		},
	}
	require.Equal(t, []Reference{
		{Type: CredentialAPIKey, Header: "Authorization", Secret: "key", Keys: []string{"token"}},
		{Type: CredentialOAuthClient, Secret: "client", Keys: []string{"client-id", "client-secret"}},
	}, References(spec))
	require.True(t, NamesSecret(spec, "client"))
	require.False(t, NamesSecret(spec, "elsewhere"), "a Secret of another namespace is not the connector's")
}

func TestCredentialValidate(t *testing.T) {
	require.NoError(t, Credential{Type: CredentialAPIKey, Header: "X-API-Key"}.Validate())
	require.ErrorContains(t, Credential{Type: CredentialAPIKey}.Validate(), "credential.header")
	require.ErrorContains(t, Credential{Type: CredentialOAuthClient, Header: "X"}.Validate(), "credential.header is for type apiKey")
	require.ErrorContains(t, Credential{Type: "password"}.Validate(), "credential.type")
	require.ErrorContains(t, Credential{Type: CredentialOAuthClient, Secret: "Not_A_Name"}.Validate(), "no Secret name")
	_, err := DecodeCredential([]byte(`{"type":"apiKey","value":"s3cr3t"}`))
	require.ErrorContains(t, err, "unknown field")
}

func TestSecretStemLeavesRoomForCredentialAPIsSuffix(t *testing.T) {
	require.Equal(t, "tenant-credential-connector-search", SecretStem("search"))
	stem := SecretStem(strings.Repeat("a", 240) + "-b")
	require.LessOrEqual(t, len(stem), maxStem)
	require.False(t, strings.HasSuffix(stem, "-"))
}
