package service

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"

	"github.com/giantswarm/connector-manager/internal/apperr"
)

// TestAnOldMCPServerCRDFailsAnApprovalWriteSayingWhy: an installation whose
// muster CRD predates tool approval fails a write of approval settings with
// the reason, whether the API server refuses the field (strict field
// validation) or drops it.
func TestAnOldMCPServerCRDFailsAnApprovalWriteSayingWhy(t *testing.T) {
	refused := kubeError(apierrors.NewBadRequest(`strict decoding error: unknown field "spec.approval"`), "create connector agent-platform/docs")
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
