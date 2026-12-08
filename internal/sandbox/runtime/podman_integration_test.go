//go:build integration

package runtime_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const integrationAlpineImage = "alpine:latest"

func TestPodmanIntegrationDetectPlatform(t *testing.T) {
	eng := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{})
	platform, err := eng.DetectPlatform(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "linux", platform.OS)
	assert.Contains(t, []string{"amd64", "arm64"}, platform.Arch)
	require.NoError(t, platform.Validate())
}

func TestPodmanIntegrationWritablePathsMountIsolation(t *testing.T) {
	ws := initIntegrationGitRepo(t)

	// 1. Writing inside /workspace/allowed/ok.txt succeeds on host.
	okArgs, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
		Sandbox:           sandboxspec.SandboxConfig{Runtime: "podman", Image: integrationAlpineImage, Network: "none"},
		HostOS:            "linux",
		ForAgentSession:   false,
		Entrypoint:        "sh",
		Args:              []string{"-c", "printf 'allowed-ok' > /workspace/allowed/ok.txt"},
		HostWorkspaceDir:  ws,
		ReadOnlyWorkspace: false,
		WritablePaths:     []string{"allowed/**"},
	})
	require.NoError(t, err)
	out, runErr := runPodmanCLI(t.Context(), okArgs...)
	require.NoError(t, runErr, "expected allowed write to succeed, output: %s", out)

	gotOK, err := os.ReadFile(filepath.Join(ws, "allowed", "ok.txt"))
	require.NoError(t, err)
	assert.Equal(t, "allowed-ok", string(gotOK))

	// 2. Writing /workspace/forbidden.txt fails with Read-only file system.
	forbiddenArgs, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
		Sandbox:           sandboxspec.SandboxConfig{Runtime: "podman", Image: integrationAlpineImage, Network: "none"},
		HostOS:            "linux",
		ForAgentSession:   false,
		Entrypoint:        "sh",
		Args:              []string{"-c", "echo bad > /workspace/forbidden.txt"},
		HostWorkspaceDir:  ws,
		ReadOnlyWorkspace: false,
		WritablePaths:     []string{"allowed/**"},
	})
	require.NoError(t, err)
	out, runErr = runPodmanCLI(t.Context(), forbiddenArgs...)
	require.Error(t, runErr)
	assert.Contains(t, out, "Read-only file system")
	_, statErr := os.Stat(filepath.Join(ws, "forbidden.txt"))
	assert.ErrorIs(t, statErr, os.ErrNotExist)

	// 3. Writing /workspace/.git/HEAD fails with Read-only file system even when workspace is unrestricted.
	gitWriteArgs, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
		Sandbox:           sandboxspec.SandboxConfig{Runtime: "podman", Image: integrationAlpineImage, Network: "none"},
		HostOS:            "linux",
		ForAgentSession:   false,
		Entrypoint:        "sh",
		Args:              []string{"-c", "echo hijack > /workspace/.git/HEAD"},
		HostWorkspaceDir:  ws,
		ReadOnlyWorkspace: false,
		WritablePaths:     nil,
	})
	require.NoError(t, err)
	out, runErr = runPodmanCLI(t.Context(), gitWriteArgs...)
	require.Error(t, runErr)
	assert.Contains(t, out, "Read-only file system")
	headBytes, err := os.ReadFile(filepath.Join(ws, ".git", "HEAD"))
	require.NoError(t, err)
	assert.NotContains(t, string(headBytes), "hijack")
}

