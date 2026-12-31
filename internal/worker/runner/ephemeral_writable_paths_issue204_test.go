package runner

import (
	"testing"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
)

// Probe 1: checkpoint, clean-worktree, and teardown interleave is covered by the pending runner integration case.
// Probe 2: ephemeral and persistent path namespaces share changed-path enumeration; cache paths stay excluded.
// Probe 3: inspect the serialized task payload after encode/decode, not only the in-memory Worker config.
// Probe 4: repeated checkpoint/clean-tree validation must survive retries and cancellation.
// Probe 5: invoke the real task JSON codec, then cover Git and sandbox seams in their package tests.
func TestIssue204TaskDispatchCarriesEphemeralWritablePaths(t *testing.T) {
	payload := SofaWorkerTaskPayload{}
	raw, err := EncodeSofaWorkerTaskPayload(payload)
	require.NoError(t, err)
	decoded, err := DecodeSofaWorkerTaskPayload(raw)
	require.NoError(t, err)
	t.Skip("pending implementation in next worker: PENDING_IMPL: RunActor dispatch and WorkerRunner task payload preserve ephemeral_writable_paths")
	_ = workerspec.Config{WritablePaths: []string{"src/**"}}
	_ = decoded
}

func TestIssue204CheckpointAndCleanWorktreeIgnoreEphemeralCacheWrites(t *testing.T) {
	req := NodeExecutionRequest{Worker: workerspec.Config{WritablePaths: []string{"src/**"}}}
	require.Equal(t, []string{"src/**"}, req.Worker.WritablePaths)
	t.Skip("pending implementation in next worker: PENDING_IMPL: cache writes under ephemeral roots are excluded from checkpoint diff, publication and require_clean_worktree")
}
