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
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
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
		"SOFA_API_TOKEN=must-be-stripped",
	})
	res, err := eng.Exec(
		t.Context(),
		"ignored-container-name",
		t.TempDir(),
		[]string{"sh", "-c", `cat; printf '|%s|%s|%s' "$OVERLAY" "$BASE_ONLY" "${SOFA_API_TOKEN:-absent}"; exit 3`},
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

func TestHostEngineRunGatekeepersExitCodeAndExpectation(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	eng := hostTestEngine([]string{"PATH=" + os.Getenv("PATH")})
	ws := t.TempDir()

	okCommand := []string{"sh", "-c", "echo gk-out; echo gk-err >&2; exit 0"}
	failure, err := eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: ws,
	}, []workerspec.GatekeeperConfig{{
		Name:           "ok",
		Command:        okCommand,
		WorkingDir:     ".",
		Timeout:        "20s",
		ExpectExitCode: 0,
	}})
	require.NoError(t, err)
	assert.Nil(t, failure)

	mismatchCommand := []string{"sh", "-c", "echo bad-out; echo bad-err >&2; exit 5"}
	failure, err = eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: ws,
	}, []workerspec.GatekeeperConfig{{
		Name:           "mismatch",
		Command:        mismatchCommand,
		WorkingDir:     ".",
		Timeout:        "20s",
		ExpectExitCode: 0,
	}})
	require.NoError(t, err)
	require.NotNil(t, failure)
	assert.Equal(t, "mismatch", failure.Name)
	assert.Equal(t, 5, failure.ExitCode)
	assert.Equal(t, 0, failure.ExpectedExitCode)
	assert.False(t, failure.TimedOut)
	assert.Equal(t, mismatchCommand, failure.Command)
	assert.Equal(t, "bad-out\n", failure.Stdout)
	assert.Equal(t, "bad-err\n", failure.Stderr)

	// ExpectExitCode is honored rather than hardcoded to zero.
	failure, err = eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: ws,
	}, []workerspec.GatekeeperConfig{{
		Name:           "expect-one",
		Command:        []string{"sh", "-c", "exit 1"},
		WorkingDir:     ".",
		Timeout:        "20s",
		ExpectExitCode: 1,
	}})
	require.NoError(t, err)
	assert.Nil(t, failure)
}

func TestHostEngineRunGatekeepersTimeoutSetsTimedOut(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	eng := hostTestEngine([]string{"PATH=" + os.Getenv("PATH")})
	failure, err := eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: t.TempDir(),
	}, []workerspec.GatekeeperConfig{{
		Name:       "sleepy",
		Command:    []string{"sh", "-c", "sleep 5"},
		WorkingDir: ".",
		Timeout:    "150ms",
	}})
	require.NoError(t, err)
	require.NotNil(t, failure)
	assert.True(t, failure.TimedOut)
	assert.Equal(t, "sleepy", failure.Name)
}

func TestHostEngineRunGatekeepersRequireCleanTreeRestoresDirtyFiles(t *testing.T) {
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
	t.Setenv("TMPDIR", snapRoot)

	eng := hostTestEngine([]string{"PATH=" + os.Getenv("PATH")})
	failure, err := eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: ws,
	}, []workerspec.GatekeeperConfig{{
		Name:             "mutating",
		Command:          []string{"sh", "-c", "printf 'dirty' > clean.txt"},
		WorkingDir:       ".",
		Timeout:          "20s",
		RequireCleanTree: true,
	}})
	require.NoError(t, err)
	require.NotNil(t, failure)
	assert.Equal(t, []string{"clean.txt"}, failure.DirtyFiles)
	assert.False(t, failure.TimedOut)

	restored, err := os.ReadFile(filepath.Join(ws, "clean.txt"))
	require.NoError(t, err)
	assert.Equal(t, "clean-head\n", string(restored))

	// No snapshot backup directory may be left behind.
	entries, err := os.ReadDir(snapRoot)
	require.NoError(t, err)
	for _, entry := range entries {
		assert.False(t, strings.HasPrefix(entry.Name(), "sofa-gk-snap-"), "snapshot backup %q must be cleaned up", entry.Name())
	}
}

