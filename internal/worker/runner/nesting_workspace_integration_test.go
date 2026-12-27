//go:build integration

package runner_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// timelineGitAdapter delegates every call to the real CLI adapter and records the ordering of the
// operations the trusted-repo contract depends on, so a test can assert that a verdict is computed
// after the mirror ran and that the commit happened on the trusted repo.
type timelineGitAdapter struct {
	*git.CLIAdapter

	mu       sync.Mutex
	timeline []string
}

func (a *timelineGitAdapter) record(entry string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.timeline = append(a.timeline, entry)
}

func (a *timelineGitAdapter) entries() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.timeline...)
}

func (a *timelineGitAdapter) indexOf(entry string) int {
	for i, got := range a.entries() {
		if got == entry {
			return i
		}
	}
	return -1
}

func (a *timelineGitAdapter) CloneLocalIsolated(ctx context.Context, srcRepoDir, dstDir string) error {
	a.record("clone" + ":" + filepath.Base(dstDir))
	return a.CLIAdapter.CloneLocalIsolated(ctx, srcRepoDir, dstDir)
}

func (a *timelineGitAdapter) SyncWorktreeFiles(ctx context.Context, srcWorktree, dstWorktree string) error {
	a.record("sync" + ":" + filepath.Base(dstWorktree))
	return a.CLIAdapter.SyncWorktreeFiles(ctx, srcWorktree, dstWorktree)
}

func (a *timelineGitAdapter) StatusPaths(ctx context.Context, workspaceDir string) ([]git.ChangedPath, error) {
	a.record("status" + ":" + filepath.Base(workspaceDir))
	return a.CLIAdapter.StatusPaths(ctx, workspaceDir)
}

func (a *timelineGitAdapter) CommitAllAndPush(ctx context.Context, repoDir, remoteURL, remoteBranch, message string, auth git.AuthConfig) (string, bool, error) {
	a.record("commit" + ":" + filepath.Base(repoDir))
	return a.CLIAdapter.CommitAllAndPush(ctx, repoDir, remoteURL, remoteBranch, message, auth)
}

func (a *timelineGitAdapter) FastForwardWorktree(ctx context.Context, repoDir, srcRepoDir string) error {
	a.record("fastforward" + ":" + filepath.Base(repoDir))
	return a.CLIAdapter.FastForwardWorktree(ctx, repoDir, srcRepoDir)
}

// volumeHostEngine is a host engine that also owns named volumes, which is what the runner asserts
// for container_nesting. The nested runtime is not involved: the Git isolation contract under test
// is independent of which engine backs the volumes.
type volumeHostEngine struct {
	*sandboxruntime.HostEngine

	mu      sync.Mutex
	created []string
	removed []string
}

func (e *volumeHostEngine) CreateVolume(_ context.Context, _ sandboxspec.SandboxConfig, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.created = append(e.created, name)
	return nil
}

func (e *volumeHostEngine) RemoveVolume(_ context.Context, _ sandboxspec.SandboxConfig, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.removed = append(e.removed, name)
	return nil
}

// StartManagedContainer returns a synthetic handle: these tests drive scripted sessions in-process, so
// the shared epoch container is a naming contract rather than a real runtime object. The Git and
// tamper-guard contracts under test do not depend on which engine backs the container.
func (e *volumeHostEngine) StartManagedContainer(_ context.Context, spec sandboxruntime.ManagedContainerSpec) (sandboxruntime.ManagedContainerHandle, error) {
	return sandboxruntime.ManagedContainerHandle{ContainerName: spec.ContainerName}, nil
}

// ReapProcesses and StopManagedContainer are no-ops because no process ever runs in the synthetic
// container owned by this engine.
func (e *volumeHostEngine) ReapProcesses(_ context.Context, _ string) error { return nil }

func (e *volumeHostEngine) StopManagedContainer(_ context.Context, _ string) error { return nil }

func (e *volumeHostEngine) volumes() (created, removed []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.created...), append([]string(nil), e.removed...)
}

type nestingIntegrationHarness struct {
	t        *testing.T
	bareDir  string
	baseSHA  string
	tempRoot string
	git      *timelineGitAdapter
	engine   *volumeHostEngine
	request  runner.NodeExecutionRequest
	runner   *runner.WorkerRunner
	launcher *scriptedSessionLauncher
	// workDirs and qcDirs record the working directory each phase really received.
	workDirs []string
	qcDirs   []string

	mu       sync.Mutex
	problems []string
}

