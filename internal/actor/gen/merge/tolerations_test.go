package merge_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Slice 146 regression: candidate tolerations must reach the nib task resource
// request exactly once, with no direct ProcessRegistry claim in MergeActor.
func TestGeneratedMergeActor_TaskSpecCarriesCandidateTolerations(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	rig.client.getFn = rig.pendingGetFn()
	rig.enqueue("worker.w1", "merge-zone")

	require.Len(t, rig.client.submitted, 1)
	assert.Equal(t, []string{"merge-zone"}, rig.client.submitted[0].Resources.Tolerations)
	assert.Equal(t, "sofa.merge.v1", rig.client.submitted[0].Executor)
}
