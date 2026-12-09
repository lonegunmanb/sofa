package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestComputeWorkspaceMounts(t *testing.T) {
	t.Parallel()

	t.Run("qc mode mounts single read-only workspace", func(t *testing.T) {
		t.Parallel()
		ws := newFakeGitDir(t)
		mounts, err := runtime.ComputeWorkspaceMounts(ws, true, []string{"docs/**"})
		require.NoError(t, err)
		assert.Equal(t, []runtime.BindMount{
			{Source: ws, Target: "/workspace", ReadOnly: true},
		}, mounts)
	})

	t.Run("work mode with nil writable_paths mounts rw workspace and trailing ro .git", func(t *testing.T) {
		t.Parallel()
		ws := newFakeGitDir(t)
		mounts, err := runtime.ComputeWorkspaceMounts(ws, false, nil)
		require.NoError(t, err)
		assert.Equal(t, []runtime.BindMount{
			{Source: ws, Target: "/workspace", ReadOnly: false},
			{Source: filepath.Join(ws, ".git"), Target: "/workspace/.git", ReadOnly: true},
		}, mounts)
	})

	t.Run("work mode with empty slice mounts single ro workspace", func(t *testing.T) {
		t.Parallel()
		ws := newFakeGitDir(t)
		mounts, err := runtime.ComputeWorkspaceMounts(ws, false, []string{})
		require.NoError(t, err)
		assert.Equal(t, []runtime.BindMount{
			{Source: ws, Target: "/workspace", ReadOnly: true},
		}, mounts)
	})

	t.Run("work mode with multi-segment paths auto-creates missing dirs and deduplicates", func(t *testing.T) {
		t.Parallel()
		ws := newFakeGitDir(t)
		mounts, err := runtime.ComputeWorkspaceMounts(ws, false, []string{"docs/spec.md", "internal/**/*.go", "internal/other.go"})
		require.NoError(t, err)

		docsInfo, err := os.Stat(filepath.Join(ws, "docs"))
		require.NoError(t, err)
		assert.True(t, docsInfo.IsDir())
		internalInfo, err := os.Stat(filepath.Join(ws, "internal"))
		require.NoError(t, err)
		assert.True(t, internalInfo.IsDir())

		assert.Equal(t, []runtime.BindMount{
			{Source: ws, Target: "/workspace", ReadOnly: true},
			{Source: filepath.Join(ws, "docs"), Target: "/workspace/docs", ReadOnly: false},
			{Source: filepath.Join(ws, "internal"), Target: "/workspace/internal", ReadOnly: false},
			{Source: filepath.Join(ws, ".git"), Target: "/workspace/.git", ReadOnly: true},
		}, mounts)
	})

	t.Run("single-segment literal root file mounts rw when present and falls back when absent", func(t *testing.T) {
		t.Parallel()
		ws := newFakeGitDir(t)
		goMod := filepath.Join(ws, "go.mod")
		require.NoError(t, os.WriteFile(goMod, []byte("module test\n"), 0o644))

		mounts, err := runtime.ComputeWorkspaceMounts(ws, false, []string{"go.mod", "docs/**"})
		require.NoError(t, err)
		assert.Equal(t, []runtime.BindMount{
			{Source: ws, Target: "/workspace", ReadOnly: true},
			{Source: goMod, Target: "/workspace/go.mod", ReadOnly: false},
			{Source: filepath.Join(ws, "docs"), Target: "/workspace/docs", ReadOnly: false},
			{Source: filepath.Join(ws, ".git"), Target: "/workspace/.git", ReadOnly: true},
		}, mounts)

		// Missing root file falls back to /workspace:rw + /.git:ro.
		mountsFallback, err := runtime.ComputeWorkspaceMounts(ws, false, []string{"new_root_file.txt", "docs/**"})
		require.NoError(t, err)
		assert.Equal(t, []runtime.BindMount{
			{Source: ws, Target: "/workspace", ReadOnly: false},
			{Source: filepath.Join(ws, ".git"), Target: "/workspace/.git", ReadOnly: true},
		}, mountsFallback)
	})

	t.Run("root-level wildcards fall back to rw workspace plus ro .git", func(t *testing.T) {
		t.Parallel()
		ws := newFakeGitDir(t)
		for _, pat := range []string{"*.md", "*", "**", ".", "v?.txt"} {
			mounts, err := runtime.ComputeWorkspaceMounts(ws, false, []string{pat})
			require.NoError(t, err, pat)
			assert.Equal(t, []runtime.BindMount{
				{Source: ws, Target: "/workspace", ReadOnly: false},
				{Source: filepath.Join(ws, ".git"), Target: "/workspace/.git", ReadOnly: true},
			}, mounts, pat)
		}
	})

	t.Run("rejects whitespace-only writable_paths entries", func(t *testing.T) {
		t.Parallel()
		ws := newFakeGitDir(t)
		for _, blank := range []string{"   ", "\t", "\n"} {
			_, err := runtime.ComputeWorkspaceMounts(ws, false, []string{"docs/**", blank})
			require.Error(t, err, "expected error for %q", blank)
			assert.Contains(t, err.Error(), "must not be empty", blank)
		}
	})

	t.Run("rejects .git and escaping writable_paths", func(t *testing.T) {
		t.Parallel()
		ws := newFakeGitDir(t)
		for _, bad := range []string{".git", ".git/**", ".git/HEAD", "../outside/**", "/etc/passwd", `docs\spec.md`, ""} {
			_, err := runtime.ComputeWorkspaceMounts(ws, false, []string{bad})
			require.Error(t, err, "expected error for %q", bad)
		}
	})
}

func TestBuildRunArgsMatrixAndGuards(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	userMountDir := t.TempDir()
	bundleDir := t.TempDir()
	skillsDir := t.TempDir()
	importsDir := t.TempDir()
	artifactsDir := t.TempDir()
	toolsDir := t.TempDir()
	harnessDir := t.TempDir()
	sessionStoreDir := t.TempDir()
	pluginSockDir := t.TempDir()

	cfg := sandboxspec.SandboxConfig{
		Runtime: "podman",
		Image:   "alpine:latest",
		Network: "bridge",
		Mounts: []sandboxspec.MountSpec{
			{Source: userMountDir, Target: "/opt/cache", ReadOnly: true},
		},
		Resources: &sandboxspec.ResourcesSpec{
			CPUs:   "2",
			Memory: "4g",
		},
	}

	args, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
		Sandbox:           cfg,
		HostOS:            "windows",
		ContainerName:     "sofa-worker-1",
		Detached:          true,
		PublishPluginPort: true,
		ForAgentSession:   true,
		Entrypoint:        "/.sofa/harness/sofa-harness-copilot",
		WorkingDir:        ".",
		Args:              []string{"--stdio"},
		HostWorkspaceDir:  ws,
		ReadOnlyWorkspace: false,
		WritablePaths:     []string{"docs/spec.md", "internal/**"},
		BundleDir:         bundleDir,
		SkillsDir:         skillsDir,
		ImportsDir:        importsDir,
		ArtifactsDir:      artifactsDir,
		ToolsDir:          toolsDir,
		HarnessDir:        harnessDir,
		SessionStoreDir:   sessionStoreDir,
		PluginSocketDir:   pluginSockDir,
	})
	require.NoError(t, err)

	// Verify base flags & zero secret env vars.
	assert.Equal(t, "run", args[0])
	assert.Contains(t, args, "--rm")
	// Only the shared node container runs its keeper as PID 1 (see SharedNodeContainer); any other
	// detached session container, such as this detached agent harness, still needs --init to reap
	// orphans.
	assert.Contains(t, args, "--init", "detached non-shared sessions must still reap orphans")
	assert.Contains(t, args, "-d")

	sharedArgs, sharedErr := runtime.BuildRunArgs(runtime.SessionMountLayout{
		Sandbox:             cfg,
		HostOS:              "windows",
		ContainerName:       "sofa-node-1",
		Detached:            true,
		SharedNodeContainer: true,
		PublishPluginPort:   true,
		ForAgentSession:     true,
		WorkingDir:          ".",
		Args:                []string{"-c", "sleep", "infinity"},
		HostWorkspaceDir:    ws,
	})
	require.NoError(t, sharedErr)
	assert.NotContains(t, sharedArgs, "--init", "the shared node container must run its keeper as PID 1")

	// Non-detached (foreground) sessions still request --init so PID 1 reaps orphans.
	fgArgs, fgErr := runtime.BuildRunArgs(runtime.SessionMountLayout{
		Sandbox:          cfg,
		HostOS:           "linux",
		ContainerName:    "sofa-foreground-1",
		ForAgentSession:  true,
		HostWorkspaceDir: ws,
	})
	require.NoError(t, fgErr)
	assert.Contains(t, fgArgs, "--init")

	envVars := collectFlagValues(args, "-e")
	assert.Equal(t, []string{
		"HOME=/tmp/sofa-home",
		"TMPDIR=/tmp",
		"GIT_OPTIONAL_LOCKS=0",
	}, envVars)

	assertFlagPair(t, args, "-w", "/workspace")
	assertFlagPair(t, args, "--network", "bridge")
	assertFlagPair(t, args, "--cpus", "2")
	assertFlagPair(t, args, "--memory", "4g")
	assertFlagPair(t, args, "--name", "sofa-worker-1")
	assertFlagPair(t, args, "-p", "127.0.0.1::19500")
	assertFlagPair(t, args, "--entrypoint", "/.sofa/harness/sofa-harness-copilot")

	mounts := collectFlagValues(args, "-v")
	require.NotEmpty(t, mounts)
	assert.Equal(t, filepath.Join(ws, ".git")+":/workspace/.git:ro", mounts[len(mounts)-1], "/workspace/.git:ro must be final mount")
	assert.Contains(t, mounts, userMountDir+":/opt/cache:ro")
	assert.Contains(t, mounts, bundleDir+":/.sofa/bundle:ro")
	assert.Contains(t, mounts, skillsDir+":/.sofa/skills:ro")
	assert.Contains(t, mounts, importsDir+":/.sofa/imports:ro")
	assert.Contains(t, mounts, artifactsDir+":/.sofa/artifacts:rw")
	assert.Contains(t, mounts, toolsDir+":/.sofa/tools:ro")
	assert.Contains(t, mounts, harnessDir+":/.sofa/harness:ro")
	assert.Contains(t, mounts, sessionStoreDir+":/.sofa/session-store:rw")
	assert.Contains(t, mounts, pluginSockDir+":/.sofa/plugin:rw")
	assert.Contains(t, mounts, ws+":/workspace:ro")
	assert.Contains(t, mounts, filepath.Join(ws, "docs")+":/workspace/docs:rw")
	assert.Contains(t, mounts, filepath.Join(ws, "internal")+":/workspace/internal:rw")

	// Image + trailing Args at end.
	require.GreaterOrEqual(t, len(args), 2)
	assert.Equal(t, []string{"alpine:latest", "--stdio"}, args[len(args)-2:])

	// ReadOnlyArtifacts mounts artifacts :ro even when workspace is :rw (gatekeeper mode).
	gkArgs, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
		Sandbox:           sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
		HostOS:            "windows",
		ForAgentSession:   false,
		HostWorkspaceDir:  ws,
		ArtifactsDir:      artifactsDir,
		ReadOnlyArtifacts: true,
	})
	require.NoError(t, err)
	assert.Contains(t, collectFlagValues(gkArgs, "-v"), artifactsDir+":/.sofa/artifacts:ro")

	// Cross-platform Agent network guard: Windows & macOS reject network = "none" for Agent sessions.
	for _, hostOS := range []string{"windows", "darwin"} {
		_, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
			HostOS:           hostOS,
			ForAgentSession:  true,
			HostWorkspaceDir: ws,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "none")
	}

	// Linux Agent session allows network = "none" (UDS over /.sofa/plugin).
	_, err = runtime.BuildRunArgs(runtime.SessionMountLayout{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
		HostOS:           "linux",
		ForAgentSession:  true,
		HostWorkspaceDir: ws,
	})
	require.NoError(t, err)

	// HandshakeEnv allows only SOFA_HARNESS_PLUGIN and PLUGIN_* keys.
	hsArgs, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		HostOS:           "windows",
		ForAgentSession:  true,
		HostWorkspaceDir: ws,
		HandshakeEnv: []string{
			"SOFA_HARNESS_PLUGIN=sofa-harness-v1",
			"PLUGIN_MIN_PORT=19500",
			"PLUGIN_MAX_PORT=19500",
			"PLUGIN_CLIENT_CERT=-----BEGIN CERTIFICATE-----\nabc\n-----END CERTIFICATE-----\n",
		},
	})
	require.NoError(t, err)
	hsEnv := collectFlagValues(hsArgs, "-e")
	assert.Contains(t, hsEnv, "SOFA_HARNESS_PLUGIN=sofa-harness-v1")
	assert.Contains(t, hsEnv, "PLUGIN_MIN_PORT=19500")
	assert.Contains(t, hsEnv, "PLUGIN_MAX_PORT=19500")

	for _, forbidden := range []string{
		"OPENAI_API_KEY=sk-secret",
		"GITHUB_TOKEN=ghp-secret",
		"SOFA_HARNESS_PLUGIN_EXTRA=nope",
		"NO_EQUALS",
		"=empty-key",
	} {
		_, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
			HostOS:           "windows",
			ForAgentSession:  true,
			HostWorkspaceDir: ws,
			HandshakeEnv:     []string{forbidden},
		})
		require.Error(t, err, "expected HandshakeEnv %q to be rejected", forbidden)
	}
}

// Issue #4: podman run defaults to --http-proxy=true, forwarding host proxy variables
// rewritten to http://_gateway:<port>, which is unresolvable inside Linux containers.
func TestBuildRunArgsDisablesPodmanHTTPProxyInjection(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)

	modes := []struct {
		name   string
		layout runtime.SessionMountLayout
	}{
		{
			name: "work",
			layout: runtime.SessionMountLayout{
				Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
				HostOS:           "windows",
				ForAgentSession:  true,
				HostWorkspaceDir: ws,
			},
		},
		{
			name: "qc",
			layout: runtime.SessionMountLayout{
				Sandbox:           sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
				HostOS:            "windows",
				ForAgentSession:   true,
				HostWorkspaceDir:  ws,
				ReadOnlyWorkspace: true,
			},
		},
		{
			name: "gatekeeper",
			layout: runtime.SessionMountLayout{
				Sandbox:           sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
				HostOS:            "windows",
				ForAgentSession:   false,
				Entrypoint:        "sh",
				Args:              []string{"-c", "go test ./..."},
				HostWorkspaceDir:  ws,
				ReadOnlyArtifacts: true,
			},
		},
		{
			name: "external_tool",
			layout: runtime.SessionMountLayout{
				Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
				HostOS:           "linux",
				ForAgentSession:  true,
				Detached:         true,
				Args:             []string{"sleep", "30"},
				HostWorkspaceDir: ws,
			},
		},
	}

	for _, mode := range modes {
		mode := mode
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			args, err := runtime.BuildRunArgs(mode.layout)
			require.NoError(t, err)

			imageIdx := slices.Index(args, "alpine:latest")
			require.NotEqual(t, -1, imageIdx, "image must be present in %v", args)

			var flagIdx []int
			for i, arg := range args {
				if arg == "--http-proxy=false" {
					flagIdx = append(flagIdx, i)
				}
			}
			require.Len(t, flagIdx, 1, "expected exactly one --http-proxy=false in %v", args)
			assert.Less(t, flagIdx[0], imageIdx, "--http-proxy=false must precede the image argument")
		})
	}

	// Explicit HCL-driven proxy env entries must survive verbatim alongside the injected flag.
	explicitEnv := []string{
		"HTTP_PROXY=http://proxy.example:8080",
		"HTTPS_PROXY=https://proxy.example:8443",
		"NO_PROXY=localhost,127.0.0.1,.internal",
		"http_proxy=http://proxy.example:8080",
	}
	args, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		HostOS:           "windows",
		ForAgentSession:  true,
		HostWorkspaceDir: ws,
		Env:              explicitEnv,
	})
	require.NoError(t, err)
	assert.Contains(t, args, "--http-proxy=false")
	assert.Equal(t, []string{
		"HOME=/tmp/sofa-home",
		"TMPDIR=/tmp",
		"GIT_OPTIONAL_LOCKS=0",
		"HTTP_PROXY=http://proxy.example:8080",
		"HTTPS_PROXY=https://proxy.example:8443",
		"NO_PROXY=localhost,127.0.0.1,.internal",
		"http_proxy=http://proxy.example:8080",
	}, collectFlagValues(args, "-e"))

	// BuildRunArgs never synthesizes proxy env vars on its own.
	bareArgs, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		HostOS:           "windows",
		ForAgentSession:  true,
		HostWorkspaceDir: ws,
	})
	require.NoError(t, err)
	for _, entry := range collectFlagValues(bareArgs, "-e") {
		key, _, _ := strings.Cut(entry, "=")
		assert.NotContains(t, strings.ToUpper(key), "PROXY", "unexpected auto-injected proxy env %q", entry)
	}

	// Malformed explicit env entries are rejected.
	for _, bad := range []string{"NO_EQUALS", "=empty-key", ""} {
		_, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
			HostOS:           "windows",
			ForAgentSession:  true,
			HostWorkspaceDir: ws,
			Env:              []string{bad},
		})
		require.Error(t, err, "expected Env %q to be rejected", bad)
	}

	// The Podman-specific flag must not leak into other container runtimes.
	for _, runtimeName := range []string{"docker", "nerdctl", "kirk"} {
		otherArgs, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: runtimeName, Image: "alpine:latest", Network: "bridge"},
			HostOS:           "linux",
			ForAgentSession:  true,
			HostWorkspaceDir: ws,
		})
		require.NoError(t, err)
		assert.NotContains(t, otherArgs, "--http-proxy=false", runtimeName)
	}
}

