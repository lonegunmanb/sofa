package runtime_test

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requireHostShell skips host-execution tests when no POSIX shell is available (e.g. bare Windows).
func requireHostShell(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skipf("host gatekeeper tests require a POSIX sh on PATH: %v", err)
	}
}

func hostTestEngine(baseEnv []string) *runtime.HostEngine {
	return runtime.NewHostEngine(runtime.HostEngineOptions{
		GitAdapter: git.NewCLIAdapter(git.CLIAdapterOptions{}),
		BaseEnv:    func() []string { return baseEnv },
	})
}

func TestHostEngineExecStdinStdoutEnvMerge(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	eng := hostTestEngine([]string{
		"PATH=" + os.Getenv("PATH"),
		"BASE_ONLY=base",
		"OVERLAY=base",
		"NIB_API_TOKEN=must-be-stripped",
	})
	res, err := eng.Exec(
		t.Context(),
		"ignored-container-name",
		t.TempDir(),
		[]string{"sh", "-c", `cat; printf '|%s|%s|%s' "$OVERLAY" "$BASE_ONLY" "${NIB_API_TOKEN:-absent}"; exit 3`},
		map[string]string{"OVERLAY": "overlay"},
		strings.NewReader("hello-stdin"),
	)
	require.NoError(t, err)
	assert.Equal(t, 3, res.ExitCode)
	assert.Equal(t, "hello-stdin|overlay|base|absent", res.Stdout)
}

func TestHostEngineExecNilContextAndEmptyCommand(t *testing.T) {
	t.Parallel()
	eng := hostTestEngine(nil)

	cmd := []string{"sh", "-c", "exit 0"}
	if goruntime.GOOS == "windows" {
		cmd = []string{"cmd", "/c", "exit 0"}
	}
	_, err := eng.Exec(nil, "", t.TempDir(), cmd, nil, nil) //nolint:staticcheck // nil ctx is the contract under test
	require.NoError(t, err)

	_, err = eng.Exec(t.Context(), "", t.TempDir(), nil, nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "command")
}

func TestHostEngineRunCommandsExitCodeAndExpectation(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	eng := hostTestEngine([]string{"PATH=" + os.Getenv("PATH")})
	ws := t.TempDir()

	okCommand := []string{"sh", "-c", "echo gk-out; echo gk-err >&2; exit 0"}
	failure, err := runCommands(eng, t.Context(), runtime.CommandBatchSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: ws,
	}, []runtime.CommandSpec{{
		Name:           "ok",
		Command:        okCommand,
		WorkingDir:     ".",
		Timeout:        "20s",
		ExpectExitCode: 0,
	}})
	require.NoError(t, err)
	assert.Nil(t, failure)

	mismatchCommand := []string{"sh", "-c", "echo bad-out; echo bad-err >&2; exit 5"}
	failure, err = runCommands(eng, t.Context(), runtime.CommandBatchSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: ws,
	}, []runtime.CommandSpec{{
		Name:           "mismatch",
		Command:        mismatchCommand,
		WorkingDir:     ".",
		Timeout:        "20s",
		ExpectExitCode: 0,
	}})
	require.NoError(t, err)
	require.NotNil(t, failure)
	assert.Equal(t, "mismatch", failure.CommandName)
	assert.Equal(t, 5, failure.ExitCode)
	assert.Equal(t, 0, failure.Expected)
	assert.False(t, failure.TimedOut)
	assert.Equal(t, mismatchCommand, failure.Command)
	assert.Equal(t, "bad-out\n", failure.Stdout)
	assert.Equal(t, "bad-err\n", failure.Stderr)

	// ExpectExitCode is honored rather than hardcoded to zero.
	failure, err = runCommands(eng, t.Context(), runtime.CommandBatchSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: ws,
	}, []runtime.CommandSpec{{
		Name:           "expect-one",
		Command:        []string{"sh", "-c", "exit 1"},
		WorkingDir:     ".",
		Timeout:        "20s",
		ExpectExitCode: 1,
	}})
	require.NoError(t, err)
	assert.Nil(t, failure)
}

