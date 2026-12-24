package runner_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// TestIssue167WritablePathsE2E_ReadOnlyRequestDecisionThenGrantedResume walks the whole Issue
// #167 lifecycle through the real executor: a read-only Work session is rejected, asks for scope
// with requested_writable_paths, the operator answers with granted_writable_paths, and the resumed
// attempt recovers the pause checkpoint losslessly, mounts the granted path :rw, writes, and passes
// QC's scope check.
func TestIssue167WritablePathsE2E_ReadOnlyRequestDecisionThenGrantedResume(t *testing.T) {
	t.Parallel()
	req := newSofaExecWorkerRequest(t, "run-writable-e2e", "worker.writable-e2e")
	req.Worker.WritablePaths = []string{}
	req.Worker.QC = &workerspec.QCConfig{
		Criteria:    cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("files are valid")}),
		Harness:     baseHarnessRef("antigravity"),
		MaxQCRounds: 2,
	}

	// Phase 1: read-only Work session rejects the out-of-scope checkpoint, then requests a grant.
	phase1 := &scriptedSessionLauncher{}
	rig := newSofaExecRig(t, phase1)
	phase1.openers = []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		sofaExecWorkOpener("read-only-work", func(_ runner.SessionLaunchRequest, _ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
			assert.Contains(t, cfg.SystemPrompt, "Workspace writes are forbidden")
			rig.fakeGit.setStatusPaths([]git.ChangedPath{{Path: "docs/guide.md"}})
			rejected := issue167ToolOutput(t, cfg, "read-only-checkpoint", session.ToolSofaCheckpoint, session.DiaryInput{
				Completed: []string{"Attempted a docs edit while read-only"},
				NextSteps: []string{"Ask the operator for docs write access"},
			})
			assert.Contains(t, rejected, `"accepted":false`)
			assert.Contains(t, rejected, "docs/guide.md")
			assert.Len(t, rig.checkpoints.snapshot(), 0, "the read-only rejection must not persist a checkpoint")
			// The rejected write is discarded, so the workspace is clean when the agent asks for scope.
			rig.fakeGit.setStatusPaths(nil)

			accepted := issue167ToolOutput(t, cfg, "scope-request", session.ToolSofaRequestDecision, map[string]any{
				"question":                 "Allow temporary writes under docs?",
				"context":                  "The docs page must be updated before QC can inspect it.",
				"category":                 "architecture",
				"requested_writable_paths": []string{" ./docs// ", "docs/guide.md"},
			})
			assert.Contains(t, accepted, `"accepted":true`)
			return harnessruntime.TurnSummary{FinalContent: "waiting on the operator scope decision"}, nil
		}),
	}
	task1 := newSofaExecWorkerTask(t, req, "writable-e2e", 1, 1, "writable-e2e-lease-1")
	outcome1, err := rig.executor.Execute(t.Context(), task1, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusWaitingHuman, outcome1.Status, outcome1.ErrorMessage)

	var request map[string]any
	for _, event := range sofaExecEventPayloads(t, rig.events.snapshot(), "sofa.worker.outcome") {
		if raw, ok := event["decision_request"]; ok {
			request, _ = raw.(map[string]any)
		}
	}
	require.NotNil(t, request, "waiting-human outcome must carry the decision request")
	assert.Equal(t, "Allow temporary writes under docs?", request["question"])
	assert.Equal(t, []any{"docs/", "docs/guide.md"}, request["requested_writable_paths"])
	assert.NotContains(t, request, "granted_writable_paths", "the agent prefill must never self-grant")

	saved := rig.checkpoints.snapshot()
	require.Len(t, saved, 1, "waiting-human must persist one pause checkpoint")
	record := sofaExecDecodeRecord(t, saved[0].Data)
	require.Equal(t, checkpoint.StatusComplete, record.Status)
	require.NotZero(t, record.Seq)
	require.NotEmpty(t, saved[0].BlobKey)
	sofaExecSeedBranch(rig.fakeGit, record.Branch, record.FinalSHA)
	digest := sha256.Sum256(saved[0].Data)
	checkpointKey := saved[0].BlobKey
	_, err = rig.artifacts.inner.Put(t.Context(), checkpointKey, strings.NewReader(string(saved[0].Data)), "")
	require.NoError(t, err)

	// Phase 2: the operator grants docs/ through the decision answer, and the resumed attempt
	// mounts docs/ :rw, writes inside it, and passes QC's scope check.
	want := []string{"docs/guide.md"}
	phase2 := &scriptedSessionLauncher{}
	rig.executor.SessionLauncher = phase2
	phase2.openers = []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		issue167E2EWorkOpener(t, rig, want),
		issue167E2EQCWorkOpener(t, want),
	}
	task2 := newSofaExecWorkerTask(t, req, "writable-e2e", 1, 2, "writable-e2e-lease-2")
	task2.CheckpointSeq = record.Seq
	task2.CheckpointBlobKey = checkpointKey
	task2.CheckpointDigest = hex.EncodeToString(digest[:])
	task2.DecisionAnswer = json.RawMessage(`{"answer_text":"Granted docs/** for this node.","granted_writable_paths":["./docs//guide.md"]}`)
	outcome2, err := rig.executor.Execute(t.Context(), task2, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome2.Status, outcome2.ErrorMessage)
	assert.Equal(t, []string{"work", "qc"}, launchPhases(phase2))
	assertIssue167E2ECheckpointContinuity(t, rig, task2, record)
}