// failf records a problem instead of failing the test. The scripted callbacks below run inside the
// session watchdog goroutine, where require/t.Fatal would Goexit the callback and deadlock the turn
// the runner is waiting on, so every in-callback assertion is deferred until Run returns.
func (h *nestingIntegrationHarness) failf(format string, args ...any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.problems = append(h.problems, fmt.Sprintf(format, args...))
}

func (h *nestingIntegrationHarness) problemSnapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.problems...)
}

// requireNoProblems reports every problem the scripted phases observed. Only call it after Run.
func (h *nestingIntegrationHarness) requireNoProblems(t *testing.T) {
	t.Helper()
	require.Empty(t, h.problemSnapshot(), "the scripted phases reported problems")
}

// callTool invokes a host tool from inside a scripted turn and reports whether the tool produced a
// handler-level error. Rejections returned by the tool itself are normal results, not errors.
func (h *nestingIntegrationHarness) callTool(cfg harnessruntime.SessionConfig, name string, payload any) (string, bool) {
	raw, err := json.Marshal(payload)
	if err != nil {
		h.failf("marshal %s arguments: %v", name, err)
		return "", false
	}
	handler := cfg.ToolHandlers[name]
	if handler == nil {
		h.failf("host tool %q is not registered for this session", name)
		return "", false
	}
	out, err := handler(context.Background(), harnessruntime.ToolInvocation{
		ToolCallID:    "tc-" + name,
		ToolName:      name,
		ArgumentsJSON: raw,
	})
	if err != nil {
		h.failf("tool %s returned a transport error: %v", name, err)
		return out.TextResultForLLM, false
	}
	if out.HandlerError != "" {
		h.failf("tool %s handler error: %s", name, out.HandlerError)
		return out.TextResultForLLM, false
	}
	return out.TextResultForLLM, true
}

// writeFile is the non-fatal counterpart of os.WriteFile for use inside scripted turns.
func (h *nestingIntegrationHarness) writeFile(path, content string) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.failf("create parent directory of %s: %v", path, err)
		return
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		h.failf("write %s: %v", path, err)
	}
}

func (h *nestingIntegrationHarness) removeAll(path string) {
	if err := os.RemoveAll(path); err != nil {
		h.failf("remove %s: %v", path, err)
	}
}

// gitOut runs git without failing the test so it is safe inside a scripted turn.
func (h *nestingIntegrationHarness) gitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// nestingPhaseScript receives the session config and the launch request. The launch request carries
// the host-side layout: the session WorkingDirectory is the in-container path (/workspace), so the
// scripts must touch req.MountLayout.HostWorkspaceDir to reach the real directories.
type nestingPhaseScript func(cfg harnessruntime.SessionConfig, req runner.SessionLaunchRequest, h *nestingIntegrationHarness)

type nestingIntegrationOptions struct {
	workScript nestingPhaseScript
	qcScript   nestingPhaseScript
	writable   []string
}