func TestHostEngineRunCommandsTimeoutSetsTimedOut(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	eng := hostTestEngine([]string{"PATH=" + os.Getenv("PATH")})
	failure, err := runCommands(eng, t.Context(), runtime.CommandBatchSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: t.TempDir(),
	}, []runtime.CommandSpec{{
		Name:       "sleepy",
		Command:    []string{"sh", "-c", "sleep 5"},
		WorkingDir: ".",
		Timeout:    "150ms",
	}})
	require.NoError(t, err)
	require.NotNil(t, failure)
	assert.True(t, failure.TimedOut)
	assert.Equal(t, "sleepy", failure.CommandName)
}

func TestHostEngineRunCommandsRequireCleanWorktreeRestoresDirtyFiles(t *testing.T) {
	requireHostShell(t)

	ws := t.TempDir()
	runGitCmd(t, ws, "init")
	runGitCmd(t, ws, "config", "user.name", "tester")
	runGitCmd(t, ws, "config", "user.email", "tester@example.invalid")
	runGitCmd(t, ws, "config", "commit.gpgsign", "false")
	runGitCmd(t, ws, "config", "core.autocrlf", "false")
	require.NoError(t, os.WriteFile(filepath.Join(ws, "clean.txt"), []byte("clean-head\n"), 0o644))
	runGitCmd(t, ws, "add", "-A")
	runGitCmd(t, ws, "commit", "-m", "init")

	snapRoot := t.TempDir()
	t.Setenv("TMPDIR", snapRoot) //nolint:tmgocheck // POSIX host test redirects os.TempDir via TMPDIR

	eng := hostTestEngine([]string{"PATH=" + os.Getenv("PATH")})
	failure, err := runCommands(eng, t.Context(), runtime.CommandBatchSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: ws,
	}, []runtime.CommandSpec{{
		Name:                 "mutating",
		Command:              []string{"sh", "-c", "printf 'dirty' > clean.txt"},
		WorkingDir:           ".",
		Timeout:              "20s",
		RequireCleanWorktree: true,
	}})
	require.NoError(t, err)
	require.NotNil(t, failure)
	assert.Equal(t, []string{"clean.txt"}, failure.DirtyPaths)
	assert.False(t, failure.TimedOut)

	restored, err := os.ReadFile(filepath.Join(ws, "clean.txt"))
	require.NoError(t, err)
	assert.Equal(t, "clean-head\n", string(restored))

	// No snapshot backup directory may be left behind.
	entries, err := os.ReadDir(snapRoot)
	require.NoError(t, err)
	for _, entry := range entries {
		assert.False(t, strings.HasPrefix(entry.Name(), "nib-cmd-snap-"), "snapshot backup %q must be cleaned up", entry.Name())
	}
}

func TestHostEngineRunCommandsRelocatesBundleArgs(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	ws := t.TempDir()
	bundleDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(bundleDir, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bundleDir, "config", "probe.sh"), []byte("echo bundle-hit\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(bundleDir, "modules", "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bundleDir, "modules", "sub", "probe.sh"), []byte("echo module-hit\n"), 0o644))
	// Workspace copy must win over the bundle copy.
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "probe.sh"), []byte("echo workspace-hit\n"), 0o644))

	eng := hostTestEngine([]string{"PATH=" + os.Getenv("PATH")})
	spec := runtime.CommandBatchSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: ws,
		BundleDir:        bundleDir,
	}

	failure, err := runCommands(eng, t.Context(), spec, []runtime.CommandSpec{
		{
			Name:       "bundle_config",
			Command:    []string{"sh", "config/probe.sh"},
			WorkingDir: ".",
			Timeout:    "20s",
		},
	})
	require.NoError(t, err)
	assert.Nil(t, failure)

	// Remove the workspace copy so the bundle copy for modules/ is used.
	require.NoError(t, os.Remove(filepath.Join(ws, "config", "probe.sh")))
	failure, err = runCommands(eng, t.Context(), spec, []runtime.CommandSpec{
		{
			Name:       "bundle_modules",
			Command:    []string{"sh", "modules/sub/probe.sh"},
			WorkingDir: ".",
			Timeout:    "20s",
		},
	})
	require.NoError(t, err)
	assert.Nil(t, failure)
}

