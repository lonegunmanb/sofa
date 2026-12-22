package runner_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	runner "github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

const (
	resumeRunID    = "run-arb-resume"
	resumeNodeAddr = "worker.impl"
	resumeRepoURL  = "https://github.com/acme/repo.git"
	repairHintText = "SECRET_QC_REPAIR_HINT"
	adoptedPlan    = "EXPERT1_PLAN_ABC"
	humanFeedback  = "HUMAN_SPEC_RULE_42"
)

// seededDuoResumeCheckpoint writes the epoch-1 checkpoint the arbitration resume path must recover,
// together with the QC ledger snapshot that carries the open blocker (and its RepairHint).
func seededDuoResumeCheckpoint(t *testing.T, ctx context.Context) (*runner.LocalNodeControlPlane, *hostFakeGitAdapter, *blob.LocalStore) {
	t.Helper()
	return seededDuoResumeCheckpointWithLedger(t, ctx, nil)
}

// seededDuoResumeCheckpointWithLedger is seededDuoResumeCheckpoint with an optional mutation hook
// applied after the blocker (with its RepairHint) is opened and before the ledger snapshot is saved.
func seededDuoResumeCheckpointWithLedger(
	t *testing.T,
	ctx context.Context,
	configureLedger func(*session.QCLedger),
) (*runner.LocalNodeControlPlane, *hostFakeGitAdapter, *blob.LocalStore) {
	t.Helper()
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       git.NewLedger(git.SourceRef{URL: resumeRepoURL, Branch: "main"}),
		OwnerNode:    resumeNodeAddr,
	})
	require.NoError(t, err)
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
	fakeGit := &hostFakeGitAdapter{fakeGitAdapter: newFakeGitAdapter(shaBase)}

	ckptMgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:       resumeRunID,
		NodeAddr:    resumeNodeAddr,
		RepoURL:     resumeRepoURL,
		StateStore:  cp,
		GitAdapter:  fakeGit,
		BlobStore:   blobStore,
		ArtifactSvc: artSvc,
	})
	require.NoError(t, err)

	seededArtifactsDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(seededArtifactsDir, "report.json"), []byte(`{"ok":true}`), 0o600))

	fakeGit.nextCommitSHAs = []string{shaCkpt1}
	_, err = ckptMgr.SaveCheckpoint(
		ctx, 1, t.TempDir(), seededArtifactsDir, nil,
		session.DiaryInput{
			Completed: []string{"implemented e2 work"},
			NextSteps: []string{"await human arbitration"},
		},
	)
	require.NoError(t, err)

	ledger, err := session.NewQCLedger(map[string]string{
		"quality": "must be correct",
		"polish":  "must be polished",
	})
	require.NoError(t, err)
	ledger.SetCurrentRound(2)
	_, err = ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "missing_guard",
		Message:          "the empty input path is unguarded",
		Path:             "internal/example.go",
		Evidence:         "go test ./...: panic on empty input",
		RepairHint:       repairHintText,
		Severity:         session.QCSeverityBlocker,
		RealisticTrigger: "A caller passes an empty request payload into the handler.",
		ReproSnippet:     "Handle(Request{Payload: nil})",
	}})
	require.NoError(t, err)
	if configureLedger != nil {
		configureLedger(ledger)
	}
	snapshot, err := ledger.Snapshot()
	require.NoError(t, err)
	require.NoError(t, cp.SaveQCLedgerSnapshot(ctx, 1, snapshot))
	require.NoError(t, cp.AdvanceEpoch(2))
	return cp, fakeGit, blobStore
}

// runArbitrationResume runs a resumed epoch with the given directive and worker config.
func runArbitrationResume(
	t *testing.T,
	cp *runner.LocalNodeControlPlane,
	fakeGit *hostFakeGitAdapter,
	blobStore *blob.LocalStore,
	launcher *duoLauncher,
	worker workerspec.Config,
	directive *runner.ArbitrationResumeDirective,
	baseSHA string,
) (runner.NodeOutcome, error) {
	t.Helper()
	return runArbitrationResumeIn(t, cp, fakeGit, blobStore, launcher, &mockSandboxEngine{}, worker, directive, baseSHA, hostSandboxes(), hostHarnesses())
}

