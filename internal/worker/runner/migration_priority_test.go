package runner_test

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type migrationProbeAdapter struct {
	*fakeGitAdapter
	mu      sync.Mutex
	builds  int
	ensures int
}

func (a *migrationProbeAdapter) BuildMigrationStart(_ context.Context, _ string, req git.MigrationStartRequest) (git.MigrationStartResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.builds++
	return git.MigrationStartResult{StartSHA: req.TargetSHA}, nil
}

func (a *migrationProbeAdapter) CheckoutCommit(_ context.Context, _, _ string) error { return nil }

func (a *migrationProbeAdapter) EnsureMigrationCommit(_ context.Context, _, _, _, _ string, _ git.AuthConfig) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ensures++
	return false, nil
}

type conflictMigrationAdapter struct {
	*migrationProbeAdapter
	conflictFiles []string
}

func (a *conflictMigrationAdapter) BuildMigrationStart(_ context.Context, _ string, req git.MigrationStartRequest) (git.MigrationStartResult, error) {
	a.mu.Lock()
	a.builds++
	a.mu.Unlock()
	return git.MigrationStartResult{
		StartSHA:      req.TargetSHA,
		Conflicted:    true,
		ConflictFiles: a.conflictFiles,
	}, nil
}

func (a *migrationProbeAdapter) buildCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.builds
}

// TestRunPrefersRecoveredCheckpointOverMigration proves a complete current-baseline checkpoint is
// restored verbatim and the deterministic migration path is never entered.
func TestRunPrefersRecoveredCheckpointOverMigration(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-priority", "worker.impl"
	const repoURL = "https://github.com/acme/repo.git"
	branch := git.CheckpointBranchName(runID, nodeAddr, 1)

	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)

	require.NoError(t, cp.RegisterCheckpointBranch(ctx, 1, repoURL, branch, shaBase))
	seq, err := cp.BeginCheckpoint(ctx, 1, branch, shaBase, session.DiaryInput{Completed: []string{"done"}})
	require.NoError(t, err)
	require.NoError(t, cp.AppendFinalSHA(ctx, 1, seq, shaCkpt1))
	require.NoError(t, cp.CompleteCheckpoint(ctx, 1, seq, shaCkpt1, nil))

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.branchTips[branch] = shaCkpt1
	fakeGit.branchContains[branch] = map[string]bool{shaCkpt1: true}
	fakeGit.nextCommitSHAs = []string{shaCkpt1}
	fakeGit.squashSHA = shaCkpt1
	fakeGit.squashed = false
	probe := &migrationProbeAdapter{fakeGitAdapter: fakeGit}

	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "work-priority", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane: cp, GitAdapter: probe, BlobStore: blobStore, ArtifactSvc: artSvc,
		SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, newPublishRequest(runID, nodeAddr))
	require.NoError(t, err, out.FailureReason)
	require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)
	assert.Zero(t, probe.buildCount(), "a recoverable checkpoint must skip deterministic migration entirely")
}

// TestRunFailsCleanlyWhenBoundMigrationStartAndSourceAreUnavailable proves the runner reports
// StatusFailed (without a control-plane bind of a new epoch) when neither the bound R1 nor the
// previous source commit can be fetched.
func TestRunFailsCleanlyWhenBoundMigrationStartAndSourceAreUnavailable(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-bound-missing", "worker.impl"
	const repoURL = "https://github.com/acme/repo.git"
	const r1 = "9999999999999999999999999999999999999999"
	branch := git.CheckpointBranchName(runID, nodeAddr, 1)

	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	bound, err := cp.BindMigrationStart(ctx, 1, repoURL, branch, r1)
	require.NoError(t, err)
	require.Equal(t, r1, bound)

	fakeGit := newFakeGitAdapter(shaBase)
	probe := &migrationProbeAdapter{fakeGitAdapter: fakeGit}
	launcher := &scriptedSessionLauncher{}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane: cp, GitAdapter: probe, BlobStore: blobStore,
		ArtifactSvc:   artifact.NewService(blobStore, artifact.ServiceOptions{}),
		SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, newPublishRequest(runID, nodeAddr))
	require.Error(t, err)
	require.Equal(t, runner.StatusFailed, out.Status)
	assert.Contains(t, out.FailureReason, r1)
	assert.Empty(t, launcher.requests, "the node must fail before any agent session starts")
	start, hasBound, epochErr := cp.GetMigrationStart(ctx, 1)
	require.NoError(t, epochErr)
	require.True(t, hasBound)
	assert.Equal(t, r1, start, "a runner failure must not rebind or advance the migration start epoch")
}

// TestRunInjectsMigrationConflictContextIntoFirstWorkPrompt proves a conflicting automatic replay
// leaves the clean target checked out, binds it, and tells the agent which files conflicted.
func TestRunInjectsMigrationConflictContextIntoFirstWorkPrompt(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-conflict", "worker.impl"
	const repoURL = "https://github.com/acme/repo.git"

	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	probe := &conflictMigrationAdapter{
		migrationProbeAdapter: &migrationProbeAdapter{fakeGitAdapter: fakeGit},
		conflictFiles:         []string{"shared.txt"},
	}

	var firstPrompt string
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "work-conflict", cfg: cfg, onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						if firstPrompt == "" {
							firstPrompt = prompt
						}
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane: cp, GitAdapter: probe, BlobStore: blobStore,
		ArtifactSvc:   artifact.NewService(blobStore, artifact.ServiceOptions{}),
		SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
	})
	require.NoError(t, err)

	req := newPublishRequest(runID, nodeAddr)
	req.BaseSHA = shaBase
	req.PreviousBaselineCheckpoints = []checkpoint.CheckpointRecord{{
		Seq:        1,
		Epoch:      0,
		Branch:     git.CheckpointBranchName(runID, nodeAddr, 0),
		BaseSHA:    shaCkpt1,
		InitialSHA: shaCkpt1,
		FinalSHA:   shaBase,
		Status:     checkpoint.StatusComplete,
		Diary:      session.DiaryInput{Completed: []string{"previous work"}},
	}}

	out, err := r.Run(ctx, req)
	require.NoError(t, err, out.FailureReason)
	require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)
	require.NotEmpty(t, firstPrompt, "the Work session must receive the first-turn prompt")
	assert.Contains(t, firstPrompt, "Automatic Baseline Migration Skipped")
	assert.Contains(t, firstPrompt, "shared.txt")
	assert.Contains(t, firstPrompt, "read-only")
}
