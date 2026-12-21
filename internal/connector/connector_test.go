package connector

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"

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
			"type": "streamable-http", "url": "https://old.example.com/mcp", "timeout": int64(30), "description": "Ops tools",
			"headers":            map[string]any{"X-Muster-Toolset": "ops", "X-Tenant": "acme"},
			"headersFrom":        []any{map[string]any{"name": "X-Api-Key", "valueFrom": map[string]any{"type": "Secret", "name": "ops-key", "key": "token"}}},
			"auth":               map[string]any{"type": "oauth", "authorizationServer": map[string]any{"issuer": "https://auth.example.com"}},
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

// TestMergeRoundTripsAGet: what get answers, edited and sent back as an
// update, keeps the hidden header values, the fields other tools own, and
// every field the stored spec has, those muster's Go types lack included.
func TestMergeRoundTripsAGet(t *testing.T) {
	read := FromObject(stored())
	require.Equal(t, Hidden, read.Spec["headers"].(map[string]any)["X-Tenant"])
	sent := roundTrip(t, read.Spec)
	sent["url"] = "https://new.example.com/mcp"
	sent["headers"].(map[string]any)["X-Tenant"] = "globex"

	out, kept, err := Merge(stored(), sent)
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

func TestMergeRefusesAChangeOfWhatOtherToolsOwn(t *testing.T) {
	resumed := stored()
	unstructured.RemoveNestedField(resumed.Object, "spec", "suspended")
	_, _, err := Merge(resumed, Spec{"type": "streamable-http", "url": "https://x.example.com", "suspended": true})
	require.ErrorIs(t, err, apperr.ErrInvalid)
	assert.Contains(t, err.Error(), "suspend_connector")

	_, _, err = Merge(stored(), Spec{"type": "streamable-http", "url": "https://x.example.com", "approval": map[string]any{"rule": "Allow"}})
	require.ErrorIs(t, err, apperr.ErrInvalid)

	_, _, err = Merge(stored(), Spec{"type": "streamable-http", "url": "https://x.example.com", "headers": map[string]any{"X-Unknown": Hidden}})
	require.ErrorIs(t, err, apperr.ErrInvalid, "a hidden value of a header the connector does not store")

	for _, field := range []string{"approval", "suspended", "restartRequestedAt"} {
		_, _, err = Merge(stored(), Spec{field: nil})
		require.ErrorIs(t, err, apperr.ErrInvalid, "null does not remove %s", field)
		assert.Contains(t, err.Error(), ownedElsewhere[field])
	}
}

// TestMergeChangesOnlyTheFieldsSent: a field the update leaves out keeps its
// stored value, a field sent replaces the whole value, and "", [], {} and
// null remove it.
func TestMergeChangesOnlyTheFieldsSent(t *testing.T) {
	allHeaders := []string{"X-Muster-Toolset", "X-Tenant"}
	for _, row := range []struct {
		name string
		sent Spec
		// change makes the expected spec from the stored one.
		change func(spec map[string]any)
		kept   []string
	}{
		{
			name: "a field left out keeps its stored value", sent: Spec{"url": "https://new.example.com/mcp"},
			change: func(spec map[string]any) { spec["url"] = "https://new.example.com/mcp" }, kept: allHeaders,
		},
		{
			name: "an object sent replaces the whole value", sent: Spec{"auth": map[string]any{"type": "none"}},
			change: func(spec map[string]any) { spec["auth"] = map[string]any{"type": "none"} }, kept: allHeaders,
		},
		{
			name: "headers sent replace the whole map", sent: Spec{"headers": map[string]any{"X-Tenant": Hidden, "X-Region": "eu"}},
			change: func(spec map[string]any) { spec["headers"] = map[string]any{"X-Tenant": "acme", "X-Region": "eu"} }, kept: []string{"X-Tenant"},
		},
		{
			name: "a list sent replaces the whole value", sent: Spec{"headersFrom": []any{map[string]any{"name": "X-Other", "valueFrom": map[string]any{"type": "Secret", "name": "other", "key": "k"}}}},
			change: func(spec map[string]any) {
				spec["headersFrom"] = []any{map[string]any{"name": "X-Other", "valueFrom": map[string]any{"type": "Secret", "name": "other", "key": "k"}}}
			},
			kept: allHeaders,
		},
		{
			name: `"" clears a text field`, sent: Spec{"description": ""},
			change: func(spec map[string]any) { delete(spec, "description") }, kept: allHeaders,
		},
		{
			name: "[] clears a list", sent: Spec{"headersFrom": []any{}},
			change: func(spec map[string]any) { delete(spec, "headersFrom") }, kept: allHeaders,
		},
		{
			name: "{} clears an object", sent: Spec{"requestMeta": map[string]any{}, "headers": map[string]any{}},
			change: func(spec map[string]any) { delete(spec, "requestMeta"); delete(spec, "headers") },
		},
		{
			name: "null removes a field", sent: Spec{"timeout": nil, "auth": nil},
			change: func(spec map[string]any) { delete(spec, "timeout"); delete(spec, "auth") }, kept: allHeaders,
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			out, kept, err := Merge(stored(), roundTrip(t, row.sent))
			require.NoError(t, err)
			want := stored().Object["spec"].(map[string]any)
			want["autoStart"] = true
			row.change(want)
			assert.Equal(t, roundTrip(t, want), roundTrip(t, out.Object["spec"].(map[string]any)))
			assert.ElementsMatch(t, row.kept, kept, "the headers whose stored values stay")
		})
	}
}