type recordedCmd struct {
	args  []string
	stdin string
}

type scriptedCmdRunner struct {
	recorded []recordedCmd
	handler  func(ctx context.Context, bin string, args []string, stdin io.Reader) (string, string, int, error)
}

func (r *scriptedCmdRunner) Run(ctx context.Context, bin string, args []string, stdin io.Reader) (string, string, int, error) {
	var stdinText string
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		stdinText = string(b)
	}
	r.recorded = append(r.recorded, recordedCmd{args: append([]string(nil), args...), stdin: stdinText})
	if r.handler != nil {
		return r.handler(ctx, bin, args, strings.NewReader(stdinText))
	}
	return "", "", 0, nil
}

func TestPodmanEngineDetectPlatformAndExec(t *testing.T) {
	t.Parallel()

	t.Run("detects linux/amd64 and docker fallback x86_64/aarch64", func(t *testing.T) {
		t.Parallel()

		runner := &scriptedCmdRunner{
			handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
				if len(args) >= 3 && args[0] == "info" && args[2] == "{{.Version.OsArch}}" {
					return "linux/arm64\n", "", 0, nil
				}
				return "", "unexpected", 1, errors.New("unexpected")
			},
		}
		eng := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})
		p, err := eng.DetectPlatform(t.Context())
		require.NoError(t, err)
		assert.Equal(t, runtime.Platform{OS: "linux", Arch: "arm64"}, p)

		dockerFallback := &scriptedCmdRunner{
			handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
				if len(args) >= 3 && args[0] == "info" {
					switch args[2] {
					case "{{.OSType}}/{{.Architecture}}":
						return "linux/x86_64\n", "", 0, nil
					default:
						return "", "template error", 1, &exec.ExitError{}
					}
				}
				return "", "", 1, errors.New("unexpected")
			},
		}
		eng2 := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "docker", Runner: dockerFallback})
		p2, err := eng2.DetectPlatform(t.Context())
		require.NoError(t, err)
		assert.Equal(t, runtime.Platform{OS: "linux", Arch: "amd64"}, p2)
	})

	t.Run("exec returns non-zero exit code without error and respects context cancellation", func(t *testing.T) {
		t.Parallel()

		runner := &scriptedCmdRunner{
			handler: func(ctx context.Context, _ string, args []string, stdin io.Reader) (string, string, int, error) {
				if ctx.Err() != nil {
					return "partial", "canceled", -1, ctx.Err()
				}
				return "out", "err", 2, nil
			},
		}
		eng := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})
		res, err := eng.Exec(t.Context(), "ctr-1", "/workspace/sub", []string{"/bin/sh", "-c", "cat"}, map[string]string{"B": "2", "A": "1"}, strings.NewReader(`{"ok":true}`))
		require.NoError(t, err)
		assert.Equal(t, 2, res.ExitCode)
		assert.Equal(t, "out", res.Stdout)
		assert.Equal(t, "err", res.Stderr)
		require.Len(t, runner.recorded, 1)
		assert.Equal(t, []string{"exec", "-i", "-w", "/workspace/sub", "-e", "A=1", "-e", "B=2", "ctr-1", "/bin/sh", "-c", "cat"}, runner.recorded[0].args)
		assert.Equal(t, `{"ok":true}`, runner.recorded[0].stdin)

		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = eng.Exec(canceledCtx, "ctr-1", "", []string{"echo"}, nil, nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})
}

func TestPodmanEngineRunGatekeepersSnapshotAndRestore(t *testing.T) {
	t.Parallel()

	// Initialize a real temporary git repository so StatusPaths & RevertPaths exercise real git semantics.
	ws := t.TempDir()
	runGitCmd(t, ws, "init")
	runGitCmd(t, ws, "config", "user.name", "tester")
	runGitCmd(t, ws, "config", "user.email", "tester@example.invalid")
	runGitCmd(t, ws, "config", "commit.gpgsign", "false")
	runGitCmd(t, ws, "config", "core.autocrlf", "false")

	require.NoError(t, os.MkdirAll(filepath.Join(ws, "allowed"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "clean.txt"), []byte("clean-head\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "deleted.txt"), []byte("to-delete\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "allowed", "worker_edit.txt"), []byte("head-v1\n"), 0o644))
	runGitCmd(t, ws, "add", "-A")
	runGitCmd(t, ws, "commit", "-m", "init")

	// Pre-gatekeeper Worker uncommitted edits:
	// 1. Modified tracked file
	const workerEditContent = "worker-modified-content\n"
	require.NoError(t, os.WriteFile(filepath.Join(ws, "allowed", "worker_edit.txt"), []byte(workerEditContent), 0o644))
	// 2. Untracked worker file
	const workerUntrackedContent = "worker-untracked\n"
	require.NoError(t, os.WriteFile(filepath.Join(ws, "allowed", "new_worker.txt"), []byte(workerUntrackedContent), 0o644))
	// 3. Deleted tracked file
	require.NoError(t, os.Remove(filepath.Join(ws, "deleted.txt")))

	runner := &scriptedCmdRunner{
		handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
			if len(args) > 0 && args[0] == "run" {
				// Simulate a misbehaving gatekeeper mutating workspace during execution:
				// - creates untracked garbage.txt
				// - overwrites allowed/worker_edit.txt
				// - reverts clean.txt? actually mutates clean.txt
				// - deletes allowed/new_worker.txt
				// - recreates deleted.txt
				_ = os.WriteFile(filepath.Join(ws, "garbage.txt"), []byte("junk"), 0o644)
				_ = os.WriteFile(filepath.Join(ws, "allowed", "worker_edit.txt"), []byte("corrupted-by-gk\n"), 0o644)
				_ = os.WriteFile(filepath.Join(ws, "clean.txt"), []byte("dirty-clean\n"), 0o644)
				_ = os.Remove(filepath.Join(ws, "allowed", "new_worker.txt"))
				_ = os.WriteFile(filepath.Join(ws, "deleted.txt"), []byte("zombie"), 0o644)
				return "gk stdout", "", 0, nil
			}
			return "", "", 0, nil
		},
	}

	eng := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{
		Runner:     runner,
		GitAdapter: git.NewCLIAdapter(git.CLIAdapterOptions{}),
	})

	gks := []workerspec.GatekeeperConfig{
		{
			Name:             "lint",
			Command:          []string{"sh", "-c", "echo ok"},
			WorkingDir:       ".",
			Timeout:          "30s",
			ExpectExitCode:   0,
			RequireCleanTree: true,
		},
		{
			Name:             "second-should-not-run",
			Command:          []string{"echo", "never"},
			WorkingDir:       ".",
			Timeout:          "30s",
			ExpectExitCode:   0,
			RequireCleanTree: true,
		},
	}

	failure, err := eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
		HostWorkspaceDir: ws,
		HostOS:           "windows",
	}, gks)
	require.NoError(t, err)
	require.NotNil(t, failure)
	assert.Equal(t, "lint", failure.Name)
	assert.Len(t, runner.recorded, 1, "subsequent gatekeeper must not execute after failure")
	assert.Equal(t, []string{
		"allowed/new_worker.txt",
		"allowed/worker_edit.txt",
		"clean.txt",
		"deleted.txt",
		"garbage.txt",
	}, failure.DirtyFiles)

	// Verify exact restoration of pre-gatekeeper workspace state!
	_, statGarbage := os.Stat(filepath.Join(ws, "garbage.txt"))
	assert.ErrorIs(t, statGarbage, os.ErrNotExist)
	_, statDeleted := os.Stat(filepath.Join(ws, "deleted.txt"))
	assert.ErrorIs(t, statDeleted, os.ErrNotExist)

	gotEdit, err := os.ReadFile(filepath.Join(ws, "allowed", "worker_edit.txt"))
	require.NoError(t, err)
	assert.Equal(t, workerEditContent, string(gotEdit))

	gotUntracked, err := os.ReadFile(filepath.Join(ws, "allowed", "new_worker.txt"))
	require.NoError(t, err)
	assert.Equal(t, workerUntrackedContent, string(gotUntracked))

	gotClean, err := os.ReadFile(filepath.Join(ws, "clean.txt"))
	require.NoError(t, err)
	assert.Equal(t, "clean-head\n", string(gotClean))
}

func TestPodmanEngineRunGatekeepersRelocatesBundleScripts(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	bundleDir := t.TempDir()

	// config/check.sh exists ONLY in bundleDir -> must relocate to /.sofa/bundle/config/check.sh.
	require.NoError(t, os.MkdirAll(filepath.Join(bundleDir, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bundleDir, "config", "check.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	// modules/sub/check.sh exists ONLY in bundleDir -> must relocate to /.sofa/bundle/modules/sub/check.sh.
	require.NoError(t, os.MkdirAll(filepath.Join(bundleDir, "modules", "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bundleDir, "modules", "sub", "check.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	// config/ws_check.sh exists in BOTH bundleDir and workspace -> must NOT shadow workspace file!
	require.NoError(t, os.WriteFile(filepath.Join(bundleDir, "config", "ws_check.sh"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "ws_check.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755))

	runner := &scriptedCmdRunner{}
	eng := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})

	failure, err := eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
		HostWorkspaceDir: ws,
		BundleDir:        bundleDir,
		HostOS:           "linux",
	}, []workerspec.GatekeeperConfig{
		{
			Name:       "bundle_sh",
			Command:    []string{"sh", "config/check.sh"},
			WorkingDir: ".",
			Timeout:    "10s",
		},
		{
			Name:       "mod_direct",
			Command:    []string{"modules/sub/check.sh", "--strict"},
			WorkingDir: ".",
			Timeout:    "10s",
		},
		{
			Name:       "workspace_precedence",
			Command:    []string{"sh", "config/ws_check.sh"},
			WorkingDir: ".",
			Timeout:    "10s",
		},
	})
	require.NoError(t, err)
	require.Nil(t, failure)
	require.Len(t, runner.recorded, 3)

	// 1. sh config/check.sh -> --entrypoint sh ... /.sofa/bundle/config/check.sh
	assertFlagPair(t, runner.recorded[0].args, "--entrypoint", "sh")
	assert.Equal(t, []string{"alpine:latest", "/.sofa/bundle/config/check.sh"}, runner.recorded[0].args[len(runner.recorded[0].args)-2:])

	// 2. modules/sub/check.sh --strict -> --entrypoint /.sofa/bundle/modules/sub/check.sh ... --strict
	assertFlagPair(t, runner.recorded[1].args, "--entrypoint", "/.sofa/bundle/modules/sub/check.sh")
	assert.Equal(t, []string{"alpine:latest", "--strict"}, runner.recorded[1].args[len(runner.recorded[1].args)-2:])

	// 3. sh config/ws_check.sh -> NOT relocated because /workspace/config/ws_check.sh exists
	assertFlagPair(t, runner.recorded[2].args, "--entrypoint", "sh")
	assert.Equal(t, []string{"alpine:latest", "config/ws_check.sh"}, runner.recorded[2].args[len(runner.recorded[2].args)-2:])
}

func newFakeGitDir(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".git"), 0o755))
	return ws
}

func collectFlagValues(args []string, flag string) []string {
	var out []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			out = append(out, args[i+1])
		}
	}
	return out
}

func assertFlagPair(t *testing.T, args []string, flag, expected string) {
	t.Helper()
	vals := collectFlagValues(args, flag)
	assert.Contains(t, vals, expected, "expected %s %s in %v", flag, expected, args)
}

func runGitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
}

func nestingSandboxConfig(outerRuntime, nestedRuntime string) sandboxspec.SandboxConfig {
	image := sandboxspec.DefaultNestedPodmanImage
	if nestedRuntime == "docker" {
		image = sandboxspec.DefaultNestedDockerImage
	}
	return sandboxspec.SandboxConfig{
		Runtime: outerRuntime,
		Image:   "alpine:latest",
		Network: "bridge",
		ContainerNesting: &sandboxspec.ContainerNestingSpec{
			Runtime:        nestedRuntime,
			Image:          image,
			Privileged:     true,
			StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
		},
	}
}

func nestingLayout(cfg sandboxspec.SandboxConfig, ws, mainName string) runtime.SessionMountLayout {
	return runtime.SessionMountLayout{
		Sandbox:           cfg,
		HostOS:            "linux",
		ContainerName:     mainName,
		Detached:          true,
		PublishPluginPort: true,
		WorkingDir:        ".",
		HostWorkspaceDir:  ws,
		ReadOnlyWorkspace: false,
	}
}

const (
	testNestingSidecar = "sofa-sc-0123456789ab"
	testNestingSockVol = "sofa-sock-0123456789ab"
	testNestingTmpVol  = "sofa-tmp-0123456789ab"
)

