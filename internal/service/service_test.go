package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"

	"github.com/giantswarm/connector-manager/internal/apperr"
	"github.com/giantswarm/connector-manager/internal/connector"
	"github.com/giantswarm/connector-manager/internal/idtoken"
	"github.com/giantswarm/connector-manager/internal/kube"
)

// TestAnOldMCPServerCRDFailsAnApprovalWriteSayingWhy: an installation whose
// muster CRD predates tool approval fails a write of approval settings with
// the reason, whether the API server refuses the field (strict field
// validation) or drops it.
func TestAnOldMCPServerCRDFailsAnApprovalWriteSayingWhy(t *testing.T) {
	refused := kubeError(t.Context(), apierrors.NewBadRequest(`strict decoding error: unknown field "spec.approval"`), "create connector agent-platform/docs")
	require.True(t, errors.Is(refused, apperr.ErrInvalid), refused)
	assert.Contains(t, refused.Error(), "does not know spec.approval (muster before tool approval); muster must be upgraded first")

	approval := &musterv1alpha1.MCPServerApproval{Rule: "Ask"}
	w := Write{Namespace: "agent-platform", Name: "docs", Mode: ModeApply}
	require.NoError(t, approvalStored(w, map[string]any{"url": "https://docs.example.com/mcp", "approval": map[string]any{"rule": "Ask"}}, approval))
	for _, dryRun := range []bool{false, true} {
		w.DryRun = dryRun
		dropped := approvalStored(w, map[string]any{"url": "https://docs.example.com/mcp"}, approval)
		require.True(t, errors.Is(dropped, apperr.ErrUnsupported), dropped)
		assert.Contains(t, dropped.Error(), "does not keep spec.approval (muster before tool approval)")
	}
}

// reviewClients are a caller's clients on a fake API server whose
// self-subject access reviews answer by verb with review.
type reviewClients struct{ clients *kube.Clients }

func (r reviewClients) Own() *kube.Clients { return r.clients }

func (r reviewClients) Caller(context.Context) (*kube.Clients, error) { return r.clients, nil }

func newReviewClients(review func(verb string) (authorizationv1.SubjectAccessReviewStatus, error), objects ...runtime.Object) reviewClients {
	typed := kubefake.NewClientset()
	typed.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		asked := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		status, err := review(asked.Spec.ResourceAttributes.Verb)
		asked.Status = status
		return true, asked, err
	})
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{connector.GVR: "MCPServerList"}, objects...)
	return reviewClients{clients: &kube.Clients{Clientset: typed, Dynamic: dyn}}
}

// permissionsOf decodes an answer as a client does: its permissions member
// (a list's own, or a connector's), and those of the connectors of a list.
func permissionsOf(t *testing.T, answer any) (permissions map[string]any, connectors []map[string]any) {
	t.Helper()
	raw, err := json.Marshal(answer)
	require.NoError(t, err)
	var decoded struct {
		Permissions map[string]any
		Connectors  []struct{ Permissions map[string]any }
	}
	require.NoError(t, json.Unmarshal(raw, &decoded), string(raw))
	for _, c := range decoded.Connectors {
		connectors = append(connectors, c.Permissions)
	}
	return decoded.Permissions, connectors
}

// TestAFailedAccessReviewLeavesItsPermissionOut: a permission whose review
// failed, an error of the API server or an evaluation error beside no
// decision, is left out of get and list, not known; a denied one is false.
// A refused token fails the call.
func TestAFailedAccessReviewLeavesItsPermissionOut(t *testing.T) {
	docs := connector.Object("agent-platform", "docs", connector.Spec{"type": "streamable-http", "url": "https://docs.example.com/mcp"})
	svc := New(newReviewClients(func(verb string) (authorizationv1.SubjectAccessReviewStatus, error) {
		switch verb {
		case "update":
			return authorizationv1.SubjectAccessReviewStatus{Allowed: false}, nil
		case "delete":
			return authorizationv1.SubjectAccessReviewStatus{}, apierrors.NewInternalError(errors.New("etcd unavailable"))
		case "create":
			return authorizationv1.SubjectAccessReviewStatus{EvaluationError: "authorization webhook timed out"}, nil
		}
		return authorizationv1.SubjectAccessReviewStatus{Allowed: true}, nil
	}, docs), Config{MusterNamespace: "agent-platform"}, nil)

	listing, err := svc.List(t.Context(), organization.Owner{})
	require.NoError(t, err)
	list, listed := permissionsOf(t, listing)
	assert.Equal(t, map[string]any{}, list, "createConnectors is not known")
	assert.Equal(t, []map[string]any{{"updateConnector": false}}, listed, "deleteConnector is not known")

	got, err := svc.Get(t.Context(), organization.Owner{}, "docs")
	require.NoError(t, err)
	shown, _ := permissionsOf(t, got)
	assert.Equal(t, map[string]any{"updateConnector": false}, shown, "deleteConnector is not known")

	refused := New(newReviewClients(func(verb string) (authorizationv1.SubjectAccessReviewStatus, error) {
		if verb == "delete" {
			return authorizationv1.SubjectAccessReviewStatus{}, apierrors.NewUnauthorized("token expired")
		}
		return authorizationv1.SubjectAccessReviewStatus{Allowed: true}, nil
	}, docs), Config{MusterNamespace: "agent-platform"}, nil)
	asCaller := idtoken.ContextWith(t.Context(), "id-token")
	_, err = refused.List(asCaller, organization.Owner{})
	assert.True(t, errors.Is(err, apperr.ErrInvalidToken), err)
	_, err = refused.Get(asCaller, organization.Owner{}, "docs")
	assert.True(t, errors.Is(err, apperr.ErrInvalidToken), err)
}

// TestARefusedTokenIsTheCallersOnlyWhenTheCallCarriesIt: a caller renews
// their token on ErrInvalidToken, which cannot fix connector-manager's own.
func TestARefusedTokenIsTheCallersOnlyWhenTheCallCarriesIt(t *testing.T) {
	refused := apierrors.NewUnauthorized("token expired")
	require.ErrorIs(t, kubeError(idtoken.ContextWith(t.Context(), "id-token"), refused, "list connectors"), apperr.ErrInvalidToken)
	own := kubeError(t.Context(), refused, "list connectors")
	require.ErrorIs(t, own, apperr.ErrUnavailable)
	require.NotErrorIs(t, own, apperr.ErrInvalidToken)
}
