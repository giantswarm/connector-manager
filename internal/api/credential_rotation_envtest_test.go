package api

import (
	"context"
	"testing"

	"github.com/giantswarm/credential-api/client"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/service"
)

func testConnectorCredentialRotation(t *testing.T, h *harness) {
	t.Helper()
	const name = connector.CredentialPrefix + "wiki-fixture"
	secrets := h.typed.CoreV1().Secrets(orgNS)
	_, err := secrets.Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: orgNS},
		StringData: map[string]string{"token": "synthetic initial value"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	for _, connectorName := range []string{"wiki", "wiki-search"} {
		spec := plainSpec()
		spec["headersFrom"] = []any{map[string]any{
			"name":      "Authorization",
			"valueFrom": map[string]any{"type": "Secret", "name": name, "key": "token"},
		}}
		h.apply(connector.GVR, orgNS, map[string]any{
			"metadata": map[string]any{"name": connectorName},
			"spec":     spec,
		})
	}

	stub := &rotationCredentialAPI{client: h.clients.users["orgadmin"].Clientset}
	h.svc.WithCredentials(service.CredentialConfig{API: stub})
	t.Cleanup(func() { h.svc.WithCredentials(service.CredentialConfig{}) })

	list, refused := h.tool("orgeditor", ToolListConnectors, map[string]any{"organization": acme})
	require.False(t, refused, list)
	require.Contains(t, list, `"credentialReferences"`)
	require.Contains(t, list, name)
	require.NotContains(t, list, "synthetic initial value")
	_, err = h.clients.users["orgeditor"].Clientset.CoreV1().Secrets(orgNS).Get(t.Context(), name, metav1.GetOptions{})
	require.True(t, apierrors.IsForbidden(err))

	args := map[string]any{"organization": acme, "name": name, "requestId": "wiki-rotation-fixture"}
	result, refused := h.tool("orgeditor", ToolReplaceCredential, args)
	require.True(t, refused, result)
	require.Contains(t, result, "forbidden")
	require.Empty(t, stub.request.Name)

	result, refused = h.tool("orgadmin", ToolReplaceCredential, args)
	require.False(t, refused, result)
	require.Contains(t, result, name)
	require.NotContains(t, result, "synthetic replacement value")
	require.Equal(t, client.VerbUpdate, stub.request.Verb)
	require.Equal(t, []client.Consumer{{Kind: connector.Kind, Name: "wiki"}, {Kind: connector.Kind, Name: "wiki-search"}}, stub.request.Consumers)
	require.Equal(t, []string{"token"}, stub.request.Fields.Required)

	stored, err := secrets.Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, string(stored.Data["token"]) == "synthetic replacement value")
}

type rotationCredentialAPI struct {
	client  kubernetes.Interface
	request client.Request
}

func (stub *rotationCredentialAPI) Open(ctx context.Context, request client.Request) (client.Status, error) {
	stub.request = request
	_, err := stub.client.CoreV1().Secrets(request.Namespace).Update(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: request.Name, Namespace: request.Namespace},
		StringData: map[string]string{"token": "synthetic replacement value"},
	}, metav1.UpdateOptions{})
	if err != nil {
		return client.Status{}, err
	}
	return client.Status{
		Name:       request.Name,
		Conditions: []client.Condition{{Type: client.ConditionComplete, Status: client.ConditionTrue}},
	}, nil
}

func (*rotationCredentialAPI) Status(context.Context, string) (client.Status, error) {
	return client.Status{}, nil
}
