package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	toolruntime "github.com/lonegunmanb/sofa/internal/tool/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func leaseDevices(ids ...string) []sandboxspec.AllocatedDevice {
	devices := make([]sandboxspec.AllocatedDevice, 0, len(ids))
	for _, id := range ids {
		devices = append(devices, sandboxspec.AllocatedDevice{Vendor: "nvidia", Type: "gpu", ID: id})
	}
	return devices
}

// toolLeaseDeps wires the runner the way the production startup modes do: a ToolExecFactory that
// forwards every container id to NewPodmanContainerExec, so a blank id dispatches to HostEngine.
func toolLeaseDeps(t *testing.T, inheritedGPU string) WorkerRunnerDeps {
	t.Helper()
	host := runtime.NewHostEngine(runtime.HostEngineOptions{
		BaseEnv: func() []string {
			return []string{"PATH=" + os.Getenv("PATH"), "CUDA_VISIBLE_DEVICES=" + inheritedGPU}
		},
	})
	dispatcher := runtime.NewDispatchEngine(runtime.DispatchEngineOptions{Host: host})
	return WorkerRunnerDeps{
		ToolExecFactory: func(containerID string) toolruntime.ContainerExecFunc {
			return toolruntime.NewPodmanContainerExec(dispatcher, containerID)
		},
	}
}

func requireHostSh(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("host shell not available")
	}
}

// TestToolExecForContainerHostDispatchChildSeesLeaseDevices pins AC2.7 at the command boundary for
// the production ToolExecFactory wiring: the host-dispatched tool subprocess must observe exactly
// the leased devices, never the parent's inherited CUDA_VISIBLE_DEVICES.
func TestToolExecForContainerHostDispatchChildSeesLeaseDevices(t *testing.T) {
	requireHostSh(t)
	t.Setenv("CUDA_VISIBLE_DEVICES", "7,8,9")

	tests := []struct {
		name    string
		devices []sandboxspec.AllocatedDevice
		want    string
	}{
		{name: "allocated lease", devices: leaseDevices("0", "1"), want: "0,1"},
		{name: "cpu only lease", devices: nil, want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &WorkerRunner{deps: toolLeaseDeps(t, "7,8,9")}
			exec := r.toolExecForContainer("", tc.devices)
			require.NotNil(t, exec)

			stdout, stderr, code, err := exec(context.Background(), t.TempDir(),
				[]string{"sh", "-c", `printf '%s' "$CUDA_VISIBLE_DEVICES"`}, nil, nil)
			require.NoError(t, err, "stderr: %s", stderr)
			require.Equal(t, 0, code)
			assert.Equal(t, tc.want, stdout)
		})
	}
}

// TestToolExecForContainerChildSeesLeaseDevicesOverInheritedToolEnv proves a caller-supplied tool
// env (external_tool env_map) cannot re-widen the device view.
func TestToolExecForContainerChildSeesLeaseDevicesOverInheritedToolEnv(t *testing.T) {
	requireHostSh(t)
	r := &WorkerRunner{deps: toolLeaseDeps(t, "")}
	exec := r.toolExecForContainer("", leaseDevices("2"))
	require.NotNil(t, exec)

	stdout, _, code, err := exec(context.Background(), t.TempDir(),
		[]string{"sh", "-c", `printf '%s' "$CUDA_VISIBLE_DEVICES"`},
		map[string]string{"CUDA_VISIBLE_DEVICES": "0,1,2,3"}, nil)
	require.NoError(t, err)
	require.Equal(t, 0, code)
	assert.Equal(t, "2", stdout, "the lease overlay must win over a tool-supplied value")
}

// TestToolExecForContainerContainerPathKeepsEnv proves container exec is untouched: the CDI flags
// already scope the device view, so the overlay must not rewrite a container tool env.
func TestToolExecForContainerContainerPathKeepsEnv(t *testing.T) {
	var got map[string]string
	r := &WorkerRunner{deps: WorkerRunnerDeps{
		ToolExecFactory: func(string) toolruntime.ContainerExecFunc {
			return func(_ context.Context, _ string, _ []string, env map[string]string, _ []byte) (string, string, int, error) {
				got = env
				return "", "", 0, nil
			}
		},
	}}
	exec := r.toolExecForContainer("sofa-node-1", leaseDevices("0"))
	require.NotNil(t, exec)

	_, _, _, err := exec(context.Background(), "/workspace", []string{"true"},
		map[string]string{"CUDA_VISIBLE_DEVICES": "0,1"}, nil)
	require.NoError(t, err)
	assert.Equal(t, "0,1", got["CUDA_VISIBLE_DEVICES"], "container exec must be left alone")
}

// TestHostSubprocessOpenerChildSeesLeaseDeviceEnv closes AC2.6 past the opener input: a real child
// process must observe the launcher-computed CUDA_VISIBLE_DEVICES. The fake plugin dumps its env
// and exits, so the gRPC handshake fails by design while the child environment stays observable.
func TestHostSubprocessOpenerChildSeesLeaseDeviceEnv(t *testing.T) {
	requireHostSh(t)

	tests := []struct {
		name    string
		devices []sandboxspec.AllocatedDevice
		want    string
	}{
		{name: "allocated lease", devices: leaseDevices("0", "1"), want: "0,1"},
		{name: "cpu only lease", devices: nil, want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dump := filepath.Join(dir, "device-env.txt")
			plugin := filepath.Join(dir, "fake-harness")
			script := "#!/bin/sh\nprintf '%s' \"$CUDA_VISIBLE_DEVICES\" > \"$DEVICE_DUMP_FILE\"\nexit 1\n"
			require.NoError(t, os.WriteFile(plugin, []byte(script), 0o755))

			baseEnv := []string{
				"PATH=" + os.Getenv("PATH"),
				"CUDA_VISIBLE_DEVICES=7,8,9",
				"DEVICE_DUMP_FILE=" + dump,
			}
			opener, err := newHostSubprocessOpener(plugin, dir,
				runtime.WithHostDeviceEnv(baseEnv, tc.devices, "linux"),
				harnessruntime.OpenerOptions{StartTimeout: 2 * time.Second})
			if opener != nil {
				t.Cleanup(func() { _ = opener.Close() })
			}
			// The opener starts the plugin eagerly, and the fake plugin dumps its env then exits,
			// so the go-plugin handshake must fail; the child environment is what is asserted.
			assert.Error(t, err, "the fake plugin must fail the gRPC handshake")

			got, readErr := os.ReadFile(dump)
			require.NoError(t, readErr, "the fake plugin must have run and dumped its env")
			assert.Equal(t, tc.want, string(got))
		})
	}
}