func TestBuildSidecarRunArgsPodmanMatrix(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	cfg.ContainerNesting.Resources = &sandboxspec.ResourcesSpec{CPUs: "2", Memory: "4g"}
	layout := nestingLayout(cfg, ws, "sofa-worker-1")
	layout.NestingStorageVolume = "sofa-store-work"

	args, err := runtime.BuildSidecarRunArgs(layout, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
	require.NoError(t, err)

	assert.Equal(t, "run", args[0])
	assert.Contains(t, args, "-d")
	assertFlagPair(t, args, "--name", testNestingSidecar)
	assertFlagPair(t, args, "--network", "bridge")
	assert.Contains(t, args, "--http-proxy=false", "outer podman must disable proxy injection on the sidecar")
	assert.Contains(t, args, "--privileged")
	assert.NotContains(t, args, "--security-opt")
	assert.NotContains(t, args, "--pid=host")

	// The sidecar owns the published plugin port; the primary container shares the netns.
	assertFlagPair(t, args, "-p", "127.0.0.1::19500")

	assertFlagPair(t, args, "--cpus", "2")
	assertFlagPair(t, args, "--memory", "4g")

	mounts := collectFlagValues(args, "-v")
	assert.Contains(t, mounts, testNestingSockVol+":/.sofa/engine:rw")
	assert.Contains(t, mounts, testNestingTmpVol+":/tmp:rw")
	assert.Contains(t, mounts, "sofa-store-work:/var/lib/containers:rw")
	assert.Contains(t, mounts, ws+":/workspace:rw")
	assert.Contains(t, mounts, filepath.Join(ws, ".git")+":/workspace/.git:ro",
		"workspace .git protection must be preserved on the sidecar")

	assertFlagPair(t, args, "--entrypoint", "/bin/sh")
	assert.Contains(t, args, sandboxspec.DefaultNestedPodmanImage)

	script := args[len(args)-3]
	assert.Contains(t, script, "chmod 0777 /.sofa/engine /tmp")
	assert.Contains(t, script, "exec podman system service --time=0 unix:///.sofa/engine/engine.sock")
	assert.Equal(t, "sh", args[len(args)-2])
	assert.Equal(t, "", args[len(args)-1], "no registry mirror argument when unset")
}

func TestBuildSidecarRunArgsUnprivilegedAndDocker(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("docker", "docker")
	cfg.ContainerNesting.Privileged = false
	cfg.ContainerNesting.RegistryMirror = "https://mirror.example.com"
	layout := nestingLayout(cfg, ws, "sofa-worker-2")
	layout.NestingStorageVolume = "sofa-store-work"

	args, err := runtime.BuildSidecarRunArgs(layout, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
	require.NoError(t, err)

	assert.NotContains(t, args, "--privileged")
	assertFlagPair(t, args, "--security-opt", "seccomp=unconfined")
	assertFlagPair(t, args, "--security-opt", "apparmor=unconfined")
	assertFlagPair(t, args, "--security-opt", "label=disable")
	assertFlagPair(t, args, "--device", "/dev/fuse")
	assert.NotContains(t, args, "--http-proxy=false", "docker outer runtime does not take podman proxy flags")
	assert.NotContains(t, args, "--pid=host")

	assert.Contains(t, args, sandboxspec.DefaultNestedDockerImage)
	script := args[len(args)-3]
	assert.Contains(t, script, "exec dockerd-rootless.sh --host=unix:///.sofa/engine/engine.sock")
	assert.Contains(t, script, `--registry-mirror="$1"`,
		"the mirror must reach the daemon through a quoted positional argument")
	assert.NotContains(t, script, "mirror.example.com",
		"the mirror URL must never be interpolated into script source")
	assert.Contains(t, script, `export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/tmp/sofa-xdg}"`,
		"the overridden entrypoint must initialize a writable rootless runtime directory")
	assert.Contains(t, script, `export HOME="${HOME:-/tmp/sofa-home}"`)
	assert.Contains(t, script, "command -v dockerd-rootless.sh")
	assert.Equal(t, "https://mirror.example.com", args[len(args)-1])

	// Inner docker stores images under the rootless docker data root.
	assert.Contains(t, collectFlagValues(args, "-v"), "sofa-store-work:/home/rootless/.local/share/docker:rw")
}

func TestBuildSidecarRunArgsInnerPodmanStoragePath(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	layout := nestingLayout(cfg, ws, "sofa-worker-3")
	layout.NestingStorageVolume = "sofa-store-work"

	args, err := runtime.BuildSidecarRunArgs(layout, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
	require.NoError(t, err)
	assert.Contains(t, collectFlagValues(args, "-v"), "sofa-store-work:/var/lib/containers:rw")
	assert.NotContains(t, args, "/home/rootless/.local/share/docker")
}

func TestBuildSidecarRunArgsRegistryMirrorTOML(t *testing.T) {
	t.Parallel()

	toml, err := runtime.BuildRegistryMirrorTOML("https://mirror.example.com")
	require.NoError(t, err)
	assert.Equal(t,
		"[[registry]]\nlocation = \"docker.io\"\n\n[[registry.mirror]]\nlocation = \"mirror.example.com\"\n",
		toml,
		"the nested engine rejects URI schemes in registry locations",
	)

	insecureTOML, err := runtime.BuildRegistryMirrorTOML("http://mirror.example.com:5000/ns")
	require.NoError(t, err)
	assert.Contains(t, insecureTOML, `location = "mirror.example.com:5000/ns"`)
	assert.Contains(t, insecureTOML, "insecure = true", "plain HTTP mirrors need the insecure option")
	assert.NotContains(t, insecureTOML, "http://")

	empty, err := runtime.BuildRegistryMirrorTOML("   ")
	require.NoError(t, err)
	assert.Empty(t, empty)

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	cfg.ContainerNesting.RegistryMirror = "https://mirror.example.com:8443/ns"
	layout := nestingLayout(cfg, ws, "sofa-worker-4")

	args, err := runtime.BuildSidecarRunArgs(layout, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
	require.NoError(t, err)
	script := args[len(args)-3]

	assert.Contains(t, script, "mkdir -p /etc/containers/registries.conf.d")
	assert.Contains(t, script, "99-sofa-mirror.conf")
	assert.Contains(t, script, `printf '%s' "$1"`, "the TOML must be written from the positional argument")
	assert.NotContains(t, script, "mirror.example.com", "no configuration value may be interpolated into script source")
	assert.Contains(t, args[len(args)-1], `location = "mirror.example.com:8443/ns"`)
	assert.NotContains(t, args[len(args)-1], "https://")
}

func TestBuildSidecarRunArgsValidation(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)

	cases := []struct {
		name   string
		mutate func(cfg *sandboxspec.SandboxConfig)
	}{
		{name: "unknown inner runtime", mutate: func(cfg *sandboxspec.SandboxConfig) {
			cfg.ContainerNesting.Runtime = "nerdctl"
		}},
		{name: "blank inner image", mutate: func(cfg *sandboxspec.SandboxConfig) {
			cfg.ContainerNesting.Image = "   "
		}},
		{name: "whitespace inner image", mutate: func(cfg *sandboxspec.SandboxConfig) {
			cfg.ContainerNesting.Image = "quay.io/podman/stable:v5.4 evil"
		}},
		{name: "blank startup timeout", mutate: func(cfg *sandboxspec.SandboxConfig) {
			cfg.ContainerNesting.StartupTimeout = ""
		}},
		{name: "non-positive startup timeout", mutate: func(cfg *sandboxspec.SandboxConfig) {
			cfg.ContainerNesting.StartupTimeout = "0s"
		}},
		{name: "unparsable startup timeout", mutate: func(cfg *sandboxspec.SandboxConfig) {
			cfg.ContainerNesting.StartupTimeout = "soon"
		}},
		{name: "non http mirror", mutate: func(cfg *sandboxspec.SandboxConfig) {
			cfg.ContainerNesting.RegistryMirror = "ftp://mirror.example.com"
		}},
		{name: "credentialed mirror", mutate: func(cfg *sandboxspec.SandboxConfig) {
			cfg.ContainerNesting.RegistryMirror = "https://user:pass@mirror.example.com"
		}},
		{name: "mirror without host", mutate: func(cfg *sandboxspec.SandboxConfig) {
			cfg.ContainerNesting.RegistryMirror = "https://"
		}},
		{name: "host outer runtime", mutate: func(cfg *sandboxspec.SandboxConfig) {
			cfg.Runtime = sandboxspec.HostRuntime
			cfg.Image = ""
			cfg.Network = "host"
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := nestingSandboxConfig("podman", "podman")
			tc.mutate(&cfg)
			layout := nestingLayout(cfg, ws, "sofa-worker-5")

			_, err := runtime.BuildSidecarRunArgs(layout, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
			require.Error(t, err)
		})
	}

	t.Run("missing nesting spec", func(t *testing.T) {
		t.Parallel()
		_, err := runtime.BuildSidecarRunArgs(runtime.SessionMountLayout{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
			HostOS:           "linux",
			HostWorkspaceDir: ws,
		}, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
		require.Error(t, err)
	})

	injectionNames := []struct {
		name               string
		sidecar, sock, tmp string
	}{
		{name: "blank sidecar", sidecar: "", sock: testNestingSockVol, tmp: testNestingTmpVol},
		{name: "sidecar with space", sidecar: "sofa sc", sock: testNestingSockVol, tmp: testNestingTmpVol},
		{name: "sidecar flag injection", sidecar: "--privileged", sock: testNestingSockVol, tmp: testNestingTmpVol},
		{name: "socket volume shell injection", sidecar: testNestingSidecar, sock: "sock;rm -rf /", tmp: testNestingTmpVol},
		{name: "tmp volume path", sidecar: testNestingSidecar, sock: testNestingSockVol, tmp: "/tmp/x"},
	}
	for _, tc := range injectionNames {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := nestingSandboxConfig("podman", "podman")
			layout := nestingLayout(cfg, ws, "sofa-worker-6")
			_, err := runtime.BuildSidecarRunArgs(layout, tc.sidecar, tc.sock, tc.tmp)
			require.Error(t, err)
		})
	}

	t.Run("injected storage volume name", func(t *testing.T) {
		t.Parallel()
		cfg := nestingSandboxConfig("podman", "podman")
		layout := nestingLayout(cfg, ws, "sofa-worker-7")
		layout.NestingStorageVolume = "store; rm -rf /"
		_, err := runtime.BuildSidecarRunArgs(layout, testNestingSidecar, testNestingSockVol, testNestingTmpVol)
		require.Error(t, err)
	})
}

// nestingLifecycleRunner plays back volume, sidecar start and readiness probe behaviour while
// recording every container CLI invocation.
func nestingLifecycleRunner(probe func(call int) (string, string, int)) *scriptedCmdRunner {
	probeCall := 0
	return &scriptedCmdRunner{handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
		switch {
		case len(args) >= 2 && args[0] == "volume":
			return "", "", 0, nil
		case len(args) > 0 && args[0] == "exec" && args[len(args)-1] == "info":
			probeCall++
			stdout, stderr, exitCode := probe(probeCall)
			if exitCode != 0 {
				return stdout, stderr, exitCode, nil
			}
			return stdout, stderr, exitCode, nil
		case len(args) > 0 && args[0] == "run":
			return "c0ffee\n", "", 0, nil
		case len(args) > 0 && args[0] == "port":
			return "127.0.0.1:49153\n", "", 0, nil
		default:
			return "", "", 0, nil
		}
	}}
}

func recordedArgs(runner *scriptedCmdRunner) [][]string {
	out := make([][]string, 0, len(runner.recorded))
	for _, rec := range runner.recorded {
		out = append(out, rec.args)
	}
	return out
}

func findRecordedIndex(t *testing.T, runner *scriptedCmdRunner, from int, predicate func([]string) bool) int {
	t.Helper()
	for i := from; i < len(runner.recorded); i++ {
		if predicate(runner.recorded[i].args) {
			return i
		}
	}
	t.Fatalf("recorded call not found from index %d; recorded=%v", from, recordedArgs(runner))
	return -1
}

func isRunArgs(args []string) bool { return len(args) > 0 && args[0] == "run" }

func isVolumeCreateArgs(args []string) bool {
	return len(args) >= 3 && args[0] == "volume" && args[1] == "create"
}

func isContainerRemoveArgs(name string) func([]string) bool {
	return func(args []string) bool {
		return len(args) >= 4 && args[0] == "rm" && args[len(args)-1] == name
	}
}

func nestingVolumeNamesFrom(t *testing.T, runner *scriptedCmdRunner, until int) (sockVol, tmpVol string) {
	t.Helper()
	for _, args := range recordedArgs(runner)[:until] {
		if !isVolumeCreateArgs(args) {
			continue
		}
		switch {
		case strings.HasPrefix(args[2], "sofa-sock-"):
			sockVol = args[2]
		case strings.HasPrefix(args[2], "sofa-tmp-"):
			tmpVol = args[2]
		}
	}
	require.NotEmpty(t, sockVol, "socket volume must be created")
	require.NotEmpty(t, tmpVol, "temporary volume must be created")
	assert.Regexp(t, `^sofa-sock-[0-9a-f]{12}$`, sockVol)
	assert.Regexp(t, `^sofa-tmp-[0-9a-f]{12}$`, tmpVol)
	return sockVol, tmpVol
}

func TestPodmanEngineStartDetachedSidecarLifecycle(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	layout := nestingLayout(cfg, ws, "sofa-worker-1")
	layout.Env = []string{"DOCKER_HOST=tcp://explicit:2375"}

	// Fail twice before reporting ready so the retry loop is exercised.
	runner := nestingLifecycleRunner(func(call int) (string, string, int) {
		if call < 3 {
			return "", "daemon not ready yet", 125
		}
		return "ok", "", 0
	})
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	name, err := engine.StartDetached(context.Background(), layout)
	require.NoError(t, err)
	assert.Equal(t, "sofa-worker-1", name)

	sockVol, tmpVol := nestingVolumeNamesFrom(t, runner, len(runner.recorded))
	sidecarName := "sofa-sc-" + strings.TrimPrefix(sockVol, "sofa-sock-")

	sidecarIdx := findRecordedIndex(t, runner, 0, isRunArgs)
	mainIdx := findRecordedIndex(t, runner, sidecarIdx+1, func(args []string) bool {
		return isRunArgs(args) && slices.Contains(args, "--network=container:"+sidecarName)
	})
	assert.Less(t, sidecarIdx, mainIdx, "the sidecar must start before the primary container")
	assert.Equal(t, []string{"run", "-d", "--name", sidecarName}, runner.recorded[sidecarIdx].args[:4])

	sidecarArgs := runner.recorded[sidecarIdx].args
	assertFlagPair(t, sidecarArgs, "-p", "127.0.0.1::19500")
	assert.Contains(t, collectFlagValues(sidecarArgs, "-v"), sockVol+":/.sofa/engine:rw")
	assert.Contains(t, collectFlagValues(sidecarArgs, "-v"), tmpVol+":/tmp:rw")

	mainArgs := runner.recorded[mainIdx].args
	assert.Contains(t, mainArgs, "--network=container:"+sidecarName)
	assert.Empty(t, collectFlagValues(mainArgs, "-p"), "the primary container must not repeat the published port")
	assert.Empty(t, collectFlagValues(mainArgs, "--network"), "the primary container joins the sidecar netns instead")

	mainMounts := collectFlagValues(mainArgs, "-v")
	assert.Contains(t, mainMounts, sockVol+":/.sofa/engine:rw")
	assert.Contains(t, mainMounts, tmpVol+":/tmp:rw")

	// Injected plumbing precedes explicit env so callers can still override it.
	assert.Equal(t, []string{
		"HOME=/tmp/sofa-home",
		"TMPDIR=/tmp",
		"GIT_OPTIONAL_LOCKS=0",
		"CONTAINER_HOST=unix:///.sofa/engine/engine.sock",
		"DOCKER_HOST=unix:///.sofa/engine/engine.sock",
		"TESTCONTAINERS_RYUK_DISABLED=true",
		"DOCKER_HOST=tcp://explicit:2375",
	}, collectFlagValues(mainArgs, "-e"))

	port, err := engine.Port(context.Background(), name, runtime.ContainerPluginPort)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:49153", port)
	assert.Equal(t, []string{"port", sidecarName, "19500"}, runner.recorded[len(runner.recorded)-1].args,
		"Port must be redirected to the sidecar that owns the publication")

	// Nothing was cleaned up on the success path.
	for _, args := range recordedArgs(runner) {
		isRemove := (len(args) > 0 && args[0] == "rm") || (len(args) > 1 && args[0] == "volume" && args[1] == "rm")
		assert.False(t, isRemove, "success path must not remove anything: %v", args)
	}
}

func TestPodmanEngineStartDetachedSidecarInjectsDockerHostOnly(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("docker", "docker")
	layout := nestingLayout(cfg, ws, "sofa-worker-2")

	runner := nestingLifecycleRunner(func(int) (string, string, int) { return "ok", "", 0 })
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "docker", Runner: runner})

	_, err := engine.StartDetached(context.Background(), layout)
	require.NoError(t, err)

	mainIdx := findRecordedIndex(t, runner, 0, func(args []string) bool {
		return isRunArgs(args) && slices.ContainsFunc(args, func(a string) bool {
			return strings.HasPrefix(a, "--network=container:")
		})
	})
	envEntries := collectFlagValues(runner.recorded[mainIdx].args, "-e")
	assert.Contains(t, envEntries, "DOCKER_HOST=unix:///.sofa/engine/engine.sock")
	assert.NotContains(t, envEntries, "CONTAINER_HOST=unix:///.sofa/engine/engine.sock")
	assert.NotContains(t, envEntries, "TESTCONTAINERS_RYUK_DISABLED=true")
}