func TestHostEngineRunCommandsRelocationPassesHostPath(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	ws := t.TempDir()
	bundleDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(bundleDir, "config"), 0o755))
	// The script records the absolute path it was invoked with so the test can prove relocation
	// used the real host bundle path rather than the container path.
	script := filepath.Join(bundleDir, "config", "record.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s' \"$0\" > \"$1\"\n"), 0o755))

	eng := hostTestEngine([]string{"PATH=" + os.Getenv("PATH")})
	outFile := filepath.Join(t.TempDir(), "recorded.txt")
	failure, err := runCommands(eng, t.Context(), runtime.CommandBatchSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: ws,
		BundleDir:        bundleDir,
	}, []runtime.CommandSpec{{
		Name:       "record",
		Command:    []string{"sh", "config/record.sh", outFile},
		WorkingDir: ".",
		Timeout:    "20s",
	}})
	require.NoError(t, err)
	assert.Nil(t, failure)
	recorded, err := os.ReadFile(outFile)
	require.NoError(t, err)
	assert.Equal(t, script, string(recorded))
	assert.NotContains(t, string(recorded), "/.sofa/bundle/")
}

func TestHostEngineRunCommandsRejectsWorkingDirEscape(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	eng := hostTestEngine([]string{"PATH=" + os.Getenv("PATH")})
	ws := t.TempDir()
	marker := filepath.Join(ws, "ran.marker")

	for _, bad := range []string{"..", "../outside", "/tmp/absolute", "C:/windows", `sub\dir`} {
		_, err := runCommands(eng, t.Context(), runtime.CommandBatchSpec{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
			HostWorkspaceDir: ws,
		}, []runtime.CommandSpec{{
			Name:       "escape",
			Command:    []string{"sh", "-c", "touch ran.marker"},
			WorkingDir: bad,
			Timeout:    "20s",
		}})
		require.Error(t, err, "working_dir %q must be rejected", bad)
		_, statErr := os.Stat(marker)
		assert.True(t, os.IsNotExist(statErr), "command must not run for working_dir %q", bad)
	}
}

func TestResolveHostWorkingDir(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	resolved, err := runtime.ResolveHostWorkingDir(ws, "")
	require.NoError(t, err)
	assert.Equal(t, filepath.Clean(ws), resolved)

	resolved, err = runtime.ResolveHostWorkingDir(ws, ".")
	require.NoError(t, err)
	assert.Equal(t, filepath.Clean(ws), resolved)

	resolved, err = runtime.ResolveHostWorkingDir(ws, "sub/dir")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(ws, "sub", "dir"), resolved)

	resolved, err = runtime.ResolveHostWorkingDir(ws, "./nested/../sibling")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(ws, "sibling"), resolved)

	for _, bad := range []string{"..", "../outside", "/abs/path", "C:/drive", `back\slash`} {
		_, err := runtime.ResolveHostWorkingDir(ws, bad)
		require.Error(t, err, "value %q must be rejected", bad)
	}

	_, err = runtime.ResolveHostWorkingDir("", ".")
	require.Error(t, err)
}

func TestHostEngineDetectPlatform(t *testing.T) {
	t.Parallel()

	eng := runtime.NewHostEngine(runtime.HostEngineOptions{})
	platform, err := eng.DetectPlatform(t.Context())
	require.NoError(t, err)
	assert.Equal(t, goruntime.GOOS, platform.OS)
	assert.Equal(t, goruntime.GOARCH, platform.Arch)
	require.NoError(t, platform.Validate())
}

