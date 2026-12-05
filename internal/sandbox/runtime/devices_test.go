package runtime_test

import (
	"os"
	"os/exec"
	"testing"

	"github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNormalizeAllocatedDevicesAcceptsGrantedIDs pins the shape the scheduler's assignments are
// normalized to: trimmed, order-preserving, and untouched otherwise.
func TestNormalizeAllocatedDevicesAcceptsGrantedIDs(t *testing.T) {
	t.Parallel()

	got, err := runtime.NormalizeAllocatedDevices([]string{" GPU-111 ", "MIG-222", "GPU-333"})
	require.NoError(t, err)
	assert.Equal(t, []string{"GPU-111", "MIG-222", "GPU-333"}, got,
		"the granted IDs must keep their allocation order so the runtime assignment matches the ledger")

	none, err := runtime.NormalizeAllocatedDevices(nil)
	require.NoError(t, err)
	assert.Nil(t, none)
}

// TestNormalizeAllocatedDevicesRejectsInvalidAssignments pins the 065 §3.1 charset contract: an
// unvalidated ID is spliced into container arguments and environment values, so blank, malformed,
// and duplicated IDs are rejected before they can reach either.
func TestNormalizeAllocatedDevicesRejectsInvalidAssignments(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		ids  []string
		want string
	}{
		{name: "blank", ids: []string{"GPU-111", "   "}, want: "blank"},
		{name: "argument injection", ids: []string{"GPU-111 --privileged"}, want: "charset"},
		{name: "shell metacharacters", ids: []string{"GPU-1;rm -rf /"}, want: "charset"},
		{name: "path separator", ids: []string{"nvidia/gpu/0"}, want: "charset"},
		{name: "duplicate", ids: []string{"GPU-111", "GPU-111"}, want: "more than once"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := runtime.NormalizeAllocatedDevices(tc.ids)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestHostDeviceVisibilityEnvPinsAssignment pins 065 §3.2: an assigned lease exposes exactly the
// granted NVIDIA device IDs, and a lease with no assignment masks every physical GPU.
func TestHostDeviceVisibilityEnvPinsAssignment(t *testing.T) {
	t.Parallel()

	assigned, err := runtime.HostDeviceVisibilityEnv([]string{"GPU-111", "MIG-222"})
	require.NoError(t, err)
	assert.Equal(t, []string{"CUDA_VISIBLE_DEVICES=GPU-111,MIG-222"}, assigned,
		"a host workload must see exactly its granted devices, in allocation order")

	masked, err := runtime.HostDeviceVisibilityEnv(nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"CUDA_VISIBLE_DEVICES=", "NVIDIA_VISIBLE_DEVICES=none"}, masked,
		"a CPU-only host workload must see no accelerator at all")

	_, err = runtime.HostDeviceVisibilityEnv([]string{"GPU-111", "GPU-111"})
	require.Error(t, err, "an invalid assignment must fail instead of being written into the environment")
}

// TestApplyHostDeviceVisibilityOverridesInheritedValue pins the leak this closes: a node shell that
// already exports the full device set must not hand it to a lease that was granted one GPU.
func TestApplyHostDeviceVisibilityOverridesInheritedValue(t *testing.T) {
	t.Parallel()

	inherited := []string{
		"PATH=/usr/bin",
		"CUDA_VISIBLE_DEVICES=0,1,2,3",
		"cuda_visible_devices=0,1,2,3",
		"NVIDIA_VISIBLE_DEVICES=all",
	}

	assigned, err := runtime.ApplyHostDeviceVisibility(inherited, []string{"GPU-111"})
	require.NoError(t, err)
	assert.Equal(t, []string{"PATH=/usr/bin", "NVIDIA_VISIBLE_DEVICES=all", "CUDA_VISIBLE_DEVICES=GPU-111"}, assigned,
		"the assignment must replace every inherited CUDA_VISIBLE_DEVICES entry")

	masked, err := runtime.ApplyHostDeviceVisibility(inherited, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"PATH=/usr/bin", "CUDA_VISIBLE_DEVICES=", "NVIDIA_VISIBLE_DEVICES=none"}, masked,
		"an unassigned lease must mask the inherited devices")

	// The pins use the host environment's last-wins semantics, so re-applying them is stable.
	reapplied, err := runtime.ApplyHostDeviceVisibility(masked, nil)
	require.NoError(t, err)
	assert.Equal(t, masked, reapplied)

	_, err = runtime.ApplyHostDeviceVisibility(inherited, []string{"GPU-111; id"})
	require.Error(t, err, "an invalid assignment must reject the launch, not degrade the pins")
}

// TestHostDeviceVisibilityInSubprocessEnvironment proves the pinned values are what a host
// subprocess actually observes, not just what the helper returns for a slice literal.
func TestHostDeviceVisibilityInSubprocessEnvironment(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	env, err := runtime.ApplyHostDeviceVisibility(
		[]string{"PATH=" + os.Getenv("PATH"), "CUDA_VISIBLE_DEVICES=0,1,2,3", "NVIDIA_VISIBLE_DEVICES=all"},
		[]string{"GPU-111", "MIG-222"},
	)
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), "sh", "-c", `printf '%s|%s' "$CUDA_VISIBLE_DEVICES" "$NVIDIA_VISIBLE_DEVICES"`)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err)
	assert.Equal(t, "GPU-111,MIG-222|all", string(out),
		"the subprocess must see only the granted devices, never the inherited 0,1,2,3")

	masked, err := runtime.ApplyHostDeviceVisibility([]string{"PATH=" + os.Getenv("PATH"), "CUDA_VISIBLE_DEVICES=0,1,2,3"}, nil)
	require.NoError(t, err)
	cmd = exec.CommandContext(t.Context(), "sh", "-c", `printf '%s|%s' "${CUDA_VISIBLE_DEVICES-<unset>}" "${NVIDIA_VISIBLE_DEVICES-<unset>}"`)
	cmd.Env = masked
	out, err = cmd.CombinedOutput()
	require.NoError(t, err)
	assert.Equal(t, "|none", string(out), "a CPU-only host workload must observe no GPU")
}
