package runner_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

const (
	issue167PriorDiary = "Finished the draft before requesting writable paths"
	issue167PriorIssue = "existing_review_note"
	issue167Checkpoint = "Saved both granted edits"
	issue167UserAnswer = "Scope approved by the operator"
)

func TestIssue167_ExecutorResumeScopeAcrossWorkAndQC(t *testing.T) {
	t.Parallel()
	t.Run("legacy static scope control", func(t *testing.T) {
		t.Parallel()
		checkIssue167ResumeScope(t, false)
	})
	t.Run("merge dispatched and decision grants on resume", func(t *testing.T) {
		t.Parallel()
		checkIssue167ResumeScope(t, true)
	})
}

func checkIssue167ResumeScope(t *testing.T, dynamic bool) {
	t.Helper()
	want := []string{"allowed/**", "docs/", "generated/report.txt"}
	req := newSofaExecWorkerRequest(t, "run-writable-scope", "worker.expansion")
	req.Worker.WritablePaths = want
	req.Worker.QC = &workerspec.QCConfig{
		Criteria: cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("files are valid")}),
		Harness:  baseHarnessRef("antigravity"), MaxQCRounds: 3,
		ReviseTriage: &workerspec.QCReviseTriageSpec{},
	}
	if dynamic {
		req.Worker.WritablePaths = []string{"allowed/**"}
		req.GrantedWritablePaths = []string{" ./docs/ "}
	}
	endpoint, triagePrompt := issue167TriageEndpoint(t)
	prov := req.ModelProviders["model_provider.openai"]
	prov.Endpoint = endpoint
	req.ModelProviders["model_provider.openai"] = prov

	launcher := &scriptedSessionLauncher{}
	rig := newSofaExecRig(t, launcher)
	launcher.openers = []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		issue167WorkOpener(t, rig, want), issue167QCOpener(t, want),
	}
	rig.fakeGit.onPrepare = func(dir string) {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "allowed"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "allowed", "draft.txt"), []byte("checkpoint draft"), 0o600))
	}
	task := newSofaExecWorkerTask(t, req, "scope-resume", 1, 2, "scope-resume-lease")
	task.DecisionAnswer = json.RawMessage(`"` + issue167UserAnswer + `"`)
	if dynamic {
		task.DecisionAnswer = json.RawMessage(`{"answer_text":"` + issue167UserAnswer + `","granted_writable_paths":["docs/","./generated//report.txt"]}`)
	}
	prior := seedIssue167Checkpoint(t, rig, req, &task)
	outcome, err := rig.executor.Execute(t.Context(), task, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status, outcome.ErrorMessage)
	assert.Equal(t, []string{"work", "qc"}, launchPhases(launcher))
	assertIssue167TriageScope(t, triagePrompt, want)
	assertIssue167CheckpointContinuity(t, rig, task, prior)
}

func seedIssue167Checkpoint(t *testing.T, rig *sofaExecRig, req runner.NodeExecutionRequest, task *nibworker.AssignedTask) checkpoint.CheckpointRecord {
	t.Helper()
	ledger, err := session.NewQCLedger(map[string]string{"quality": "files are valid"})
	require.NoError(t, err)
	ledger.SetCurrentRound(1)
	_, err = ledger.OpenIssues([]session.QCIssueInput{{
		Criterion: "quality", Code: issue167PriorIssue, Severity: session.QCSeverityNit, Message: "Keep the existing observation on the ledger",
	}})
	require.NoError(t, err)
	snapshot, err := ledger.Snapshot()
	require.NoError(t, err)
	prior := checkpoint.CheckpointRecord{
		Seq: 4, Epoch: req.Epoch, Branch: sofaExecScopedBranch(git.CheckpointBranchName(req.RunID, req.NodeAddr, req.Epoch), "g1-a1"),
		BaseSHA: shaBase, InitialSHA: shaBase, FinalSHA: shaCkpt1, Status: checkpoint.StatusComplete,
		Diary:            session.DiaryInput{Completed: []string{issue167PriorDiary}, NextSteps: []string{"Finish the granted edits"}},
		QCLedgerSnapshot: snapshot,
	}
	raw, err := json.Marshal(prior)
	require.NoError(t, err)
	digest := sha256.Sum256(raw)
	task.CheckpointSeq = prior.Seq
	task.CheckpointBlobKey = "g1-a1/runs/run-writable-scope/checkpoints/worker.expansion/seq-000004.json"
	task.CheckpointDigest = hex.EncodeToString(digest[:])
	sofaExecSeedBranch(rig.fakeGit, prior.Branch, prior.FinalSHA)
	_, err = rig.artifacts.inner.Put(t.Context(), task.CheckpointBlobKey, strings.NewReader(string(raw)), "")
	require.NoError(t, err)
	return prior
}

