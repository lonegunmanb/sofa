package runner_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// nestingSessionScript plays one harness session turn for a nesting test.
type nestingSessionScript func(t *testing.T, cfg harnessruntime.SessionConfig, req runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error)

// nestingHarness wires a WorkerRunner whose Work/QC sandboxes can toggle container_nesting.
type nestingHarness struct {
	git      *fakeGitAdapter
	engine   *mockSandboxEngine
	launcher *scriptedSessionLauncher
	request  runner.NodeExecutionRequest
	runner   *runner.WorkerRunner
	// workTurns and qcTurns record every executed turn, so rework rounds that reuse an existing
	// session are still observable.
	workTurns []runner.SessionLaunchRequest
	qcTurns   []runner.SessionLaunchRequest
}

type nestingOptions struct {
	workNesting          bool
	engine               sandboxruntime.Engine
	statusPaths          []git.ChangedPath
	gatekeeperFailures   []*sandboxruntime.GatekeeperFailure
	maxGatekeeperReworks int
	maxQCReworks         int
	workScript           nestingSessionScript
	qcScript             nestingSessionScript
	workSessions         int
	qcSessions           int
	setup                func(*fakeGitAdapter)
	// afterWorkTurn runs once a Work turn has handed off, modelling an inner container that keeps
	// mutating the worktree after the harness reported completion.
	afterWorkTurn func(*fakeGitAdapter)
}

func nestingSpec() *sandboxspec.ContainerNestingSpec {
	return &sandboxspec.ContainerNestingSpec{
		Runtime:        "podman",
		Image:          sandboxspec.DefaultNestedPodmanImage,
		Privileged:     true,
		StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
	}
}

func nestingWorkScript(t *testing.T, cfg harnessruntime.SessionConfig, req runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "summary.md"), []byte("ok"), 0o644))
	invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
	return harnessruntime.TurnSummary{FinalContent: "done"}, nil
}

func nestingQCScript(t *testing.T, cfg harnessruntime.SessionConfig, _ runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
	t.Helper()
	invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
	return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
}

func newNestingHarness(t *testing.T, opts nestingOptions) *nestingHarness {
	t.Helper()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1, shaCkpt2, shaCkpt3}
	fakeGit.statusPaths = opts.statusPaths
	if opts.setup != nil {
		opts.setup(fakeGit)
	}

	h := &nestingHarness{
		git:    fakeGit,
		engine: &mockSandboxEngine{failures: opts.gatekeeperFailures},
	}

	var engine sandboxruntime.Engine = h.engine
	if opts.engine != nil {
		engine = opts.engine
	}

	workScript := opts.workScript
	if workScript == nil {
		workScript = nestingWorkScript
	}
	qcScript := opts.qcScript
	if qcScript == nil {
		qcScript = nestingQCScript
	}
	baseWorkScript, baseQCScript := workScript, qcScript
	workScript = func(t *testing.T, cfg harnessruntime.SessionConfig, req runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
		h.workTurns = append(h.workTurns, req)
		summary, turnErr := baseWorkScript(t, cfg, req)
		if opts.afterWorkTurn != nil {
			opts.afterWorkTurn(fakeGit)
		}
		return summary, turnErr
	}
	qcScript = func(t *testing.T, cfg harnessruntime.SessionConfig, req runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
		h.qcTurns = append(h.qcTurns, req)
		return baseQCScript(t, cfg, req)
	}

	workSessions := opts.workSessions
	if workSessions == 0 {
		workSessions = 1 + len(opts.gatekeeperFailures)
	}
	qcSessions := opts.qcSessions
	if qcSessions == 0 {
		qcSessions = 1
	}

	// Dispatch on the phase label rather than on launch order so rework rounds that reuse an
	// existing session cannot shift a QC round onto a Work script.
	pool := workSessions + qcSessions
	openers := make([]func(string, runner.SessionLaunchRequest) harnessruntime.Opener, 0, pool)
	for range pool {
		openers = append(openers, func(phase string, req runner.SessionLaunchRequest) harnessruntime.Opener {
			script := workScript
			if phase == "qc" {
				script = qcScript
			}
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				return &scriptedSession{
					id:  phase + "-" + filepath.Base(req.MountLayout.HostWorkspaceDir),
					cfg: cfg,
					onTurn: func(string, harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						return script(t, cfg, req)
					},
				}, nil
			}}
		})
	}

	h.launcher = &scriptedSessionLauncher{openers: openers}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		ArtifactSvc:     artifact.NewService(blobStore, artifact.ServiceOptions{}),
		SandboxEngine:   engine,
		SessionLauncher: h.launcher,
	})
	require.NoError(t, err)

	sandboxes := testSandboxes()
	if opts.workNesting {
		ws := sandboxes["sandbox.work"]
		ws.ContainerNesting = nestingSpec()
		sandboxes["sandbox.work"] = ws
	}

	maxGatekeeperReworks := opts.maxGatekeeperReworks
	if maxGatekeeperReworks == 0 {
		maxGatekeeperReworks = 1
	}

	h.request = runner.NodeExecutionRequest{
		RunID: "run-nesting-trusted", NodeAddr: "worker.impl", Epoch: 1,
		RepoURL: "https://github.com/acme/repo.git", BasedSource: "main", BaseSHA: shaBase,
		TempRoot:             filepath.Join(t.TempDir(), "runner-tmp"),
		Sandboxes:            sandboxes,
		Harnesses:            testHarnesses(),
		ModelProviders:       testProviders(),
		MaxGatekeeperReworks: maxGatekeeperReworks,
		Worker:               workerspecConfig(opts.maxQCReworks),
	}
	h.runner = r
	return h
}

