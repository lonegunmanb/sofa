package runtime_test

import (
	"strings"
	"testing"

	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func deviceLayout(ws string) sandboxruntime.SessionMountLayout {
	return sandboxruntime.SessionMountLayout{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		HostOS:           "linux",
		ContainerName:    "sofa-worker-1",
		Detached:         true,
		WorkingDir:       ".",
		HostWorkspaceDir: ws,
	}
}

// collectDeviceFlags returns every value following a --device flag, in argv order.
// collectDeviceFlags returns only the CDI device flags, so the fixed --device /dev/fuse entry of
// the unprivileged nesting branch does not pollute allocation assertions.
func collectDeviceFlags(args []string) []string {
	var out []string
	for i, arg := range args {
		if arg == "--device" && i+1 < len(args) && strings.HasPrefix(args[i+1], "nvidia.com/gpu=") {
			out = append(out, args[i+1])
		}
	}
	return out
}

func indexOfArg(args []string, want string) int {
	for i, arg := range args {
		if arg == want {
			return i
		}
	}
	return -1
}

// TestBuildRunArgsEmitsOneCDIFlagPerAllocatedDevice pins the per-device isolation contract: one
// --device nvidia.com/gpu=<id> per allocated card, in allocation order, immediately before the
// image positional argument.
func TestBuildRunArgsEmitsOneCDIFlagPerAllocatedDevice(t *testing.T) {
	t.Parallel()

	layout := deviceLayout(newFakeGitDir(t))
	layout.Args = []string{"sleep", "3600"}
	layout.AllocatedDevices = []sandboxspec.AllocatedDevice{
		{Vendor: "nvidia", Type: "gpu", ID: "0"},
		{Vendor: "nvidia", Type: "gpu", ID: "1"},
	}

	args, err := sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)

	assert.Equal(t, []string{"nvidia.com/gpu=0", "nvidia.com/gpu=1"}, collectDeviceFlags(args),
		"allocation order must be preserved and no device may be widened or dropped")

	imageIdx := indexOfArg(args, "alpine:latest")
	require.Greater(t, imageIdx, 4)
	assert.Equal(t,
		[]string{"--device", "nvidia.com/gpu=0", "--device", "nvidia.com/gpu=1"},
		args[imageIdx-4:imageIdx],
		"CDI flags must be emitted contiguously right before the image")
}

// TestBuildRunArgsDeviceIDGrammar pins the accepted CDI id alphabet (real card UUIDs, MIG ids and
// ordinal indexes) so validation is not accidentally narrower than the scheduler.
func TestBuildRunArgsDeviceIDGrammar(t *testing.T) {
	t.Parallel()

	layout := deviceLayout(newFakeGitDir(t))
	layout.AllocatedDevices = []sandboxspec.AllocatedDevice{
		{Vendor: "nvidia", Type: "gpu", ID: "GPU-3f1a9c2e-0b7d-4a51-9a5e-1c2d3e4f5a6b"},
		{Vendor: "nvidia", Type: "gpu", ID: "MIG-GPU-3f1a9c2e/1/0"},
		{Vendor: "nvidia", Type: "gpu", ID: "0"},
	}

	args, err := sandboxruntime.BuildRunArgs(layout)
	// The slash in a MIG directory id is outside the frozen alphabet, so this must be rejected
	// rather than silently passed to the container runtime.
	require.Error(t, err)
	assert.Nil(t, args)
	assert.Contains(t, err.Error(), "MIG-GPU")

	layout.AllocatedDevices = []sandboxspec.AllocatedDevice{
		{Vendor: "nvidia", Type: "gpu", ID: "GPU-3f1a9c2e-0b7d-4a51-9a5e-1c2d3e4f5a6b"},
		{Vendor: "nvidia", Type: "gpu", ID: "MIG-3f1a9c2e.0"},
	}
	args, err = sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)
	assert.Equal(t,
		[]string{"nvidia.com/gpu=GPU-3f1a9c2e-0b7d-4a51-9a5e-1c2d3e4f5a6b", "nvidia.com/gpu=MIG-3f1a9c2e.0"},
		collectDeviceFlags(args))
}