func TestDispatchEngineRouting(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	t.Run("detect platform reports host without a container runtime", func(t *testing.T) {
		t.Parallel()
		runner := &scriptedCmdRunner{handler: func(context.Context, string, []string, io.Reader) (string, string, int, error) {
			return "", "must not be called", 1, context.Canceled
		}}
		dispatch := runtime.NewDispatchEngine(runtime.DispatchEngineOptions{
			Host:      runtime.NewHostEngine(runtime.HostEngineOptions{}),
			Container: runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner, RuntimeBin: "missing-runtime"}),
		})
		platform, err := dispatch.DetectPlatform(t.Context())
		require.NoError(t, err)
		assert.Equal(t, goruntime.GOOS, platform.OS)
		assert.Empty(t, runner.recorded)
	})

	t.Run("exec routes empty container name to host", func(t *testing.T) {
		t.Parallel()
		runner := &scriptedCmdRunner{handler: func(context.Context, string, []string, io.Reader) (string, string, int, error) {
			return "", "container must not run", 1, nil
		}}
		dispatch := runtime.NewDispatchEngine(runtime.DispatchEngineOptions{
			Host:      hostTestEngine([]string{"PATH=" + os.Getenv("PATH")}),
			Container: runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner}),
		})
		res, err := dispatch.Exec(t.Context(), "  ", t.TempDir(), []string{"sh", "-c", "printf host-out"}, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, "host-out", res.Stdout)
		assert.Empty(t, runner.recorded)
	})

	t.Run("exec routes non-empty container name to container", func(t *testing.T) {
		t.Parallel()
		runner := &scriptedCmdRunner{handler: func(_ context.Context, bin string, args []string, _ io.Reader) (string, string, int, error) {
			assert.Equal(t, "podman", bin)
			return "container-out", "", 0, nil
		}}
		dispatch := runtime.NewDispatchEngine(runtime.DispatchEngineOptions{
			Host:      hostTestEngine([]string{"PATH=" + os.Getenv("PATH")}),
			Container: runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner}),
		})
		res, err := dispatch.Exec(t.Context(), "ctr-1", "", []string{"echo", "container"}, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, "container-out", res.Stdout)
		require.Len(t, runner.recorded, 1)
		assert.Contains(t, runner.recorded[0].args, "ctr-1")
	})

	t.Run("run commands routes on sandbox runtime", func(t *testing.T) {
		t.Parallel()
		runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
			if len(args) > 0 && args[0] == "run" {
				return "container-gk", "", 0, nil
			}
			return "", "", 0, nil
		}}
		dispatch := runtime.NewDispatchEngine(runtime.DispatchEngineOptions{
			Host:      hostTestEngine([]string{"PATH=" + os.Getenv("PATH")}),
			Container: runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner}),
		})

		_, err := runCommands(dispatch, t.Context(), runtime.CommandBatchSpec{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
			HostWorkspaceDir: t.TempDir(),
		}, []runtime.CommandSpec{{
			Name:       "host-gk",
			Command:    []string{"sh", "-c", "printf host-gk"},
			WorkingDir: ".",
			Timeout:    "20s",
		}})
		require.NoError(t, err)
		assert.Empty(t, runner.recorded, "host runtime must not invoke the container engine")

		_, err = runCommands(dispatch, t.Context(), runtime.CommandBatchSpec{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
			HostWorkspaceDir: t.TempDir(),
			HostOS:           "linux",
		}, []runtime.CommandSpec{{
			Name:       "container-gk",
			Command:    []string{"sh", "-c", "exit 0"},
			WorkingDir: ".",
			Timeout:    "20s",
		}})
		require.NoError(t, err)
		require.Len(t, runner.recorded, 1)
		assert.Equal(t, "run", runner.recorded[0].args[0])
	})

	t.Run("nil options default both sub-engines", func(t *testing.T) {
		t.Parallel()
		dispatch := runtime.NewDispatchEngine(runtime.DispatchEngineOptions{})
		platform, err := dispatch.DetectPlatform(t.Context())
		require.NoError(t, err)
		assert.Equal(t, goruntime.GOOS, platform.OS)
	})
}

func TestSanitizeHostBaseEnvParityBetweenPackages(t *testing.T) {
	t.Parallel()

	in := []string{
		"PATH=/bin",
		"APP_API_TOKEN=a",
		"SOFA_API_TOKEN=b",
		"SOFA_HARNESS_PLUGIN=c",
		"SOFA_TOOL_X=sofa-tool",
		"NIB_HARNESS_PLUGIN=n",
		"NIB_TOOL_X=nib-tool",
		"PLUGIN_X=d",
		"GIT_DIR=e",
		"GIT_WORK_TREE=f",
		"GIT_INDEX_FILE=g",
		"GIT_TERMINAL_PROMPT=h",
		"HOME=/home/dev",
		"NO_EQUALS",
	}
	want := harnessruntime.SanitizeHostBaseEnv(in)
	got := runtime.SanitizeHostBaseEnv(in)
	assert.True(t, slices.Equal(want, got), "sanitizer implementations must agree: want %v got %v", want, got)
	assert.Contains(t, got, "SOFA_API_TOKEN=b")
	assert.Contains(t, got, "SOFA_HARNESS_PLUGIN=c")
	assert.Contains(t, got, "SOFA_TOOL_X=sofa-tool")
	assert.NotContains(t, got, "APP_API_TOKEN=a")
	assert.NotContains(t, got, "NIB_HARNESS_PLUGIN=n")
	assert.NotContains(t, got, "NIB_TOOL_X=nib-tool")
	assert.NotContains(t, got, "PLUGIN_X=d")

	extended := runtime.SanitizeHostBaseEnvWithPolicy(in, []string{"SOFA_API_TOKEN"}, []string{"SOFA_TOOL_"})
	assert.NotContains(t, extended, "SOFA_API_TOKEN=b")
	assert.NotContains(t, extended, "SOFA_TOOL_X=sofa-tool")
	assert.Contains(t, extended, "SOFA_HARNESS_PLUGIN=c")
}