func (h *nestingHarness) run(t *testing.T) (runner.NodeOutcome, error) {
	t.Helper()
	return h.runner.Run(context.Background(), h.request)
}

// workClones returns only the clones that materialise the Work workspace, ignoring the disposable
// per-round QC checkouts.
func (h *nestingHarness) workClones() []dirPair {
	var out []dirPair
	for _, call := range h.git.cloneCalls {
		if filepath.Base(call.dst) == "work-workspace" {
			out = append(out, call)
		}
	}
	return out
}

// phases returns the launch requests for the given phase label.
func (h *nestingHarness) phases(phase string) []runner.SessionLaunchRequest {
	var out []runner.SessionLaunchRequest
	for _, req := range h.launcher.requests {
		if req.Phase == phase {
			out = append(out, req)
		}
	}
	return out
}

func workerspecConfig(maxQCRounds int) workerspec.Config {
	if maxQCRounds == 0 {
		maxQCRounds = 1
	}
	return workerspec.Config{
		Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
		ModelProvider: baseProviderRef("openai"), Model: "gpt-5",
		SystemPrompt:  cty.StringVal("domain guidance only"),
		Prompt:        cty.StringVal("go"),
		WritablePaths: []string{"summary.md"},
		Artifacts: map[string]workerspec.Artifact{
			"summary": {Name: "summary", Type: "file", Path: "summary.md", Required: true},
		},
		QC: &workerspec.QCConfig{
			Criteria:    cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}),
			MaxQCRounds: maxQCRounds,
			// A gatekeeper is required so every nesting test exercises the verdict boundary that
			// must never receive the work image store.
			Gatekeepers: []workerspec.GatekeeperConfig{
				{Name: "unit", Command: []string{"go", "test", "./..."}},
			},
		},
	}
}