func issue167WorkOpener(t *testing.T, rig *sofaExecRig, want []string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
	t.Helper()
	return sofaExecWorkOpener("resumed-work", func(launch runner.SessionLaunchRequest, prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		if !assert.Len(t, rig.sandbox.nodeContainers, 1, "the expanded work mount must exist before Work starts") {
			return harnessruntime.TurnSummary{}, errors.New("missing Work container")
		}
		spec := rig.sandbox.nodeContainers[0]
		assert.Equal(t, want, spec.WritablePaths)
		assert.Equal(t, spec.HostWorkspaceDir, launch.MountLayout.HostWorkspaceDir)
		assertIssue167ExpandedMounts(t, spec)
		for _, p := range want {
			assert.Contains(t, cfg.SystemPrompt, "  - `"+p+"`")
		}
		assert.Contains(t, prompt, issue167PriorDiary)
		assert.Contains(t, prompt, issue167UserAnswer)
		body, err := os.ReadFile(filepath.Join(spec.HostWorkspaceDir, "allowed", "draft.txt"))
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		assert.Equal(t, "checkpoint draft", string(body))
		head, err := rig.fakeGit.HeadSHA(t.Context(), spec.HostWorkspaceDir)
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		assert.Equal(t, shaCkpt1, head, "mounting the new scope must keep the recovered commit")

		rig.fakeGit.setStatusPaths([]git.ChangedPath{{Path: "docs/guide.md"}, {Path: "generated/report.txt"}, {Path: "generated/private.txt"}})
		diary := session.DiaryInput{Completed: []string{issue167Checkpoint}, NextSteps: []string{"Have QC inspect the changes"}}
		denied := issue167ToolOutput(t, cfg, "denied-checkpoint", session.ToolSofaCheckpoint, diary)
		assert.Contains(t, denied, `"accepted":false`)
		assert.Contains(t, denied, "[generated/private.txt]", "a sibling in the same bind mount is still outside the logical allowlist")
		assert.Len(t, rig.checkpoints.snapshot(), 0, "the rejected handoff must not save a checkpoint")

		rig.fakeGit.setStatusPaths([]git.ChangedPath{{Path: "allowed/draft.txt"}, {Path: "docs/guide.md"}, {Path: "generated/report.txt"}})
		accepted := issue167ToolOutput(t, cfg, "accepted-checkpoint", session.ToolSofaCheckpoint, diary)
		if !assert.Contains(t, accepted, `"accepted":true`, "checkpoint precheck must use the same scope as the Work gate") {
			return harnessruntime.TurnSummary{}, errors.New("Work changes could not be checkpointed")
		}
		if err := finishIssue167Work(t, cfg); err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		return harnessruntime.TurnSummary{FinalContent: "Work done"}, nil
	})
}

func assertIssue167ExpandedMounts(t *testing.T, spec sandboxruntime.NodeContainerSpec) {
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
		filepath.Join(spec.HostWorkspaceDir, "allowed") + ":/workspace/allowed:rw",
		filepath.Join(spec.HostWorkspaceDir, "docs") + ":/workspace/docs:rw",
		filepath.Join(spec.HostWorkspaceDir, "generated") + ":/workspace/generated:rw",
	}, workspaceVolumes, "workspace volume flags for the node container launch")
}