func runArbitrationResumeIn(
	t *testing.T,
	cp *runner.LocalNodeControlPlane,
	fakeGit *hostFakeGitAdapter,
	blobStore *blob.LocalStore,
	launcher *duoLauncher,
	engine *mockSandboxEngine,
	worker workerspec.Config,
	directive *runner.ArbitrationResumeDirective,
	baseSHA string,
	sandboxes map[string]sandboxspec.SandboxConfig,
	harnessesMap map[string]harnessspec.HarnessConfig,
) (runner.NodeOutcome, error) {
	t.Helper()
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		ArtifactSvc:     artSvc,
		SandboxEngine:   engine,
		SessionLauncher: launcher,
	})
	require.NoError(t, err)
	return r.Run(context.Background(), runner.NodeExecutionRequest{
		RunID:                resumeRunID,
		NodeAddr:             resumeNodeAddr,
		Epoch:                2,
		RepoURL:              resumeRepoURL,
		BasedSource:          "main",
		BaseSHA:              baseSHA,
		Sandboxes:            hostSandboxes(),
		Harnesses:            hostHarnesses(),
		ModelProviders:       testProviders(),
		TempRoot:             t.TempDir(),
		Worker:               worker,
		ArbitrationDirective: directive,
		ArbitrationCompleted: true,
	})
}

// approveE2DirectiveForLatestCheckpoint builds the exact checkpoint fingerprint an arbitration card
// would carry for the newest persisted record.
func approveE2DirectiveForLatestCheckpoint(t *testing.T, cp *runner.LocalNodeControlPlane, resultJSON json.RawMessage) *runner.ArbitrationResumeDirective {
	t.Helper()
	records, err := cp.ListCheckpoints(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, records)
	rec := records[0]
	directive := &runner.ArbitrationResumeDirective{
		Action:        runner.ArbitrationDirectiveApproveE2,
		TriggerRound:  2,
		CheckpointSeq: rec.Seq,
		FinalSHA:      rec.FinalSHA,
		ResultJSON:    resultJSON,
	}
	if rec.ArtifactsSnapshot != nil {
		directive.HasArtifacts = true
		directive.ArtifactsSHA256 = rec.ArtifactsSnapshot.SHA256
	}
	return directive
}

// TestWorkerRunnerApproveE2PublishesRestoredE2WithoutAnySession asserts the approve_e2 fast path:
// the frozen e2 tree is checkpointed, its artifacts are published and the work_branch is pushed
// without a single Work/QC/expert session launch.
func TestWorkerRunnerApproveE2PublishesRestoredE2WithoutAnySession(t *testing.T) {
	ctx := context.Background()
	cp, fakeGit, blobStore := seededDuoResumeCheckpoint(t, ctx)
	fakeGit.nextCommitSHAs = []string{shaCkpt2, shaCkpt3}

	launcher := newDuoLauncher(map[string]duoPhaseScript{})
	worker := duoWorkerConfig(2, 3, true, false, false)
	worker.Artifacts = map[string]workerspec.Artifact{
		"report": {
			Name:        "report",
			Type:        "file",
			Path:        "report.json",
			Description: "approved e2 report",
			Required:    true,
			NonEmpty:    true,
		},
	}
	outcome, err := runArbitrationResume(t, cp, fakeGit, blobStore, launcher, worker,
		approveE2DirectiveForLatestCheckpoint(t, cp, json.RawMessage(`{"approved":true}`)), "")
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)
	assert.Equal(t, git.CandidateBranchName(resumeRunID, resumeNodeAddr, 2), outcome.WorkBranch)
	assert.JSONEq(t, `{"approved":true}`, string(outcome.ResultJSON))
	require.Len(t, outcome.Artifacts, 1)
	assert.Equal(t, "report", outcome.Artifacts[0].Name)
	assert.NotEmpty(t, fakeGit.pushedCommits, "approve_e2 must push work_branch")
	assert.Empty(t, launcher.phases(), "approve_e2 must never launch a session")
	assert.Zero(t, launcher.calls("work"))
	assert.Zero(t, launcher.calls("qc"))
	assert.Zero(t, launcher.calls("expert1"))
}

// TestWorkerRunnerApproveE2StartsNoNodeContainer asserts the short-circuit happens before the
// shared node container: a container-mode worker publishes without any container or volume.
func TestWorkerRunnerApproveE2StartsNoNodeContainer(t *testing.T) {
	ctx := context.Background()
	cp, fakeGit, blobStore := seededDuoResumeCheckpoint(t, ctx)
	fakeGit.nextCommitSHAs = []string{shaCkpt2, shaCkpt3}

	engine := &mockSandboxEngine{}
	launcher := newDuoLauncher(map[string]duoPhaseScript{})
	worker := duoWorkerConfig(2, 3, true, false, false)
	worker.Sandbox = baseSandboxRef("work")
	outcome, err := runArbitrationResumeIn(t, cp, fakeGit, blobStore, launcher, engine, worker,
		approveE2DirectiveForLatestCheckpoint(t, cp, json.RawMessage(`{"ok":true}`)), "", testSandboxes(), testHarnesses())
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)
	assert.Empty(t, engine.nodeContainers, "approve_e2 must not start the shared node container")
	assert.Empty(t, engine.createdVolumes, "approve_e2 must not create the nesting storage volume")
	assert.Empty(t, launcher.phases())
}