func TestPodmanEngineStartDetachedProbeTimeoutCleansUp(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	cfg.ContainerNesting.StartupTimeout = "300ms"
	layout := nestingLayout(cfg, ws, "sofa-worker-3")

	runner := nestingLifecycleRunner(func(int) (string, string, int) {
		return "", "cannot connect to the nested engine socket", 125
	})
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	_, err := engine.StartDetached(context.Background(), layout)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not become ready")
	assert.Contains(t, err.Error(), "cannot connect to the nested engine socket")

	sockVol, tmpVol := nestingVolumeNamesFrom(t, runner, len(runner.recorded))
	sidecarName := "sofa-sc-" + strings.TrimPrefix(sockVol, "sofa-sock-")

	assert.False(t, slices.ContainsFunc(recordedArgs(runner), func(args []string) bool {
		return slices.Contains(args, "--network=container:"+sidecarName)
	}), "the primary container must never start after a probe timeout")

	sidecarStartIdx := findRecordedIndex(t, runner, 0, isRunArgs)
	mainRmIdx := findRecordedIndex(t, runner, sidecarStartIdx, isContainerRemoveArgs("sofa-worker-3"))
	sidecarRmIdx := findRecordedIndex(t, runner, mainRmIdx, isContainerRemoveArgs(sidecarName))
	volumeRmIdx := findRecordedIndex(t, runner, sidecarRmIdx, func(args []string) bool {
		return len(args) > 0 && args[0] == "volume" && args[1] == "rm" &&
			slices.Contains(args, sockVol) && slices.Contains(args, tmpVol)
	})
	assert.Less(t, mainRmIdx, sidecarRmIdx, "main container is removed before the sidecar")
	assert.Less(t, sidecarRmIdx, volumeRmIdx, "temporary volumes are removed last")
}

func TestPodmanEngineStartDetachedSidecarHonorsContextCancellation(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	cfg.ContainerNesting.StartupTimeout = "30s"
	layout := nestingLayout(cfg, ws, "sofa-worker-4")

	ctx, cancel := context.WithCancel(context.Background())
	runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
		if len(args) > 0 && args[0] == "exec" {
			cancel()
			return "", "not ready", 125, nil
		}
		return "", "", 0, nil
	}}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	_, err := engine.StartDetached(ctx, layout)
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)
}

func TestPodmanEngineRemoveContainerCascadesSidecar(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	layout := nestingLayout(cfg, ws, "sofa-worker-5")
	layout.NestingStorageVolume = "sofa-store-work"

	runner := nestingLifecycleRunner(func(int) (string, string, int) { return "ok", "", 0 })
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	name, err := engine.StartDetached(context.Background(), layout)
	require.NoError(t, err)
	startRecorded := len(runner.recorded)
	sockVol, tmpVol := nestingVolumeNamesFrom(t, runner, startRecorded)
	sidecarName := "sofa-sc-" + strings.TrimPrefix(sockVol, "sofa-sock-")

	require.NoError(t, engine.RemoveContainer(context.Background(), name))

	after := runner.recorded[startRecorded:]
	require.Len(t, after, 3)
	assert.Equal(t, []string{"rm", "-f", "-v", "-t", "2", name}, after[0].args)
	assert.Equal(t, []string{"rm", "-f", "-v", "-t", "2", sidecarName}, after[1].args)
	assert.Equal(t, []string{"volume", "rm", "-f", sockVol, tmpVol}, after[2].args)

	for _, rec := range after {
		assert.NotContains(t, rec.args, "sofa-store-work",
			"the externally supplied image-store volume must never be removed")
	}

	// The pair is forgotten, so a second removal must not cascade again.
	secondStart := len(runner.recorded)
	require.NoError(t, engine.RemoveContainer(context.Background(), name))
	second := runner.recorded[secondStart:]
	require.Len(t, second, 1)
	assert.Equal(t, []string{"rm", "-f", "-v", "-t", "2", name}, second[0].args)
}

func TestPodmanEngineRunGatekeepersSidecarLifecycle(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := nestingSandboxConfig("podman", "podman")
	runner := nestingLifecycleRunner(func(int) (string, string, int) { return "ok", "", 0 })
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	failure, err := engine.RunGatekeepers(context.Background(), runtime.GatekeeperRunSpec{
		Sandbox:              cfg,
		HostWorkspaceDir:     ws,
		HostOS:               "linux",
		NestingStorageVolume: "sofa-store-work",
	}, []workerspec.GatekeeperConfig{{
		Name:           "unit",
		Command:        []string{"sh", "-c", "true"},
		Timeout:        "30s",
		ExpectExitCode: 0,
	}})
	require.NoError(t, err)
	require.Nil(t, failure)

	sidecarIdx := findRecordedIndex(t, runner, 0, isRunArgs)
	mainIdx := findRecordedIndex(t, runner, sidecarIdx+1, func(args []string) bool {
		return isRunArgs(args) && slices.ContainsFunc(args, func(a string) bool {
			return strings.HasPrefix(a, "--network=container:sofa-sc-")
		})
	})
	assert.Less(t, sidecarIdx, mainIdx, "each gatekeeper sidecar starts before its container")

	sidecarArgs := runner.recorded[sidecarIdx].args
	sidecarName := collectFlagValues(sidecarArgs, "--name")[0]
	assert.NotContains(t, sidecarArgs, "/var/lib/containers",
		"gatekeeper sidecars must use a fresh image store")
	assert.NotContains(t, collectFlagValues(sidecarArgs, "-v"), "sofa-store-work")

	mainArgs := runner.recorded[mainIdx].args
	assert.Contains(t, mainArgs, "--network=container:"+sidecarName)

	sockVol, tmpVol := nestingVolumeNamesFrom(t, runner, len(runner.recorded))
	mainRmIdx := findRecordedIndex(t, runner, mainIdx+1, func(args []string) bool {
		return len(args) >= 4 && args[0] == "rm" && strings.HasPrefix(args[len(args)-1], "sofa-gk-")
	})
	sidecarRmIdx := findRecordedIndex(t, runner, mainRmIdx, isContainerRemoveArgs(sidecarName))
	volumeRmIdx := findRecordedIndex(t, runner, sidecarRmIdx, func(args []string) bool {
		return len(args) > 0 && args[0] == "volume" && args[1] == "rm" &&
			slices.Contains(args, sockVol) && slices.Contains(args, tmpVol)
	})
	assert.Less(t, mainRmIdx, sidecarRmIdx, "main container is removed before the sidecar")
	assert.Less(t, sidecarRmIdx, volumeRmIdx, "temporary volumes are removed last")
}

func TestPodmanEngineRunGatekeepersWithoutNestingIsUnchanged(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cfg := sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"}
	runner := nestingLifecycleRunner(func(int) (string, string, int) { return "ok", "", 0 })
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	failure, err := engine.RunGatekeepers(context.Background(), runtime.GatekeeperRunSpec{
		Sandbox:          cfg,
		HostWorkspaceDir: ws,
		HostOS:           "linux",
	}, []workerspec.GatekeeperConfig{{
		Name:           "unit",
		Command:        []string{"sh", "-c", "true"},
		Timeout:        "30s",
		ExpectExitCode: 0,
	}})
	require.NoError(t, err)
	require.Nil(t, failure)

	// Exactly one container run and no sidecar/volume bookkeeping.
	require.Len(t, runner.recorded, 1)
	assertFlagPair(t, runner.recorded[0].args, "--network", "bridge")
	assert.Empty(t, collectFlagValues(runner.recorded[0].args, "volume"))
}

// ---------------------------------------------------------------------------
// Slice 057 — shared epoch node container, exec gatekeepers and process reaping
// ---------------------------------------------------------------------------

// nodeContainerSpecForTest builds the two-role node container spec shared by every round of one
// (node, epoch) execution.
func nodeContainerSpecForTest(t *testing.T, hostOS string) runtime.NodeContainerSpec {
	t.Helper()
	ws := newFakeGitDir(t)
	spec := runtime.NodeContainerSpec{
		Sandbox:             sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		HostOS:              hostOS,
		ContainerName:       "sofa-node-1-abcdef",
		HostWorkspaceDir:    ws,
		BundleDir:           filepath.Join(t.TempDir(), "bundle"),
		ImportsDir:          filepath.Join(t.TempDir(), "imports"),
		ArtifactsDir:        filepath.Join(t.TempDir(), "artifacts"),
		WorkToolsDir:        filepath.Join(t.TempDir(), "tools-work"),
		QCToolsDir:          filepath.Join(t.TempDir(), "tools-qc"),
		WorkSkillsDir:       filepath.Join(t.TempDir(), "skills-work"),
		QCSkillsDir:         filepath.Join(t.TempDir(), "skills-qc"),
		WorkSessionStoreDir: filepath.Join(t.TempDir(), "store-work"),
		QCSessionStoreDir:   filepath.Join(t.TempDir(), "store-qc"),
		WorkHarnessDir:      filepath.Join(t.TempDir(), "harness-work"),
		QCHarnessDir:        filepath.Join(t.TempDir(), "harness-qc"),
		PluginSocketDir:     filepath.Join(t.TempDir(), "plugin-sock"),
	}
	return spec
}

func TestPodmanEngineStartNodeContainerDualRoleMounts(t *testing.T) {
	t.Parallel()

	spec := nodeContainerSpecForTest(t, "linux")
	runner := &scriptedCmdRunner{}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	handle, err := engine.StartNodeContainer(context.Background(), spec)
	require.NoError(t, err)
	assert.Equal(t, spec.ContainerName, handle.ContainerName)
	assert.Zero(t, handle.HostPluginPort, "linux publishes no TCP port")
	assert.Empty(t, handle.SidecarContainerName)

	require.Len(t, runner.recorded, 1)
	args := runner.recorded[0].args
	assert.Equal(t, "run", args[0])
	assert.Contains(t, args, "-d", "the node container must be long-lived and detached")
	assert.NotContains(t, args, "--init", "detached node container must run keeper script as PID 1 so ReapProcesses never kills it")
	assertFlagPair(t, args, "--name", spec.ContainerName)
	assertFlagPair(t, args, "--entrypoint", "/bin/sh")
	// The blocking PID 1 keeps the container alive between rounds and exits on TERM/INT.
	require.Equal(t, []string{"-c", runtime.NodeContainerBlockingScriptForTest()}, args[len(args)-2:])
	assert.Equal(t, "alpine:latest", args[len(args)-3])

	mounts := collectFlagValues(args, "-v")
	for _, want := range []string{
		spec.BundleDir + ":/.sofa/bundle:ro",
		spec.ImportsDir + ":/.sofa/imports:ro",
		spec.ArtifactsDir + ":/.sofa/artifacts:rw",
		spec.WorkHarnessDir + ":/.sofa/harness/work:ro",
		spec.QCHarnessDir + ":/.sofa/harness/qc:ro",
		spec.WorkSkillsDir + ":/.sofa/skills/work:ro",
		spec.QCSkillsDir + ":/.sofa/skills/qc:ro",
		spec.WorkToolsDir + ":/.sofa/tools/work:ro",
		spec.QCToolsDir + ":/.sofa/tools/qc:ro",
		spec.WorkSessionStoreDir + ":/.sofa/session-store/work:rw",
		spec.QCSessionStoreDir + ":/.sofa/session-store/qc:rw",
		spec.PluginSocketDir + ":/.sofa/plugin:rw",
		spec.HostWorkspaceDir + ":/workspace:rw",
		filepath.Join(spec.HostWorkspaceDir, ".git") + ":/workspace/.git:ro",
	} {
		assert.Contains(t, mounts, want)
	}
	assert.Equal(t, filepath.Join(spec.HostWorkspaceDir, ".git")+":/workspace/.git:ro", mounts[len(mounts)-1],
		"the .git protection mount must stay last")
	assert.Empty(t, collectFlagValues(args, "-p"), "linux uses the bind-mounted plugin socket")
}

func TestPodmanEngineStartNodeContainerPluginChannel(t *testing.T) {
	t.Parallel()

	t.Run("non-linux publishes one loopback plugin port and reports it", func(t *testing.T) {
		t.Parallel()
		spec := nodeContainerSpecForTest(t, "darwin")
		spec.PublishPluginPort = true
		runner := &scriptedCmdRunner{
			handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
				if len(args) >= 3 && args[0] == "port" && args[2] == "19500" {
					return "127.0.0.1:41234\n", "", 0, nil
				}
				return "", "", 0, nil
			},
		}
		engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

		handle, err := engine.StartNodeContainer(context.Background(), spec)
		require.NoError(t, err)
		assert.Equal(t, 41234, handle.HostPluginPort)
		require.Len(t, runner.recorded, 2)
		assertFlagPair(t, runner.recorded[0].args, "-p", "127.0.0.1::19500")
		assert.NotContains(t, collectFlagValues(runner.recorded[0].args, "-v"), spec.PluginSocketDir+":/.sofa/plugin:rw",
			"non-linux hosts cannot share a unix socket directory with the container")
	})
}

func TestPodmanEngineStartNodeContainerSingleNestingSidecar(t *testing.T) {
	t.Parallel()

	spec := nodeContainerSpecForTest(t, "linux")
	spec.Sandbox = nestingSandboxConfig("podman", "podman")
	spec.Sandbox.ContainerNesting.StartupTimeout = "5s"
	spec.NestingStorageVolume = "sofa-store-work"

	runner := &scriptedCmdRunner{}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	handle, err := engine.StartNodeContainer(context.Background(), spec)
	require.NoError(t, err)
	require.NotEmpty(t, handle.SidecarContainerName)

	var sidecarRuns, containerRuns int
	var sidecarName string
	for _, rec := range runner.recorded {
		switch {
		case rec.args[0] == "run" && slices.Contains(rec.args, "--privileged"):
			sidecarRuns++
			names := collectFlagValues(rec.args, "--name")
			require.Len(t, names, 1)
			sidecarName = names[0]
			assert.Contains(t, collectFlagValues(rec.args, "-v"), "sofa-store-work:/var/lib/containers:rw")
		case rec.args[0] == "run":
			containerRuns++
			assert.Contains(t, rec.args, "--network=container:"+sidecarName)
			assertFlagPair(t, rec.args, "--name", spec.ContainerName)
		}
	}
	assert.Equal(t, 1, sidecarRuns, "a node container must start at most one nesting sidecar")
	assert.Equal(t, 1, containerRuns)
	assert.Equal(t, sidecarName, handle.SidecarContainerName)

	varied := 0
	for _, rec := range runner.recorded {
		if rec.args[0] == "volume" && rec.args[1] == "create" {
			varied++
		}
	}
	assert.Equal(t, 2, varied, "the shared socket and tmp volumes are created exactly once")

	require.NoError(t, engine.StopNodeContainer(context.Background(), spec.ContainerName))
	var removed []string
	for _, rec := range runner.recorded {
		if rec.args[0] == "rm" {
			removed = append(removed, rec.args[len(rec.args)-1])
		}
	}
	assert.ElementsMatch(t, []string{spec.ContainerName, sidecarName}, removed,
		"teardown must release the container and its sidecar exactly once")
}