func TestHostEngineRunGatekeepersRelocatesBundleArgs(t *testing.T) {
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
	spec := runtime.GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: ws,
		BundleDir:        bundleDir,
	}

	failure, err := eng.RunGatekeepers(t.Context(), spec, []workerspec.GatekeeperConfig{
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
	failure, err = eng.RunGatekeepers(t.Context(), spec, []workerspec.GatekeeperConfig{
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

func TestHostEngineRunGatekeepersRelocationPassesHostPath(t *testing.T) {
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
	failure, err := eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: ws,
		BundleDir:        bundleDir,
	}, []workerspec.GatekeeperConfig{{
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

func TestHostEngineRunGatekeepersRejectsWorkingDirEscape(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	eng := hostTestEngine([]string{"PATH=" + os.Getenv("PATH")})
	ws := t.TempDir()
	marker := filepath.Join(ws, "ran.marker")

	for _, bad := range []string{"..", "../outside", "/tmp/absolute", "C:/windows", `sub\dir`} {
		_, err := eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
			HostWorkspaceDir: ws,
		}, []workerspec.GatekeeperConfig{{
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

	t.Run("run gatekeepers routes on sandbox runtime", func(t *testing.T) {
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

		_, err := dispatch.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
			HostWorkspaceDir: t.TempDir(),
		}, []workerspec.GatekeeperConfig{{
			Name:       "host-gk",
			Command:    []string{"sh", "-c", "printf host-gk"},
			WorkingDir: ".",
			Timeout:    "20s",
		}})
		require.NoError(t, err)
		assert.Empty(t, runner.recorded, "host runtime must not invoke the container engine")

		_, err = dispatch.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
			HostWorkspaceDir: t.TempDir(),
			HostOS:           "linux",
		}, []workerspec.GatekeeperConfig{{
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
}

// TestHostEngineStopNodeContainerBlankIsANoOp pins the frozen Engine precondition split (QC-009):
// the host engine owns no container, so a blank target is a no-op, while any real name must fail
// because the host engine can never stop one.
func TestHostEngineStopNodeContainerBlankIsANoOp(t *testing.T) {
	t.Parallel()

	engine := runtime.NewHostEngine(runtime.HostEngineOptions{})
	require.NoError(t, engine.StopNodeContainer(context.Background(), ""))
	require.NoError(t, engine.StopNodeContainer(context.Background(), "   "))

	err := engine.StopNodeContainer(context.Background(), "sofa-node-1-abcdef")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "host engine cannot stop container")
}

// TestHostEngineRunGatekeepersPinAllocatedDeviceVisibility pins QC-018's host half: the gatekeeper
// subprocess of a lease must observe exactly the assigned NVIDIA device IDs, and a CPU-only lease
// must observe none, even when the node's own environment already exports the full device set.
func TestHostEngineRunGatekeepersPinAllocatedDeviceVisibility(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	ws := t.TempDir()
	inherited := []string{
		"PATH=" + os.Getenv("PATH"),
		"CUDA_VISIBLE_DEVICES=0,1,2,3",
		"NVIDIA_VISIBLE_DEVICES=all",
	}
	eng := hostTestEngine(inherited)

	probe := func(t *testing.T, allocated []string) string {
		t.Helper()
		failure, err := eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
			HostWorkspaceDir: ws,
			AllocatedDevices: allocated,
		}, []workerspec.GatekeeperConfig{{
			Name: "device-visibility",
			Command: []string{"sh", "-c",
				`printf '%s|%s' "${CUDA_VISIBLE_DEVICES-<unset>}" "${NVIDIA_VISIBLE_DEVICES-<unset>}"; exit 7`},
			WorkingDir:     ".",
			Timeout:        "20s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.NotNil(t, failure, "the probe exits 7 on purpose so its environment is captured")
		return failure.Stdout
	}

	assert.Equal(t, "GPU-111,MIG-222|all", probe(t, []string{"GPU-111", "MIG-222"}),
		"an assigned lease must see only the granted devices, never the inherited 0,1,2,3")
	assert.Equal(t, "|none", probe(t, nil),
		"a CPU-only lease must not observe any accelerator")

	failure, err := eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: ws,
		AllocatedDevices: []string{"GPU-111", "GPU-111"},
	}, []workerspec.GatekeeperConfig{{
		Name:           "duplicate-assignment",
		Command:        []string{"sh", "-c", "exit 0"},
		WorkingDir:     ".",
		Timeout:        "20s",
		ExpectExitCode: 0,
	}})
	require.Error(t, err, "an invalid assignment must refuse to run the gatekeeper")
	assert.Nil(t, failure)
	assert.Contains(t, err.Error(), "more than once")
}