func TestPodmanIntegrationDetachedExecStdinAndExitCodes(t *testing.T) {
	ws := initIntegrationGitRepo(t)
	eng := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{})

	cid, err := eng.StartDetached(t.Context(), runtime.SessionMountLayout{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: integrationAlpineImage, Network: "none"},
		HostOS:           "linux",
		Entrypoint:       "sleep",
		Args:             []string{"30"},
		HostWorkspaceDir: ws,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = eng.RemoveContainer(cleanupCtx, cid)
	})

	// 1. Exec with JSON via stdin, env var, stdout & stderr.
	res, err := eng.Exec(
		t.Context(),
		cid,
		".",
		[]string{"sh", "-c", `cat; printf '|env=%s' "$TEST_VAR"; echo err-msg >&2`},
		map[string]string{"TEST_VAR": "ok"},
		strings.NewReader(`{"hello":"sofa"}`),
	)
	require.NoError(t, err)
	assert.Equal(t, 0, res.ExitCode)
	assert.Equal(t, `{"hello":"sofa"}|env=ok`, res.Stdout)
	assert.Contains(t, res.Stderr, "err-msg")

	// 2. Non-zero exit code returned in ExecResult with err == nil.
	resFail, err := eng.Exec(
		t.Context(),
		cid,
		".",
		[]string{"sh", "-c", "echo fail-out; echo fail-err >&2; exit 42"},
		nil,
		nil,
	)
	require.NoError(t, err)
	assert.Equal(t, 42, resFail.ExitCode)
	assert.Contains(t, resFail.Stdout, "fail-out")
	assert.Contains(t, resFail.Stderr, "fail-err")

	// 3. Timeout returns non-nil context error.
	timeoutCtx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	_, err = eng.Exec(timeoutCtx, cid, ".", []string{"sleep", "10"}, nil, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestPodmanIntegrationRunGatekeepers(t *testing.T) {
	eng := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{
		GitAdapter: git.NewCLIAdapter(git.CLIAdapterOptions{}),
	})
	sbCfg := sandboxspec.SandboxConfig{
		Runtime: "podman",
		Image:   integrationAlpineImage,
		Network: "none",
	}

	t.Run("passing gatekeeper preserves pre-existing worker edit", func(t *testing.T) {
		ws := initIntegrationGitRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(ws, "allowed"), 0o755))
		workerFile := filepath.Join(ws, "allowed", "worker_edit.txt")
		require.NoError(t, os.WriteFile(workerFile, []byte("worker-v1\n"), 0o644))

		failure, err := eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
			Sandbox:          sbCfg,
			HostWorkspaceDir: ws,
			HostOS:           "linux",
		}, []workerspec.GatekeeperConfig{
			{
				Name:             "verify-worker-file",
				Command:          []string{"sh", "-c", "grep -q worker-v1 /workspace/allowed/worker_edit.txt"},
				WorkingDir:       ".",
				Timeout:          "20s",
				ExpectExitCode:   0,
				RequireCleanTree: true,
			},
		})
		require.NoError(t, err)
		assert.Nil(t, failure)

		got, err := os.ReadFile(workerFile)
		require.NoError(t, err)
		assert.Equal(t, "worker-v1\n", string(got))
	})

	t.Run("failing exit code stops pipeline and reports details", func(t *testing.T) {
		ws := initIntegrationGitRepo(t)
		failure, err := eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
			Sandbox:          sbCfg,
			HostWorkspaceDir: ws,
			HostOS:           "linux",
		}, []workerspec.GatekeeperConfig{
			{
				Name:             "unit-tests",
				Command:          []string{"sh", "-c", "echo test-out; echo test-err >&2; exit 7"},
				WorkingDir:       ".",
				Timeout:          "20s",
				ExpectExitCode:   0,
				RequireCleanTree: true,
			},
		})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Equal(t, "unit-tests", failure.Name)
		assert.Equal(t, 7, failure.ExitCode)
		assert.Equal(t, 0, failure.ExpectedExitCode)
		assert.False(t, failure.TimedOut)
		assert.Contains(t, failure.Stdout, "test-out")
		assert.Contains(t, failure.Stderr, "test-err")
	})

	t.Run("timeout cancels gatekeeper and reports TimedOut", func(t *testing.T) {
		ws := initIntegrationGitRepo(t)
		failure, err := eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
			Sandbox:          sbCfg,
			HostWorkspaceDir: ws,
			HostOS:           "linux",
		}, []workerspec.GatekeeperConfig{
			{
				Name:             "slow-check",
				Command:          []string{"sleep", "15"},
				WorkingDir:       ".",
				Timeout:          "1s",
				ExpectExitCode:   0,
				RequireCleanTree: true,
			},
		})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Equal(t, "slow-check", failure.Name)
		assert.True(t, failure.TimedOut)
	})

	t.Run("require_clean_worktree catches garbage and restores mutated pre-existing worker edit", func(t *testing.T) {
		ws := initIntegrationGitRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(ws, "allowed"), 0o755))
		workerFile := filepath.Join(ws, "allowed", "worker_edit.txt")
		const expectedWorkerContent = "exact-worker-content\n"
		require.NoError(t, os.WriteFile(workerFile, []byte(expectedWorkerContent), 0o644))

		failure, err := eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
			Sandbox:          sbCfg,
			HostWorkspaceDir: ws,
			HostOS:           "linux",
		}, []workerspec.GatekeeperConfig{
			{
				Name:             "sneaky-gatekeeper",
				Command:          []string{"sh", "-c", "echo junk > /workspace/garbage.txt && echo mutated > /workspace/allowed/worker_edit.txt"},
				WorkingDir:       ".",
				Timeout:          "20s",
				ExpectExitCode:   0,
				RequireCleanTree: true,
			},
		})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Equal(t, "sneaky-gatekeeper", failure.Name)
		assert.Equal(t, []string{"allowed/worker_edit.txt", "garbage.txt"}, failure.DirtyFiles)

		_, garbageErr := os.Stat(filepath.Join(ws, "garbage.txt"))
		assert.ErrorIs(t, garbageErr, os.ErrNotExist)

		gotWorkerContent, err := os.ReadFile(workerFile)
		require.NoError(t, err)
		assert.Equal(t, expectedWorkerContent, string(gotWorkerContent))
	})
}

