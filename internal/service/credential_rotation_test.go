package service

import (
	"testing"

	"github.com/giantswarm/credential-api/client"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/connector"
)

func TestRotationFieldsCollectEveryConnectorUsingTheSecret(t *testing.T) {
	const secret = connector.CredentialPrefix + "wiki-example"
	objects := []unstructured.Unstructured{
		*connector.Object("agents-acme", "wiki-search", connector.Spec{
			"headersFrom": []any{secretHeader(secret, "authorization")},
		}),
		*connector.Object("agents-acme", "unrelated", connector.Spec{
			"headersFrom": []any{secretHeader("another-secret", "authorization")},
		}),
		*connector.Object("agents-acme", "wiki", connector.Spec{
			"headersFrom": []any{secretHeader(secret, "authorization")},
		}),
	}
	fields, consumers, err := rotationFields(objects, secret)
	require.NoError(t, err)
	require.Equal(t, []string{"authorization"}, fields.Required)
	require.True(t, fields.Properties["authorization"].WriteOnly)
	require.Equal(t, []client.Consumer{
		{Kind: connector.Kind, Name: "wiki"},
		{Kind: connector.Kind, Name: "wiki-search"},
	}, consumers)
}

func TestRotationFieldsRequireBothOAuthClientFields(t *testing.T) {
	const secret = connector.CredentialPrefix + "oauth-example"
	object := connector.Object("agents-acme", "wiki", connector.Spec{
		"auth": map[string]any{
			"type": "oauth",
			"authorizationServer": map[string]any{
				"clientCredentialsSecretRef": map[string]any{"name": secret},
			},
		},
	})
	fields, consumers, err := rotationFields([]unstructured.Unstructured{*object}, secret)
	require.NoError(t, err)
	require.Equal(t, []string{"client-id", "client-secret"}, fields.Required)
	require.True(t, fields.Properties["client-id"].WriteOnly)
	require.True(t, fields.Properties["client-secret"].WriteOnly)
	require.Equal(t, []client.Consumer{{Kind: connector.Kind, Name: "wiki"}}, consumers)

	err = unstructured.SetNestedSlice(object.Object, []any{secretHeader(secret, "client-secret")}, "spec", "headersFrom")
	require.NoError(t, err)
	_, _, err = rotationFields([]unstructured.Unstructured{*object}, secret)
	require.ErrorIs(t, err, apperr.ErrConflict)
}

func secretHeader(secret, key string) map[string]any {
	return map[string]any{
		"name":      "Authorization",
		"valueFrom": map[string]any{"type": "Secret", "name": secret, "key": key},
	}
}
