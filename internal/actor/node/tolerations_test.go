package node_test

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/registry"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Slice 146: a worker node forwards its declared tolerations to the registry funnel and tags the
// claim as worker work so the taint rejection funnel can attribute the miss.
func TestNodeActor_ClaimSlotCarriesWorkerTolerationsAndTaskKind(t *testing.T) {
	t.Parallel()

	runID := "run-taint-claim"
	nodeAddr := "worker.build"
	rig := newTestRig(t, runID, nodeAddr)

	req := baseStartReq(runID, nodeAddr)
	req.Worker = workerPlan(t, workerspec.Config{Tolerations: []string{"zone:canary", "gpu"}})
	_, err := rig.actor.StartOrResume(context.Background(), req)
	require.NoError(t, err)

	require.Len(t, rig.slots.claimCalls, 1)
	claim := rig.slots.claimCalls[0]
	assert.Equal(t, []string{"zone:canary", "gpu"}, claim.Tolerations)
	assert.Equal(t, registry.TaskKindWorker, claim.TaskKind)
}