func TestPodmanEngineStopNodeContainerIsIdempotent(t *testing.T) {
	t.Parallel()

	runner := &scriptedCmdRunner{
		handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
			if args[0] == "rm" {
				return "", "Error: no such container: " + args[len(args)-1], 1, errors.New("exit status 1")
			}
			return "", "", 0, nil
		},
	}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	require.NoError(t, engine.StopNodeContainer(context.Background(), "already-gone"),
		"idempotence covers an absent NAMED container only")
	require.NoError(t, engine.StopNodeContainer(context.Background(), "already-gone"))
	require.Len(t, runner.recorded, 2)

	// A blank target is a caller bug on the container engine: unlike the host engine, which has no
	// container to name, the container engine must fail closed instead of silently doing nothing.
	err := engine.StopNodeContainer(context.Background(), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "node container name is required to stop")
	require.Error(t, engine.StopNodeContainer(context.Background(), "   \t "))
	require.Len(t, runner.recorded, 2, "a blank target must never reach the runtime")
}

func TestPodmanEngineReapProcesses(t *testing.T) {
	t.Parallel()

	runner := &scriptedCmdRunner{}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
	require.NoError(t, engine.ReapProcesses(context.Background(), "sofa-node-1-abcdef"))
	require.Len(t, runner.recorded, 1)
	args := runner.recorded[0].args
	require.Equal(t, []string{"exec", "sofa-node-1-abcdef", "/bin/sh", "-c"}, args[:4])
	require.Len(t, args, 5)
	assert.Contains(t, args[4], "proc_root='/proc'")
	assert.Contains(t, args[4], "[0-9]*/stat")
	assert.Contains(t, args[4], "kill -9")

	require.Error(t, engine.ReapProcesses(context.Background(), "  "))
}

func TestNodeReapScriptKillsEverythingButPidOneAndSelf(t *testing.T) {
	t.Parallel()

	procRoot := t.TempDir()
	killLog := filepath.Join(t.TempDir(), "killed.log")
	killScript := filepath.Join(t.TempDir(), "kill")
	require.NoError(t, os.WriteFile(killScript, []byte("#!/bin/sh\nprintf '%s\\n' \"$2\" >> "+killLog+"\n"), 0o755))

	// PID 1 must never be killed, and a process whose comm field contains ") " must still have its
	// ppid parsed from the last ") " prefix.
	require.NoError(t, os.MkdirAll(filepath.Join(procRoot, "1"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(procRoot, "1", "stat"),
		[]byte("1 (sh) S 0 1 1 0 -1 4194560\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(procRoot, "4242"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(procRoot, "4242", "stat"),
		[]byte("4242 (a) weird name) S 1 4242 4242 0 -1 4194560\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(procRoot, "4243"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(procRoot, "4243", "stat"),
		[]byte("4243 (sleep) S 4242 4243 4243 0 -1 4194560\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(procRoot, "notapid"), 0o755))

	// The fixture is created by the same shell process that sources the reaper, so the reaper's own
	// PID ($self) is present in the tree and must survive.
	script := runtime.NodeReapScriptForTest(procRoot, killScript)
	scriptPath := filepath.Join(t.TempDir(), "reap.sh")
	require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o644))
	wrapper := `mkdir -p "$1/$$" && printf '%s (wrapper) S 1 1 1 0 -1 4194560\n' "$$" > "$1/$$/stat" && shift && . "$1"`
	cmd := exec.Command("sh", "-c", wrapper, "sh", procRoot, scriptPath)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "reaper failed: %s", string(out))

	raw, err := os.ReadFile(killLog)
	require.NoError(t, err)
	killed := strings.Fields(string(raw))
	assert.NotContains(t, killed, "1", "PID 1 must never be killed")
	assert.Len(t, killed, 2, "only the two non-init, non-self processes may be killed")
	assert.ElementsMatch(t, []string{"4242", "4243"}, killed)
}

func TestPodmanEngineExecGatekeeperRunsInExistingContainer(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	runner := &scriptedCmdRunner{}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	failure, err := engine.RunGatekeepers(context.Background(), runtime.GatekeeperRunSpec{
		Sandbox:               sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		HostWorkspaceDir:      ws,
		HostOS:                "linux",
		ExistingContainerName: "sofa-node-1-abcdef",
	}, []workerspec.GatekeeperConfig{{
		Name:           "unit",
		Command:        []string{"sh", "-c", "true"},
		WorkingDir:     "sub",
		Timeout:        "30s",
		ExpectExitCode: 0,
	}})
	require.NoError(t, err)
	require.Nil(t, failure)

	require.Len(t, runner.recorded, 1, "gatekeepers must reuse the shared container instead of starting one")
	assert.False(t, slices.Contains(runner.recorded[0].args, "run"))
	args := runner.recorded[0].args
	assert.Equal(t, "exec", args[0])
	assert.Contains(t, args, "sofa-node-1-abcdef")
	assert.Contains(t, args, "-w")
	assert.Equal(t, []string{"sh", "-c", "true"}, args[len(args)-3:])

	// A non-zero exit inside the shared container is reported as a gatekeeper failure record, not
	// as an execution error.
	runner2 := &scriptedCmdRunner{
		handler: func(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
			return "boom", "bad", 3, nil
		},
	}
	engine2 := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner2})
	failure, err = engine2.RunGatekeepers(context.Background(), runtime.GatekeeperRunSpec{
		Sandbox:               sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		HostWorkspaceDir:      ws,
		HostOS:                "linux",
		ExistingContainerName: "sofa-node-1-abcdef",
	}, []workerspec.GatekeeperConfig{{
		Name:           "unit",
		Command:        []string{"sh", "-c", "false"},
		Timeout:        "30s",
		ExpectExitCode: 0,
	}})
	require.NoError(t, err)
	require.NotNil(t, failure)
	assert.Equal(t, 3, failure.ExitCode)
	assert.Equal(t, "boom", failure.Stdout)
	assert.Equal(t, "bad", failure.Stderr)
}

// TestPodmanEngineExecGatekeeperIgnoresWorkspaceWrites pins QC-003: a gatekeeper that execs into the
// shared epoch container and only writes the workspace must keep its own exit-code verdict. The
// engine never consults or restores the epoch worktree, so the write consumes no rework budget and no
// Git adapter is required at all.
func TestPodmanEngineExecGatekeeperIgnoresWorkspaceWrites(t *testing.T) {
	t.Parallel()

	ws := newFakeGitDir(t)
	cachePath := filepath.Join(ws, "web", "node_modules", ".vite", "vitest", "results.json")
	scratchPath := filepath.Join(ws, "qc_scratch.go")
	runner := &scriptedCmdRunner{
		handler: func(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
			require.NoError(t, os.MkdirAll(filepath.Dir(cachePath), 0o755))
			require.NoError(t, os.WriteFile(cachePath, []byte("{}"), 0o644))
			require.NoError(t, os.WriteFile(scratchPath, []byte("package scratch\n"), 0o644))
			return "", "", 0, nil
		},
	}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	failure, err := engine.RunGatekeepers(context.Background(), runtime.GatekeeperRunSpec{
		Sandbox:               sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		HostWorkspaceDir:      ws,
		HostOS:                "linux",
		ExistingContainerName: "sofa-node-1-abcdef",
	}, []workerspec.GatekeeperConfig{{
		Name:             "unit",
		Command:          []string{"sh", "-c", "true"},
		Timeout:          "30s",
		ExpectExitCode:   0,
		RequireCleanTree: true,
	}})
	require.NoError(t, err)
	require.Nil(t, failure, "a workspace-only write must never be a container gatekeeper failure")
	require.Len(t, runner.recorded, 1, "the gatekeeper must run exactly once")
	assert.FileExists(t, scratchPath, "the runner, not the engine, owns the epoch workspace restore")
	require.FileExists(t, cachePath, "the engine must never clean the epoch workspace")

	// Exit-code failures still fail, because only the workspace policy moved to the runner.
	runner2 := &scriptedCmdRunner{
		handler: func(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
			return "", "exit 2", 2, nil
		},
	}
	engine2 := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner2})
	failure, err = engine2.RunGatekeepers(context.Background(), runtime.GatekeeperRunSpec{
		Sandbox:               sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		HostWorkspaceDir:      ws,
		HostOS:                "linux",
		ExistingContainerName: "sofa-node-1-abcdef",
	}, []workerspec.GatekeeperConfig{{
		Name:             "unit",
		Command:          []string{"sh", "-c", "false"},
		Timeout:          "30s",
		ExpectExitCode:   0,
		RequireCleanTree: true,
	}})
	require.NoError(t, err)
	require.NotNil(t, failure)
	assert.Equal(t, 2, failure.ExitCode)
	assert.Empty(t, failure.DirtyFiles)
}

// TestPodmanEngineStartNodeContainerRollsBackStartedContainer pins QC-001: once `run` has created
// the detached container, every later failure in the start path must remove it again. cleanup() only
// owns the nesting sidecar, so a non-nested start that fails during port discovery would otherwise
// leave a running container behind.
func TestPodmanEngineStartNodeContainerRollsBackStartedContainer(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		nesting     bool
		portStdout  string
		portErr     error
		wantErrText string
	}{
		{
			name:        "non-nested port discovery failure",
			portErr:     errors.New("exit status 125"),
			wantErrText: "inspect port 19500",
		},
		{
			name:        "non-nested malformed port mapping",
			portStdout:  "not-a-mapping\n",
			wantErrText: "malformed port mapping",
		},
		{
			name:        "nested port discovery failure",
			nesting:     true,
			portErr:     errors.New("exit status 125"),
			wantErrText: "inspect port 19500",
		},
		{
			name:        "nested malformed port mapping",
			nesting:     true,
			portStdout:  "127.0.0.1:not-a-port\n",
			wantErrText: "malformed port mapping",
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			spec := nodeContainerSpecForTest(t, "darwin")
			spec.PublishPluginPort = true
			if tc.nesting {
				spec.Sandbox = nestingSandboxConfig("podman", "podman")
				spec.Sandbox.ContainerNesting.StartupTimeout = "5s"
				spec.NestingStorageVolume = "sofa-store-work"
			}
			runner := &scriptedCmdRunner{
				handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
					if len(args) >= 2 && args[0] == "port" {
						if tc.portErr != nil {
							return "", "no such published port", 1, tc.portErr
						}
						return tc.portStdout, "", 0, nil
					}
					return "", "", 0, nil
				},
			}
			engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

			_, err := engine.StartNodeContainer(context.Background(), spec)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErrText)

			var removed []string
			for _, rec := range runner.recorded {
				if rec.args[0] == "rm" {
					removed = append(removed, rec.args[len(rec.args)-1])
				}
			}
			assert.Contains(t, removed, spec.ContainerName,
				"a container that `run` already created must be rolled back under a fresh context")
			if tc.nesting {
				assert.Len(t, removed, 2, "the sidecar must be rolled back together with the container")
			} else {
				assert.Equal(t, []string{spec.ContainerName}, removed, "a non-nested start owns no other container")
			}
		})
	}
}

// TestPodmanEngineStartNodeContainerRunFailureLeavesNothingBehind pins the other half of QC-001: a
// failed `run` never created a container, so the rollback must not attempt to remove anything.
func TestPodmanEngineStartNodeContainerRunFailureLeavesNothingBehind(t *testing.T) {
	t.Parallel()

	spec := nodeContainerSpecForTest(t, "linux")
	runner := &scriptedCmdRunner{
		handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
			if args[0] == "run" {
				return "", "no space left on device", 125, errors.New("exit status 125")
			}
			return "", "", 0, nil
		},
	}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

	_, err := engine.StartNodeContainer(context.Background(), spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "start node container")

	for _, rec := range runner.recorded {
		assert.NotEqual(t, "rm", rec.args[0], "a container that never started must not be removed")
	}
}

// multiRuntimeCall records which CLI binary the engine dispatched one command to, which is the
// contract the multi-runtime ledger has to prove.
type multiRuntimeCall struct {
	bin  string
	args []string
}

// multiRuntimeRunner is a CommandRunner that records the binary of every call so per-runtime
// dispatch can be asserted deterministically without a container engine.
type multiRuntimeRunner struct {
	calls   []multiRuntimeCall
	handler func(ctx context.Context, bin string, args []string) (stdout, stderr string, exitCode int, err error)
}

func (r *multiRuntimeRunner) Run(ctx context.Context, bin string, args []string, _ io.Reader) (string, string, int, error) {
	r.calls = append(r.calls, multiRuntimeCall{bin: bin, args: append([]string(nil), args...)})
	if r.handler != nil {
		return r.handler(ctx, bin, args)
	}
	return "", "", 0, nil
}

func (r *multiRuntimeRunner) find(from int, predicate func(call multiRuntimeCall) bool) int {
	for i := from; i < len(r.calls); i++ {
		if predicate(r.calls[i]) {
			return i
		}
	}
	return -1
}

func isContainerRunCall(call multiRuntimeCall) bool {
	return len(call.args) > 0 && call.args[0] == "run"
}

func TestPodmanEngineMultiRuntimeDispatch(t *testing.T) {
	t.Parallel()

	cases := []struct {
		runtimeName     string
		wantBin         string
		wantOCIRuntime  string
		wantLogDriver   bool
		wantHTTPProxy   bool
		wantPluginMount bool
		wantPortPublish bool
	}{
		{sandboxspec.PodmanRuntime, "podman", "", false, true, true, false},
		{sandboxspec.DockerRuntime, "docker", "", false, false, true, false},
		{sandboxspec.NerdctlRuntime, "nerdctl", "", false, false, true, false},
		{sandboxspec.KataRuntime, "nerdctl", runtime.KataOCIRuntime, false, false, false, true},
		{sandboxspec.GVisorRuntime, "nerdctl", runtime.GVisorOCIRuntime, true, false, false, true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.runtimeName, func(t *testing.T) {
			t.Parallel()

			runner := &multiRuntimeRunner{handler: func(_ context.Context, _ string, args []string) (string, string, int, error) {
				if len(args) > 0 && args[0] == "port" {
					return "0.0.0.0:55001\n", "", 0, nil
				}
				return "", "", 0, nil
			}}
			engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})

			spec := nodeContainerSpecForTest(t, "linux")
			spec.Sandbox = sandboxspec.SandboxConfig{Runtime: tc.runtimeName, Image: "alpine:latest", Network: "bridge"}
			spec.ContainerName = "sofa-mr-" + tc.runtimeName
			spec.PublishPluginPort = true

			handle, err := engine.StartNodeContainer(t.Context(), spec)
			require.NoError(t, err)
			require.NotEmpty(t, runner.calls)

			run := runner.calls[0]
			require.True(t, isContainerRunCall(run), "first dispatched command must be run, got %v", run.args)
			assert.Equal(t, tc.wantBin, run.bin)
			if tc.wantOCIRuntime == "" {
				assert.NotContains(t, run.args, "--runtime")
			} else {
				assertFlagPair(t, run.args, "--runtime", tc.wantOCIRuntime)
			}
			assert.Equal(t, tc.wantLogDriver, slices.Contains(run.args, "--log-driver=none"))
			assert.Equal(t, tc.wantHTTPProxy, slices.Contains(run.args, "--http-proxy=false"))

			pluginMounted := slices.ContainsFunc(collectFlagValues(run.args, "-v"), func(mount string) bool {
				return strings.Contains(mount, "/.sofa/plugin")
			})
			assert.Equal(t, tc.wantPluginMount, pluginMounted, "only runtimes sharing a bind-mounted UDS carry /.sofa/plugin")
			if tc.wantPortPublish {
				wantPublish := "127.0.0.1::19500"
				if goruntime.GOOS == "windows" && tc.runtimeName == sandboxspec.GVisorRuntime {
					wantPublish = "19500"
				}
				assertFlagPair(t, run.args, "-p", wantPublish)
				assert.Equal(t, 55001, handle.HostPluginPort)
			} else {
				assert.Empty(t, collectFlagValues(run.args, "-p"))
				assert.Zero(t, handle.HostPluginPort)
			}

			start := len(runner.calls)
			_, err = engine.Exec(t.Context(), spec.ContainerName, "", []string{"true"}, nil, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.wantBin, runner.calls[start].bin, "exec must use the owning CLI")

			start = len(runner.calls)
			require.NoError(t, engine.ReapProcesses(t.Context(), spec.ContainerName))
			assert.Equal(t, tc.wantBin, runner.calls[start].bin, "reap must use the owning CLI")
			assert.Equal(t, "exec", runner.calls[start].args[0])

			start = len(runner.calls)
			require.NoError(t, engine.StopNodeContainer(t.Context(), spec.ContainerName))
			assert.Equal(t, tc.wantBin, runner.calls[start].bin)
			wantRm := []string{"rm", "-f", "-v", spec.ContainerName}
			if tc.wantBin == "podman" {
				wantRm = []string{"rm", "-f", "-v", "-t", "2", spec.ContainerName}
			}
			assert.Equal(t, wantRm, runner.calls[start].args, "docker/nerdctl rm must never receive -t")
		})
	}
}

