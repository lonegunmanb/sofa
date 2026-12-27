package runner_test

import (
	"context"
	"os"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func allocatedGPUDevices() []sandboxspec.AllocatedDevice {
	return []sandboxspec.AllocatedDevice{
		{Vendor: "nvidia", Type: "gpu", ID: "GPU-111"},
		{Vendor: "nvidia", Type: "gpu", ID: "MIG-222"},
	}
}

// TestRunnerForwardsAllocatedDevicesToEverySandboxBoundary pins slice 065's transport contract:
// the lease allocation reaches the node container spec, every session mount layout, and every
// gatekeeper spec, and it survives arg building as per-device CDI flags.
func TestRunnerForwardsAllocatedDevicesToEverySandboxBoundary(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{})
	devices := allocatedGPUDevices()
	h.request.AllocatedDevices = devices

	outcome, err := h.run(t)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	require.NotEmpty(t, h.engine.nodeContainers, "the container path must start a node container")
	spec := h.engine.nodeContainers[0]
	assert.Equal(t, devices, spec.AllocatedDevices, "ManagedContainerSpec must receive the forwarded devices")

	layout, args := nodeContainerArgs(t, spec)
	assert.Equal(t, devices, layout.AllocatedDevices, "ManagedContainerLayout must preserve the allocation")
	assert.Equal(t,
		[]string{"nvidia.com/gpu=GPU-111", "nvidia.com/gpu=MIG-222"},
		deviceFlagValues(args),
		"the node container argv must carry one CDI flag per allocated device")

	require.NotEmpty(t, h.workTurns, "at least one work turn must have run")
	require.NotEmpty(t, h.qcTurns, "at least one qc turn must have run")
	for _, turn := range append(append([]runner.SessionLaunchRequest{}, h.workTurns...), h.qcTurns...) {
		assert.Equal(t, devices, turn.MountLayout.AllocatedDevices,
			"every session mount layout must carry the allocation (phase %q)", turn.Phase)
	}

	require.NotEmpty(t, h.engine.calls, "the QC gatekeeper must have run")
	for _, gk := range h.engine.calls {
		assert.Equal(t, devices, gk.AllocatedDevices, "GatekeeperRunSpec must carry the allocation")
	}
}

// TestRunnerWithoutAllocationKeepsDevicelessBehaviour proves an omission stays nil end-to-end and
// never injects a CDI flag or a host device env overlay.
func TestRunnerWithoutAllocationKeepsDevicelessBehaviour(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{})

	outcome, err := h.run(t)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	require.NotEmpty(t, h.engine.nodeContainers)
	spec := h.engine.nodeContainers[0]
	assert.Empty(t, spec.AllocatedDevices)

	_, args := nodeContainerArgs(t, spec)
	assert.Empty(t, deviceFlagValues(args), "no allocation must never produce a CDI flag")
	assert.NotContains(t, args, "--device")

	for _, turn := range append(append([]runner.SessionLaunchRequest{}, h.workTurns...), h.qcTurns...) {
		assert.Empty(t, turn.MountLayout.AllocatedDevices)
	}
	for _, gk := range h.engine.calls {
		assert.Empty(t, gk.AllocatedDevices)
	}
}

// nodeContainerArgs renders the argv the container runtime would receive for the started node
// container. The runner never materializes the bind-mount source on the control-plane host (real
// runtimes create missing bind sources), so the test supplies it before arg building validates it.
func nodeContainerArgs(t *testing.T, spec sandboxruntime.ManagedContainerSpec) (sandboxruntime.SessionMountLayout, []string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(spec.HostWorkspaceDir, 0o755))
	layout, err := sandboxruntime.ManagedContainerLayout(spec)
	require.NoError(t, err)
	args, err := sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)
	return layout, args
}

func deviceFlagValues(args []string) []string {
	var out []string
	for i, arg := range args {
		if arg == "--device" && i+1 < len(args) {
			out = append(out, args[i+1])
		}
	}
	return out
}

// TestExecuteMergeCandidateForwardsAllocatedDevices closes the one-shot merge path: the merge
// gatekeepers run in ephemeral containers that must carry the same per-device CDI flags as the
// node container, so the lease allocation has to reach their GatekeeperRunSpec.
func TestExecuteMergeCandidateForwardsAllocatedDevices(t *testing.T) {
	ctx := context.Background()
	repoURL := "https://github.com/acme/repo.git"
	runID := "run-merge-devices"
	managedBranch := git.WorkBranchName(runID, "merge.int")

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.branchTips[managedBranch] = shaBase
	fakeGit.rebaseOutcomes = []git.RebaseOutcome{{TargetSHA: shaBase, RebasedSHA: shaRebase}}

	gkEngine := &mockSandboxEngine{}
	devices := allocatedGPUDevices()

	_, err := runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
		RunID:            runID,
		MergeNodeAddr:    "merge.int",
		Epoch:            1,
		RepoURL:          repoURL,
		BasedSource:      "main",
		CandidateBranch:  "sofa/work/" + runID + "/w",
		Gatekeepers:      []workerspec.GatekeeperConfig{{Name: "reg", Command: []string{"true"}, WorkingDir: ".", Timeout: "1m"}},
		GitAdapter:       fakeGit,
		SandboxEngine:    gkEngine,
		AllocatedDevices: devices,
	})
	require.NoError(t, err)

	require.Len(t, gkEngine.calls, 1, "the merge gatekeeper batch must run once")
	assert.Equal(t, devices, gkEngine.calls[0].AllocatedDevices,
		"merge gatekeeper containers must receive the merge lease allocation")
}

// TestExecuteMergeCandidateWithoutAllocationKeepsGatekeepersUnaltered keeps the additive
// contract: a merge without a device lease must behave byte-for-byte as before.
func TestExecuteMergeCandidateWithoutAllocationKeepsGatekeepersUnaltered(t *testing.T) {
	ctx := context.Background()
	repoURL := "https://github.com/acme/repo.git"
	runID := "run-merge-no-devices"
	managedBranch := git.WorkBranchName(runID, "merge.int")

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.branchTips[managedBranch] = shaBase
	fakeGit.rebaseOutcomes = []git.RebaseOutcome{{TargetSHA: shaBase, RebasedSHA: shaRebase}}

	gkEngine := &mockSandboxEngine{}
	_, err := runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
		RunID:           runID,
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		RepoURL:         repoURL,
		BasedSource:     "main",
		CandidateBranch: "sofa/work/" + runID + "/w",
		Gatekeepers:     []workerspec.GatekeeperConfig{{Name: "reg", Command: []string{"true"}, WorkingDir: ".", Timeout: "1m"}},
		GitAdapter:      fakeGit,
		SandboxEngine:   gkEngine,
	})
	require.NoError(t, err)

	require.Len(t, gkEngine.calls, 1)
	assert.Empty(t, gkEngine.calls[0].AllocatedDevices)
}