// newNestingIntegrationHarness wires a WorkerRunner over a real local bare repository, a real CLI
// git adapter and a real container_nesting activation. container_nesting is only legal on a
// container runtime, so both sandboxes declare podman; the injected engine and session launcher keep
// the run in-process, so what is real here is the Git/trusted-repo plumbing and the nesting
// activation rules, not the nested sidecar.
func newNestingIntegrationHarness(t *testing.T, opts nestingIntegrationOptions) *nestingIntegrationHarness {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for the trusted-repo integration test")
	}
	ctx := context.Background()
	bareDir, _, baseSHA := initBareRepoForRunner(t)

	sharedRoot := t.TempDir()
	tempRoot := filepath.Join(sharedRoot, "runner-tmp")
	blobStore, err := blob.NewLocalStore(filepath.Join(sharedRoot, "blobs"))
	require.NoError(t, err)

	runID := "run-int-nesting-trusted"
	nodeAddr := "worker.nesting"
	ledger := git.NewLedger(git.SourceRef{URL: bareDir, Branch: "main"})
	h := &nestingIntegrationHarness{
		t:        t,
		bareDir:  bareDir,
		baseSHA:  baseSHA,
		tempRoot: tempRoot,
		git:      &timelineGitAdapter{CLIAdapter: git.NewCLIAdapter(git.CLIAdapterOptions{Ledger: ledger})},
	}
	h.engine = &volumeHostEngine{HostEngine: sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{GitAdapter: h.git})}

	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch:        1,
		Ledger:              ledger,
		OwnerNode:           nodeAddr,
		CheckpointStatePath: filepath.Join(sharedRoot, "cp-ckpt.json"),
		StatePath:           filepath.Join(sharedRoot, "cp-state.json"),
	})
	require.NoError(t, err)

	// The launcher is index based, so hand it a pool sized for every phase the run may enter
	// (Work, gatekeeper rework, QC round and QC rework). The opener dispatches on the phase label,
	// so identical openers never shift a QC round onto a Work script.
	const sessionPool = 12
	openers := make([]func(string, runner.SessionLaunchRequest) harnessruntime.Opener, 0, sessionPool)
	for range sessionPool {
		openers = append(openers, func(phase string, launch runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				return &scriptedSession{
					id:  phase + "-int-nesting",
					cfg: cfg,
					onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						if phase == "qc" {
							h.qcDirs = append(h.qcDirs, launch.MountLayout.HostWorkspaceDir)
							if opts.qcScript != nil {
								opts.qcScript(cfg, launch, h)
							} else {
								h.callTool(cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
									"decision": "pass", "summary": "ok",
								})
							}
							return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
						}
						h.workDirs = append(h.workDirs, launch.MountLayout.HostWorkspaceDir)
						opts.workScript(cfg, launch, h)
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					},
				}, nil
			}}
		})
	}

	h.launcher = &scriptedSessionLauncher{openers: openers}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      h.git,
		BlobStore:       blobStore,
		ArtifactSvc:     artifact.NewService(blobStore, artifact.ServiceOptions{}),
		SandboxEngine:   h.engine,
		SessionLauncher: h.launcher,
	})
	require.NoError(t, err)
	h.runner = r

	nesting := &sandboxspec.ContainerNestingSpec{
		Runtime:        "podman",
		Image:          sandboxspec.DefaultNestedPodmanImage,
		Privileged:     true,
		StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
		RegistryMirror: "https://mirror.internal",
		Resources:      &sandboxspec.ResourcesSpec{CPUs: "2", Memory: "2g"},
	}
	workSandbox := sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none", ContainerNesting: nesting}
	writable := opts.writable
	if writable == nil {
		writable = []string{"allowed/**"}
	}

	h.request = runner.NodeExecutionRequest{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Epoch:       1,
		RepoURL:     bareDir,
		BasedSource: "main",
		BaseSHA:     baseSHA,
		TempRoot:    tempRoot,
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.work": workSandbox,
		},
		Harnesses:      map[string]harnessspec.HarnessConfig{"harness.scripted": {Name: "scripted"}},
		ModelProviders: testProviders(),
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("work"),
			Harness:       baseHarnessRef("scripted"),
			Model:         "work-model",
			SystemPrompt:  cty.StringVal("work"),
			Prompt:        cty.StringVal("Implement feature"),
			WritablePaths: writable,
			Artifacts: map[string]workerspec.Artifact{
				"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
			},
			QC: &workerspec.QCConfig{
				Criteria:    cty.MapVal(map[string]cty.Value{"feature_content": cty.StringVal("feature.txt must match")}),
				Model:       "qc-model",
				MaxQCRounds: 1,
				Gatekeepers: []workerspec.GatekeeperConfig{
					{Name: "status", Command: []string{"git", "status", "--porcelain"}, WorkingDir: ".", Timeout: "1m"},
				},
			},
		},
	}
	_ = ctx
	return h
}

func (h *nestingIntegrationHarness) run() (runner.NodeOutcome, error) {
	return h.runner.Run(context.Background(), h.request)
}

