package sofahooks

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVerifySofaRunHooksPreserveRunActorDefaultSeam verifies that sofa's production RunHooks
// leaves RunActor's built-in domain callback, output projection, and cleanup path in control.
func TestVerifySofaRunHooksPreserveRunActorDefaultSeam(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	hooks := SofaRunHooks{}

	decision, err := hooks.DispatchDomainNode(ctx, run.DomainNodeRequest{
		RunID: "run-conformance", NodeAddr: "worker.conformance", Kind: "worker",
	})
	require.NoError(t, err)
	assert.False(t, decision.Handled)

	callback, err := hooks.HandleDomainCallback(ctx, run.DomainCallbackRequest{
		RunID: "run-conformance", NodeAddr: "worker.conformance", Kind: "worker", Status: "succeeded",
	})
	require.NoError(t, err)
	assert.False(t, callback.Handled)

	outputs, err := hooks.BuildNodeOutputValue(ctx, run.NodeOutputValueRequest{
		NodeAddr: "worker.conformance", Kind: "worker",
	})
	require.NoError(t, err)
	assert.False(t, outputs.Handled)
	assert.Empty(t, outputs.Values)

	expansion, err := hooks.EvalDynamicExpansion(ctx, run.DynamicExpansionRequest{})
	require.NoError(t, err)
	assert.Empty(t, expansion.Items)

	afterConfig, err := hooks.EvalAfterConfig(ctx, run.AfterConfigRequest{Kind: "after_step"})
	require.NoError(t, err)
	assert.Nil(t, afterConfig.Config)
	assert.Empty(t, afterConfig.Tolerations)

	targets := []git.BranchTarget{{RepoURL: "https://example.test/repo.git", Branch: "work/run-conformance/worker"}}
	cleanup, err := hooks.CleanupRunResources(ctx, run.CleanupRunResourcesRequest{
		RunID: "run-conformance", DeletedTargets: targets,
	})
	require.NoError(t, err)
	assert.Equal(t, targets, cleanup.DeletedTargets)

	assert.NotNil(t, hooks.NewGitAdapter())
}