func initIntegrationGitRepo(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	for _, args := range [][]string{
		{"init"},
		{"config", "user.name", "tester"},
		{"config", "user.email", "tester@example.invalid"},
		{"config", "commit.gpgsign", "false"},
		{"config", "core.autocrlf", "false"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = ws
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, string(out))
	}
	require.NoError(t, os.WriteFile(filepath.Join(ws, "README.md"), []byte("hello\n"), 0o644))
	for _, args := range [][]string{
		{"add", "-A"},
		{"commit", "-m", "initial"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = ws
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, string(out))
	}
	return ws
}

func runPodmanCLI(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "podman", args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// requirePodmanIntegration skips the test when a real podman runtime is unavailable.
func requirePodmanIntegration(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skipf("podman is not installed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if out, err := runPodmanCLI(ctx, "info", "--format", "{{.Host.OS}}"); err != nil {
		t.Skipf("podman info failed, skipping integration test: %v (%s)", err, strings.TrimSpace(out))
	}
}

// requireIntegrationImage skips the test when image cannot be used locally.
func requireIntegrationImage(t *testing.T, image string) {
	t.Helper()
	if _, err := runPodmanCLI(t.Context(), "image", "exists", image); err == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if out, err := runPodmanCLI(ctx, "pull", image); err != nil {
		t.Skipf("image %q is not available: %v (%s)", image, err, strings.TrimSpace(out))
	}
}

// integrationRuntimeInventory snapshots every container and volume name on the host, keyed by kind
// so unrelated sessions are never mistaken for this test's resources.
func integrationRuntimeInventory(t *testing.T) map[string]struct{} {
	t.Helper()
	inventory := map[string]struct{}{}
	for _, probe := range []struct {
		kind string
		args []string
	}{
		{kind: "container", args: []string{"ps", "-a", "--format", "{{.Names}}"}},
		{kind: "volume", args: []string{"volume", "ls", "--format", "{{.Name}}"}},
	} {
		stdout, err := runPodmanCLI(t.Context(), probe.args...)
		require.NoError(t, err, "podman %v: %s", probe.args, stdout)
		for _, line := range strings.Split(stdout, "\n") {
			if name := strings.TrimSpace(line); name != "" {
				inventory[probe.kind+":"+name] = struct{}{}
			}
		}
	}
	return inventory
}

// integrationRuntimeDelta returns the inventory entries created since baseline.
func integrationRuntimeDelta(t *testing.T, baseline map[string]struct{}) map[string]struct{} {
	t.Helper()
	delta := map[string]struct{}{}
	for key := range integrationRuntimeInventory(t) {
		if _, existed := baseline[key]; !existed {
			delta[key] = struct{}{}
		}
	}
	return delta
}

// startNestedIntegrationSandbox starts a primary container that runs a Podman remote client against
// a real nested engine sidecar. The primary image is the nested engine image on purpose: it ships
// the Podman client required to reach the sidecar socket through CONTAINER_HOST.
func startNestedIntegrationSandbox(t *testing.T, mainName, workspaceDir string) *runtime.PodmanEngine {
	t.Helper()

	eng := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{
		GitAdapter: git.NewCLIAdapter(git.CLIAdapterOptions{}),
	})
	// Bounded fallback cleanup is registered before startup so a failed start cannot leak.
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
		defer cancel()
		_ = eng.RemoveContainer(cleanupCtx, mainName)
	})

	_, err := eng.StartDetached(t.Context(), runtime.SessionMountLayout{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   sandboxspec.DefaultNestedPodmanImage,
			Network: "bridge",
			ContainerNesting: &sandboxspec.ContainerNestingSpec{
				Runtime:        "podman",
				Image:          sandboxspec.DefaultNestedPodmanImage,
				Privileged:     true,
				StartupTimeout: "180s",
			},
		},
		HostOS:           "linux",
		ContainerName:    mainName,
		Entrypoint:       "sleep",
		Args:             []string{"1800"},
		HostWorkspaceDir: workspaceDir,
	})
	require.NoError(t, err)
	return eng
}

