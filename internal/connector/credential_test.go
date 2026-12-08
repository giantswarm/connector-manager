package connector

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFindNewSecretIsTheReferenceWithoutAName(t *testing.T) {
	spec := Spec{"headersFrom": []any{
		map[string]any{"name": "X-Existing", "valueFrom": map[string]any{"type": "Secret", "name": "shared-key", "key": "token"}},
		map[string]any{"name": "X-API-Key", "valueFrom": map[string]any{"type": "Secret", "key": "token"}},
	}}
	ref, err := FindNewSecret(spec)
	require.NoError(t, err)
	require.Equal(t, &NewSecret{Header: "X-API-Key", Keys: []string{"token"}}, ref)

	SetNewSecretName(spec, *ref, "tenant-credential-connector-search-x7k2q")
	require.Equal(t, []any{
		map[string]any{"name": "X-Existing", "valueFrom": map[string]any{"type": "Secret", "name": "shared-key", "key": "token"}},
		map[string]any{"name": "X-API-Key", "valueFrom": map[string]any{"type": "Secret", "name": "tenant-credential-connector-search-x7k2q", "key": "token"}},
	}, spec["headersFrom"])
	ref, err = FindNewSecret(spec)
	require.NoError(t, err)
	require.Nil(t, ref, "every reference names a Secret")
}

func TestFindNewSecretOfAnOAuthClientReadsMustersDefaultKeys(t *testing.T) {
	spec := Spec{"auth": map[string]any{"type": "oauth", "authorizationServer": map[string]any{
		"issuer": "https://auth.example.com", "clientCredentialsSecretRef": map[string]any{},
	}}}
	ref, err := FindNewSecret(spec)
	require.NoError(t, err)
	require.Equal(t, &NewSecret{Keys: []string{DefaultClientIDKey, DefaultClientSecretKey}}, ref)
	require.True(t, ref.OAuthClient())
	SetNewSecretName(spec, *ref, "client")
	require.Equal(t, map[string]any{"name": "client"},
		spec["auth"].(map[string]any)["authorizationServer"].(map[string]any)["clientCredentialsSecretRef"])
}

func TestFindNewSecretRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		spec Spec
		want string
	}{
		"two new keys": {Spec{"headersFrom": []any{
			map[string]any{"name": "A", "valueFrom": map[string]any{"type": "Secret", "key": "token"}},
			map[string]any{"name": "B", "valueFrom": map[string]any{"type": "Secret", "key": "token"}},
		}}, "one new key"},
		"a header without its name":               {Spec{"headersFrom": []any{map[string]any{"valueFrom": map[string]any{"type": "Secret", "key": "token"}}}}, "header's name"},
		"a header without its key":                {Spec{"headersFrom": []any{map[string]any{"name": "X-API-Key", "valueFrom": map[string]any{"type": "Secret"}}}}, "valueFrom.key"},
		"a token exchange client":                 {Spec{"auth": map[string]any{"tokenExchange": map[string]any{"clientCredentialsSecretRef": map[string]any{}}}}, "existing Secret"},
		"an OAuth client without auth.type oauth": {Spec{"auth": map[string]any{"type": "none", "authorizationServer": map[string]any{"clientCredentialsSecretRef": map[string]any{}}}}, "auth.type oauth"},
		"an OAuth client in another namespace":    {Spec{"auth": map[string]any{"type": "oauth", "authorizationServer": map[string]any{"clientCredentialsSecretRef": map[string]any{"namespace": "other"}}}}, "namespace"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := FindNewSecret(tc.spec)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestGenerateNameEndsWithItsSeparator(t *testing.T) {
	require.Equal(t, "tenant-credential-connector-search-", GenerateName("search"))
}