func issue167QCOpener(t *testing.T, want []string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
	t.Helper()
	return sofaExecWorkOpener("resumed-qc", func(_ runner.SessionLaunchRequest, _ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		assert.Contains(t, cfg.SystemPrompt, "Read-Only Audit Environment")
		for _, p := range want {
			assert.Contains(t, cfg.SystemPrompt, "  - `"+p+"`")
		}
		listed := issue167ToolOutput(t, cfg, "issue-list", nibsession.ToolSofaQCListIssues, map[string]string{"status": "open"})
		assert.Contains(t, listed, issue167PriorIssue)
		assert.Contains(t, listed, "QC-001")

		finding := session.QCIssueInput{
			Criterion: "quality", Code: "wrong_report_total", Severity: session.QCSeverityBlocker,
			Message: "The generated report includes a subtotal twice", Path: "/workspace/generated/private.txt:7",
			RealisticTrigger: "A report with two entries labels the subtotal as a third entry.",
			ReproSnippet:     "Two entries of 1 produce a recorded total of 4 instead of 2.",
			RepairHint:       "Count each report entry once. Regression test: two entries of 1 produce a recorded total of 2.",
		}
		denied := issue167ToolOutput(t, cfg, "denied-blocker", session.ToolSofaQCOpenIssues, map[string]any{"issues": []session.QCIssueInput{finding}})
		assert.Contains(t, denied, `"accepted":false`)
		assert.Contains(t, denied, "writable_paths")
		finding.Path = "/workspace/generated/report.txt:7"
		accepted := issue167ToolOutput(t, cfg, "accepted-blocker", session.ToolSofaQCOpenIssues, map[string]any{"issues": []session.QCIssueInput{finding}})
		if !assert.Contains(t, accepted, `"accepted":true`) {
			return harnessruntime.TurnSummary{}, errors.New("QC rejected the granted blocker")
		}
		assert.Contains(t, accepted, "QC-002", "restore the ledger sequence; do not allocate an ID for the rejected blocker")
		verdict := issue167ToolOutput(t, cfg, "verdict", session.ToolSofaQCSubmitVerdict, map[string]string{"decision": "revise", "summary": "report scope checked"})
		if !assert.Contains(t, verdict, `"accepted":true`) {
			return harnessruntime.TurnSummary{}, errors.New("QC verdict was rejected")
		}
		return harnessruntime.TurnSummary{}, nil
	})
}

// Sessions run on a watchdog goroutine: report an error instead of calling FailNow there.
func issue167ToolOutput(t *testing.T, cfg harnessruntime.SessionConfig, id, name string, payload any) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	if !assert.NoError(t, err) || !assert.NotNil(t, cfg.ToolHandlers[name], "missing tool %s", name) {
		return ""
	}
	out, err := cfg.ToolHandlers[name](t.Context(), harnessruntime.ToolInvocation{ToolCallID: id, ToolName: name, ArgumentsJSON: raw})
	assert.NoError(t, err)
	assert.Empty(t, out.HandlerError)
	return out.TextResultForLLM
}

func finishIssue167Work(t *testing.T, cfg harnessruntime.SessionConfig) error {
	t.Helper()
	reply := issue167ToolOutput(t, cfg, "board-reply", session.ToolSofaPostMessage, map[string]string{"message": "Acknowledged the scope decision."})
	if !assert.Contains(t, reply, `"accepted":true`) {
		return errors.New("unable to acknowledge the scope decision")
	}
	completed := issue167ToolOutput(t, cfg, "complete", session.ToolSofaCompleteWork, map[string]string{"summary": "scope inspected"})
	if !assert.Contains(t, completed, `"accepted":true`) {
		return errors.New("unable to complete Work after checking scope")
	}
	return nil
}

func issue167TriageEndpoint(t *testing.T) (string, <-chan string) {
	t.Helper()
	messages := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Messages) == 0 {
			http.Error(w, "missing triage prompt", http.StatusBadRequest)
			return
		}
		select {
		case messages <- request.Messages[len(request.Messages)-1].Content:
		default:
			http.Error(w, "unexpected additional triage call", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{
			"content": `{"decisions":[{"issue_id":"QC-002","decision":"downgrade_to_nit","rationale":"The report fixture is illustrative."}]}`,
		}}}})
	}))
	t.Cleanup(server.Close)
	return server.URL, messages
}

func assertIssue167TriageScope(t *testing.T, messages <-chan string, want []string) {
	t.Helper()
	select {
	case prompt := <-messages:
		_, rest, found := strings.Cut(prompt, "<untrusted_writable_paths>")
		require.True(t, found)
		scope, _, found := strings.Cut(rest, "</untrusted_writable_paths>")
		require.True(t, found)
		for _, p := range want {
			assert.Contains(t, scope, "\n- "+p+"\n")
		}
		assert.NotContains(t, scope, "generated/private.txt")
		assert.Contains(t, prompt, `"writable_scope":"in_scope"`)
	default:
		t.Fatal("QC revise did not reach the triage provider")
	}
}