// TestRunnerNestingDisabledKeepsSingleWorkspaceNoVolumeAndNoClone pins the byte-identical
// non-nesting path: one workspace dir for every phase, no clone, no sync, no named volume.
func TestRunnerNestingDisabledKeepsSingleWorkspaceNoVolumeAndNoClone(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{})
	outcome, err := h.run(t)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	assert.Empty(t, h.git.cloneCalls, "nesting disabled must not clone a work workspace")
	assert.Empty(t, h.git.syncCalls, "nesting disabled must not mirror worktrees")
	assert.Empty(t, h.git.fastForwardCalls, "nesting disabled must not fast-forward")
	assert.Empty(t, h.engine.createdVolumes, "nesting disabled must not create a work image store")

	requests := h.launcher.requests
	require.NotEmpty(t, requests)
	var first string
	for i, req := range requests {
		assert.Empty(t, req.NestingStorageVolume, "request %d must not carry a nesting volume", i)
		dir := req.MountLayout.HostWorkspaceDir
		assert.Equal(t, "workspace", filepath.Base(dir), "request %d must mount the single workspace dir", i)
		if i == 0 {
			first = dir
			continue
		}
		assert.Equal(t, first, dir, "every phase must share the single workspace dir")
	}
}

// TestRunnerWorkReworkReusesSameNestingStorageVolume proves rework rounds 2..n reuse the
// node-level image store while every Gatekeeper/QC sidecar keeps it empty.
func TestRunnerWorkReworkReusesSameNestingStorageVolume(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{
		workNesting: true,
		gatekeeperFailures: []*sandboxruntime.GatekeeperFailure{
			{Name: "unit", Command: []string{"go", "test", "./..."}, ExitCode: 1, ExpectedExitCode: 0, Stderr: "FAIL"},
		},
	})
	outcome, err := h.run(t)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	workRequests := h.workTurns
	require.GreaterOrEqual(t, len(workRequests), 2, "gatekeeper failure must trigger a rework round")
	require.Len(t, h.engine.createdVolumes, 1, "exactly one node-level image store")

	volume := h.engine.createdVolumes[0]
	assert.NotEmpty(t, volume, "Work nesting must pass a non-empty image-store volume")
	for i, req := range workRequests {
		assert.Equal(t, volume, req.NestingStorageVolume, "work attempt %d must reuse the node image store", i)
	}
	for i, spec := range h.engine.calls {
		assert.Empty(t, spec.NestingStorageVolume, "gatekeeper run %d must never mount the work image store", i)
	}
}

// TestRunnerQCSessionsShareWorkerSandboxWithoutNestingVolume pins the Gatekeeper/QC boundary: the
// QC session receives the owning worker sandbox (including its container_nesting spec) but never
// the work image store.
func TestRunnerQCSessionsShareWorkerSandboxWithoutNestingVolume(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{workNesting: true})
	outcome, err := h.run(t)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	workSandbox := h.request.Sandboxes["sandbox.work"]
	qcRequests := h.qcTurns
	require.NotEmpty(t, qcRequests)
	for i, req := range qcRequests {
		assert.Empty(t, req.NestingStorageVolume, "QC session %d must never mount a nesting volume", i)
		assert.Equal(t, workSandbox, req.Sandbox, "QC session %d must run in the owning worker sandbox", i)
	}
	require.NotEmpty(t, h.engine.calls)
	for i, spec := range h.engine.calls {
		assert.Empty(t, spec.NestingStorageVolume, "gatekeeper run %d must never mount a nesting volume", i)
		assert.Equal(t, workSandbox, spec.Sandbox, "gatekeeper run %d must run in the owning worker sandbox", i)
	}
}