// TestWorkerRunnerApproveE2WithoutAlignedCheckpointFails asserts the hard failure: the ordinary
// ErrNoAlignedCheckpoint fallback would publish an empty tree as approved work.
func TestWorkerRunnerApproveE2WithoutAlignedCheckpointFails(t *testing.T) {
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	require.NoError(t, cp.AdvanceEpoch(2))
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	fakeGit := &hostFakeGitAdapter{fakeGitAdapter: newFakeGitAdapter(shaBase)}

	launcher := newDuoLauncher(map[string]duoPhaseScript{})
	worker := duoWorkerConfig(2, 3, true, false, false)
	outcome, runErr := runArbitrationResume(t, cp, fakeGit, blobStore, launcher, worker, &runner.ArbitrationResumeDirective{
		Action:        runner.ArbitrationDirectiveApproveE2,
		TriggerRound:  2,
		CheckpointSeq: 1,
		FinalSHA:      shaCkpt1,
	}, shaBase)
	require.Error(t, runErr)
	require.Equal(t, runner.StatusFailed, outcome.Status)
	assert.Contains(t, outcome.FailureReason, "checkpoint seq 1 is missing")
	assert.Empty(t, launcher.phases())
	assert.Empty(t, fakeGit.pushedCommits)
}

// TestWorkerRunnerAdoptExpert1ResumesE3WithoutRepairHints asserts the adopt_expert1 resume: the e3
// Work prompt carries the human-approved plan, the persisted QC RepairHint is physically dropped,
// the fresh QC notice carries the human decision and the auditors run stateless.
func TestWorkerRunnerAdoptExpert1ResumesE3WithoutRepairHints(t *testing.T) {
	ctx := context.Background()
	cp, fakeGit, blobStore := seededDuoResumeCheckpoint(t, ctx)
	fakeGit.nextCommitSHAs = []string{shaCkpt2, shaCkpt3, testSHA(4)}

	var workPrompts []string
	var qcPrompts []string
	var qcCfgs []harnessruntime.SessionConfig
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work": workScript(&workPrompts, "e3 rework complete"),
		"qc": func(call int, req runner.SessionLaunchRequest) harnessruntime.Opener {
			return captureQCSessionConfig(qcPassAfterResolvingScript(&qcPrompts, 0)(call, req), &qcCfgs)
		},
	})
	outcome, err := runArbitrationResume(t, cp, fakeGit, blobStore, launcher, duoWorkerConfig(2, 3, true, false, false),
		&runner.ArbitrationResumeDirective{
			Action:             runner.ArbitrationDirectiveAdoptExpert1,
			SelectedExpertRole: "expert1",
			SelectedPlan:       adoptedPlan,
			TriggerRound:       2,
		}, "")
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)
	assert.Zero(t, launcher.calls("expert1"), "a resumed arbitration must never rerun the experts")
	assert.Zero(t, launcher.calls("expert2"))

	require.Len(t, workPrompts, 1)
	assert.Contains(t, workPrompts[0], adoptedPlan)
	assert.Contains(t, workPrompts[0], "Human Decision (authoritative)")
	assert.NotContains(t, workPrompts[0], repairHintText, "stale QC repair hints must not reach the e3 turn")

	require.Len(t, qcPrompts, 1)
	assert.Contains(t, qcPrompts[0], "Fresh QC Audit After Arbitration")
	assert.Contains(t, qcPrompts[0], adoptedPlan)
	assert.Contains(t, qcPrompts[0], "Human-approved plan")
	assert.NotContains(t, qcPrompts[0], repairHintText)
	require.Len(t, qcCfgs, 1)
	assert.Empty(t, qcCfgs[0].ResumeSessionID, "the post-arbitration auditor must be stateless")
}

// TestWorkerRunnerClarifyAndReworkInjectsHumanFeedback asserts the clarification directive reaches
// both the e3 Work prompt and the fresh QC notice.
func TestWorkerRunnerClarifyAndReworkInjectsHumanFeedback(t *testing.T) {
	ctx := context.Background()
	cp, fakeGit, blobStore := seededDuoResumeCheckpoint(t, ctx)
	fakeGit.nextCommitSHAs = []string{shaCkpt2, shaCkpt3, testSHA(4)}

	var workPrompts []string
	var qcPrompts []string
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work": workScript(&workPrompts, "clarified rework complete"),
		"qc":   qcPassAfterResolvingScript(&qcPrompts, 0),
	})
	outcome, err := runArbitrationResume(t, cp, fakeGit, blobStore, launcher, duoWorkerConfig(2, 3, true, false, false),
		&runner.ArbitrationResumeDirective{
			Action:        runner.ArbitrationDirectiveClarifyAndRework,
			HumanFeedback: humanFeedback,
			TriggerRound:  2,
		}, "")
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)
	require.Len(t, workPrompts, 1)
	assert.Contains(t, workPrompts[0], humanFeedback)
	assert.Contains(t, workPrompts[0], "Human guidance")
	assert.NotContains(t, workPrompts[0], repairHintText)
	require.Len(t, qcPrompts, 1)
	assert.Contains(t, qcPrompts[0], humanFeedback)
	assert.Contains(t, qcPrompts[0], "Human-approved plan")
}