func TestHostEngineExtraStripEnvPolicyAppliesToExecAndRunCommands(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	base := []string{
		"PATH=" + os.Getenv("PATH"),
		"SOFA_API_TOKEN=secret-token",
		"SOFA_TOOL_X=secret-tool",
		"KEEP=visible",
	}
	eng := runtime.NewHostEngine(runtime.HostEngineOptions{
		BaseEnv:               func() []string { return base },
		ExtraStripEnvKeys:     []string{"SOFA_API_TOKEN"},
		ExtraStripEnvPrefixes: []string{"SOFA_TOOL_"},
	})
	probe := `printf '%s|%s|%s' "${SOFA_API_TOKEN:-absent}" "${SOFA_TOOL_X:-absent}" "$KEEP"`
	res, err := eng.Exec(t.Context(), "", t.TempDir(), []string{"sh", "-c", probe}, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "absent|absent|visible", res.Stdout)

	scoped := eng.WithAllocatedDevices(nil)
	results := []runtime.CommandRunResult{}
	failure, err := runCommands(scoped, t.Context(), runtime.CommandBatchSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: t.TempDir(),
		Results:          &results,
	}, []runtime.CommandSpec{{
		Name:       "env",
		Command:    []string{"sh", "-c", probe},
		WorkingDir: ".",
		Timeout:    "20s",
	}})
	require.NoError(t, err)
	require.Nil(t, failure)
	require.Len(t, results, 1)
	assert.Equal(t, "absent|absent|visible", results[0].OutputTail)
}

// TestHostEngineStopNodeContainerBlankIsANoOp pins the frozen Engine precondition split (QC-009):
// the host engine owns no container, so a blank target is a no-op, while any real name must fail
// because the host engine can never stop one.
func TestHostEngineStopManagedContainerBlankIsANoOp(t *testing.T) {
	t.Parallel()

	engine := runtime.NewHostEngine(runtime.HostEngineOptions{})
	require.NoError(t, engine.StopManagedContainer(context.Background(), ""))
	require.NoError(t, engine.StopManagedContainer(context.Background(), "   "))

	err := engine.StopManagedContainer(context.Background(), "sofa-node-1-abcdef")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "host engine cannot stop container")

	_, err = engine.StartManagedContainer(context.Background(), runtime.ManagedContainerSpec{ContainerName: "sofa-node-1-abcdef"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "host engine cannot start a managed container")
}

// --- Slice 065: host-runtime GPU isolation ---------------------------------

func nvidiaGPU(ids ...string) []sandboxspec.AllocatedDevice {
	devices := make([]sandboxspec.AllocatedDevice, 0, len(ids))
	for _, id := range ids {
		devices = append(devices, sandboxspec.AllocatedDevice{Vendor: "nvidia", Type: "gpu", ID: id})
	}
	return devices
}