func issue167E2EWorkOpener(t *testing.T, rig *sofaExecRig, want []string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
	t.Helper()
	return sofaExecWorkOpener("granted-work", func(_ runner.SessionLaunchRequest, prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		if !assert.NotEmpty(t, rig.sandbox.nodeContainers, "the expanded work mount must exist before Work starts") {
			return harnessruntime.TurnSummary{}, errors.New("missing Work container")
		}
		spec := rig.sandbox.nodeContainers[len(rig.sandbox.nodeContainers)-1]
		assert.Equal(t, want, spec.WritablePaths)
		assertIssue167E2EDocsMount(t, spec)
		assert.Contains(t, cfg.SystemPrompt, "  - `docs/guide.md`")
		assert.Contains(t, prompt, "Granted docs/** for this node.")
		assert.Contains(t, prompt, "Allow temporary writes under docs?")
		assert.Contains(t, prompt, "paused for human input", "the pause diary must survive the resume")
		assert.Contains(t, prompt, "resume after human decision")

		// The write succeeds: the file exists in the widened mount and the checkpoint accepts it.
		require.NoError(t, os.MkdirAll(filepath.Join(spec.HostWorkspaceDir, "docs"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(spec.HostWorkspaceDir, "docs", "guide.md"), []byte("updated guide"), 0o600))
		rig.fakeGit.setStatusPaths([]git.ChangedPath{{Path: "docs/guide.md"}})
		accepted := issue167ToolOutput(t, cfg, "docs-checkpoint", session.ToolSofaCheckpoint, session.DiaryInput{
			Completed: []string{"Updated the docs guide"},
			NextSteps: []string{"Have QC inspect the docs change"},
		})
		if !assert.Contains(t, accepted, `"accepted":true`) {
			return harnessruntime.TurnSummary{}, errors.New("Work could not checkpoint the granted write")
		}
		if err := finishIssue167Work(t, cfg); err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		return harnessruntime.TurnSummary{FinalContent: "docs updated"}, nil
	})
}

func assertIssue167E2EDocsMount(t *testing.T, spec sandboxruntime.NodeContainerSpec) {
	t.Helper()
	layout, err := sandboxruntime.NodeContainerLayout(spec)
	if !assert.NoError(t, err) {
		return
	}
	args, err := sandboxruntime.BuildRunArgs(layout)
	if !assert.NoError(t, err) {
		return
	}
	var workspaceVolumes []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "-v" && args[i] != "--volume" {
			continue
		}
		volume := args[i+1]
		_, target, ok := strings.Cut(volume, ":/workspace")
		if ok && (target == "" || strings.HasPrefix(target, ":") || strings.HasPrefix(target, "/")) {
			workspaceVolumes = append(workspaceVolumes, volume)
		}
	}
	assert.ElementsMatch(t, []string{
		spec.HostWorkspaceDir + ":/workspace:ro",
		filepath.Join(spec.HostWorkspaceDir, ".git") + ":/workspace/.git:ro",
		filepath.Join(spec.HostWorkspaceDir, "docs") + ":/workspace/docs:rw",
	}, workspaceVolumes)
}