func TestPodmanEngineGVisorStandaloneGatekeeperUsesDetachedExec(t *testing.T) {
	t.Parallel()

	gate := func(name string) workerspec.GatekeeperConfig {
		return workerspec.GatekeeperConfig{
			Name:           name,
			Command:        []string{"/bin/sh", "-c", "echo gate"},
			WorkingDir:     ".",
			Timeout:        "20s",
			ExpectExitCode: 0,
		}
	}
	runSpec := func(t *testing.T, cfg sandboxspec.SandboxConfig) runtime.GatekeeperRunSpec {
		t.Helper()
		tmp := t.TempDir()
		return runtime.GatekeeperRunSpec{
			Sandbox:          cfg,
			HostOS:           "linux",
			HostWorkspaceDir: newFakeGitDir(t),
			BundleDir:        filepath.Join(tmp, "bundle"),
			ImportsDir:       filepath.Join(tmp, "imports"),
			ArtifactsDir:     filepath.Join(tmp, "artifacts"),
		}
	}
	runnerWith := func(exitCode int) *multiRuntimeRunner {
		return &multiRuntimeRunner{handler: func(_ context.Context, _ string, args []string) (string, string, int, error) {
			if len(args) == 0 {
				return "", "", 0, nil
			}
			switch {
			case args[0] == "exec" && args[len(args)-1] == "info":
				return "", "", 0, nil
			case args[0] == "exec":
				return "gvisor-out\n", "gvisor-err\n", exitCode, nil
			default:
				return "", "", 0, nil
			}
		}}
	}

	t.Run("standalone gatekeeper runs detached, execs, then removes synchronously", func(t *testing.T) {
		t.Parallel()

		runner := runnerWith(0)
		engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})
		failure, err := engine.RunGatekeepers(t.Context(), runSpec(t, sandboxspec.SandboxConfig{
			Runtime: sandboxspec.GVisorRuntime, Image: "alpine:latest", Network: "bridge",
		}), []workerspec.GatekeeperConfig{gate("standalone")})
		require.NoError(t, err)
		require.Nil(t, failure)
		require.Len(t, runner.calls, 3, "gVisor standalone must run, exec, then remove exactly once: %v", runner.calls)

		run, execCall, rm := runner.calls[0], runner.calls[1], runner.calls[2]
		assert.True(t, isContainerRunCall(run))
		assert.Equal(t, "nerdctl", run.bin)
		assert.Contains(t, run.args, "-d", "gVisor gatekeepers must run detached to keep stdout")
		assert.Contains(t, run.args, "--log-driver=none")
		assertFlagPair(t, run.args, "--runtime", runtime.GVisorOCIRuntime)
		assertFlagPair(t, run.args, "--entrypoint", "/bin/sh")
		assert.Contains(t, run.args, runtime.NodeContainerBlockingScriptForTest())

		names := collectFlagValues(run.args, "--name")
		require.Len(t, names, 1)

		assert.Equal(t, "nerdctl", execCall.bin)
		assert.Equal(t, "exec", execCall.args[0])
		assert.Contains(t, execCall.args, names[0])
		assert.Equal(t, []string{"/bin/sh", "-c", "echo gate"}, execCall.args[len(execCall.args)-3:])

		assert.Equal(t, "nerdctl", rm.bin)
		assert.Equal(t, []string{"rm", "-f", "-v", names[0]}, rm.args,
			"the gVisor container is destroyed before the host worktree is reconciled")
	})

	t.Run("captured stdout and exit code survive the detached hop", func(t *testing.T) {
		t.Parallel()

		runner := runnerWith(3)
		engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})
		failure, err := engine.RunGatekeepers(t.Context(), runSpec(t, sandboxspec.SandboxConfig{
			Runtime: sandboxspec.GVisorRuntime, Image: "alpine:latest", Network: "bridge",
		}), []workerspec.GatekeeperConfig{gate("mismatch")})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Equal(t, 3, failure.ExitCode, "the detached exec exit code must be reported verbatim")
		assert.Equal(t, "gvisor-out\n", failure.Stdout)
		assert.Equal(t, "gvisor-err\n", failure.Stderr)
		require.Len(t, runner.calls, 3, "removal must still happen after a failing gate: %v", runner.calls)
		assert.Equal(t, "rm", runner.calls[2].args[0])
	})

	t.Run("container nesting never falls back to foreground run", func(t *testing.T) {
		t.Parallel()

		// The unified isolated-kernel sidecar lands in slice 140. What slice 137 owns is the routing
		// decision: configuring container_nesting must never downgrade a gVisor gatekeeper back to the
		// foreground `run --rm` form that silently discards stdout.
		cfg := nestingSandboxConfig(sandboxspec.GVisorRuntime, sandboxspec.DockerRuntime)
		runner := runnerWith(0)
		engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})
		_, err := engine.RunGatekeepers(t.Context(), runSpec(t, cfg), []workerspec.GatekeeperConfig{gate("nested")})

		for _, call := range runner.calls {
			if !isContainerRunCall(call) {
				continue
			}
			assert.Equal(t, "nerdctl", call.bin)
			assert.Contains(t, call.args, "-d", "gVisor containers are always started detached: %v", call.args)
			assert.NotContains(t, call.args, "--rm", "a foreground --rm run would discard gatekeeper stdout")
			if slices.ContainsFunc(collectFlagValues(call.args, "--name"), func(name string) bool {
				return strings.HasPrefix(name, "sofa-gk-")
			}) {
				assertFlagPair(t, call.args, "--runtime", runtime.GVisorOCIRuntime)
				assert.Contains(t, call.args, "--log-driver=none")
			}
		}
		if err != nil {
			// Pre-140 the nested DinD sidecar rejects isolated-kernel runtimes; only that gap may surface.
			assert.Contains(t, err.Error(), "sidecar", "unexpected failure: %v", err)
			assert.NotContains(t, err.Error(), "run --rm")
		}
	})
}

func TestPodmanEngineCrossInstanceRemoveContainerNeverSilentlyLeaks(t *testing.T) {
	t.Parallel()

	const name = "sofa-kata-cross-instance"
	runner := &multiRuntimeRunner{handler: func(_ context.Context, bin string, args []string) (string, string, int, error) {
		if len(args) > 0 && args[0] == "port" {
			return "0.0.0.0:55002\n", "", 0, nil
		}
		if len(args) > 0 && args[0] == "rm" && bin == "podman" {
			// A cleanup engine that guesses podman observes exactly this and must never call it success.
			return "", "Error: no such container: " + name, 125, errors.New("exit status 125")
		}
		return "", "", 0, nil
	}}

	spec := nodeContainerSpecForTest(t, "linux")
	spec.Sandbox = sandboxspec.SandboxConfig{Runtime: sandboxspec.KataRuntime, Image: "alpine:latest", Network: "bridge"}
	spec.ContainerName = name
	spec.PublishPluginPort = true

	first := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})
	_, err := first.StartNodeContainer(t.Context(), spec)
	require.NoError(t, err)

	second := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})
	start := len(runner.calls)
	require.NoError(t, second.RemoveContainer(t.Context(), name))

	removals := runner.calls[start:]
	require.Len(t, removals, 1, "the Kata MicroVM must be destroyed by exactly one precise CLI call: %v", removals)
	assert.Equal(t, "nerdctl", removals[0].bin, "podman cannot own a nerdctl-managed Kata MicroVM")
	assert.Equal(t, []string{"rm", "-f", "-v", name}, removals[0].args)
}

// ---------------------------------------------------------------------------
// Slice 140 — isolated-kernel (Kata dual-MicroVM / gVisor DinG) RSA-4096 mTLS sidecar
// ---------------------------------------------------------------------------

// isolatedNestingRunner answers the documented isolated-kernel CLI sequence. The inspect reply is
// stdout-only because a Kata MicroVM reports its bridge address nowhere else.
func isolatedNestingRunner(t *testing.T, mainName string, failMainRun bool) *multiRuntimeRunner {
	t.Helper()
	return &multiRuntimeRunner{handler: func(_ context.Context, _ string, args []string) (string, string, int, error) {
		if len(args) == 0 {
			return "", "", 0, nil
		}
		switch args[0] {
		case "network", "volume":
			return "", "", 0, nil
		case "inspect":
			return "10.89.0.2\n", "", 0, nil
		case "run":
			if failMainRun && slices.Contains(args, mainName) {
				return "", "cannot start the primary sandbox", 125, errors.New("exit status 125")
			}
			return "c0ffee\n", "", 0, nil
		case "exec":
			if args[len(args)-1] == "info" {
				return "Server Version: 27.0\n", "", 0, nil
			}
			return "", "", 0, nil
		case "port":
			return "19500/tcp -> 0.0.0.0:56789\n", "", 0, nil
		default:
			return "", "", 0, nil
		}
	}}
}

// sidecarScriptArg extracts the `-euc <script>` payload from a sidecar argv.
func sidecarScriptArg(t *testing.T, args []string) string {
	t.Helper()
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-euc" {
			return args[i+1]
		}
	}
	t.Fatalf("sidecar argv carries no -euc script: %v", args)
	return ""
}

func collectMountTarget(t *testing.T, args []string, target string) string {
	t.Helper()
	for _, mount := range collectFlagValues(args, "-v") {
		if idx := strings.LastIndex(mount, ":"+target+":"); idx >= 0 {
			return mount
		}
	}
	t.Fatalf("no mount targets %q in %v", target, collectFlagValues(args, "-v"))
	return ""
}