// execRootDir resolves the single per-attempt exec root the runner created. The temp root also
// holds the persistent plugin log directory (`plugin-logs/<run>`), which is not an exec root.
func (h *nestingIntegrationHarness) execRootDir() (string, error) {
	matches, err := filepath.Glob(filepath.Join(h.tempRoot, "*", "*"))
	if err != nil {
		return "", err
	}
	roots := make([]string, 0, len(matches))
	for _, match := range matches {
		rel, relErr := filepath.Rel(h.tempRoot, match)
		if relErr != nil {
			return "", relErr
		}
		if strings.HasPrefix(rel, "plugin-logs"+string(filepath.Separator)) {
			continue
		}
		roots = append(roots, match)
	}
	if len(roots) != 1 {
		return "", fmt.Errorf("expected exactly one exec root under %s, got %v", h.tempRoot, roots)
	}
	return roots[0], nil
}

// execRootPath resolves the exec root or records a problem and returns the best guess.
func (h *nestingIntegrationHarness) execRootPath() string {
	root, err := h.execRootDir()
	if err != nil {
		h.failf("%v", err)
		return ""
	}
	return root
}

// writeFeature writes an authorized change into the Work workspace and the required artifact into the
// artifacts directory the phase was actually given (which is not inside the work directory for a
// container sandbox).
func (h *nestingIntegrationHarness) writeFeature(workDir, artifactsDir string) {
	h.writeFile(filepath.Join(workDir, "allowed", "feature.txt"), "feature-v1\n")
	h.writeFile(filepath.Join(artifactsDir, "report.json"), `{"status":"ok"}`+"\n")
}

func writeRequiredReport(t *testing.T, workDir string) {
	t.Helper()
	artifactsDir := filepath.Join(workDir, ".sofa", "artifacts")
	require.NoError(t, os.MkdirAll(artifactsDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(artifactsDir, "report.json"), []byte(`{"status":"ok"}`+"\n"), 0o644))
}

func gitOK(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v in %s: %s", args, dir, string(out))
	return strings.TrimSpace(string(out))
}

func gitStatusPorcelain(t *testing.T, dir string) string {
	t.Helper()
	return gitOK(t, dir, "status", "--porcelain", "-uall")
}

// checkTrue records a failed expectation without failing the test: see failf for why the scripted
// phases must never call require/t.Fatal.
func (h *nestingIntegrationHarness) checkTrue(cond bool, format string, args ...any) {
	if !cond {
		h.failf(format, args...)
	}
}

// checkCleanTree asserts that dir has no worktree changes.
func (h *nestingIntegrationHarness) checkCleanTree(dir, what string) {
	out, err := h.gitOut(dir, "status", "--porcelain", "-uall")
	h.checkTrue(err == nil && out == "", "%s must be clean, got %q (%v)", what, out, err)
}

// checkAccepted asserts that a host tool result carries the expected accepted flag.
func (h *nestingIntegrationHarness) checkAccepted(result string, want bool, what string) {
	needle := `"accepted":false`
	if want {
		needle = `"accepted":true`
	}
	h.checkTrue(strings.Contains(result, needle), "%s: expected %s, got %q", what, needle, result)
}