func issue167E2EQCWorkOpener(t *testing.T, want []string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
	t.Helper()
	return sofaExecWorkOpener("granted-qc", func(_ runner.SessionLaunchRequest, _ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		assert.Contains(t, cfg.SystemPrompt, "Read-Only Audit Environment")
		for _, p := range want {
			assert.Contains(t, cfg.SystemPrompt, "  - `"+p+"`")
		}
		inScope := session.QCIssueInput{
			Criterion: "quality", Code: "docs_stale_sentence", Severity: session.QCSeverityNit,
			Message: "The docs guide still contains a stale sentence", Path: "/workspace/docs/guide.md:3",
			RealisticTrigger: "A reader follows the guide to the removed endpoint.",
			ReproSnippet:     "Open docs/guide.md and read line 3.",
			RepairHint:       "Remove the stale sentence. Regression test: assert the guide no longer mentions it.",
		}
		accepted := issue167ToolOutput(t, cfg, "docs-nit", session.ToolSofaQCOpenIssues, map[string]any{"issues": []session.QCIssueInput{inScope}})
		if !assert.Contains(t, accepted, `"accepted":true`) {
			return harnessruntime.TurnSummary{}, errors.New("QC rejected an in-scope issue")
		}
		outOfScope := inScope
		outOfScope.Code = "docs_private_sentence"
		outOfScope.Severity = session.QCSeverityBlocker
		outOfScope.Path = "/workspace/docs/secret.txt:1"
		denied := issue167ToolOutput(t, cfg, "private-nit", session.ToolSofaQCOpenIssues, map[string]any{"issues": []session.QCIssueInput{outOfScope}})
		assert.Contains(t, denied, `"accepted":false`)
		assert.Contains(t, denied, "writable_paths")
		verdict := issue167ToolOutput(t, cfg, "verdict", session.ToolSofaQCSubmitVerdict, map[string]string{"decision": "pass", "summary": "docs scope checked"})
		if !assert.Contains(t, verdict, `"accepted":true`) {
			return harnessruntime.TurnSummary{}, errors.New("QC verdict was rejected")
		}
		return harnessruntime.TurnSummary{}, nil
	})
}

func assertIssue167E2ECheckpointContinuity(t *testing.T, rig *sofaExecRig, task nibworker.AssignedTask, prior checkpoint.CheckpointRecord) {
	t.Helper()
	assert.Contains(t, rig.artifacts.getKeys, task.CheckpointBlobKey)
	assert.Equal(t, prior.FinalSHA, rig.fakeGit.branchTips[prior.Branch])
	raw, err := json.Marshal(prior)
	require.NoError(t, err)
	assert.JSONEq(t, string(raw), string(rig.artifacts.readBlob(t, task.CheckpointBlobKey)))
	found := false
	for _, item := range rig.checkpoints.snapshot() {
		record := sofaExecDecodeRecord(t, item.Data)
		if len(record.Diary.Completed) == 1 && record.Diary.Completed[0] == "Updated the docs guide" {
			found = true
			assert.True(t, strings.HasPrefix(item.BlobKey, "g1-a2/"))
			assert.Equal(t, prior.Seq+1, record.Seq)
			assert.Equal(t, prior.FinalSHA, record.InitialSHA)
			return
		}
	}
	assert.True(t, found, "the resumed checkpoint must preserve the prior checkpoint as its initial commit")
}

// TestIssue167WritablePathsE2E_InvalidDecisionGrantRejected proves an invalid granted_writable_paths
// answer fails closed before Work starts, so the node cannot silently widen scope.
func TestIssue167WritablePathsE2E_InvalidDecisionGrantRejected(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		answer string
	}{
		{name: "parent traversal", answer: `{"granted_writable_paths":["docs/","../outside"]}`},
		{name: "git control path", answer: `{"granted_writable_paths":[".git/**"]}`},
		{name: "sofa control path", answer: `{"granted_writable_paths":[".sofa/state"]}`},
		{name: "absolute path", answer: `{"granted_writable_paths":["/var/tmp/docs"]}`},
		{name: "blank path", answer: `{"granted_writable_paths":[" "]} `},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := newSofaExecWorkerRequest(t, "run-invalid-grant-e2e", "worker.invalid-grant")
			req.Worker.WritablePaths = []string{}
			launcher := &scriptedSessionLauncher{}
			rig := newSofaExecRig(t, launcher)
			task := newSofaExecWorkerTask(t, req, "invalid-grant-e2e", 1, 2, "invalid-grant-lease")
			task.DecisionAnswer = json.RawMessage(tc.answer)
			outcome, err := rig.executor.Execute(t.Context(), task, rig.runtime)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "writable_paths")
			assertIssue167NeverStarted(t, rig, launcher, outcome)
		})
	}
}
