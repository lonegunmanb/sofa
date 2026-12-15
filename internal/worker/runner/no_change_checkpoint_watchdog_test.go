package runner_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func (f *fakeGitAdapter) setHeadSHA(sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.headSHA = sha
}

func TestWorkerRunnerCheckpointCallbackReportsNoChangesCleanVsDirty(t *testing.T) {
	ctx := context.Background()
	tempRoot := t.TempDir()
	blobStore, err := blob.NewLocalStore(filepath.Join(tempRoot, "blobs"))
	require.NoError(t, err)
	ledger := git.NewLedger(git.SourceRef{URL: "https://github.com/acme/repo.git", Branch: "main"})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       ledger,
		OwnerNode:    "worker.watchdog",
	})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaBase, shaBase, shaBase, shaBase, shaCkpt1, shaCkpt1}

	var payloads []map[string]any
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "work-watchdog", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						for i := 0; i < 6; i++ {
							raw := invokeToolMustOK(t, cfg, session.ToolSofaCheckpoint, map[string]any{
								"completed":  []string{fmt.Sprintf("iteration %d", i+1)},
								"next_steps": []string{"continue"},
							})
							var payload map[string]any
							require.NoError(t, json.Unmarshal([]byte(raw), &payload))
							payloads = append(payloads, payload)
						}
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "qc-watchdog", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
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
		RunID:          "run-watchdog",
		NodeAddr:       "worker.watchdog",
		Epoch:          1,
		RepoURL:        "https://github.com/acme/repo.git",
		BasedSource:    "main",
		BaseSHA:        shaBase,
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: testProviders(),
		TempRoot:       t.TempDir(),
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
	require.Len(t, payloads, 6)

	for i := 0; i < 4; i++ {
		assert.Equal(t, float64(i+1), payloads[i]["consecutive_no_change_checkpoints"],
			"clean checkpoint %d must report its consecutive no-change count", i+1)
	}
	assert.Empty(t, payloads[0]["warning"], "below the soft threshold there must be no warning")
	assert.NotEmpty(t, payloads[3]["warning"], "the fourth clean checkpoint must emit soft guidance")

	_, hasCounterAfterDirty := payloads[4]["consecutive_no_change_checkpoints"]
	assert.False(t, hasCounterAfterDirty, "an advanced commit SHA must reset the no-change counter")
	assert.Empty(t, payloads[4]["warning"], "a dirty checkpoint must not emit no-change guidance")

	assert.Equal(t, float64(1), payloads[5]["consecutive_no_change_checkpoints"])
	assert.Empty(t, payloads[5]["warning"], "a single clean checkpoint after progress is below the soft threshold")
}

func TestWorkerRunnerCheckpointWatchdogResetsWhenHeadAdvancesBetweenCleanCheckpoints(t *testing.T) {
	ctx := context.Background()
	tempRoot := t.TempDir()
	blobStore, err := blob.NewLocalStore(filepath.Join(tempRoot, "blobs"))
	require.NoError(t, err)
	ledger := git.NewLedger(git.SourceRef{URL: "https://github.com/acme/repo.git", Branch: "main"})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       ledger,
		OwnerNode:    "worker.watchdog.head",
	})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)

	var payloads []map[string]any
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "work-watchdog-head", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						for i := 0; i < 5; i++ {
							if i == 3 {
								// HEAD advances between clean checkpoints while the worktree itself stays
								// unchanged, so each checkpoint still reports InitialSHA == FinalSHA.
								fakeGit.setHeadSHA(shaCkpt1)
							}
							raw := invokeToolMustOK(t, cfg, session.ToolSofaCheckpoint, map[string]any{
								"completed":  []string{fmt.Sprintf("iteration %d", i+1)},
								"next_steps": []string{"continue"},
							})
							var payload map[string]any
							require.NoError(t, json.Unmarshal([]byte(raw), &payload))
							payloads = append(payloads, payload)
						}
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "qc-watchdog-head", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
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
		RunID:          "run-watchdog-head",
		NodeAddr:       "worker.watchdog.head",
		Epoch:          1,
		RepoURL:        "https://github.com/acme/repo.git",
		BasedSource:    "main",
		BaseSHA:        shaBase,
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: testProviders(),
		TempRoot:       t.TempDir(),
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
	require.Len(t, payloads, 5)

	for i := 0; i < 3; i++ {
		assert.Equal(t, float64(i+1), payloads[i]["consecutive_no_change_checkpoints"],
			"clean checkpoint %d at the same HEAD must accumulate", i+1)
		assert.Empty(t, payloads[i]["warning"])
	}

	_, hasCounterAfterHeadAdvance := payloads[3]["consecutive_no_change_checkpoints"]
	assert.False(t, hasCounterAfterHeadAdvance,
		"a clean checkpoint at a newly advanced HEAD must reset the no-change streak")
	assert.Empty(t, payloads[3]["warning"], "progress between checkpoints must not emit a false warning")
	assert.Empty(t, payloads[3]["guidance"])

	assert.Equal(t, float64(1), payloads[4]["consecutive_no_change_checkpoints"])
	assert.Empty(t, payloads[4]["warning"])
}