// TestWorkerRunnerNestingCheckpointPublishesFromTrustedRepoIntegration is the real-Git counterpart of
// the orchestration unit tests: a periodic checkpoint mirrors the Work worktree into the trusted
// repo, the verdict is computed there, the commit is created there, and the Work clone is
// fast-forwarded onto it, leaving a clean status and the full BaseSHA..HEAD history.
func TestWorkerRunnerNestingCheckpointPublishesFromTrustedRepoIntegration(t *testing.T) {
	var checkpointSHA string
	h := newNestingIntegrationHarness(t, nestingIntegrationOptions{
		workScript: func(cfg harnessruntime.SessionConfig, launch runner.SessionLaunchRequest, h *nestingIntegrationHarness) {
			workDir := launch.MountLayout.HostWorkspaceDir
			root := h.execRootPath()
			trustedDir := filepath.Join(root, "trusted-repo")
			h.writeFeature(workDir, launch.MountLayout.ArtifactsDir)

			accepted, ok := h.callTool(cfg, session.ToolSofaCheckpoint, map[string]any{
				"completed": []string{"added feature.txt"}, "next_steps": []string{"finish"},
			})
			if !ok {
				h.failf("checkpoint tool failed: %s", accepted)
			}
			h.checkAccepted(accepted, true, "the periodic checkpoint")

			// The commit was created on the trusted repo and mirrored content reached it.
			trustedHead, trustedErr := h.gitOut(trustedDir, "rev-parse", "HEAD")
			h.checkTrue(trustedErr == nil, "read the trusted HEAD: %v", trustedErr)
			workHead, workErr := h.gitOut(workDir, "rev-parse", "HEAD")
			h.checkTrue(workErr == nil, "read the Work HEAD: %v", workErr)
			h.checkTrue(trustedHead == workHead,
				"the Work clone must be fast-forwarded onto the trusted commit: trusted %q work %q", trustedHead, workHead)
			checkpointSHA = trustedHead
			h.checkTrue(trustedHead != h.baseSHA, "the checkpoint must create a new commit, still at base %q", trustedHead)

			content, showErr := h.gitOut(trustedDir, "show", "HEAD:allowed/feature.txt")
			h.checkTrue(showErr == nil && content == "feature-v1",
				"the mirrored worktree content must reach the trusted commit, got %q (%v)", content, showErr)

			h.checkCleanTree(workDir, "the Work clone after the fast-forward")
			history, logErr := h.gitOut(workDir, "log", "--oneline", h.baseSHA+"..HEAD")
			h.checkTrue(logErr == nil && history != "", "the Work clone must carry BaseSHA..HEAD, got %q (%v)", history, logErr)
			_, shallowErr := os.Stat(filepath.Join(workDir, ".git", "shallow"))
			h.checkTrue(os.IsNotExist(shallowErr), "the Work clone must never be shallow, %v", shallowErr)
			shallowRepo, _ := h.gitOut(trustedDir, "rev-parse", "--is-shallow-repository")
			h.checkTrue(shallowRepo == "false", "the trusted repo must never be shallow, got %q", shallowRepo)

			// The verdict is computed on the trusted repo, after the mirror, before the commit, and
			// never on the corruptible Work clone.
			syncIdx := h.git.indexOf("sync:" + filepath.Base(trustedDir))
			statusIdx := h.git.indexOf("status:" + filepath.Base(trustedDir))
			commitIdx := h.git.indexOf("commit:" + filepath.Base(trustedDir))
			h.checkTrue(syncIdx >= 0, "the Work worktree must be mirrored, timeline %v", h.git.entries())
			h.checkTrue(statusIdx > syncIdx, "the verdict must follow the mirror, timeline %v", h.git.entries())
			h.checkTrue(commitIdx > statusIdx, "the commit must follow the verdict, timeline %v", h.git.entries())
			h.checkTrue(h.git.indexOf("status:"+filepath.Base(workDir)) == -1,
				"no verdict may be taken from the Work clone, timeline %v", h.git.entries())

			if text, ok := h.callTool(cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"}); !ok {
				h.failf("complete work failed: %s", text)
			}
		},
	})

	outcome, err := h.run()
	require.NoError(t, err)
	h.requireNoProblems(t)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)

	// The published branch carries the mirrored content and the checkpoint commit is reachable in the
	// bare repository. Everything under the exec root is gone by now, so post-run evidence comes from
	// the remote and from the recorded timeline.
	require.NotEmpty(t, checkpointSHA)
	published := gitOK(t, h.bareDir, "--git-dir="+h.bareDir, "show", outcome.WorkBranch+":allowed/feature.txt")
	assert.Equal(t, "feature-v1", published)
	assert.NotEmpty(t, outcome.CommitSHA)
	gitOK(t, h.bareDir, "--git-dir="+h.bareDir, "cat-file", "-e", checkpointSHA+"^{commit}")

	// Post-QC publication collapses the checkpoint chain into ONE deterministic squashed commit whose
	// tree equals the checkpoint head, while the epoch checkpoint branch keeps every intermediate
	// commit immutable in the bare remote.
	bareGit := "--git-dir=" + h.bareDir
	req := h.request
	require.Equal(t, "1", gitOK(t, h.bareDir, bareGit, "rev-list", "--count", h.baseSHA+".."+outcome.CommitSHA),
		"work_branch must publish exactly one squashed commit on top of base_sha")
	require.Equal(t, gitOK(t, h.bareDir, bareGit, "rev-parse", checkpointSHA+"^{tree}"),
		gitOK(t, h.bareDir, bareGit, "rev-parse", outcome.CommitSHA+"^{tree}"),
		"the squashed tree must equal the final checkpoint tree")
	body := gitOK(t, h.bareDir, bareGit, "log", "-1", "--format=%B", outcome.CommitSHA)
	assert.Contains(t, body, "sofa: "+req.NodeAddr)
	assert.Contains(t, body, "Base-SHA: "+h.baseSHA)
	assert.Contains(t, body, "Source-Head-SHA: "+checkpointSHA, "the raw checkpoint head must stay reverse-lookupable")
	ckptBranch := git.CheckpointBranchName(req.RunID, req.NodeAddr, req.Epoch)
	ckptCount, err := strconv.Atoi(gitOK(t, h.bareDir, bareGit, "rev-list", "--count", h.baseSHA+".."+ckptBranch))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, ckptCount, 1, "the checkpoint branch must retain its own commits")
	assert.NotEqual(t, gitOK(t, h.bareDir, bareGit, "rev-parse", ckptBranch), outcome.CommitSHA,
		"publication must never rewrite the immutable checkpoint branch")
}

