package sofahooks

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue212HooksKeepFailedNodeResumeOnActorControlPath(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	hooks := SofaRunHooks{}

	decision, err := hooks.DispatchDomainNode(ctx, run.DomainNodeRequest{
		RunID: "run-212-hooks", NodeAddr: "worker.w1", Kind: "worker",
	})
	require.NoError(t, err)
	assert.False(t, decision.Handled)

	callback, err := hooks.HandleDomainCallback(ctx, run.DomainCallbackRequest{
		RunID: "run-212-hooks", NodeAddr: "worker.w1", Kind: "worker", Status: "failed",
	})
	require.NoError(t, err)
	assert.False(t, callback.Handled)
}