// TestWorkerRunnerArbitrationResumeReworkExhaustsBudgetWithoutRerunningExperts asserts the resumed
// e3 rework preserves the persisted budget: the next QC rejection pauses for a human instead of
// relaunching experts or resetting arbitrations_used.
func TestWorkerRunnerArbitrationResumeReworkDoesNotRerunExperts(t *testing.T) {
	ctx := context.Background()
	cp, fakeGit, blobStore := seededDuoResumeCheckpoint(t, ctx)
	fakeGit.nextCommitSHAs = []string{shaCkpt2, shaCkpt3, testSHA(4), testSHA(5), testSHA(6), testSHA(7), testSHA(8)}

	var workPrompts []string
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work": workScript(&workPrompts, "still broken"),
		"qc":   qcReviseScript(nil),
	})
	worker := withMaxArbitrations(duoWorkerConfig(2, 2, true, false, false), 1)
	outcome, err := runArbitrationResume(t, cp, fakeGit, blobStore, launcher, worker,
		&runner.ArbitrationResumeDirective{
			Action:       runner.ArbitrationDirectiveAdoptExpert1,
			SelectedPlan: adoptedPlan,
			TriggerRound: 2,
		}, "")
	require.NoError(t, err)
	require.Equal(t, runner.StatusWaitingHuman, outcome.Status)
	require.NotNil(t, outcome.ArbitrationDecision)
	assert.True(t, outcome.ArbitrationDecision.IsBudgetExhausted)
	assert.Equal(t, 1, outcome.ArbitrationDecision.ArbitrationsUsed)
	assert.Equal(t, 1, outcome.ArbitrationDecision.MaxArbitrations)
	assert.Zero(t, launcher.calls("expert1"), "arbitration is a once-per-execution decision")
	assert.Zero(t, launcher.calls("expert2"))
	require.NotEmpty(t, workPrompts)
	assert.Contains(t, workPrompts[0], adoptedPlan)
}

func TestWorkerRunnerArbitrationResumeFailFailsWithoutLaunchingSessions(t *testing.T) {
	ctx := context.Background()
	cp, fakeGit, blobStore := seededDuoResumeCheckpoint(t, ctx)
	launcher := newDuoLauncher(map[string]duoPhaseScript{})

	outcome, err := runArbitrationResume(t, cp, fakeGit, blobStore, launcher,
		duoWorkerConfig(2, 2, true, false, false),
		&runner.ArbitrationResumeDirective{
			Action:       runner.ArbitrationDirectiveFail,
			TriggerRound: 2,
		}, "")
	require.NoError(t, err)
	require.Equal(t, runner.StatusFailed, outcome.Status)
	assert.Contains(t, outcome.FailureReason, "human operator chose fail")
	assert.Empty(t, launcher.phases())
}

func TestWorkerRunnerArbitrationResumePreservesPersistedBudget(t *testing.T) {
	ctx := context.Background()
	cp, fakeGit, blobStore := seededDuoResumeCheckpointWithLedger(t, ctx, func(ledger *session.QCLedger) {
		ledger.RecordArbitrationRun(false)
		ledger.RecordArbitrationRun(true)
	})
	fakeGit.nextCommitSHAs = []string{shaCkpt2, shaCkpt3, testSHA(4)}

	var workPrompts []string
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work": workScript(&workPrompts, "reworked after clarification"),
		"qc":   qcReviseScript(nil),
	})
	worker := withMaxArbitrations(duoWorkerConfig(2, 3, true, false, false), 2)
	outcome, err := runArbitrationResume(t, cp, fakeGit, blobStore, launcher, worker,
		&runner.ArbitrationResumeDirective{
			Action:        runner.ArbitrationDirectiveClarifyAndRework,
			HumanFeedback: humanFeedback,
			TriggerRound:  2,
		}, "")
	require.NoError(t, err)
	require.Equal(t, runner.StatusWaitingHuman, outcome.Status)
	require.NotNil(t, outcome.ArbitrationDecision)
	assert.True(t, outcome.ArbitrationDecision.IsBudgetExhausted)
	assert.Equal(t, 2, outcome.ArbitrationDecision.ArbitrationsUsed)
	assert.Equal(t, 2, outcome.ArbitrationDecision.MaxArbitrations)
	assert.Zero(t, launcher.calls("expert1"))
	assert.Zero(t, launcher.calls("expert2"))
	require.NotEmpty(t, workPrompts)
	assert.Contains(t, workPrompts[0], humanFeedback)
}