// TestWorkerRunnerNestingCorruptedWorkGitSurvivesIntegration destroys the Work clone's Git directory
// mid-turn. The trusted repo keeps the only copy of the truth, the checkpoint still succeeds, and the
// Work clone is rebuilt from the trusted repo.
func TestWorkerRunnerNestingCorruptedWorkGitSurvivesIntegration(t *testing.T) {
	h := newNestingIntegrationHarness(t, nestingIntegrationOptions{
		workScript: func(cfg harnessruntime.SessionConfig, launch runner.SessionLaunchRequest, h *nestingIntegrationHarness) {
			workDir := launch.MountLayout.HostWorkspaceDir
			root := h.execRootPath()
			trustedDir := filepath.Join(root, "trusted-repo")
			h.writeFeature(workDir, launch.MountLayout.ArtifactsDir)

			// A privileged inner container destroys the Work clone's repository and writes an
			// unauthorized path: the exact scenario the trusted repo exists to survive.
			h.removeAll(filepath.Join(workDir, ".git"))
			h.writeFile(filepath.Join(workDir, "secret", "leak.txt"), "leak\n")

			accepted, ok := h.callTool(cfg, session.ToolSofaCheckpoint, map[string]any{
				"completed": []string{"added feature.txt"}, "next_steps": []string{"finish"},
			})
			if !ok {
				h.failf("checkpoint tool failed: %s", accepted)
			}
			h.checkAccepted(accepted, false, "the unauthorized handoff must be rejected")
			h.checkTrue(strings.Contains(accepted, "secret/leak.txt"),
				"the rejection must name the offending path, got %q", accepted)

			// The trusted repo survived the inner corruption untouched by the destroyed Work .git.
			_, headErr := os.Stat(filepath.Join(trustedDir, ".git", "HEAD"))
			h.checkTrue(headErr == nil, "the trusted repo must survive the Work .git destruction, %v", headErr)
			h.checkTrue(h.git.indexOf("status:"+filepath.Base(workDir)) == -1,
				"no verdict may be taken from the Work clone, timeline %v", h.git.entries())
			_, leakErr := os.Stat(filepath.Join(trustedDir, "secret", "leak.txt"))
			h.checkTrue(os.IsNotExist(leakErr), "the unauthorized write must be rolled back in the trusted repo, %v", leakErr)

			// The Work clone was rebuilt and is usable again.
			_, rebuiltHead := os.Stat(filepath.Join(workDir, ".git", "HEAD"))
			h.checkTrue(rebuiltHead == nil, "the Work clone must be rebuilt from the trusted repo, %v", rebuiltHead)
			h.checkCleanTree(workDir, "the rebuilt Work clone")
			workHead, workErr := h.gitOut(workDir, "rev-parse", "HEAD")
			trustedHead, trustedErr := h.gitOut(trustedDir, "rev-parse", "HEAD")
			h.checkTrue(workErr == nil && trustedErr == nil && workHead == trustedHead,
				"the rebuilt Work clone must match the trusted commit: work %q trusted %q (%v/%v)",
				workHead, trustedHead, workErr, trustedErr)

			// The model corrects the write and hands off again.
			h.writeFeature(workDir, launch.MountLayout.ArtifactsDir)
			if text, ok := h.callTool(cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"}); !ok {
				h.failf("complete work failed: %s", text)
			}
		},
	})

	outcome, err := h.run()
	require.NoError(t, err)
	h.requireNoProblems(t)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)

	// The published branch carries the authorized work and never the unauthorized path.
	assert.Equal(t, "feature-v1", gitOK(t, h.bareDir, "--git-dir="+h.bareDir, "show", outcome.WorkBranch+":allowed/feature.txt"))
	show := exec.Command("git", "--git-dir="+h.bareDir, "show", outcome.WorkBranch+":secret/leak.txt")
	out, showErr := show.CombinedOutput()
	assert.Error(t, showErr, "the unauthorized path must not be published, got %s", string(out))
}