// TestPodmanIntegrationNestedContainerEngine exercises a real nested container engine: nested
// container execution through the shared socket, shared /tmp and workspace mounts, and inner port
// publication through the shared network namespace.
func TestPodmanIntegrationNestedContainerEngine(t *testing.T) {
	requirePodmanIntegration(t)
	requireIntegrationImage(t, sandboxspec.DefaultNestedPodmanImage)
	requireIntegrationImage(t, integrationAlpineImage)

	ws := initIntegrationGitRepo(t)
	baseline := integrationRuntimeInventory(t)
	mainName := "sofa-itest-nested-" + uuid.NewString()[:8]
	eng := startNestedIntegrationSandbox(t, mainName, ws)

	owned := integrationRuntimeDelta(t, baseline)
	require.NotEmpty(t, owned, "the sidecar, its volumes, and the primary container must be visible while running")

	t.Run("nested engine runs a container", func(t *testing.T) {
		cctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		res, err := eng.Exec(cctx, mainName, ".", []string{"podman", "run", "--rm", integrationAlpineImage, "echo", "nested-ok"}, nil, nil)
		require.NoError(t, err)
		require.Equal(t, 0, res.ExitCode, "nested podman run failed: %s", res.Stderr)
		assert.Contains(t, res.Stdout, "nested-ok")
	})

	t.Run("shared tmp volume is visible to a nested run", func(t *testing.T) {
		cctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		script := strings.Join([]string{
			"mkdir -p /tmp/sofa-nested-itest",
			"printf 'hello-from-sandbox' > /tmp/sofa-nested-itest/hello.txt",
			"podman run --rm -v /tmp/sofa-nested-itest:/data:ro " + integrationAlpineImage + " cat /data/hello.txt",
		}, " && ")
		res, err := eng.Exec(cctx, mainName, ".", []string{"sh", "-c", script}, nil, nil)
		require.NoError(t, err)
		require.Equal(t, 0, res.ExitCode, "shared /tmp nested run failed: %s", res.Stderr)
		assert.Contains(t, res.Stdout, "hello-from-sandbox")
	})

	t.Run("workspace mount is visible to a nested run", func(t *testing.T) {
		cctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		res, err := eng.Exec(cctx, mainName, ".", []string{"podman", "run", "--rm",
			"-v", "/workspace:/ws:ro", integrationAlpineImage, "cat", "/ws/README.md"}, nil, nil)
		require.NoError(t, err)
		require.Equal(t, 0, res.ExitCode, "workspace nested run failed: %s", res.Stderr)
		assert.Contains(t, res.Stdout, "hello")
	})

	t.Run("inner published port is reachable on the shared loopback", func(t *testing.T) {
		cctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		inner := `while true; do { printf "HTTP/1.0 200 OK\r\nContent-Length: 15\r\n\r\nnested-port-ok\n"; } | nc -l -p 18080; done`
		startScript := "podman run -d --name sofa-nested-web -p 18080:18080 " + integrationAlpineImage + " sh -c " + strconv.Quote(inner)
		res, err := eng.Exec(cctx, mainName, ".", []string{"sh", "-c", startScript}, nil, nil)
		require.NoError(t, err)
		require.Equal(t, 0, res.ExitCode, "inner port publish failed: %s", res.Stderr)

		// Probe from another nested container that shares the sidecar network namespace.
		var body string
		for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); {
			probe, probeErr := eng.Exec(cctx, mainName, ".", []string{"podman", "run", "--rm", "--network=host",
				integrationAlpineImage, "wget", "-qO-", "http://127.0.0.1:18080"}, nil, nil)
			if probeErr == nil && probe.ExitCode == 0 && strings.Contains(probe.Stdout, "nested-port-ok") {
				body = probe.Stdout
				break
			}
			time.Sleep(3 * time.Second)
		}
		assert.Contains(t, body, "nested-port-ok",
			"an inner published port must be reachable at 127.0.0.1:18080 on the shared network namespace")
	})
}

