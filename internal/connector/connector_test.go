package connector

import (
	"encoding/json"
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
		err := RefusePlainCredentials(tc.headers, nil)
		if !tc.refused {
			assert.NoError(t, err, "%v", tc.headers)
			continue
		}
		require.ErrorIs(t, err, apperr.ErrInvalid, "%v", tc.headers)
		for _, value := range tc.headers {
			assert.NotContains(t, err.Error(), value, "the refusal does not repeat the value")
		}
	}
	assert.NoError(t, RefusePlainCredentials(map[string]string{"X-Session-Region": "eu"}, []string{"X-Session-Region"}), "a header kept as stored is not checked")
}

func stored() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"type": "streamable-http", "url": "https://old.example.com/mcp", "timeout": int64(30),
			"headers":            map[string]any{"X-Muster-Toolset": "ops", "X-Tenant": "acme"},
			"requestMeta":        map[string]any{"AWS_REGION": "eu-west-1"},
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

// roundTrip is what a client sends back after a get: the JSON of the read
// spec.
func roundTrip(t *testing.T, spec Spec) Spec {
	t.Helper()
	raw, err := json.Marshal(spec)
	require.NoError(t, err)
	var out Spec
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// TestReplaceRoundTripsAGet: what get answers, edited and sent back as an
// update, keeps the hidden header values, the fields other tools own, and
// every field the stored spec has, those muster's Go types lack included.
func TestReplaceRoundTripsAGet(t *testing.T) {
	read := FromObject(stored())
	require.Equal(t, Hidden, read.Spec["headers"].(map[string]any)["X-Tenant"])
	sent := roundTrip(t, read.Spec)
	sent["url"] = "https://new.example.com/mcp"
	sent["headers"].(map[string]any)["X-Tenant"] = "globex"

	out, kept, err := Replace(stored(), sent)
	require.NoError(t, err)
	spec := out.Object["spec"].(map[string]any)
	assert.Equal(t, "https://new.example.com/mcp", spec["url"])
	assert.Equal(t, map[string]any{"X-Muster-Toolset": "ops", "X-Tenant": "globex"}, spec["headers"], "a hidden header keeps its stored value, a new value replaces it")
	assert.Equal(t, []string{"X-Muster-Toolset"}, kept)
	assert.Equal(t, map[string]any{"AWS_REGION": "eu-west-1"}, spec["requestMeta"])
	assert.Equal(t, map[string]any{"rule": "Ask"}, spec["approval"])
	assert.Equal(t, true, spec["suspended"])
	assert.Equal(t, "2026-11-30T10:00:00Z", spec["restartRequestedAt"])
	// The API server stores the CRD's default, so only an object read
	// without it reaches this: an envtest cannot.
	assert.Equal(t, true, spec["autoStart"], "no autoStart sent and none stored: create_connector's default")
	assert.Equal(t, "7", out.GetResourceVersion(), "the update is made against the version read")
}

func TestReplaceRefusesAChangeOfWhatOtherToolsOwn(t *testing.T) {
	resumed := stored()
	unstructured.RemoveNestedField(resumed.Object, "spec", "suspended")
	_, _, err := Replace(resumed, Spec{"type": "streamable-http", "url": "https://x.example.com", "suspended": true})
	require.ErrorIs(t, err, apperr.ErrInvalid)
	assert.Contains(t, err.Error(), "suspend_connector")

	_, _, err = Replace(stored(), Spec{"type": "streamable-http", "url": "https://x.example.com", "approval": map[string]any{"rule": "Allow"}})
	require.ErrorIs(t, err, apperr.ErrInvalid)

	_, _, err = Replace(stored(), Spec{"type": "streamable-http", "url": "https://x.example.com", "headers": map[string]any{"X-Unknown": Hidden}})
	require.ErrorIs(t, err, apperr.ErrInvalid, "a hidden value of a header the connector does not store")
}