// TestWorkerRunnerNestingHandoffRejectionRevertsBothTreesIntegration proves the pre-freeze handoff
// gate both rejects and repairs: the unauthorized write disappears from the trusted repo and from the
// Work clone, and the delivery that follows publishes a tree without it.
func TestWorkerRunnerNestingHandoffRejectionRevertsBothTreesIntegration(t *testing.T) {
	var rejectedOnce bool
	h := newNestingIntegrationHarness(t, nestingIntegrationOptions{
		workScript: func(cfg harnessruntime.SessionConfig, launch runner.SessionLaunchRequest, h *nestingIntegrationHarness) {
			workDir := launch.MountLayout.HostWorkspaceDir
			root := h.execRootPath()
			trustedDir := filepath.Join(root, "trusted-repo")
			first := !rejectedOnce
			rejectedOnce = true

			h.writeFeature(workDir, launch.MountLayout.ArtifactsDir)
			if first {
				h.writeFile(filepath.Join(workDir, "secret", "leak.txt"), "leak\n")
			}
			result, ok := h.callTool(cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
			if !ok {
				h.failf("the handoff tool itself failed: %s", result)
			}
			if !first {
				h.checkAccepted(result, true, "the corrected handoff")
				return
			}
			h.checkAccepted(result, false, "the unauthorized handoff")
			h.checkTrue(strings.Contains(result, "secret/leak.txt"),
				"the rejection must name the offending path, got %q", result)

			// Both trees are back on the last trusted commit before the model reads the rejection.
			_, workLeak := os.Stat(filepath.Join(workDir, "secret", "leak.txt"))
			h.checkTrue(os.IsNotExist(workLeak), "the unauthorized write must be reverted in the Work clone, %v", workLeak)
			_, trustedLeak := os.Stat(filepath.Join(trustedDir, "secret", "leak.txt"))
			h.checkTrue(os.IsNotExist(trustedLeak), "the unauthorized write must be reverted in the trusted repo, %v", trustedLeak)
			h.checkCleanTree(trustedDir, "the trusted repo after the rollback")
			h.checkCleanTree(workDir, "the Work clone after the rollback")

			// The hard reset discarded the authorized work too, so the model redoes it.
			h.writeFeature(workDir, launch.MountLayout.ArtifactsDir)
			if text, ok := h.callTool(cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"}); !ok {
				h.failf("complete work failed: %s", text)
			}
		},
	})

	outcome, err := h.run()
	require.NoError(t, err)
	h.requireNoProblems(t)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)
	require.True(t, rejectedOnce)

	// The published branch never saw the unauthorized path.
	show := exec.Command("git", "--git-dir="+h.bareDir, "show", outcome.WorkBranch+":secret/leak.txt")
	out, showErr := show.CombinedOutput()
	require.Error(t, showErr, "the unauthorized path must not be published, got %s", string(out))
	assert.Equal(t, "feature-v1", gitOK(t, h.bareDir, "--git-dir="+h.bareDir, "show", outcome.WorkBranch+":allowed/feature.txt"))
}

