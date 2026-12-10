package runner_test

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// countingCheckpointControlPlane counts committed checkpoint phases so a test can prove the
// cooperative pause path saves exactly one checkpoint (the one sofa_pause already persisted).
type countingCheckpointControlPlane struct {
	runner.NodeControlPlane
	beginCalls atomic.Int64
}

func (c *countingCheckpointControlPlane) BeginCheckpoint(ctx context.Context, reqEpoch uint64, branch, initialSHA string, diary session.DiaryInput) (uint64, error) {
	c.beginCalls.Add(1)
	return c.NodeControlPlane.BeginCheckpoint(ctx, reqEpoch, branch, initialSHA, diary)
}

func newPauseRunnerRig(t *testing.T) (*runner.WorkerRunner, *fakeGitAdapter, *countingCheckpointControlPlane) {
	t.Helper()
	tempRoot := t.TempDir()
	blobStore, err := blob.NewLocalStore(filepath.Join(tempRoot, "blobs"))
	require.NoError(t, err)
	ledger := git.NewLedger(git.SourceRef{URL: "https://github.com/acme/repo.git", Branch: "main"})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       ledger,
		OwnerNode:    "worker.pause",
	})
	require.NoError(t, err)
	counter := &countingCheckpointControlPlane{NodeControlPlane: cp}
	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}

	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "work-pause", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaPause, map[string]any{
							"completed":  []string{"drafted the implementation"},
							"next_steps": []string{"finish the tests"},
						})
						return harnessruntime.TurnSummary{FinalContent: "paused"}, nil
					}}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    counter,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
	})
	require.NoError(t, err)
	return r, fakeGit, counter
}

// TestWorkerRunner_PausedOutcomeMapsToStatusPaused proves a Work session handing in its work
// through sofa_pause surfaces as a paused node outcome, with no extra checkpoint and no decision.
func TestWorkerRunner_PausedOutcomeMapsToStatusPaused(t *testing.T) {
	r, _, counter := newPauseRunnerRig(t)

	out, err := r.Run(context.Background(), runner.NodeExecutionRequest{
		RunID:          "run-pause",
		NodeAddr:       "worker.pause",
		Epoch:          1,
		RepoURL:        "https://github.com/acme/repo.git",
		BasedSource:    "main",
		BaseSHA:        shaBase,
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: testProviders(),
		TempRoot:       t.TempDir(),
		PauseRequested: func() bool { return true },
		Worker: workerspec.Config{
			Sandbox:      baseSandboxRef("work"),
			Harness:      baseHarnessRef("copilot"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
			Prompt:       cty.StringVal("build"),
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusPaused, out.Status)
	assert.Nil(t, out.DecisionRequest)
	assert.Empty(t, out.FailureReason)
	assert.EqualValues(t, 1, counter.beginCalls.Load(),
		"sofa_pause already persisted the checkpoint through OnCheckpointRequested; the runner must not save a second one")
}

// TestWorkerRunner_PauseRequestedNotWiredIntoQC proves the cooperative-pause signal only governs the
// Work phase (design D4): a QC session keeps producing its verdict while a pause is pending.
func TestWorkerRunner_PauseRequestedNotWiredIntoQC(t *testing.T) {
	ctx := context.Background()
	tempRoot := t.TempDir()
	blobStore, err := blob.NewLocalStore(filepath.Join(tempRoot, "blobs"))
	require.NoError(t, err)
	ledger := git.NewLedger(git.SourceRef{URL: "https://github.com/acme/repo.git", Branch: "main"})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       ledger,
		OwnerNode:    "worker.qc",
	})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}

	var paused atomic.Bool
	qcLaunches := 0
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "work-qc-pause", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				// The pause lands while the QC session runs; it must still be able to submit.
				paused.Store(true)
				qcLaunches++
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "qc-qc-pause", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
						return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
					}}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:          "run-qc-pause",
		NodeAddr:       "worker.qc",
		Epoch:          1,
		RepoURL:        "https://github.com/acme/repo.git",
		BasedSource:    "main",
		BaseSHA:        shaBase,
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: testProviders(),
		TempRoot:       t.TempDir(),
		PauseRequested: paused.Load,
		Worker: workerspec.Config{
			Sandbox:      baseSandboxRef("work"),
			Harness:      baseHarnessRef("copilot"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
			Prompt:       cty.StringVal("build"),
			QC: &workerspec.QCConfig{
				Criteria:    cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
				MaxQCRounds: 1,
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)
	assert.True(t, paused.Load(), "the pause must have been requested while QC ran")
	assert.Equal(t, 1, qcLaunches)
}