// TestRunnerRemovesWorkStoreVolumeExactlyOnce covers the defer that owns the volume lifecycle on
// both the success and the failure exit.
func TestRunnerRemovesWorkStoreVolumeExactlyOnce(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		h := newNestingHarness(t, nestingOptions{workNesting: true})
		outcome, err := h.run(t)
		require.NoError(t, err)
		require.Equal(t, runner.StatusSucceeded, outcome.Status)
		require.Len(t, h.engine.createdVolumes, 1)
		assert.Equal(t, []string{h.engine.createdVolumes[0]}, h.engine.removedVolumes)
	})

	t.Run("failure", func(t *testing.T) {
		h := newNestingHarness(t, nestingOptions{
			workNesting: true,
			workScript: func(t *testing.T, _ harnessruntime.SessionConfig, _ runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
				return harnessruntime.TurnSummary{}, errors.New("harness exploded")
			},
			maxGatekeeperReworks: 0,
		})
		_, err := h.run(t)
		require.Error(t, err)
		require.Len(t, h.engine.createdVolumes, 1)
		assert.Equal(t, []string{h.engine.createdVolumes[0]}, h.engine.removedVolumes,
			"a failed run must still remove the image store exactly once")
	})
}

// TestRunnerSyncsWorktreeIntoTrustedBeforeEveryVerdict pins the ordering invariant: the worktree
// mirror lands in the trusted repo before any status/verdict runs, and no verdict ever targets the
// privileged work directory.
func TestRunnerSyncsWorktreeIntoTrustedBeforeEveryVerdict(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{workNesting: true})
	outcome, err := h.run(t)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	require.NotEmpty(t, h.git.syncCalls, "nesting must mirror the work worktree into the trusted repo")
	workClones := h.workClones()
	require.Len(t, workClones, 1, "the work workspace is cloned exactly once")
	workDir := workClones[0].dst
	trustedDir := workClones[0].src
	assert.Equal(t, "work-workspace", filepath.Base(workDir))
	assert.Equal(t, "trusted-repo", filepath.Base(trustedDir))
	assert.Equal(t, filepath.Dir(trustedDir), filepath.Dir(workDir), "both dirs live in the same exec root")

	verdictSyncs := 0
	for _, call := range h.git.syncCalls {
		if call.dst != trustedDir {
			continue
		}
		verdictSyncs++
		assert.Equal(t, workDir, call.src, "every trusted-repo sync must read the work worktree")
	}
	require.NotEmpty(t, verdictSyncs, "the work worktree must be mirrored into the trusted repo")
	require.NotEmpty(t, h.git.statusDirs)
	for i, dir := range h.git.statusDirs {
		assert.Equal(t, trustedDir, dir, "status %d must inspect the trusted repo, never the work worktree", i)
	}
	for i, dir := range h.git.revertDirs {
		assert.Equal(t, trustedDir, dir, "revert %d must target the trusted repo", i)
	}

	workRequests := h.workTurns
	require.NotEmpty(t, workRequests)
	for i, req := range workRequests {
		assert.Equal(t, workDir, req.MountLayout.HostWorkspaceDir, "work attempt %d mounts the work workspace", i)
	}
}