func TestIsolatedKernelContainerNestingLifecycleAndRollback(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name              string
		sandboxRuntime    string
		wantOCIRuntime    string
		wantLogDriverNone bool
	}{
		{"katacontainer", sandboxspec.KataRuntime, "io.containerd.kata.v2", false},
		{"gvisor", sandboxspec.GVisorRuntime, "io.containerd.runsc.v1", true},
	}

	for _, tc := range cases {
		t.Run(tc.name+" lifecycle and port routing", func(t *testing.T) {
			t.Parallel()

			ws := newFakeGitDir(t)
			mainName := "sofa-worker-iso-" + tc.name
			cfg := nestingSandboxConfig(tc.sandboxRuntime, "docker")
			cfg.ContainerNesting.Image = sandboxspec.DefaultNestedIsolatedDockerImg
			// A config that still claims privileged must be neutralised: the isolated kernel has a
			// hard, hardware-verified red line against --privileged.
			cfg.ContainerNesting.Privileged = true
			layout := nestingLayout(cfg, ws, mainName)
			layout.NestingStorageVolume = "sofa-work-store-abc"
			tlsRoot := t.TempDir()

			runner := isolatedNestingRunner(t, mainName, false)
			engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner, TLSTempRoot: tlsRoot})

			name, err := engine.StartDetached(t.Context(), layout)
			require.NoError(t, err)
			require.Equal(t, mainName, name)

			networkIdx := runner.find(0, func(call multiRuntimeCall) bool {
				return len(call.args) >= 3 && call.args[0] == "network" && call.args[1] == "create"
			})
			require.NotEqual(t, -1, networkIdx, "the dedicated bridge must be created: %v", runner.calls)
			assert.Equal(t, "nerdctl", runner.calls[networkIdx].bin)
			netName := runner.calls[networkIdx].args[2]
			require.Regexp(t, `^sofa-net-[0-9a-f]{12}$`, netName)
			suffix := strings.TrimPrefix(netName, "sofa-net-")

			tmpVolIdx := runner.find(0, func(call multiRuntimeCall) bool {
				return len(call.args) >= 3 && call.args[0] == "volume" && call.args[1] == "create" &&
					strings.HasPrefix(call.args[2], "sofa-tmp-")
			})
			require.NotEqual(t, -1, tmpVolIdx, "the shared /tmp volume must be created: %v", runner.calls)
			tmpVol := runner.calls[tmpVolIdx].args[2]
			assert.Equal(t, "sofa-tmp-"+suffix, tmpVol)
			assert.False(t, slices.ContainsFunc(recordedIsolatedArgs(runner), func(args []string) bool {
				return slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "sofa-sock-") })
			}), "an isolated kernel has no cross-kernel unix socket volume")

			sidecarName := "sofa-sc-" + suffix
			sidecarIdx := runner.find(0, func(call multiRuntimeCall) bool {
				return len(call.args) > 0 && call.args[0] == "run" && slices.Contains(call.args, sidecarName)
			})
			require.NotEqual(t, -1, sidecarIdx, "the engine sidecar must start: %v", runner.calls)
			assert.Less(t, networkIdx, sidecarIdx, "the bridge exists before the sidecar joins it")
			assert.Less(t, tmpVolIdx, sidecarIdx, "the /tmp volume exists before the sidecar mounts it")

			sidecarCall := runner.calls[sidecarIdx]
			sidecarArgs := sidecarCall.args
			assert.Equal(t, "nerdctl", sidecarCall.bin, "only nerdctl can start an isolated-kernel sidecar")
			assert.Contains(t, sidecarArgs, "-d")
			assertFlagPair(t, sidecarArgs, "--name", sidecarName)
			assertFlagPair(t, sidecarArgs, "--network", netName)
			assertFlagPair(t, sidecarArgs, "--runtime", tc.wantOCIRuntime)
			assertFlagPair(t, sidecarArgs, "--cap-add", "all")
			assertFlagPair(t, sidecarArgs, "--security-opt", "seccomp=unconfined")
			assert.NotContains(t, sidecarArgs, "--privileged", "hard red line: Kata/gVisor crash on privileged")
			assert.NotContains(t, sidecarArgs, "/dev/fuse", "no host FUSE node may cross the kernel boundary")
			assert.Equal(t, tc.wantLogDriverNone, slices.Contains(sidecarArgs, "--log-driver=none"))
			assertFlagPair(t, sidecarArgs, "-e", "HOME=/tmp/sofa-home")
			assertFlagPair(t, sidecarArgs, "-e", "TMPDIR=/tmp")
			assert.Contains(t, sidecarArgs, sandboxspec.DefaultNestedIsolatedDockerImg)

			tlsServerMount := collectMountTarget(t, sidecarArgs, "/.sofa/engine-tls-server")
			assert.True(t, strings.HasSuffix(tlsServerMount, ":/.sofa/engine-tls-server:ro"))
			assert.Contains(t, tlsServerMount, "sofa-etls-")
			assert.Contains(t, collectFlagValues(sidecarArgs, "-v"), tmpVol+":/tmp:rw")

			mounts := collectFlagValues(sidecarArgs, "-v")
			script := sidecarScriptArg(t, sidecarArgs)
			assert.Contains(t, script, "sleep 0.05")
			assert.Contains(t, script, "/.sofa/engine-tls-server/ready")
			assert.Contains(t, script, "--host=tcp://0.0.0.0:2376")
			assert.Contains(t, script, "--tlsverify")
			assert.Contains(t, script, "--tlscacert=/.sofa/engine-tls-server/ca.pem")
			assert.Contains(t, script, "--tlscert=/.sofa/engine-tls-server/server-cert.pem")
			assert.Contains(t, script, "--tlskey=/.sofa/engine-tls-server/server-key.pem")

			if tc.sandboxRuntime == sandboxspec.GVisorRuntime {
				assertFlagPair(t, sidecarArgs, "--tmpfs", "/var/lib/docker:exec")
				assert.False(t, slices.ContainsFunc(mounts, func(m string) bool {
					return strings.Contains(m, "sofa-work-store-abc")
				}), "gVisor's gofer mount breaks overlay2, so the backing volume must be ignored")
				assert.Contains(t, script, "exec dockerd --iptables=false --ip6tables=false")
				assert.NotContains(t, script, "dind dockerd")
				assert.NotContains(t, script, "mount -o remount,rw /proc/sys")
				assert.NotContains(t, script, "truncate -s 64G")
			} else {
				assert.Contains(t, mounts, "sofa-work-store-abc:/.sofa/docker-backing:rw",
					"the backing volume is mounted under /.sofa, never on /var/lib/docker")
				assert.False(t, slices.ContainsFunc(mounts, func(m string) bool {
					return strings.Contains(m, ":/var/lib/docker")
				}), "virtiofs cannot host overlay2")
				assert.NotContains(t, sidecarArgs, "--tmpfs")
				assert.Contains(t, script, "mount -o remount,rw /proc/sys")
				assert.Contains(t, script, "mount -o remount,rw /sys/fs/cgroup")
				assert.Contains(t, script, "/sys/fs/cgroup/init")
				assert.Contains(t, script, "cgroup.subtree_control")
				assert.Contains(t, script, "mkdir -p /sys/fs/cgroup/init")
				assert.Contains(t, script, "mknod -m 0660 /dev/loop-control c 10 237")
				assert.Contains(t, script, `"/dev/loop$n"`)
				assert.Contains(t, script, "truncate -s 64G")
				assert.Contains(t, script, "mkfs.ext4 -F -q")
				assert.Contains(t, script, "e2fsck -pf")
				assert.Contains(t, script, "falling back to volatile tmpfs")
				assert.Contains(t, script, "mount -t tmpfs -o exec tmpfs /var/lib/docker")
				assert.Contains(t, script, "if command -v dind >/dev/null 2>&1")
				assert.Contains(t, script, "exec dind dockerd")
				assert.NotContains(t, script, "--iptables=false",
					"Kata keeps the guest kernel's full bridge networking")
			}

			// ⑤ inspect must read stdout only and ⑦ must probe before the primary container starts.
			inspectIdx := runner.find(sidecarIdx, func(call multiRuntimeCall) bool {
				return len(call.args) > 0 && call.args[0] == "inspect"
			})
			require.NotEqual(t, -1, inspectIdx)
			assert.Equal(t, []string{
				"inspect",
				"--format",
				"{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}{{.NetworkSettings.IPAddress}}",
				sidecarName,
			}, runner.calls[inspectIdx].args)
			probeIdx := runner.find(inspectIdx, func(call multiRuntimeCall) bool {
				return len(call.args) > 0 && call.args[0] == "exec" && call.args[len(call.args)-1] == "info"
			})
			require.NotEqual(t, -1, probeIdx, "the sidecar must be probed for readiness")
			assert.Equal(t, []string{
				"exec",
				sidecarName,
				"docker",
				"--host=tcp://127.0.0.1:2376",
				"--tlsverify",
				"--tlscacert=/.sofa/engine-tls-server/ca.pem",
				"--tlscert=/.sofa/engine-tls-server/probe-cert.pem",
				"--tlskey=/.sofa/engine-tls-server/probe-key.pem",
				"info",
			}, runner.calls[probeIdx].args)

			primaryIdx := runner.find(probeIdx, func(call multiRuntimeCall) bool {
				return len(call.args) > 0 && call.args[0] == "run" && slices.Contains(call.args, mainName)
			})
			require.NotEqual(t, -1, primaryIdx, "the primary container starts only after the probe")
			primaryCall := runner.calls[primaryIdx]
			assert.Equal(t, "nerdctl", primaryCall.bin)
			primaryArgs := primaryCall.args
			assertFlagPair(t, primaryArgs, "--network", netName)
			assert.False(t, slices.ContainsFunc(primaryArgs, func(a string) bool {
				return strings.HasPrefix(a, "--network=container:")
			}), "two MicroVMs cannot share one network namespace")
			wantPublish := "127.0.0.1::19500"
			if goruntime.GOOS == "windows" && tc.sandboxRuntime == sandboxspec.GVisorRuntime {
				wantPublish = "19500"
			}
			assertFlagPair(t, primaryArgs, "-p", wantPublish)
			assert.NotContains(t, primaryArgs, "--privileged")
			assert.NotContains(t, primaryArgs, "--cap-add", "the primary sandbox stays zero-privilege")
			// The primary sandbox itself still runs on the isolated kernel.
			assertFlagPair(t, primaryArgs, "--runtime", tc.wantOCIRuntime)

			envEntries := collectFlagValues(primaryArgs, "-e")
			assert.Contains(t, envEntries, "DOCKER_HOST=tcp://10.89.0.2:2376")
			assert.Contains(t, envEntries, "DOCKER_TLS_VERIFY=1")
			assert.Contains(t, envEntries, "DOCKER_CERT_PATH=/.sofa/engine-tls")
			assert.Contains(t, envEntries, "SOFA_NESTING_HOST=10.89.0.2")
			assert.Contains(t, envEntries, "TESTCONTAINERS_HOST_OVERRIDE=10.89.0.2")
			assert.Contains(t, envEntries, "TESTCONTAINERS_RYUK_DISABLED=true")
			assert.NotContains(t, envEntries, "DOCKER_HOST=unix:///.sofa/engine/engine.sock")

			primaryMounts := collectFlagValues(primaryArgs, "-v")
			clientMount := collectMountTarget(t, primaryArgs, "/.sofa/engine-tls")
			assert.True(t, strings.HasSuffix(clientMount, ":/.sofa/engine-tls:ro"))
			assert.Contains(t, clientMount, "sofa-etls-")
			assert.Contains(t, primaryMounts, tmpVol+":/tmp:rw")
			assert.Equal(t, filepath.Join(ws, ".git")+":/workspace/.git:ro", primaryMounts[len(primaryMounts)-1],
				"the /workspace/.git:ro mask must stay the final mount")

			// Port() must query the primary container: the isolated sidecar shares no netns.
			portStart := len(runner.calls)
			addr, err := engine.Port(t.Context(), mainName, 19500)
			require.NoError(t, err)
			assert.Equal(t, "127.0.0.1:56789", addr)
			require.Len(t, runner.calls, portStart+1)
			assert.Equal(t, "port", runner.calls[portStart].args[0])
			assert.Equal(t, mainName, runner.calls[portStart].args[1],
				"the primary container owns the published plugin port")

			// Five-step reverse teardown with the /workspace permission hand-back.
			teardownStart := len(runner.calls)
			require.NoError(t, engine.StopNodeContainer(t.Context(), mainName))
			teardown := runner.calls[teardownStart:]

			findIn := func(predicate func(multiRuntimeCall) bool) int {
				for i, call := range teardown {
					if predicate(call) {
						return i
					}
				}
				t.Fatalf("expected teardown command missing from %v", teardown)
				return -1
			}
			mainRmIdx := findIn(func(call multiRuntimeCall) bool {
				return len(call.args) >= 2 && call.args[0] == "rm" && call.args[len(call.args)-1] == mainName
			})
			chmodIdx := findIn(func(call multiRuntimeCall) bool {
				return len(call.args) >= 2 && call.args[0] == "exec" && call.args[1] == sidecarName &&
					slices.Contains(call.args, "chmod")
			})
			assert.Equal(t, []string{"exec", sidecarName, "chmod", "-R", "u+rwX,go+rX", "/workspace"},
				teardown[chmodIdx].args, "the rootful sidecar must hand /workspace back to the worker")
			assert.Equal(t, "nerdctl", teardown[chmodIdx].bin)
			sidecarRmIdx := findIn(func(call multiRuntimeCall) bool {
				return len(call.args) >= 2 && call.args[0] == "rm" && call.args[len(call.args)-1] == sidecarName
			})
			volumeRmIdx := findIn(func(call multiRuntimeCall) bool {
				return len(call.args) > 0 && call.args[0] == "volume" && call.args[1] == "rm" &&
					slices.Contains(call.args, tmpVol)
			})
			networkRmIdx := findIn(func(call multiRuntimeCall) bool {
				return len(call.args) > 0 && call.args[0] == "network" && call.args[1] == "rm" &&
					slices.Contains(call.args, netName)
			})
			assert.Less(t, mainRmIdx, chmodIdx, "the primary container is removed first")
			assert.Less(t, chmodIdx, sidecarRmIdx, "the permission hand-back precedes sidecar removal")
			assert.Less(t, sidecarRmIdx, volumeRmIdx, "temporary volumes are removed after the sidecar")
			assert.Less(t, volumeRmIdx, networkRmIdx, "the bridge is removed after its consumers")
			assert.Equal(t, "nerdctl", teardown[networkRmIdx].bin)

			entries, err := os.ReadDir(tlsRoot)
			require.NoError(t, err)
			assert.Empty(t, entries, "the host-side sofa-etls-* PKI directory must be removed")
		})

		t.Run(tc.name+" primary run failure rolls back every resource", func(t *testing.T) {
			t.Parallel()

			ws := newFakeGitDir(t)
			mainName := "sofa-worker-iso-fail-" + tc.name
			cfg := nestingSandboxConfig(tc.sandboxRuntime, "docker")
			cfg.ContainerNesting.Image = sandboxspec.DefaultNestedIsolatedDockerImg
			layout := nestingLayout(cfg, ws, mainName)
			layout.NestingStorageVolume = "sofa-work-store-abc"
			tlsRoot := t.TempDir()

			runner := isolatedNestingRunner(t, mainName, true)
			engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner, TLSTempRoot: tlsRoot})

			_, err := engine.StartDetached(t.Context(), layout)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "cannot start the primary sandbox")

			netName := ""
			for _, call := range runner.calls {
				if len(call.args) >= 3 && call.args[0] == "network" && call.args[1] == "create" {
					netName = call.args[2]
				}
			}
			require.NotEmpty(t, netName)
			sidecarName := "sofa-sc-" + strings.TrimPrefix(netName, "sofa-net-")
			tmpVol := "sofa-tmp-" + strings.TrimPrefix(netName, "sofa-net-")

			assert.True(t, slices.ContainsFunc(recordedIsolatedArgs(runner), func(args []string) bool {
				return len(args) >= 2 && args[0] == "rm" && args[len(args)-1] == sidecarName
			}), "the sidecar must be rolled back: %v", recordedIsolatedArgs(runner))
			assert.True(t, slices.ContainsFunc(recordedIsolatedArgs(runner), func(args []string) bool {
				return len(args) > 0 && args[0] == "volume" && args[1] == "rm" && slices.Contains(args, tmpVol)
			}), "the temp volume must be rolled back: %v", recordedIsolatedArgs(runner))
			assert.True(t, slices.ContainsFunc(recordedIsolatedArgs(runner), func(args []string) bool {
				return len(args) > 0 && args[0] == "network" && args[1] == "rm" && slices.Contains(args, netName)
			}), "the bridge must be rolled back: %v", recordedIsolatedArgs(runner))

			entries, readErr := os.ReadDir(tlsRoot)
			require.NoError(t, readErr)
			assert.Empty(t, entries, "the host PKI directory must be rolled back")
		})
	}
}

func recordedIsolatedArgs(runner *multiRuntimeRunner) [][]string {
	out := make([][]string, 0, len(runner.calls))
	for _, call := range runner.calls {
		out = append(out, call.args)
	}
	return out
}

func TestBuildRunArgs_NerdctlDetachedOmitsRM(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".git"), 0o755))

	for _, rt := range []string{sandboxspec.NerdctlRuntime, sandboxspec.GVisorRuntime, sandboxspec.KataRuntime} {
		t.Run("detached_"+rt, func(t *testing.T) {
			args, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
				Sandbox: sandboxspec.SandboxConfig{
					Runtime: rt,
					Image:   "alpine:latest",
					Network: "bridge",
				},
				HostWorkspaceDir:    ws,
				ContainerName:       "sofa-node-test",
				Detached:            true,
				SharedNodeContainer: true,
			})
			require.NoError(t, err)
			assert.Contains(t, args, "-d")
			assert.NotContains(t, args, "--rm", "nerdctl rejects combining -d and --rm")
		})
	}

	t.Run("detached_docker_keeps_rm", func(t *testing.T) {
		args, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
			Sandbox: sandboxspec.SandboxConfig{
				Runtime: sandboxspec.DockerRuntime,
				Image:   "alpine:latest",
				Network: "bridge",
			},
			HostWorkspaceDir:    ws,
			ContainerName:       "sofa-node-docker",
			Detached:            true,
			SharedNodeContainer: true,
		})
		require.NoError(t, err)
		assert.Contains(t, args, "-d")
		assert.Contains(t, args, "--rm")
	})

	t.Run("foreground_nerdctl_keeps_rm", func(t *testing.T) {
		args, err := runtime.BuildRunArgs(runtime.SessionMountLayout{
			Sandbox: sandboxspec.SandboxConfig{
				Runtime: sandboxspec.NerdctlRuntime,
				Image:   "alpine:latest",
				Network: "bridge",
			},
			HostWorkspaceDir: ws,
			Detached:         false,
		})
		require.NoError(t, err)
		assert.NotContains(t, args, "-d")
		assert.Contains(t, args, "--rm")
	})
}

type concurrentPortFakeRunner struct {
	mu            sync.Mutex
	inFlightRuns  int
	maxConcurrent int
	nextPort      int
	portByName    map[string]int
	forcePort     int
	removed       []string
}

func (r *concurrentPortFakeRunner) Run(ctx context.Context, bin string, args []string, _ io.Reader) (string, string, int, error) {
	if len(args) == 0 {
		return "", "", 0, nil
	}
	switch args[0] {
	case "run":
		name := ""
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--name" {
				name = args[i+1]
				break
			}
		}
		r.mu.Lock()
		r.inFlightRuns++
		if r.inFlightRuns > r.maxConcurrent {
			r.maxConcurrent = r.inFlightRuns
		}
		// Simulate nerdctl's non-atomic userspace port probe: read nextPort BEFORE sleeping,
		// then commit after sleeping. Two overlapping runs read the same port!
		chosen := r.nextPort
		if r.forcePort > 0 {
			chosen = r.forcePort
		}
		r.mu.Unlock()

		time.Sleep(15 * time.Millisecond)

		r.mu.Lock()
		r.inFlightRuns--
		r.portByName[name] = chosen
		if r.forcePort == 0 && chosen == r.nextPort {
			r.nextPort++
		}
		r.mu.Unlock()
		return "cid-" + name + "\n", "", 0, nil
	case "port":
		name := ""
		if len(args) >= 2 {
			name = args[1]
		}
		r.mu.Lock()
		p := r.portByName[name]
		r.mu.Unlock()
		return fmt.Sprintf("127.0.0.1:%d\n", p), "", 0, nil
	case "rm":
		r.mu.Lock()
		if len(args) >= 2 {
			r.removed = append(r.removed, args[len(args)-1])
		}
		r.mu.Unlock()
		return "", "", 0, nil
	default:
		return "", "", 0, nil
	}
}