// TestWorkerRunnerNestingQCRoundAuditsSharedWorkspaceIntegration proves the slice-057 contract for a
// nested container epoch: the shared node container has exactly one workspace mount, so QC audits the
// epoch workspace in place. QC therefore sees the full BaseSHA..HEAD history of the trusted repo (no
// shallow file, no alternates) instead of a per-round clone, and any write it attempts through the
// mount is rolled back by the host-side restore instead of failing the node.
func TestWorkerRunnerNestingQCRoundAuditsSharedWorkspaceIntegration(t *testing.T) {
	var workDir string
	var warnings []string
	h := newNestingIntegrationHarness(t, nestingIntegrationOptions{
		workScript: func(cfg harnessruntime.SessionConfig, launch runner.SessionLaunchRequest, h *nestingIntegrationHarness) {
			workDir = launch.MountLayout.HostWorkspaceDir
			h.writeFeature(workDir, launch.MountLayout.ArtifactsDir)
			// A periodic checkpoint gives the audited workspace real history past the base commit.
			if text, ok := h.callTool(cfg, session.ToolSofaCheckpoint, map[string]any{
				"completed": []string{"added feature.txt"}, "next_steps": []string{"finish"},
			}); !ok {
				h.failf("checkpoint tool failed: %s", text)
			} else {
				h.checkAccepted(text, true, "the periodic checkpoint")
			}
			if text, ok := h.callTool(cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"}); !ok {
				h.failf("complete work failed: %s", text)
			}
		},
		qcScript: func(cfg harnessruntime.SessionConfig, launch runner.SessionLaunchRequest, h *nestingIntegrationHarness) {
			qcDir := launch.MountLayout.HostWorkspaceDir
			root := h.execRootPath()
			trustedDir := filepath.Join(root, "trusted-repo")
			h.checkTrue(filepath.Clean(qcDir) == filepath.Clean(workDir),
				"QC must audit the shared epoch workspace in place, got %q for workspace %q", qcDir, workDir)
			_, shallowErr := os.Stat(filepath.Join(qcDir, ".git", "shallow"))
			h.checkTrue(os.IsNotExist(shallowErr), "QC must never audit a shallow clone, %v", shallowErr)
			_, alternatesErr := os.Stat(filepath.Join(qcDir, ".git", "objects", "info", "alternates"))
			h.checkTrue(os.IsNotExist(alternatesErr), "the audited workspace must not borrow objects, %v", alternatesErr)

			// The base commit is reachable and the checkpoint commit is part of the history.
			if out, catErr := h.gitOut(qcDir, "cat-file", "-e", h.baseSHA+"^{commit}"); catErr != nil {
				h.failf("the audited workspace must carry BaseSHA..HEAD: %v (%s)", catErr, out)
			}
			count, countErr := h.gitOut(qcDir, "rev-list", "--count", "HEAD")
			h.checkTrue(countErr == nil && count != "1",
				"the audited workspace must keep full history past the base commit, got %q (%v)", count, countErr)

			// A write during the read-only QC window is rolled back by the host restore, so it can
			// never reach the trusted repo or the published commit either.
			h.writeFile(filepath.Join(qcDir, "allowed", "qc_note.txt"), "qc\n")
			_, leakErr := os.Stat(filepath.Join(trustedDir, "allowed", "qc_note.txt"))
			h.checkTrue(os.IsNotExist(leakErr), "QC writes must never reach the trusted repo, %v", leakErr)

			h.callTool(cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
		},
	})
	h.request.OnEvent = func(ev harnessruntime.Event) {
		if ev.Kind == harnessruntime.EventSessionWarning {
			warnings = append(warnings, ev.ErrorMessage)
		}
	}

	outcome, err := h.run()
	require.NoError(t, err)
	h.requireNoProblems(t)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)

	// The host restore reverted the QC write before the verdict was published.
	_, restoredErr := os.Stat(filepath.Join(workDir, "allowed", "qc_note.txt"))
	require.True(t, os.IsNotExist(restoredErr), "the QC write must be reverted from the audited workspace, got %v", restoredErr)
	assert.Equal(t, []string{
		"worker runner: container qc round 1 restored workspace changes: allowed/qc_note.txt",
	}, warnings)

	// The published branch never carries the QC write.
	show := exec.Command("git", "--git-dir="+h.bareDir, "show", outcome.WorkBranch+":allowed/qc_note.txt")
	out, showErr := show.CombinedOutput()
	require.Error(t, showErr, "QC writes must never be published, got %s", string(out))

	created, removed := h.engine.volumes()
	require.Len(t, created, 1, "exactly one node-level Work image store")
	assert.Equal(t, created, removed, "the Work image store must be released exactly once")
}
