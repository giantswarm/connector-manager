package connector

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/connector-manager/internal/apperr"
)

func TestRefusePlainCredentials(t *testing.T) {
	for _, tc := range []struct {
		headers map[string]string
		refused bool
	}{
		{headers: map[string]string{"X-Muster-Toolset": "ops"}},
		{headers: map[string]string{"Accept-Language": "en"}},
		{headers: map[string]string{"Authorization": "v4lue-1"}, refused: true},
		{headers: map[string]string{"X-Api-Key": "v4lue-2"}, refused: true},
		{headers: map[string]string{"X-Auth-Token": "v4lue-3"}, refused: true},
		{headers: map[string]string{"Private-Token": "v4lue-4"}, refused: true},
		{headers: map[string]string{"Cookie": "v4lue-5"}, refused: true},
		{headers: map[string]string{"X-Forward": "Bearer v4lue-6"}, refused: true},
		{headers: map[string]string{"X-Forward": "basic v4lue-7"}, refused: true},
	} {
		err := RefusePlainCredentials(&Spec{Headers: tc.headers})
		if !tc.refused {
			assert.NoError(t, err, "%v", tc.headers)
			continue
		}
		require.ErrorIs(t, err, apperr.ErrInvalid, "%v", tc.headers)
		for _, value := range tc.headers {
			assert.NotContains(t, err.Error(), value, "the refusal does not repeat the value")
		}
	}
}

func TestDecodeSpecRefusesWhatTheseToolsDoNotWrite(t *testing.T) {
	_, err := DecodeSpec([]byte(`{"type":"sse","url":"https://x.example.com","approval":{"rule":"Allow"}}`))
	require.ErrorIs(t, err, apperr.ErrInvalid)
	assert.Contains(t, err.Error(), "spec.approval")
	_, err = DecodeSpec([]byte(`{"type":"sse","url":"https://x.example.com","urll":"typo"}`))
	require.ErrorIs(t, err, apperr.ErrInvalid, "an unknown field is a mistake, not dropped")
}

func stored() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"type": "streamable-http", "url": "https://old.example.com/mcp",
			"headers":            map[string]any{"X-Muster-Toolset": "ops", "X-Tenant": "acme"},
			"approval":           map[string]any{"rule": "Ask"},
			"suspended":          true,
			"restartRequestedAt": "2026-11-30T10:00:00Z",
		},
	}}
	obj.SetGroupVersionKind(GVK)
	obj.SetNamespace("agent-platform")
	obj.SetName("ops")
	obj.SetResourceVersion("7")
	return obj
}

// TestReplaceRoundTripsAGet: what get answers, edited and sent back as an
// update, keeps the hidden header values and the fields other tools own.
func TestReplaceRoundTripsAGet(t *testing.T) {
	read, err := FromObject(stored())
	require.NoError(t, err)
	require.Equal(t, Hidden, read.Spec.Headers["X-Tenant"])
	read.Spec.URL = "https://new.example.com/mcp"
	read.Spec.Headers["X-Tenant"] = "globex"

	out, err := Replace(stored(), &read.Spec)
	require.NoError(t, err)
	spec := out.Object["spec"].(map[string]any)
	assert.Equal(t, "https://new.example.com/mcp", spec["url"])
	assert.Equal(t, map[string]any{"X-Muster-Toolset": "ops", "X-Tenant": "globex"}, spec["headers"], "a hidden header keeps its stored value, a new value replaces it")
	assert.Equal(t, map[string]any{"rule": "Ask"}, spec["approval"])
	assert.Equal(t, true, spec["suspended"])
	assert.Equal(t, "2026-11-30T10:00:00Z", spec["restartRequestedAt"])
	assert.Equal(t, "7", out.GetResourceVersion(), "the update is made against the version read")
}

func TestReplaceRefusesAChangeOfWhatOtherToolsOwn(t *testing.T) {
	spec, err := DecodeSpec([]byte(`{"type":"streamable-http","url":"https://old.example.com/mcp","suspended":false}`))
	require.NoError(t, err)
	_, err = Replace(stored(), spec)
	require.NoError(t, err, "false is the zero value, sent as nothing: suspended stays")

	resumed := stored()
	unstructured.RemoveNestedField(resumed.Object, "spec", "suspended")
	spec.Suspended = true
	_, err = Replace(resumed, spec)
	require.ErrorIs(t, err, apperr.ErrInvalid)
	assert.Contains(t, err.Error(), "suspend_connector")

	spec, err = DecodeSpec([]byte(`{"type":"streamable-http","url":"https://x.example.com","headers":{"X-Unknown":"(hidden)"}}`))
	require.NoError(t, err)
	_, err = Replace(stored(), spec)
	require.ErrorIs(t, err, apperr.ErrInvalid, "a hidden value of a header the connector does not store")
}