func assertIssue167CheckpointContinuity(t *testing.T, rig *sofaExecRig, task nibworker.AssignedTask, prior checkpoint.CheckpointRecord) {
	t.Helper()
	assert.Contains(t, rig.artifacts.getKeys, task.CheckpointBlobKey)
	assert.Equal(t, prior.FinalSHA, rig.fakeGit.branchTips[prior.Branch])
	raw, err := json.Marshal(prior)
	require.NoError(t, err)
	assert.JSONEq(t, string(raw), string(rig.artifacts.readBlob(t, task.CheckpointBlobKey)))
	saved := rig.checkpoints.snapshot()
	require.NotEmpty(t, saved)
	for _, item := range saved {
		record := sofaExecDecodeRecord(t, item.Data)
		assert.Greater(t, record.Seq, prior.Seq)
		assert.True(t, strings.HasPrefix(item.BlobKey, "g1-a2/"))
		if len(record.Diary.Completed) == 1 && record.Diary.Completed[0] == issue167Checkpoint {
			assert.Equal(t, prior.Seq+1, record.Seq)
			assert.Equal(t, prior.FinalSHA, record.InitialSHA)
			assert.Contains(t, string(record.QCLedgerSnapshot), issue167PriorIssue)
			return
		}
	}
	t.Fatal("no resumed checkpoint persisted the Work diary and prior QC ledger")
}

func TestIssue167_ExecutorGrantIngress_Adversarial(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		initial   []string
		payload   []string
		answer    string
		wantPaths []string
		wantErr   bool
		pending   bool
	}{
		{name: "omitted scope remains nil with legacy answer", answer: `"ordinary answer"`},
		{name: "explicit empty remains empty", initial: []string{}, answer: `{"answers":{"choice":"continue"}}`, wantPaths: []string{}},
		{name: "answer prefill is never a grant", initial: []string{}, answer: `{"requested_writable_paths":["docs/"]}`, wantPaths: []string{}},
		{name: "unrestricted with valid grants still nil", payload: []string{"docs/"}, answer: `{"granted_writable_paths":["src/"]}`},
		{name: "empty expands from payload only", initial: []string{}, payload: []string{"docs/"}, wantPaths: []string{"docs/"}, pending: true},
		{name: "empty expands from decision only", initial: []string{}, answer: `{"granted_writable_paths":["docs/"]}`, wantPaths: []string{"docs/"}, pending: true},
		{name: "empty grant lists retain explicit empty", initial: []string{}, answer: `{"granted_writable_paths":[]}`, wantPaths: []string{}},
		{name: "invalid payload rejects whole grant even with unrestricted initial", payload: []string{"docs/", "../outside"}, wantErr: true, pending: true},
		{name: "invalid answer rejects valid payload grant", initial: []string{}, payload: []string{"docs/"}, answer: `{"granted_writable_paths":["nested/.Sofa/state"]}`, wantErr: true, pending: true},
		{name: "invalid answer still rejected with unrestricted initial", answer: `{"granted_writable_paths":["/outside"]}`, wantErr: true, pending: true},
		{name: "wrong answer field type fails closed", initial: []string{}, answer: `{"granted_writable_paths":"docs/"}`, wantErr: true, pending: true},
		{name: "mixed answer types fail closed", initial: []string{}, answer: `{"granted_writable_paths":["docs/",7]}`, wantErr: true, pending: true},
		{name: "null grant field fails closed", initial: []string{}, answer: `{"granted_writable_paths":null}`, wantErr: true, pending: true},
		{
			name:      "thirty-two distinct grants across payload and decision succeed",
			initial:   []string{},
			payload:   issue167GrantPaths(31, "granted-"),
			answer:    issue167GrantAnswer([]string{"decision-only/file.txt"}),
			wantPaths: append(issue167GrantPaths(31, "granted-"), "decision-only/file.txt"),
			pending:   true,
		},
		{
			name:      "overlapping grants across payload and decision count once",
			initial:   []string{},
			payload:   issue167GrantPaths(32, "granted-"),
			answer:    issue167GrantAnswer([]string{"granted-00/file.txt"}),
			wantPaths: issue167GrantPaths(32, "granted-"),
			pending:   true,
		},
		{
			name:    "thirty-three distinct grants across payload and decision exceed node cap",
			initial: []string{},
			payload: issue167GrantPaths(32, "granted-"),
			answer:  issue167GrantAnswer([]string{"decision-only/file.txt"}),
			wantErr: true,
			pending: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := newSofaExecWorkerRequest(t, "run-scope-ingress", "worker.ingress")
			req.Worker.WritablePaths, req.GrantedWritablePaths = tc.initial, tc.payload
			checkIssue167GrantIngress(t, req, tc.answer, tc.wantPaths, tc.wantErr)
		})
	}
}