// TestRunnerTrustedRepoSurvivesCorruptedWorkGitAndBlocksUnauthorizedWrites covers the recovery
// path: unauthorized writes are rolled back on the trusted repo and a damaged work .git is rebuilt.
func TestRunnerTrustedRepoSurvivesCorruptedWorkGitAndBlocksUnauthorizedWrites(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{
		workNesting: true,
		afterWorkTurn: func(f *fakeGitAdapter) {
			// The privileged inner container destroyed work-workspace/.git, so the fast-forward
			// realignment fails and the runner has to delete and re-clone the copy from the trusted
			// repo. It also keeps writing outside writable_paths after handoff, so the trusted repo
			// must reject and roll back the stray change.
			clones := f.cloneDirs()
			require.NotEmpty(t, clones, "nesting must clone the work workspace before the turn")
			require.NoError(t, os.RemoveAll(filepath.Join(clones[0].dst, ".git")))
			f.setStatusPaths([]git.ChangedPath{{Path: "cmd/evil.go", Untracked: true}})
		},
	})
	outcome, err := h.run(t)
	require.NoError(t, err)
	// A write outside writable_paths is fail-closed: the trusted repo is rolled back and the attempt
	// fails rather than publishing state the allowlist never authorised.
	require.Equal(t, runner.StatusFailed, outcome.Status)
	require.Contains(t, outcome.FailureReason, "unauthorized paths detected after work freeze and reverted")

	workClones := h.workClones()
	require.NotEmpty(t, workClones, "nesting must clone the work workspace out of the trusted repo")
	trustedDir := workClones[0].src
	assert.Equal(t, "trusted-repo", filepath.Base(trustedDir))

	require.Len(t, workClones, 2, "a damaged work workspace must be rebuilt from the trusted repo")
	assert.Equal(t, trustedDir, workClones[1].src, "the rebuild must clone from the trusted repo")
	assert.Equal(t, workClones[0].dst, workClones[1].dst, "the rebuild must reuse the work workspace path")

	require.NotEmpty(t, h.git.revertedPaths, "the unauthorized write must be rolled back")
	for i, dir := range h.git.revertDirs {
		assert.Equal(t, trustedDir, dir, "rollback %d must operate on the trusted repo", i)
	}
	// The stray write was mirrored into the trusted repo before it was judged, so the trusted repo is
	// hard-reset to the last trusted commit and the work workspace is re-aligned onto the resulting
	// HEAD; because the work repository is unusable it is rebuilt instead of trusting its own HEAD.
	assert.Contains(t, h.git.resetCalls, trustedDir, "the trusted repo must be reset to drop the stray change")
	require.NotEmpty(t, h.git.fastForwardCalls, "the work workspace must be re-aligned from the trusted repo")
	lastFF := h.git.fastForwardCalls[len(h.git.fastForwardCalls)-1]
	assert.Equal(t, trustedDir, lastFF.src, "realignment must read the trusted repo, never the work HEAD")
	assert.Equal(t, workClones[0].dst, lastFF.dst)
}

// TestRunnerQCRoundWritesDoNotAffectTrustedRepoOrPublishedSHA proves QC never audits the trusted
// repo and never mutates the published SHA, and that the round scratch dir is removed.
func TestRunnerQCRoundWritesDoNotAffectTrustedRepoOrPublishedSHA(t *testing.T) {
	var qcDir string
	h := newNestingHarness(t, nestingOptions{
		workNesting: true,
		qcScript: func(t *testing.T, cfg harnessruntime.SessionConfig, req runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
			qcDir = req.MountLayout.HostWorkspaceDir
			require.NoError(t, os.WriteFile(filepath.Join(qcDir, "qc-scratch.txt"), []byte("scratch"), 0o644))
			invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
			return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
		},
	})
	outcome, err := h.run(t)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	require.NotEmpty(t, h.git.cloneCalls, "nesting must clone the work workspace out of the trusted repo")
	trustedDir := h.git.cloneCalls[0].src
	workDir := h.git.cloneCalls[0].dst
	assert.Equal(t, "qc-workspace-r1", filepath.Base(qcDir))
	assert.NotEqual(t, trustedDir, qcDir, "QC must never audit inside the trusted repo")
	assert.NotEqual(t, workDir, qcDir, "QC must run in its own scratch clone")

	// The QC clone is seeded from the trusted repo and topped up with uncommitted work deltas.
	require.GreaterOrEqual(t, len(h.git.cloneCalls), 2)
	assert.Equal(t, trustedDir, h.git.cloneCalls[1].src)
	assert.Equal(t, qcDir, h.git.cloneCalls[1].dst)
	var qcSyncSeen bool
	for _, call := range h.git.syncCalls {
		if call.dst == qcDir {
			qcSyncSeen = true
			assert.Equal(t, workDir, call.src)
		}
	}
	assert.True(t, qcSyncSeen, "QC must receive the uncommitted work deltas")

	assert.Equal(t, shaCkpt1, outcome.CommitSHA, "QC scratch writes must not change the published commit")
	_, statErr := os.Stat(qcDir)
	assert.True(t, os.IsNotExist(statErr), "the QC round scratch dir must be removed when the round ends")
}