// TestBuildRunArgsEmptyAllocationIsByteIdenticalToHEAD pins today's exact argv so an absent
// allocation can never change container behaviour.
func TestBuildRunArgsEmptyAllocationIsByteIdenticalToHEAD(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	want := []string{
		"run", "--rm", "--init", "-w", "/workspace", "--network", "bridge",
		"-e", "HOME=/tmp/sofa-home", "-e", "TMPDIR=/tmp", "-e", "GIT_OPTIONAL_LOCKS=0",
		"--http-proxy=false", "--name", "sofa-worker-1", "-d",
		"-v", ws + ":/workspace:rw",
		"-v", ws + "/.git:/workspace/.git:ro",
		"alpine:latest",
	}

	args, err := sandboxruntime.BuildRunArgs(deviceLayout(ws))
	require.NoError(t, err)
	assert.Equal(t, want, args)

	emptyLayout := deviceLayout(ws)
	emptyLayout.AllocatedDevices = []sandboxspec.AllocatedDevice{}
	emptyArgs, err := sandboxruntime.BuildRunArgs(emptyLayout)
	require.NoError(t, err)
	assert.Equal(t, want, emptyArgs, "an empty (non-nil) allocation must behave like an absent one")
	assert.Empty(t, collectDeviceFlags(emptyArgs))
}

// TestBuildRunArgsAppleDevicesEmitNoCDIFlags proves Apple silicon (unified memory, no CDI vendor
// spec) is never passed to a Linux container runtime.
func TestBuildRunArgsAppleDevicesEmitNoCDIFlags(t *testing.T) {
	t.Parallel()

	layout := deviceLayout(newFakeGitDir(t))
	layout.AllocatedDevices = []sandboxspec.AllocatedDevice{
		{Vendor: "apple", Type: "gpu", ID: "0"},
		{Vendor: "nvidia", Type: "mig", ID: "1"},
		{Vendor: "amd", Type: "gpu", ID: "2"},
	}

	args, err := sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)
	assert.Empty(t, collectDeviceFlags(args))
	assert.NotContains(t, args, "--device")
}

// TestBuildRunArgsRejectsUnsafeDeviceIDs proves a hostile id aborts arg building instead of
// producing an unvalidated --device flag.
func TestBuildRunArgsRejectsUnsafeDeviceIDs(t *testing.T) {
	t.Parallel()

	for _, id := range []string{"", "0=1", `0"`, "0'", "0;rm -rf /", "0 1", "0/1", "0\n1", "$(id)", "0|1"} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			layout := deviceLayout(newFakeGitDir(t))
			layout.AllocatedDevices = []sandboxspec.AllocatedDevice{{Vendor: "nvidia", Type: "gpu", ID: id}}

			args, err := sandboxruntime.BuildRunArgs(layout)
			require.Error(t, err, "device id %q must be rejected", id)
			assert.Nil(t, args)
			assert.NotContains(t, err.Error(), "\x00")
		})
	}
}

// TestBuildRunArgsNeverRendersSchedulerReserveAsHardCaps pins that device allocation alone never
// materialises --cpus/--memory; only an explicit sandbox.resources configuration may.
func TestBuildRunArgsNeverRendersSchedulerReserveAsHardCaps(t *testing.T) {
	t.Parallel()

	layout := deviceLayout(newFakeGitDir(t))
	layout.AllocatedDevices = []sandboxspec.AllocatedDevice{{Vendor: "nvidia", Type: "gpu", ID: "0"}}
	args, err := sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)
	assert.NotContains(t, args, "--cpus")
	assert.NotContains(t, args, "--memory")
}