func issue167GrantPaths(count int, prefix string) []string {
	out := make([]string, count)
	for i := range out {
		out[i] = fmt.Sprintf("%s%02d/file.txt", prefix, i)
	}
	return out
}

func issue167GrantAnswer(paths []string) string {
	raw, _ := json.Marshal(map[string]any{"granted_writable_paths": paths})
	return string(raw)
}

func checkIssue167GrantIngress(t *testing.T, req runner.NodeExecutionRequest, answer string, wantPaths []string, wantErr bool) {
	t.Helper()
	launcher := sofaExecSingleWorkLauncher("scope-ingress", func(_ runner.SessionLaunchRequest, _ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		if wantErr {
			return harnessruntime.TurnSummary{}, errors.New("test observed Work start despite invalid grants")
		}
		switch {
		case wantPaths == nil:
			assert.Contains(t, cfg.SystemPrompt, "ordinary workspace files")
		case len(wantPaths) == 0:
			assert.Contains(t, cfg.SystemPrompt, "Workspace writes are forbidden")
		default:
			for _, path := range wantPaths {
				assert.Contains(t, cfg.SystemPrompt, "  - `"+path+"`")
			}
		}
		return harnessruntime.TurnSummary{}, finishIssue167Work(t, cfg)
	})
	rig := newSofaExecRig(t, launcher)
	task := newSofaExecWorkerTask(t, req, "scope-ingress", 1, 1, "scope-lease")
	task.DecisionAnswer = json.RawMessage(answer)
	outcome, err := rig.executor.Execute(t.Context(), task, rig.runtime)
	if wantErr {
		assertIssue167NeverStarted(t, rig, launcher, outcome)
		require.ErrorContains(t, err, "writable_paths")
		return
	}
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status, outcome.ErrorMessage)
	require.Len(t, rig.sandbox.nodeContainers, 1)
	assert.Equal(t, wantPaths, rig.sandbox.nodeContainers[0].WritablePaths)
}

func assertIssue167NeverStarted(t *testing.T, rig *sofaExecRig, launcher *scriptedSessionLauncher, outcome nibworker.Outcome) {
	t.Helper()
	assert.Equal(t, model.TaskStatusFailed, outcome.Status)
	assert.Empty(t, launcher.requests)
	assert.Empty(t, rig.sandbox.nodeContainers)
	assert.Empty(t, rig.checkpoints.snapshot())
	assert.Empty(t, rig.artifacts.putSnapshot())
	assert.Empty(t, rig.fakeGit.statusDirs)
	assert.Empty(t, rig.fakeGit.pushedCommits)
}

func TestIssue167_ExecutorGrantExpansionMountBudget(t *testing.T) {
	t.Parallel()
	for _, name := range []string{sandboxspec.NerdctlRuntime, sandboxspec.KataRuntime, "gvisor"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			req := newSofaExecWorkerRequest(t, "run-mount-budget", "worker.budget")
			sandbox := req.Sandboxes["sandbox.work"]
			sandbox.Runtime = name
			req.Sandboxes["sandbox.work"] = sandbox
			for i := 0; i < 30; i++ {
				req.GrantedWritablePaths = append(req.GrantedWritablePaths, fmt.Sprintf("generated-%02d/output.txt", i))
			}
			launcher := &scriptedSessionLauncher{}
			rig := newSofaExecRig(t, launcher)
			task := newSofaExecWorkerTask(t, req, "scope-budget", 1, 2, "scope-budget-lease")
			outcome, err := rig.executor.Execute(t.Context(), task, rig.runtime)
			assertIssue167NeverStarted(t, rig, launcher, outcome)
			require.ErrorContains(t, err, sandboxspec.ContainerdNerdctlMountsLabelKey)
			assert.Contains(t, err.Error(), name)
			assert.Contains(t, err.Error(), "4096")
			assert.Contains(t, err.Error(), "writable_paths")
			assert.Contains(t, err.Error(), `runtime = "docker"`)
		})
	}
}
