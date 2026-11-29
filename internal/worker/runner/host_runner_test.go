package runner_test

import (
	"context"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	runner "github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
)

// hostFakeGitAdapter layers the host workspace helpers onto fakeGitAdapter so the runner can take
// its host workspace branch.
type hostFakeGitAdapter struct {
	*fakeGitAdapter
	excludeCalls []string
}

func (h *hostFakeGitAdapter) EnsureSofaExclude(_ context.Context, workspaceDir string) error {
	h.excludeCalls = append(h.excludeCalls, workspaceDir)
	infoDir := filepath.Join(workspaceDir, ".git", "info")
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(infoDir, "exclude"), []byte("/.sofa/\n"), 0o644)
}

func (h *hostFakeGitAdapter) CloneShallowSnapshot(_ context.Context, _, destDir string) error {
	return os.MkdirAll(filepath.Join(destDir, ".git", "shallow"), 0o755)
}

func (h *hostFakeGitAdapter) SyncWorktreeChanges(_ context.Context, _, _ string) error { return nil }

func hostSandboxes() map[string]sandboxspec.SandboxConfig {
	catalog := testSandboxes()
	catalog["sandbox.host"] = sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"}
	return catalog
}

func hostHarnesses() map[string]harnessspec.HarnessConfig { return testHarnesses() }

func TestWorkerRunnerHostWorkSessionUsesHostLayout(t *testing.T) {
	ctx := context.Background()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}
	hostGit := &hostFakeGitAdapter{fakeGitAdapter: fakeGit}

	var (
		launchReq   runner.SessionLaunchRequest
		sessionCfg  harnessruntime.SessionConfig
		launchCount int
		excludeBody string
		artifactsOK bool
		importsOK   bool
	)
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				launchReq = req
				launchCount++
				ws := req.MountLayout.HostWorkspaceDir
				if info, statErr := os.Stat(filepath.Join(ws, ".sofa", "artifacts")); statErr == nil && info.IsDir() {
					artifactsOK = true
				}
				if info, statErr := os.Stat(filepath.Join(ws, ".sofa", "imports")); statErr == nil && info.IsDir() {
					importsOK = true
				}
				if raw, readErr := os.ReadFile(filepath.Join(ws, ".git", "info", "exclude")); readErr == nil {
					excludeBody = string(raw)
				}
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					sessionCfg = cfg
					return &scriptedSession{id: "w-host", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      hostGit,
		BlobStore:       blobStore,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
	})
	require.NoError(t, err)

	execRoot := t.TempDir()
	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:    "run-host",
		NodeAddr: "worker.host",
		Epoch:    1,
		RepoURL:  "https://github.com/acme/repo.git", BasedSource: "main",
		Sandboxes: hostSandboxes(), Harnesses: hostHarnesses(),
		TempRoot: execRoot,
		Worker: workerspec.Config{
			Sandbox:      baseSandboxRef("host"),
			Harness:      baseHarnessRef("copilot"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
			Prompt:       cty.StringVal("go"),
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, out.Status)
	require.Equal(t, 1, launchCount, "host work must launch exactly one session")

	workspaceDir := launchReq.MountLayout.HostWorkspaceDir
	require.True(t, filepath.IsAbs(workspaceDir), "host workspace dir must be absolute, got %q", workspaceDir)
	assert.Equal(t, workspaceDir, sessionCfg.WorkingDirectory, "host session must run in the host workspace dir")
	assert.NotEqual(t, "/.sofa/session-store", sessionCfg.SessionStoreDirectory)
	assert.True(t, filepath.IsAbs(sessionCfg.SessionStoreDirectory), "host session store must be absolute, got %q", sessionCfg.SessionStoreDirectory)

	assert.Equal(t, filepath.Join(workspaceDir, ".sofa", "artifacts"), launchReq.MountLayout.ArtifactsDir)
	assert.Equal(t, filepath.Join(workspaceDir, ".sofa", "imports"), launchReq.MountLayout.ImportsDir)
	assert.True(t, artifactsOK, "host mode must create <workspace>/.sofa/artifacts")
	assert.True(t, importsOK, "host mode must create <workspace>/.sofa/imports")

	assert.Equal(t, goruntime.GOOS, launchReq.Platform.OS, "host phase must compile for the host OS")
	assert.Equal(t, normalizeArchForTest(goruntime.GOARCH), launchReq.Platform.Arch)

	assert.Equal(t, []string{workspaceDir}, hostGit.excludeCalls, "host workspace must be excluded exactly once")
	assert.Contains(t, excludeBody, "/.sofa/")
}

func normalizeArchForTest(arch string) string {
	switch arch {
	case "amd64", "arm64", "386", "arm", "riscv64":
		return arch
	default:
		return "amd64"
	}
}

func TestWorkerRunnerHostRejectsNonHostGitAdapter(t *testing.T) {
	ctx := context.Background()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      newFakeGitAdapter(shaBase),
		BlobStore:       blobStore,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: &scriptedSessionLauncher{},
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:    "run-host-unsupported",
		NodeAddr: "worker.host",
		Epoch:    1,
		RepoURL:  "https://github.com/acme/repo.git", BasedSource: "main",
		Sandboxes: hostSandboxes(), Harnesses: hostHarnesses(),
		TempRoot: t.TempDir(),
		Worker: workerspec.Config{
			Sandbox:      baseSandboxRef("host"),
			Harness:      baseHarnessRef("copilot"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
			Prompt:       cty.StringVal("go"),
		},
	})
	require.Error(t, err)
	require.Equal(t, runner.StatusFailed, out.Status)
	assert.Contains(t, err.Error(), "host sandbox requires a git adapter with host workspace support")
}

func TestWorkerRunnerHostRevertsSofaEvenWhenWritablePathsAllowAll(t *testing.T) {
	ctx := context.Background()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	hostGit := &hostFakeGitAdapter{fakeGitAdapter: fakeGit}
	hostGit.statusPaths = []git.ChangedPath{
		{Path: ".sofa/artifacts/report.json"},
		{Path: "allowed/ok.go"},
	}

	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "w-sofa", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      hostGit,
		BlobStore:       blobStore,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:    "run-sofa",
		NodeAddr: "worker.sofa",
		Epoch:    1,
		RepoURL:  "https://github.com/acme/repo.git", BasedSource: "main",
		Sandboxes: hostSandboxes(), Harnesses: hostHarnesses(),
		TempRoot: t.TempDir(),
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("host"),
			Harness:       baseHarnessRef("copilot"),
			Model:         "gpt-5",
			SystemPrompt:  cty.StringVal("sys"),
			Prompt:        cty.StringVal("go"),
			WritablePaths: []string{"**"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusFailed, out.Status)
	require.Contains(t, out.FailureReason, "max protocol attempts")
	require.Equal(t, [][]string{{".sofa/artifacts/report.json"}}, fakeGit.revertedPaths)
	require.Equal(t, []git.ChangedPath{{Path: "allowed/ok.go"}}, fakeGit.statusPaths)
	assert.False(t, strings.Contains(strings.Join(func() []string {
		var flat []string
		for _, p := range fakeGit.revertedPaths {
			flat = append(flat, p...)
		}
		return flat
	}(), ","), "allowed/ok.go"), "authorized paths must never be reverted")
}