func TestFromObjectReadsDisplayNameAndTags(t *testing.T) {
	obj := Object("agent-platform", "docs", Spec{"url": "https://docs.example.com/mcp"})
	obj.SetAnnotations(map[string]string{toolkitk8s.DisplayNameAnnotation: "Docs", toolkitk8s.TagsAnnotation: "docs,Product,docs"})
	c := FromObject(obj)
	assert.Equal(t, "Docs", c.DisplayName)
	assert.Equal(t, []string{"docs", "product"}, c.Tags)
}

func TestETagChangesWithDisplayNameAndTags(t *testing.T) {
	obj := Object("agent-platform", "docs", Spec{})
	untitled := ETag(obj)
	require.NoError(t, Metadata{DisplayName: new("Docs")}.Apply(obj))
	titled := ETag(obj)
	assert.NotEqual(t, untitled, titled)
	require.NoError(t, Metadata{Tags: &[]string{"docs"}}.Apply(obj))
	assert.NotEqual(t, titled, ETag(obj))
}

func TestETagIgnoresAnnotationSpellingPeopleDoNotSee(t *testing.T) {
	obj := Object("agent-platform", "docs", Spec{})
	obj.SetAnnotations(map[string]string{toolkitk8s.DisplayNameAnnotation: "Docs", toolkitk8s.TagsAnnotation: "docs,ops"})
	read := ETag(obj)
	obj.SetAnnotations(map[string]string{toolkitk8s.DisplayNameAnnotation: " Docs ", toolkitk8s.TagsAnnotation: "docs, Ops", "unrelated": "x"})
	assert.Equal(t, read, ETag(obj))
}

func TestETagOfAConnectorWithoutDisplayNameOrTagsIsToolkitsPlainETag(t *testing.T) {
	obj := Object("agent-platform", "docs", Spec{})
	obj.SetUID("uid-1")
	assert.Equal(t, toolkitk8s.ETag(obj), ETag(obj))
}

func TestMetadataApply(t *testing.T) {
	obj := Object("agent-platform", "docs", Spec{})
	require.NoError(t, Metadata{DisplayName: new(" Docs "), Tags: &[]string{"docs"}}.Apply(obj))
	assert.Equal(t, map[string]string{toolkitk8s.DisplayNameAnnotation: "Docs", toolkitk8s.TagsAnnotation: "docs"}, obj.GetAnnotations())

	require.NoError(t, Metadata{}.Apply(obj))
	assert.Equal(t, map[string]string{toolkitk8s.DisplayNameAnnotation: "Docs", toolkitk8s.TagsAnnotation: "docs"}, obj.GetAnnotations(), "nil fields keep")

	err := Metadata{DisplayName: new("Other"), Tags: &[]string{"Docs"}}.Apply(obj)
	require.ErrorIs(t, err, apperr.ErrInvalid)
	require.ErrorIs(t, err, toolkitk8s.ErrInvalidTags)
	assert.Equal(t, "Docs", toolkitk8s.DisplayName(obj), "a refusal changes nothing")

	require.NoError(t, Metadata{DisplayName: new(""), Tags: &[]string{}}.Apply(obj))
	assert.Empty(t, obj.GetAnnotations())
}

func TestMetadataIsZero(t *testing.T) {
	assert.True(t, Metadata{}.IsZero())
	assert.False(t, Metadata{DisplayName: new("")}.IsZero())
	assert.False(t, Metadata{Tags: &[]string{}}.IsZero())
}