// TestRunnerQCRoundCleanupFailureIsReported covers the disposable per-round QC copy lifecycle: a
// failed removal must reach the node outcome (event + returned error) instead of being discarded,
// because there is no logger in this repository and the returned error is the only durable surface.
func TestRunnerQCRoundCleanupFailureIsReported(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{workNesting: true})
	var events []harnessruntime.Event
	h.request.OnEvent = func(ev harnessruntime.Event) { events = append(events, ev) }

	original := *runner.QCRoundWorkspaceRemoval
	*runner.QCRoundWorkspaceRemoval = func(string) error { return errors.New("device or resource busy") }
	t.Cleanup(func() { *runner.QCRoundWorkspaceRemoval = original })

	outcome, err := h.run(t)
	require.Error(t, err, "a QC round cleanup failure must not be discarded")
	assert.Contains(t, err.Error(), "remove QC round workspace")
	assert.Contains(t, err.Error(), "device or resource busy")
	// A cleanup failure is a lifecycle defect, not a reason to rewrite an already-decided status.
	assert.Equal(t, runner.StatusSucceeded, outcome.Status)

	var warned bool
	for _, ev := range events {
		if strings.Contains(ev.ErrorMessage, "remove QC round workspace") {
			assert.Equal(t, harnessruntime.EventSessionWarning, ev.Kind)
			warned = true
		}
	}
	assert.True(t, warned, "the cleanup failure must also be emitted as a session warning")
}

// TestRunnerQCRoundCleanupFailureSurfacesWithoutEventCallback covers the no-observer case: the
// returned error is the only durable surface (the daemon maps it to the node report's err_message),
// so joining it must not depend on an OnEvent callback being wired.
func TestRunnerQCRoundCleanupFailureSurfacesWithoutEventCallback(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{workNesting: true})
	require.Nil(t, h.request.OnEvent, "this case pins the behaviour when no event observer exists")

	original := *runner.QCRoundWorkspaceRemoval
	*runner.QCRoundWorkspaceRemoval = func(string) error { return errors.New("read-only file system") }
	t.Cleanup(func() { *runner.QCRoundWorkspaceRemoval = original })

	outcome, err := h.run(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read-only file system")
	assert.Equal(t, runner.StatusSucceeded, outcome.Status)
}

// TestRunnerQCRoundCleanupSuccessIsSilent pins the ordinary path: when the disposable copy is
// removed, nothing is reported.
func TestRunnerQCRoundCleanupSuccessIsSilent(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{workNesting: true})
	var warnings []string
	h.request.OnEvent = func(ev harnessruntime.Event) {
		if ev.Kind == harnessruntime.EventSessionWarning {
			warnings = append(warnings, ev.ErrorMessage)
		}
	}

	outcome, err := h.run(t)
	require.NoError(t, err)
	assert.Equal(t, runner.StatusSucceeded, outcome.Status)
	assert.Empty(t, warnings, "a successful QC round cleanup must not warn")
}

// TestRunnerWorkWorkspaceFastForwardKeepsCleanStatus proves the work workspace tracks the trusted
// repo after a checkpoint instead of drifting.
func TestRunnerWorkWorkspaceFastForwardKeepsCleanStatus(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{workNesting: true})
	outcome, err := h.run(t)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	require.NotEmpty(t, h.git.fastForwardCalls, "the work workspace must be fast-forwarded after a checkpoint")
	require.NotEmpty(t, h.git.cloneCalls, "nesting must clone the work workspace out of the trusted repo")
	workDir := h.git.cloneCalls[0].dst
	trustedDir := h.git.cloneCalls[0].src
	for i, call := range h.git.fastForwardCalls {
		assert.Equal(t, workDir, call.dst, "fast-forward %d must update the work workspace", i)
		assert.Equal(t, trustedDir, call.src, "fast-forward %d must pull from the trusted repo", i)
	}
	assert.Empty(t, h.git.resetCalls, "a healthy fast-forward must not need a hard reset")
}

