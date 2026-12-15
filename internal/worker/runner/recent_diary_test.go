package runner_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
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

func seedRecentDiaryCheckpoint(
	t *testing.T,
	cp runner.NodeControlPlane,
	fakeGit *fakeGitAdapter,
	runID, nodeAddr string,
	epoch, seq uint64,
	finalSHA string,
	diary session.DiaryInput,
) string {
	t.Helper()
	ctx := context.Background()
	branch := fmt.Sprintf("%s/%04d", git.CheckpointBranchName(runID, nodeAddr, epoch), seq)
	gotSeq, err := cp.BeginCheckpoint(ctx, epoch, branch, shaBase, diary)
	require.NoError(t, err)
	require.Equal(t, seq, gotSeq)
	require.NoError(t, cp.AppendFinalSHA(ctx, epoch, seq, finalSHA))
	require.NoError(t, cp.CompleteCheckpoint(ctx, epoch, seq, finalSHA, nil))
	fakeGit.mu.Lock()
	fakeGit.branchTips[branch] = finalSHA
	fakeGit.branchContains[branch] = map[string]bool{finalSHA: true}
	fakeGit.mu.Unlock()
	return branch
}

func TestWorkerRunnerInjectsLatestTwoRestoredDiariesWhenTimelineOmitsCheckpoints(t *testing.T) {
	const (
		runID    = "run-recent-bootstrap"
		nodeAddr = "worker.impl"
	)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	diaries := []session.DiaryInput{
		{Completed: []string{"RESTORED_FIRST_COMPLETED"}, NextSteps: []string{"RESTORED_FIRST_NEXT"}},
		{Completed: []string{"RESTORED_SECOND_COMPLETED"}, NextSteps: []string{"RESTORED_SECOND_NEXT"}},
		{Completed: []string{"RESTORED_THIRD_COMPLETED"}, NextSteps: []string{"RESTORED_THIRD_NEXT"}},
	}
	for i, diary := range diaries {
		sha := []string{shaCkpt1, shaCkpt2, shaCkpt3}[i]
		seedRecentDiaryCheckpoint(t, cp, fakeGit, runID, nodeAddr, 1, uint64(i+1), sha, diary)
	}

	cpWithoutTimelineCheckpoints := &bootstrapOverrideControlPlane{
		NodeControlPlane: cp,
		override: func(boot runner.SessionBootstrap) (runner.SessionBootstrap, error) {
			boot.Checkpoints = nil
			boot.Conversation = []session.ConversationEntry{{
				ID:          "conv-no-diary",
				TimelineSeq: 1,
				Kind:        session.ConversationKindHumanMessage,
				Text:        "continue without restored diary timeline",
			}}
			return boot, nil
		},
	}

	res := runRecoveryScenario(t, cpWithoutTimelineCheckpoints, fakeGit, 1)
	require.NoError(t, res.err)
	require.Equal(t, runner.StatusSucceeded, res.outcome.Status, res.outcome.FailureReason)
	assert.Contains(t, res.prompt, "continue without restored diary timeline")
	assert.Contains(t, res.prompt, "## Recent Checkpoint Diaries")
	assert.Contains(t, res.prompt, "RESTORED_SECOND_COMPLETED")
	assert.Contains(t, res.prompt, "RESTORED_SECOND_NEXT")
	assert.Contains(t, res.prompt, "RESTORED_THIRD_COMPLETED")
	assert.Contains(t, res.prompt, "RESTORED_THIRD_NEXT")
	assert.NotContains(t, res.prompt, "RESTORED_FIRST_COMPLETED")
	assert.Equal(t, 1, strings.Count(res.prompt, "RESTORED_THIRD_COMPLETED"))
}

