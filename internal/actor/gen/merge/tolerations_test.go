package merge_test

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Slice 146: a merge candidate carries its streamed tolerations into the registry claim and tags
// the claim as merge work.
func TestGeneratedMergeActor_ClaimCarriesCandidateTolerations(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rig := newMergeTestRig(t, 4, nil)

	req := enqueueReq("worker.w1", "sofa/work/run-1/w1")
	req.Tolerations = []string{"merge-zone"}
	_, err := rig.actor.EnqueueCandidate(ctx, req)
	require.NoError(t, err)

	claims := rig.slots.claims
	require.Len(t, claims, 1)
	assert.Equal(t, []string{"merge-zone"}, claims[0].Tolerations)
	assert.Equal(t, registry.TaskKindMerge, claims[0].TaskKind)
}