// TestRunnerNestingWithoutVolumeManagerFailsClosed proves the runner refuses to run nesting when
// the sandbox engine cannot own named volumes, instead of silently dropping image storage.
func TestRunnerNestingWithoutVolumeManagerFailsClosed(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{workNesting: true, engine: engineWithoutVolumes{}})
	_, err := h.run(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "volume")
	assert.Empty(t, h.git.cloneCalls, "the run must fail before any workspace work happens")
}

// TestRunnerHandoffRejectionRollsBackBothTrees covers the normal pre-freeze handoff rejection: when
// sofa_complete_work is refused because the workspace contains a path outside writable_paths, the
// mirrored write must be removed from the trusted repo AND from the work clone instead of being
// left for the next checkpoint to publish.
func TestRunnerHandoffRejectionRollsBackBothTrees(t *testing.T) {
	var gitFake *fakeGitAdapter
	checked := false
	h := newNestingHarness(t, nestingOptions{
		workNesting:  true,
		workSessions: 3,
		statusPaths:  []git.ChangedPath{{Path: "cmd/evil.go", Untracked: true}},
		setup:        func(f *fakeGitAdapter) { gitFake = f },
		workScript: func(t *testing.T, cfg harnessruntime.SessionConfig, req runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
			require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "summary.md"), []byte("ok"), 0o644))
			if !checked {
				checked = true
				rejected := invokeToolOutcome(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
				assert.Contains(t, rejected, `"accepted":false`, "the handoff must be rejected")
				assert.Contains(t, rejected, "cmd/evil.go", "the rejection must name the offending path")

				// The rejection is only meaningful if both trees are back on the last trusted
				// commit by the time the model reads the rejection: the trusted repo is reset and
				// the work clone is re-pointed at it.
				resetDirs := gitFake.resetDirSnapshot()
				require.Len(t, resetDirs, 1, "the trusted repo must be reset, got %v", resetDirs)
				assert.Equal(t, "trusted-repo", filepath.Base(resetDirs[0]))
				targets := gitFake.fastForwardCalls
				require.NotEmpty(t, targets, "the work clone must be re-aligned with the trusted repo")
				last := targets[len(targets)-1]
				assert.Equal(t, "work-workspace", filepath.Base(last.dst))
				assert.Equal(t, "trusted-repo", filepath.Base(last.src))
			}
			// The model corrects the write and hands off again.
			invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
			return harnessruntime.TurnSummary{FinalContent: "done"}, nil
		},
	})

	outcome, err := h.run(t)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, "the corrected retry must publish")
	require.True(t, checked, "the work script must have run at least once")
}

// TestRunnerHandoffRejectionKeepsSingleWorkspaceSemantics pins the nesting-disabled behaviour: the
// offending write is reported but left in place so the model can correct it, exactly as before 044.
func TestRunnerHandoffRejectionKeepsSingleWorkspaceSemantics(t *testing.T) {
	var gitFake *fakeGitAdapter
	checked := false
	h := newNestingHarness(t, nestingOptions{
		workSessions: 3,
		statusPaths:  []git.ChangedPath{{Path: "cmd/evil.go", Untracked: true}},
		setup:        func(f *fakeGitAdapter) { gitFake = f },
		workScript: func(t *testing.T, cfg harnessruntime.SessionConfig, req runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
			require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "summary.md"), []byte("ok"), 0o644))
			if !checked {
				checked = true
				rejected := invokeToolOutcome(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
				assert.Contains(t, rejected, `"accepted":false`)
				assert.Contains(t, rejected, "cmd/evil.go")
				require.Empty(t, gitFake.revertDirSnapshot(),
					"the single-directory layout must not roll back at handoff")
				gitFake.setStatusPaths(nil)
			}
			invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
			return harnessruntime.TurnSummary{FinalContent: "done"}, nil
		},
	})

	outcome, err := h.run(t)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)
	require.True(t, checked)
}