func TestStartNodeContainer_NerdctlPortAllocationIsConcurrencySafe(t *testing.T) {
	ws := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".git"), 0o755))

	runner := &concurrentPortFakeRunner{
		nextPort:   49153,
		portByName: make(map[string]int),
	}
	eng := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})

	runtimes := []string{
		sandboxspec.NerdctlRuntime,
		sandboxspec.GVisorRuntime,
		sandboxspec.KataRuntime,
		sandboxspec.NerdctlRuntime,
		sandboxspec.GVisorRuntime,
		sandboxspec.KataRuntime,
	}

	var wg sync.WaitGroup
	handles := make([]runtime.NodeContainerHandle, len(runtimes))
	errs := make([]error, len(runtimes))

	for i, rt := range runtimes {
		wg.Add(1)
		go func(idx int, runtimeName string) {
			defer wg.Done()
			handles[idx], errs[idx] = eng.StartNodeContainer(context.Background(), runtime.NodeContainerSpec{
				ContainerName:     fmt.Sprintf("sofa-node-conc-%d", idx),
				Sandbox:           sandboxspec.SandboxConfig{Runtime: runtimeName, Image: "alpine:latest", Network: "bridge"},
				HostWorkspaceDir:  ws,
				HostOS:            "windows",
				PublishPluginPort: true,
			})
		}(i, rt)
	}
	wg.Wait()

	assert.Equal(t, 1, runner.maxConcurrent,
		"concurrent nerdctl/gvisor/katacontainer port-publishing starts must be serialized to prevent nerdctl TOCTOU port collisions")

	seenPorts := make(map[int]string, len(runtimes))
	for i := range runtimes {
		require.NoError(t, errs[i], "worker %d must start cleanly", i)
		require.Greater(t, handles[i].HostPluginPort, 0)
		if prev, dup := seenPorts[handles[i].HostPluginPort]; dup {
			t.Fatalf("port collision: %s and %s both got port %d", prev, handles[i].ContainerName, handles[i].HostPluginPort)
		}
		seenPorts[handles[i].HostPluginPort] = handles[i].ContainerName
	}

	// Stopping containers must release their claimed ports so subsequent containers can reuse them.
	for _, h := range handles {
		require.NoError(t, eng.StopNodeContainer(context.Background(), h.ContainerName))
	}
	runner.mu.Lock()
	runner.nextPort = 49153
	runner.mu.Unlock()
	reused, err := eng.StartNodeContainer(context.Background(), runtime.NodeContainerSpec{
		ContainerName:     "sofa-node-reuse",
		Sandbox:           sandboxspec.SandboxConfig{Runtime: sandboxspec.KataRuntime, Image: "alpine:latest", Network: "bridge"},
		HostWorkspaceDir:  ws,
		HostOS:            "windows",
		PublishPluginPort: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 49153, reused.HostPluginPort)
}

func TestStartNodeContainer_RejectsCollidingPublishedPluginPortAndRollsBack(t *testing.T) {
	ws := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".git"), 0o755))

	runner := &concurrentPortFakeRunner{
		forcePort:  49153,
		portByName: make(map[string]int),
	}
	eng := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})

	first, err := eng.StartNodeContainer(context.Background(), runtime.NodeContainerSpec{
		ContainerName:     "sofa-node-first",
		Sandbox:           sandboxspec.SandboxConfig{Runtime: sandboxspec.KataRuntime, Image: "alpine:latest", Network: "bridge"},
		HostWorkspaceDir:  ws,
		HostOS:            "windows",
		PublishPluginPort: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 49153, first.HostPluginPort)

	_, err = eng.StartNodeContainer(context.Background(), runtime.NodeContainerSpec{
		ContainerName:     "sofa-node-second",
		Sandbox:           sandboxspec.SandboxConfig{Runtime: sandboxspec.GVisorRuntime, Image: "alpine:latest", Network: "bridge"},
		HostWorkspaceDir:  ws,
		HostOS:            "windows",
		PublishPluginPort: true,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "49153")
	assert.Contains(t, err.Error(), "sofa-node-first")
	assert.Contains(t, runner.removed, "sofa-node-second", "colliding container must be rolled back")
}

// ---------------------------------------------------------------------------
// Slice 155 — expert role mounts, concurrent plugin ports and gatekeeper results
// ---------------------------------------------------------------------------

// TestNodeContainerExpertRoleMounts pins the byte-for-byte compatibility of an unconfigured node
// container plus the symmetric expert1/expert2 mount tree required by duo_review arbitration.
func TestNodeContainerExpertRoleMounts(t *testing.T) {
	t.Parallel()

	withIPC := func(spec runtime.NodeContainerSpec) runtime.NodeContainerSpec {
		root := t.TempDir()
		spec.WorkToolIPCDir = filepath.Join(root, "ipc-work")
		spec.QCToolIPCDir = filepath.Join(root, "ipc-qc")
		return spec
	}
	base, err := runtime.NodeContainerLayout(withIPC(nodeContainerSpecForTest(t, "linux")))
	require.NoError(t, err)
	require.Len(t, base.RoleMounts, 10, "a node container without experts keeps exactly the work/qc mounts")

	type expertDirs struct {
		harness, skills, tools, store, ipc string
	}
	newDirs := func(t *testing.T) expertDirs {
		t.Helper()
		root := t.TempDir()
		return expertDirs{
			harness: filepath.Join(root, "harness"),
			skills:  filepath.Join(root, "skills"),
			tools:   filepath.Join(root, "tools"),
			store:   filepath.Join(root, "store"),
			ipc:     filepath.Join(root, "ipc"),
		}
	}
	e1, e2 := newDirs(t), newDirs(t)

	spec := withIPC(nodeContainerSpecForTest(t, "linux"))
	spec.Expert1HarnessDir = e1.harness
	spec.Expert1SkillsDir = e1.skills
	spec.Expert1ToolsDir = e1.tools
	spec.Expert1SessionStoreDir = e1.store
	spec.Expert1ToolIPCDir = e1.ipc
	spec.Expert2HarnessDir = e2.harness
	spec.Expert2SkillsDir = e2.skills
	spec.Expert2ToolsDir = e2.tools
	spec.Expert2SessionStoreDir = e2.store
	spec.Expert2ToolIPCDir = e2.ipc

	layout, err := runtime.NodeContainerLayout(spec)
	require.NoError(t, err)
	require.Len(t, layout.RoleMounts, 20, "each expert adds five mounts after the work/qc pairs")

	expertMounts := layout.RoleMounts[10:]
	want := []runtime.BindMount{
		{Source: e1.harness, Target: "/.sofa/harness/expert1", ReadOnly: true},
		{Source: e1.skills, Target: "/.sofa/skills/expert1", ReadOnly: true},
		{Source: e1.tools, Target: "/.sofa/tools/expert1", ReadOnly: true},
		{Source: e1.store, Target: "/.sofa/session-store/expert1", ReadOnly: false},
		{Source: e1.ipc, Target: "/.sofa/tool-ipc/expert1", ReadOnly: false},
		{Source: e2.harness, Target: "/.sofa/harness/expert2", ReadOnly: true},
		{Source: e2.skills, Target: "/.sofa/skills/expert2", ReadOnly: true},
		{Source: e2.tools, Target: "/.sofa/tools/expert2", ReadOnly: true},
		{Source: e2.store, Target: "/.sofa/session-store/expert2", ReadOnly: false},
		{Source: e2.ipc, Target: "/.sofa/tool-ipc/expert2", ReadOnly: false},
	}
	require.Equal(t, want, expertMounts)

	// The role directory names are part of the frozen contract with the harness entrypoint.
	assert.Equal(t, "expert1", runtime.NodeExpert1Role)
	assert.Equal(t, "expert2", runtime.NodeExpert2Role)
	assert.Equal(t, "/.sofa/tool-ipc/expert1", runtime.NodeExpert1ToolIPCDir)
	assert.Equal(t, "/.sofa/tool-ipc/expert2", runtime.NodeExpert2ToolIPCDir)

	runArgs, err := runtime.BuildRunArgs(layout)
	require.NoError(t, err)
	volumes := collectFlagValues(runArgs, "-v")
	for _, m := range want {
		assert.Contains(t, volumes, m.FlagValue(), "the expert mount must reach the container argv")
	}
}

// TestPodmanEngineStartNodeContainerExpertPluginPorts pins the concurrent loopback publication of
// the expert plugin ports on non-Linux hosts, both for a regular container and for the shared-netns
// nesting sidecar that owns the publication.
func TestPodmanEngineStartNodeContainerExpertPluginPorts(t *testing.T) {
	t.Parallel()

	hostPort := func(port string) string {
		switch port {
		case "19500":
			return "127.0.0.1:49152"
		case "19501":
			return "127.0.0.1:49161"
		case "19502":
			return "[::1]:49162"
		default:
			return ""
		}
	}
	newRunner := func() *scriptedCmdRunner {
		return &scriptedCmdRunner{handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
			switch {
			case len(args) > 0 && args[0] == "port" && len(args) >= 3:
				if mapping := hostPort(args[2]); mapping != "" {
					return mapping + "\n", "", 0, nil
				}
				return "", "no such published port", 1, nil
			case len(args) > 0 && args[0] == "run":
				return "c0ffee\n", "", 0, nil
			}
			return "", "", 0, nil
		}}
	}
	expertSpec := func(t *testing.T, hostOS string) runtime.NodeContainerSpec {
		t.Helper()
		spec := nodeContainerSpecForTest(t, hostOS)
		spec.PublishPluginPort = true
		root := t.TempDir()
		spec.Expert1HarnessDir = filepath.Join(root, "h1")
		spec.Expert2HarnessDir = filepath.Join(root, "h2")
		spec.ExtraPluginPorts = []int{runtime.ContainerExpert1PluginPort, runtime.ContainerExpert2PluginPort}
		return spec
	}

	t.Run("regular container publishes every expert port", func(t *testing.T) {
		t.Parallel()

		runner := newRunner()
		engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
		handle, err := engine.StartNodeContainer(context.Background(), expertSpec(t, "darwin"))
		require.NoError(t, err)

		require.Len(t, runner.recorded, 4, "one run plus one port query per published port")
		published := collectFlagValues(runner.recorded[0].args, "-p")
		assert.Equal(t, []string{"127.0.0.1::19500", "127.0.0.1::19501", "127.0.0.1::19502"}, published)
		assert.Equal(t, 49152, handle.HostPluginPort)
		require.Equal(t, map[int]int{19501: 49161, 19502: 49162}, handle.ExtraHostPluginPorts)
	})

	t.Run("no expert ports keeps the single plugin port", func(t *testing.T) {
		t.Parallel()

		spec := nodeContainerSpecForTest(t, "darwin")
		spec.PublishPluginPort = true
		runner := newRunner()
		engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
		handle, err := engine.StartNodeContainer(context.Background(), spec)
		require.NoError(t, err)

		require.Len(t, runner.recorded, 2)
		assert.Equal(t, []string{"127.0.0.1::19500"}, collectFlagValues(runner.recorded[0].args, "-p"))
		assert.Equal(t, 49152, handle.HostPluginPort)
		assert.Empty(t, handle.ExtraHostPluginPorts)
	})

	t.Run("nesting sidecar owns the expert port publication", func(t *testing.T) {
		t.Parallel()

		spec := expertSpec(t, "darwin")
		spec.Sandbox = nestingSandboxConfig("podman", "podman")
		spec.Sandbox.ContainerNesting.StartupTimeout = "5s"
		spec.NestingStorageVolume = "sofa-store-work"
		runner := newRunner()
		engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
		handle, err := engine.StartNodeContainer(context.Background(), spec)
		require.NoError(t, err)

		var sidecarArgs, mainArgs []string
		for _, rec := range runner.recorded {
			if len(rec.args) == 0 || rec.args[0] != "run" {
				continue
			}
			if sidecarArgs == nil {
				sidecarArgs = rec.args
				continue
			}
			mainArgs = rec.args
		}
		require.NotNil(t, mainArgs)
		assert.ElementsMatch(t,
			[]string{"127.0.0.1::19500", "127.0.0.1::19501", "127.0.0.1::19502"},
			collectFlagValues(sidecarArgs, "-p"),
			"the shared-netns sidecar publishes every plugin port because the primary shares its netns")
		assert.Empty(t, collectFlagValues(mainArgs, "-p"), "the primary must never publish a port of its own")
		require.Equal(t, map[int]int{19501: 49161, 19502: 49162}, handle.ExtraHostPluginPorts)
	})

	t.Run("invalid extra port is rejected before any container starts", func(t *testing.T) {
		t.Parallel()

		for _, port := range []int{0, -1, 70000, runtime.ContainerPluginPort} {
			spec := expertSpec(t, "darwin")
			spec.ExtraPluginPorts = []int{port}
			runner := newRunner()
			engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
			_, err := engine.StartNodeContainer(context.Background(), spec)
			require.Error(t, err, "extra plugin port %d must be rejected", port)
			assert.Contains(t, err.Error(), "plugin port")
			assert.Empty(t, runner.recorded, "a rejected spec must never reach the container runtime")
		}
	})
}

// TestPodmanEngineRunGatekeepersCapturesPassOutputTails pins the optional pass-state output capture:
// only a passed gatekeeper records a tail, and the tail never exceeds 8 KiB.
func TestPodmanEngineRunGatekeepersCapturesPassOutputTails(t *testing.T) {
	t.Parallel()

	longOutput := strings.Repeat("0123456789", 900) // 9000 bytes, above the 8 KiB cap
	spec := func(results *[]runtime.GatekeeperRunResult) runtime.GatekeeperRunSpec {
		return runtime.GatekeeperRunSpec{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
			HostWorkspaceDir: newFakeGitDir(t),
			HostOS:           "linux",
			Results:          results,
		}
	}

	t.Run("passing exec gatekeeper records its output tail", func(t *testing.T) {
		t.Parallel()

		runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
			return "all good\n", "warning: slow\n", 0, nil
		}}
		engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
		runSpec := spec(&[]runtime.GatekeeperRunResult{})
		runSpec.ExistingContainerName = "sofa-node-1-abcdef"
		failure, err := engine.RunGatekeepers(context.Background(), runSpec, []workerspec.GatekeeperConfig{{
			Name: "unit", Command: []string{"sh", "-c", "true"}, Timeout: "30s", ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.Nil(t, failure)
		require.Len(t, *runSpec.Results, 1)
		assert.Equal(t, runtime.GatekeeperRunResult{
			Name:       "unit",
			ExitCode:   0,
			OutputTail: "all good\nwarning: slow\n",
		}, (*runSpec.Results)[0])
	})

	t.Run("standalone gatekeeper tail is capped at 8 KiB", func(t *testing.T) {
		t.Parallel()

		runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
			if len(args) > 0 && args[0] == "run" {
				return longOutput, "", 0, nil
			}
			return "", "", 0, nil
		}}
		engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
		runSpec := spec(&[]runtime.GatekeeperRunResult{})
		failure, err := engine.RunGatekeepers(context.Background(), runSpec, []workerspec.GatekeeperConfig{{
			Name: "lint", Command: []string{"sh", "-c", "true"}, Timeout: "30s", ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.Nil(t, failure)
		require.Len(t, *runSpec.Results, 1)
		tail := (*runSpec.Results)[0].OutputTail
		assert.Len(t, tail, 8<<10)
		assert.Equal(t, longOutput[len(longOutput)-(8<<10):], tail)
	})

	t.Run("failing gatekeeper and nil results stay silent", func(t *testing.T) {
		t.Parallel()

		runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
			return "", "boom", 2, nil
		}}
		engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
		results := []runtime.GatekeeperRunResult{}
		runSpec := spec(&results)
		runSpec.ExistingContainerName = "sofa-node-1-abcdef"
		failure, err := engine.RunGatekeepers(context.Background(), runSpec, []workerspec.GatekeeperConfig{{
			Name: "unit", Command: []string{"sh", "-c", "false"}, Timeout: "30s", ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Empty(t, results, "a failed gatekeeper is reported through GatekeeperFailure, not Results")

		nilSpec := spec(nil)
		nilSpec.ExistingContainerName = "sofa-node-1-abcdef"
		runner2 := &scriptedCmdRunner{handler: func(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
			return "fine\n", "", 0, nil
		}}
		engine2 := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner2})
		failure, err = engine2.RunGatekeepers(context.Background(), nilSpec, []workerspec.GatekeeperConfig{{
			Name: "unit", Command: []string{"sh", "-c", "true"}, Timeout: "30s", ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.Nil(t, failure)
	})
}