// TestBuildSidecarRunArgsEmitsOneCDIFlagPerAllocatedDevice pins QC/sidecar parity: the nesting
// sidecar sees exactly the same device isolation as the node container.
func TestBuildSidecarRunArgsEmitsOneCDIFlagPerAllocatedDevice(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	cfg.ContainerNesting.Privileged = false
	layout := nestingLayout(cfg, ws, "sofa-worker-1")
	layout.AllocatedDevices = []sandboxspec.AllocatedDevice{
		{Vendor: "nvidia", Type: "gpu", ID: "GPU-111"},
		{Vendor: "nvidia", Type: "gpu", ID: "MIG-222"},
		{Vendor: "apple", Type: "gpu", ID: "0"},
	}

	args, err := sandboxruntime.BuildSidecarRunArgs(layout, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
	require.NoError(t, err)
	assert.Equal(t, []string{"nvidia.com/gpu=GPU-111", "nvidia.com/gpu=MIG-222"}, collectDeviceFlags(args))

	imageIdx := indexOfArg(args, sandboxspec.DefaultNestedPodmanImage)
	require.Greater(t, imageIdx, 6)
	assert.Equal(t,
		[]string{"--device", "nvidia.com/gpu=GPU-111", "--device", "nvidia.com/gpu=MIG-222", "--entrypoint", "/bin/sh"},
		args[imageIdx-6:imageIdx],
		"sidecar CDI flags must be emitted contiguously before the image")
}

// TestBuildSidecarRunArgsRejectsUnsafeDeviceIDs mirrors the primary-container rejection on the
// sidecar path.
func TestBuildSidecarRunArgsRejectsUnsafeDeviceIDs(t *testing.T) {
	t.Parallel()

	cfg := nestingSandboxConfig("podman", "podman")
	cfg.ContainerNesting.Privileged = false
	layout := nestingLayout(cfg, newFakeGitDir(t), "sofa-worker-1")
	layout.AllocatedDevices = []sandboxspec.AllocatedDevice{{Vendor: "nvidia", Type: "gpu", ID: "0;id"}}

	args, err := sandboxruntime.BuildSidecarRunArgs(layout, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
	require.Error(t, err)
	assert.Nil(t, args)
}

// TestBuildSidecarRunArgsEmptyAllocationKeepsBaseline proves the sidecar argv is unchanged when no
// device is allocated.
func TestBuildSidecarRunArgsEmptyAllocationKeepsBaseline(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	withDevices := nestingLayout(cfg, ws, "sofa-worker-1")
	empty := nestingLayout(cfg, ws, "sofa-worker-1")
	empty.AllocatedDevices = nil

	want, err := sandboxruntime.BuildSidecarRunArgs(empty, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
	require.NoError(t, err)
	got, err := sandboxruntime.BuildSidecarRunArgs(withDevices, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
	require.NoError(t, err)

	assert.Equal(t, want, got)
	assert.Empty(t, collectDeviceFlags(got))
}

// TestBuildSidecarRunArgsRejectsPrivilegedNestingWithAllocation pins QC-003's fail-closed rule: a
// privileged sidecar inherits the host device namespace wholesale, so --device selectors cannot
// restrict the nested engine to the leased devices. Rather than advertise an isolation boundary
// that does not exist, the builder refuses the unsupported combination and emits no argv.
func TestBuildSidecarRunArgsRejectsPrivilegedNestingWithAllocation(t *testing.T) {
	t.Parallel()

	cfg := nestingSandboxConfig("podman", "podman")
	require.True(t, cfg.ContainerNesting.Privileged, "fixture must exercise the privileged nesting default")
	layout := nestingLayout(cfg, newFakeGitDir(t), "sofa-worker-1")
	layout.AllocatedDevices = []sandboxspec.AllocatedDevice{{Vendor: "nvidia", Type: "gpu", ID: "0"}}

	args, err := sandboxruntime.BuildSidecarRunArgs(layout, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
	require.Error(t, err)
	assert.Nil(t, args, "a rejected combination must not emit a runnable argv")
	assert.Contains(t, err.Error(), "privileged")
	assert.Contains(t, err.Error(), "device")
}

// TestBuildSidecarRunArgsPrivilegedWithoutAllocationKeepsBaseline proves the fail-closed guard is
// scoped to leases: an unprivileged-free privileged sidecar with no allocation keeps today's argv.
func TestBuildSidecarRunArgsPrivilegedWithoutAllocationKeepsBaseline(t *testing.T) {
	t.Parallel()

	cfg := nestingSandboxConfig("podman", "podman")
	layout := nestingLayout(cfg, newFakeGitDir(t), "sofa-worker-1")

	args, err := sandboxruntime.BuildSidecarRunArgs(layout, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
	require.NoError(t, err)
	assert.Contains(t, args, "--privileged")
	assert.Empty(t, collectDeviceFlags(args))
}

// TestBuildSidecarRunArgsUnprivilegedNestingEmitsCDIFlags proves the isolation guarantee holds for
// the supported configuration: without --privileged the per-device --device allowlist is the only
// route to host GPUs, so the emitted flags are the complete device boundary.
func TestBuildSidecarRunArgsUnprivilegedNestingEmitsCDIFlags(t *testing.T) {
	t.Parallel()

	cfg := nestingSandboxConfig("podman", "podman")
	cfg.ContainerNesting.Privileged = false
	layout := nestingLayout(cfg, newFakeGitDir(t), "sofa-worker-1")
	layout.AllocatedDevices = []sandboxspec.AllocatedDevice{{Vendor: "nvidia", Type: "gpu", ID: "0"}}

	args, err := sandboxruntime.BuildSidecarRunArgs(layout, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
	require.NoError(t, err)
	assert.NotContains(t, args, "--privileged")
	assert.Equal(t, []string{"nvidia.com/gpu=0"}, collectDeviceFlags(args))
}