func TestWorkerRunnerReworkPromptCarriesRecentDiariesAndQCStaysExempt(t *testing.T) {
	ctx := context.Background()
	const (
		runID    = "run-recent-rework"
		nodeAddr = "worker.recent-rework"
	)
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
	ledger := git.NewLedger(git.SourceRef{URL: "https://github.com/acme/repo.git", Branch: "main"})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       ledger,
		OwnerNode:    nodeAddr,
	})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaRebase, shaSquashed}
	seedRecentDiaryCheckpoint(t, cp, fakeGit, runID, nodeAddr, 1, 1, shaCkpt1, session.DiaryInput{
		Completed: []string{"RESTORED_OLD_COMPLETED"},
		NextSteps: []string{"RESTORED_OLD_NEXT"},
	})
	seedRecentDiaryCheckpoint(t, cp, fakeGit, runID, nodeAddr, 1, 2, shaCkpt2, session.DiaryInput{
		Completed: []string{"RESTORED_LATEST_COMPLETED"},
		NextSteps: []string{"RESTORED_LATEST_NEXT"},
	})

	var (
		workPrompts []string
		qcPrompt    string
		qcSysPrompt string
	)
	gatekeeperFailure := &sandboxruntime.GatekeeperFailure{
		Name:             "unit",
		Command:          []string{"go", "test", "./..."},
		ExitCode:         1,
		ExpectedExitCode: 0,
		Stderr:           "FAIL: TestRecentDiary",
	}
	engine := &mockSandboxEngine{failures: []*sandboxruntime.GatekeeperFailure{gatekeeperFailure, nil}}
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "work-recent-1", cfg: cfg, onTurn: func(prompt string, turnCfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						workPrompts = append(workPrompts, prompt)
						invokeToolMustOK(t, turnCfg, session.ToolSofaCheckpoint, map[string]any{
							"completed":  []string{"IN_SESSION_COMPLETED"},
							"next_steps": []string{"IN_SESSION_NEXT"},
						})
						invokeToolMustOK(t, turnCfg, session.ToolSofaCompleteWork, map[string]any{"summary": "attempt one"})
						return harnessruntime.TurnSummary{FinalContent: "attempt one done"}, nil
					}}, nil
				}}
			},
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "work-recent-1", cfg: cfg, onTurn: func(prompt string, turnCfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						workPrompts = append(workPrompts, prompt)
						invokeToolMustOK(t, turnCfg, session.ToolSofaCompleteWork, map[string]any{"summary": "rework done"})
						return harnessruntime.TurnSummary{FinalContent: "rework done"}, nil
					}}, nil
				}}
			},
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					qcSysPrompt = cfg.SystemPrompt
					return &scriptedSession{id: "qc-recent", cfg: cfg, onTurn: func(prompt string, turnCfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						qcPrompt = prompt
						invokeToolMustOK(t, turnCfg, session.ToolSofaQCSubmitVerdict, map[string]any{
							"decision": "pass",
							"summary":  "ok",
						})
						return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
					}}, nil
				}}
			},
		},
	}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		ArtifactSvc:     artSvc,
		SandboxEngine:   engine,
		SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:          runID,
		NodeAddr:       nodeAddr,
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
			Prompt:       cty.StringVal("implement recent diary rework"),
			QC: &workerspec.QCConfig{
				Criteria:    cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
				MaxQCRounds: 1,
				Gatekeepers: []workerspec.GatekeeperConfig{{
					Name:           "unit",
					Command:        []string{"go", "test", "./..."},
					WorkingDir:     ".",
					Timeout:        "5m",
					ExpectExitCode: 0,
				}},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)
	require.Len(t, workPrompts, 2)

	assert.Equal(t, 1, strings.Count(workPrompts[0], "RESTORED_LATEST_COMPLETED"),
		"the interleaved timeline already carries restored diary items, so the summary must not duplicate them")
	reworkPrompt := workPrompts[1]
	assert.Contains(t, reworkPrompt, "## Recent Checkpoint Diaries")
	assert.Contains(t, reworkPrompt, "RESTORED_LATEST_COMPLETED")
	assert.Contains(t, reworkPrompt, "RESTORED_LATEST_NEXT")
	assert.Contains(t, reworkPrompt, "IN_SESSION_COMPLETED")
	assert.Contains(t, reworkPrompt, "IN_SESSION_NEXT")
	assert.NotContains(t, reworkPrompt, "RESTORED_OLD_COMPLETED")
	assert.Equal(t, 1, strings.Count(reworkPrompt, "IN_SESSION_COMPLETED"))
	assert.Equal(t, 1, strings.Count(reworkPrompt, "RESTORED_LATEST_COMPLETED"))

	assert.NotContains(t, qcSysPrompt, "## Recent Checkpoint Diaries")
	assert.NotContains(t, qcSysPrompt, "RESTORED_LATEST_COMPLETED")
	assert.NotContains(t, qcPrompt, "## Recent Checkpoint Diaries")
	assert.NotContains(t, qcPrompt, "RESTORED_LATEST_COMPLETED")
	assert.NotContains(t, qcPrompt, "IN_SESSION_COMPLETED")
	assert.NotContains(t, qcPrompt, "IN_SESSION_NEXT")
}

func TestWorkerRunnerInSessionContinuationCarriesRecentDiaries(t *testing.T) {
	ctx := context.Background()
	const (
		runID    = "run-recent-continuation"
		nodeAddr = "worker.recent-continuation"
	)
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
	ledger := git.NewLedger(git.SourceRef{URL: "https://github.com/acme/repo.git", Branch: "main"})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       ledger,
		OwnerNode:    nodeAddr,
	})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaRebase, shaSquashed}
	seedRecentDiaryCheckpoint(t, cp, fakeGit, runID, nodeAddr, 1, 1, shaCkpt1, session.DiaryInput{
		Completed: []string{"RESTORED_SEED_COMPLETED"},
		NextSteps: []string{"RESTORED_SEED_NEXT"},
	})

	var workPrompts []string
	workTurns := 0
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "work-continuation", cfg: cfg, onTurn: func(prompt string, turnCfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						workTurns++
						workPrompts = append(workPrompts, prompt)
						if workTurns == 1 {
							invokeToolMustOK(t, turnCfg, session.ToolSofaCheckpoint, map[string]any{
								"completed":  []string{"SESSION_TURN_COMPLETED"},
								"next_steps": []string{"SESSION_TURN_NEXT"},
							})
							return harnessruntime.TurnSummary{FinalContent: "checkpointed progress"}, nil
						}
						invokeToolMustOK(t, turnCfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "qc-continuation", cfg: cfg, onTurn: func(_ string, turnCfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, turnCfg, session.ToolSofaQCSubmitVerdict, map[string]any{
							"decision": "pass",
							"summary":  "ok",
						})
						return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
					}}, nil
				}}
			},
		},
	}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		ArtifactSvc:     artSvc,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:          runID,
		NodeAddr:       nodeAddr,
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
			Prompt:       cty.StringVal("implement continuation diary"),
			QC: &workerspec.QCConfig{
				Criteria:    cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
				MaxQCRounds: 1,
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)
	require.Len(t, workPrompts, 2)

	assert.Equal(t, 1, strings.Count(workPrompts[0], "RESTORED_SEED_COMPLETED"))
	continuation := workPrompts[1]
	assert.Contains(t, continuation, "## Recent Checkpoint Diaries")
	assert.Contains(t, continuation, "RESTORED_SEED_COMPLETED")
	assert.Contains(t, continuation, "RESTORED_SEED_NEXT")
	assert.Contains(t, continuation, "SESSION_TURN_COMPLETED")
	assert.Contains(t, continuation, "SESSION_TURN_NEXT")
}