// TestHostDeviceEnvMatrix pins the Linux-only CUDA_VISIBLE_DEVICES derivation, including the
// mandatory empty value that stops a CPU-only host node from seeing every card on the box.
func TestHostDeviceEnvMatrix(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		devices []sandboxspec.AllocatedDevice
		hostOS  string
		want    map[string]string
	}{
		{name: "linux two nvidia", devices: nvidiaGPU("0", "1"), hostOS: "linux",
			want: map[string]string{"CUDA_VISIBLE_DEVICES": "0,1"}},
		{name: "linux one uuid", devices: nvidiaGPU("GPU-abc"), hostOS: "linux",
			want: map[string]string{"CUDA_VISIBLE_DEVICES": "GPU-abc"}},
		{name: "linux none", devices: nil, hostOS: "linux",
			want: map[string]string{"CUDA_VISIBLE_DEVICES": ""}},
		{name: "linux empty slice", devices: []sandboxspec.AllocatedDevice{}, hostOS: "linux",
			want: map[string]string{"CUDA_VISIBLE_DEVICES": ""}},
		{name: "linux apple only", devices: []sandboxspec.AllocatedDevice{{Vendor: "apple", Type: "gpu", ID: "0"}}, hostOS: "linux",
			want: map[string]string{"CUDA_VISIBLE_DEVICES": ""}},
		{name: "linux nvidia non-gpu type", devices: []sandboxspec.AllocatedDevice{{Vendor: "nvidia", Type: "mig", ID: "1"}}, hostOS: "linux",
			want: map[string]string{"CUDA_VISIBLE_DEVICES": ""}},
		{name: "darwin", devices: nvidiaGPU("0"), hostOS: "darwin", want: nil},
		{name: "windows", devices: nvidiaGPU("0"), hostOS: "windows", want: nil},
		{name: "darwin none", devices: nil, hostOS: "darwin", want: nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, runtime.HostDeviceEnv(tc.devices, tc.hostOS))
		})
	}
}

// TestHostDeviceEnvEmptyValueIsPresent proves the key is emitted with an empty value rather than
// omitted: an unset CUDA_VISIBLE_DEVICES means "all devices" to the CUDA runtime.
func TestHostDeviceEnvEmptyValueIsPresent(t *testing.T) {
	t.Parallel()

	env, found := runtime.HostDeviceEnv(nil, "linux")["CUDA_VISIBLE_DEVICES"]
	assert.True(t, found, "the key must be present so CUDA sees zero devices")
	assert.Equal(t, "", env)
}

// TestWithHostDeviceEnvReplacesInheritedValue proves the sanitized host env can never leak the
// parent process's GPU set, and that unrelated entries are preserved verbatim.
func TestWithHostDeviceEnvReplacesInheritedValue(t *testing.T) {
	t.Parallel()

	base := []string{"PATH=/usr/bin", "CUDA_VISIBLE_DEVICES=0,1,2,3", "HOME=/root"}
	got := runtime.WithHostDeviceEnv(base, nvidiaGPU("2"), "linux")
	assert.Equal(t, []string{"PATH=/usr/bin", "CUDA_VISIBLE_DEVICES=2", "HOME=/root"}, got)
	assert.Equal(t, 1, countEnvKey(got, "CUDA_VISIBLE_DEVICES"))
}

// TestWithHostDeviceEnvReplacesCaseInsensitively covers a lowercase inherited key, which must not
// survive alongside the injected uppercase one.
func TestWithHostDeviceEnvReplacesCaseInsensitively(t *testing.T) {
	t.Parallel()

	got := runtime.WithHostDeviceEnv([]string{"cuda_visible_devices=0,1,2,3"}, nil, "linux")
	assert.Equal(t, 1, countEnvKey(got, "CUDA_VISIBLE_DEVICES"))
	assert.Equal(t, []string{"CUDA_VISIBLE_DEVICES="}, got)
}

// TestWithHostDeviceEnvNonLinuxIsUnchanged proves macOS/Windows host runs keep their env.
func TestWithHostDeviceEnvNonLinuxIsUnchanged(t *testing.T) {
	t.Parallel()

	base := []string{"PATH=/usr/bin", "CUDA_VISIBLE_DEVICES=0,1,2,3"}
	for _, hostOS := range []string{"darwin", "windows"} {
		assert.Equal(t, base, runtime.WithHostDeviceEnv(base, nvidiaGPU("0"), hostOS))
	}
}

func countEnvKey(env []string, key string) int {
	count := 0
	for _, entry := range env {
		if name, _, _ := strings.Cut(entry, "="); strings.EqualFold(name, key) {
			count++
		}
	}
	return count
}

