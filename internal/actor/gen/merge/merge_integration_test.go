//go:build integration

package merge_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/model"
)

// TestGeneratedMergeActor_TaskBackedLocalBlobIntegration exercises the full
// submit -> poll -> pin -> adopt -> ACK path against a real LocalStore. The
// nib/client boundary is faked only so the test remains runnable without an
// external nib daemon.
func TestGeneratedMergeActor_TaskBackedLocalBlobIntegration(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	refs := []model.ArtifactRef{{Name: "merged", BlobKey: "artifacts/merged.patch"}}
	rig.client.getFn = rig.terminalGetFn("succeeded", refs)
	rig.enqueue("worker.a")
	require.Equal(t, 1, rig.client.counts("submit"))
	require.Equal(t, 1, rig.client.counts("ack"))
	assert.Equal(t, uint64(2), rig.envelope().Domain.LatestEpoch)
	assert.Equal(t, testSHA2, rig.envelope().Domain.LatestTargetSHA)
}