// TestPodmanIntegrationNestedContainerEngineRemoveContainerLeavesNoArtifacts verifies that removing
// the primary container destroys exactly the resources this test created, including anonymous
// image-store volumes, while leaving unrelated host resources untouched.
func TestPodmanIntegrationNestedContainerEngineRemoveContainerLeavesNoArtifacts(t *testing.T) {
	requirePodmanIntegration(t)
	requireIntegrationImage(t, sandboxspec.DefaultNestedPodmanImage)

	ws := initIntegrationGitRepo(t)
	baseline := integrationRuntimeInventory(t)
	mainName := "sofa-itest-cleanup-" + uuid.NewString()[:8]
	eng := startNestedIntegrationSandbox(t, mainName, ws)

	owned := integrationRuntimeDelta(t, baseline)
	require.NotEmpty(t, owned, "the sidecar, its volumes, and the primary container must be visible while running")

	cleanupCtx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()
	require.NoError(t, eng.RemoveContainer(cleanupCtx, mainName))

	remaining := integrationRuntimeInventory(t)
	for key := range owned {
		assert.NotContains(t, remaining, key, "leaked nested-container artifact %q after RemoveContainer", key)
	}
	// Unrelated host resources must survive: only this test's delta is removed.
	assert.Subset(t, remaining, baseline, "unrelated containers and volumes must not be removed")
}

// TestPodmanIntegrationAssignedDeviceReachesRuntime pins the CDI boundary against a real podman:
// the granted device id is handed to the runtime as a CDI device reference, so a host that does
// not publish it fails the launch loudly instead of starting a workload with unrestricted device
// access. On a GPU host that publishes the id the container is started and inspected instead.
func TestPodmanIntegrationAssignedDeviceReachesRuntime(t *testing.T) {
	requirePodmanIntegration(t)
	requireIntegrationImage(t, integrationAlpineImage)

	const deviceID = "GPU-066-integration"
	ws := t.TempDir()
	args, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   integrationAlpineImage,
			Network: "none",
			Resources: &sandboxspec.ResourcesSpec{
				CPUs:    "1",
				Memory:  "1g",
				Devices: []sandboxspec.DeviceSpec{{Name: "nvidia/gpu", Count: 1}},
			},
		},
		HostOS:           "linux",
		HostWorkspaceDir: ws,
		AllocatedDevices: []sandboxspec.AllocatedDevice{{Vendor: "nvidia", Type: "gpu", ID: deviceID}},
	})
	require.NoError(t, err)
	require.Contains(t, args, "--device")
	require.Contains(t, args, "nvidia.com/gpu="+deviceID)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, runErr := runPodmanCLI(ctx, args...)
	lowered := strings.ToLower(out)
	require.Error(t, runErr)
	assert.Contains(t, lowered, strings.ToLower(deviceID),
		"podman must reject the exact CDI reference the scheduler granted, got: %s", out)
}