// TestHostEngineGatekeeperChildSeesLeaseDeviceEnv pins AC2.7 at the command boundary: the child
// process a host gatekeeper runs must observe exactly the leased devices, so an inherited
// CUDA_VISIBLE_DEVICES from the worker process can never widen the gatekeeper's GPU view.
func TestHostEngineGatekeeperChildSeesLeaseDeviceEnv(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	tests := []struct {
		name    string
		devices []sandboxspec.AllocatedDevice
		want    string
	}{
		{name: "allocated lease", devices: nvidiaGPU("0", "1"), want: "0,1"},
		{name: "cpu only lease", devices: nil, want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			eng := hostTestEngine([]string{
				"PATH=" + os.Getenv("PATH"),
				"CUDA_VISIBLE_DEVICES=7,8,9",
			})
			ws := t.TempDir()
			dump := filepath.Join(t.TempDir(), "gatekeeper-devices.txt")

			failure, err := runCommands(eng, t.Context(), runtime.CommandBatchSpec{
				Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
				HostWorkspaceDir: ws,
				HostOS:           "linux",
				AllocatedDevices: tc.devices,
			}, []runtime.CommandSpec{{
				Name:           "dump-devices",
				Command:        []string{"sh", "-c", `printf '%s' "$CUDA_VISIBLE_DEVICES" > ` + dump},
				WorkingDir:     ".",
				Timeout:        "20s",
				ExpectExitCode: 0,
			}})
			require.NoError(t, err)
			require.Nil(t, failure)

			got, readErr := os.ReadFile(dump)
			require.NoError(t, readErr)
			assert.Equal(t, tc.want, string(got))
		})
	}
}

// TestHostEngineRunCommandsCapturesPassOutputTails pins slice 155's optional pass-state output
// capture on the host engine: a passed command records its trailing stdout+stderr, capped at
// 8 KiB, and a failed one only reports through CommandFailure.
func TestHostEngineRunCommandsCapturesPassOutputTails(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	eng := hostTestEngine([]string{"PATH=" + os.Getenv("PATH")})
	ws := t.TempDir()
	hostSpec := func(results *[]runtime.CommandRunResult) runtime.CommandBatchSpec {
		return runtime.CommandBatchSpec{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
			HostWorkspaceDir: ws,
			Results:          results,
		}
	}

	results := []runtime.CommandRunResult{}
	failure, err := runCommands(eng, t.Context(), hostSpec(&results), []runtime.CommandSpec{{
		Name:           "unit",
		Command:        []string{"sh", "-c", "echo host-out; echo host-err >&2; exit 0"},
		WorkingDir:     ".",
		Timeout:        "20s",
		ExpectExitCode: 0,
	}})
	require.NoError(t, err)
	require.Nil(t, failure)
	require.Len(t, results, 1)
	assert.Equal(t, "unit", results[0].Name)
	assert.Equal(t, 0, results[0].ExitCode)
	assert.Equal(t, "host-out\nhost-err\n", results[0].OutputTail)

	// The tail is bounded so a chatty gatekeeper cannot inflate a run checkpoint.
	results = []runtime.CommandRunResult{}
	failure, err = runCommands(eng, t.Context(), hostSpec(&results), []runtime.CommandSpec{{
		Name:           "chatty",
		Command:        []string{"sh", "-c", "i=0; while [ $i -lt 300 ]; do echo 0123456789012345678901234567890123456789; i=$((i+1)); done"},
		WorkingDir:     ".",
		Timeout:        "20s",
		ExpectExitCode: 0,
	}})
	require.NoError(t, err)
	require.Nil(t, failure)
	require.Len(t, results, 1)
	assert.LessOrEqual(t, len(results[0].OutputTail), 8<<10)
	assert.True(t, strings.HasSuffix(results[0].OutputTail, "0123456789\n"))

	// A failing command is reported through CommandFailure only.
	results = []runtime.CommandRunResult{}
	failure, err = runCommands(eng, t.Context(), hostSpec(&results), []runtime.CommandSpec{{
		Name:           "broken",
		Command:        []string{"sh", "-c", "exit 4"},
		WorkingDir:     ".",
		Timeout:        "20s",
		ExpectExitCode: 0,
	}})
	require.NoError(t, err)
	require.NotNil(t, failure)
	assert.Empty(t, results)
}
