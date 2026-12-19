package runner_test

import (
	"context"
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

type e2eReviseTriageCompleter func(context.Context, runner.ReviseTriageRequest) (runner.ReviseTriageAssessment, error)

func (f e2eReviseTriageCompleter) Complete(ctx context.Context, req runner.ReviseTriageRequest) (runner.ReviseTriageAssessment, error) {
	return f(ctx, req)
}

func TestReviseTriagePhase_RunnerRunFullDowngradeSkipsReworkAndEmitsSinglePassSummary(t *testing.T) {
	t.Parallel()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	const repoURL = "https://github.com/acme/revise-triage.git"
	const nodeAddr = "worker.impl"
	gitLedger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       gitLedger,
		OwnerNode:    nodeAddr,
	})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1, shaCkpt2, shaCkpt3, shaRebase}
	launcher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workCompleteOpener(t, "work-sess-1"),
		qcOpenReviseOpener(t, "qc-sess-1", []session.QCIssueInput{
			{Code: "bug_one", Message: "first blocker"},
			{Code: "bug_two", Message: "second blocker"},
		}),
	}}
	var capturedIDs []string
	completer := e2eReviseTriageCompleter(func(_ context.Context, req runner.ReviseTriageRequest) (runner.ReviseTriageAssessment, error) {
		decisions := make([]runner.ReviseTriageDecision, 0, len(req.Input.Issues))
		for _, issue := range req.Input.Issues {
			capturedIDs = append(capturedIDs, issue.ID)
			decisions = append(decisions, runner.ReviseTriageDecision{
				IssueID:   issue.ID,
				Decision:  runner.ReviseTriageDecisionDowngradeToNit,
				Rationale: "style-only follow-up",
			})
		}
		return runner.ReviseTriageAssessment{Decisions: decisions}, nil
	})
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
		ReviseTriage:    completer,
	})
	require.NoError(t, err)

	var events []harnessruntime.Event
	out, runErr := r.Run(context.Background(), runner.NodeExecutionRequest{
		RunID:          "run-revise-triage-e2e",
		NodeAddr:       nodeAddr,
		Epoch:          1,
		RepoURL:        repoURL,
		BasedSource:    "main",
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: testProviders(),
		TempRoot:       filepath.Join(t.TempDir(), "tmp"),
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("work"),
			Harness:       baseHarnessRef("copilot"),
			ModelProvider: baseProviderRef("openai"),
			Model:         "gpt-5",
			SystemPrompt:  cty.StringVal("Implement the frozen blueprint."),
			Prompt:        cty.StringVal("Implement the feature."),
			QC: &workerspec.QCConfig{
				Criteria:               cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
				Harness:                baseHarnessRef("antigravity"),
				MaxQCRounds:            4,
				MaxQCNegotiationRounds: 2,
				ReviseTriage:           &workerspec.QCReviseTriageSpec{Enabled: true},
			},
		},
		OnEvent: func(ev harnessruntime.Event) { events = append(events, ev) },
	})
	require.NoError(t, runErr)
	assert.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)
	assert.Equal(t, []string{"work", "qc"}, launchPhases(launcher), "full downgrade must skip rework and duo review")
	require.Len(t, capturedIDs, 2)

	var summaries []runner.QCRoundVerdictSummary
	for _, ev := range events {
		if ev.Kind == harnessruntime.EventSessionWarning {
			assert.NotContains(t, ev.ErrorMessage, "revise triage")
		}
		if ev.Kind != runner.EventKindQCVerdictSummary {
			continue
		}
		summary, ok := runner.ParseQCRoundVerdictSummary(ev.Text)
		require.True(t, ok)
		summaries = append(summaries, summary)
	}
	require.Len(t, summaries, 1, "exactly one qc_verdict_summary per (epoch, round)")
	summary := summaries[0]
	assert.Equal(t, "pass", summary.Decision)
	assert.Equal(t, "revise", summary.OriginalDecision)
	assert.Equal(t, 2, summary.TriagedDowngrades)
	assert.ElementsMatch(t, capturedIDs, summary.TriageDowngradedIDs)
	assert.Equal(t, 0, summary.BlockerCount)
	assert.Equal(t, 2, summary.NitCount)

	snapshot, err := cp.LoadQCLedgerSnapshot(context.Background())
	require.NoError(t, err)
	var restored session.QCLedger
	require.NoError(t, restored.Restore(snapshot))
	assert.Empty(t, restored.OpenBlockerIssuesSnapshot())
	assert.Len(t, restored.OpenIssuesSnapshot(), 2)
}
