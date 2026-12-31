package run_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/require"
)

const issue197PlanRepo = "https://github.com/example/sofa.git"

func TestIssue197_ScopedCheckpointSelectionAfterGatekeeperAdversarial(t *testing.T) {
	// Probe 1: actual Work checkpoints, QC failure and cold actor force-succeed.
	// Probe 2: a refreshed proof has a new blob key but the same diary ordinal.
	// Probe 3: read both digests from storage and observe the actual Git publication request.
	// Probe 4: denying sidecars cannot drop A or confer A's proof on B.
	// Probe 5: TaskWorker dispatch, real Git checkpoints and RunActor receipt adoption.
	for _, name := range []string{"QC ends after A", "unsaved B", "saved B"} {
		t.Run(name, func(t *testing.T) {
			f := newIssue197Workflow(t, "run-197-select", false)
			work := func(cfg harnessruntime.SessionConfig, workspace string, n int) error {
				content := fmt.Sprintf("change %d\n", n)
				if err := os.WriteFile(filepath.Join(workspace, "work.txt"), []byte(content), 0o600); err != nil {
					return err
				}
				if n == 1 || name == "saved B" {
					if err := issue197WorkCheckpoint(cfg); err != nil {
						return err
					}
				}
				return issue157InvokeTool(cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
			}
			qc := func(cfg harnessruntime.SessionConfig) error {
				if name == "QC ends after A" {
					return errors.New("QC provider failed after pass")
				}
				return issue197OpenBlocker(cfg)
			}
			launcher := &issue197Launcher{work: work, qc: qc}
			wk := f.worker(t, launcher, &issue197Gatekeeper{failSecond: true})
			end := issue157StartWorkerTask(t, f.srv, wk, f.spec, "proc-issue197")
			require.Equal(t, model.TaskStatusFailed, end.Terminal.Status)
			if name == "QC ends after A" {
				require.Contains(t, end.Terminal.ErrorMessage, "QC provider failed after pass")
			} else {
				require.Contains(t, end.Terminal.ErrorMessage, `Gatekeeper "test" failed`)
			}
			require.GreaterOrEqual(t, len(end.CheckpointHistory), 2)
			a, initial := issue197ReadMirror(t, f.h, end.CheckpointHistory[0].BlobKey, end.CheckpointHistory[0].OutcomeDigest)
			checked, checkedData := issue197ReadMirror(t, f.h, end.CheckpointHistory[1].BlobKey, end.CheckpointHistory[1].OutcomeDigest)
			require.Empty(t, runner.GatekeeperTreeFromMirror(initial, a))
			require.Equal(t, a.Seq, checked.Seq)
			require.Equal(t, a.FinalSHA, checked.FinalSHA)
			require.NotEmpty(t, runner.GatekeeperTreeFromMirror(checkedData, checked))
			issue197AdoptFailure(t, f.h, "adopt worker failure")
			f.reload(t)
			if name != "saved B" {
				require.Len(t, end.CheckpointHistory, 2)
				issue197AssertPromotion(t, f.h, a.FinalSHA, true)
				return
			}
			require.Len(t, end.CheckpointHistory, 3)
			b, unchecked := issue197ReadMirror(t, f.h, end.CheckpointBlobKey, end.CheckpointDigest)
			require.NotEqual(t, a.FinalSHA, b.FinalSHA)
			require.Empty(t, runner.GatekeeperTreeFromMirror(unchecked, b))
			issue197AssertPromotion(t, f.h, b.FinalSHA, false)
			issue197OverridePromotion(t, f.h, b.FinalSHA)
		})
	}
}

func issue197OverridePromotion(t *testing.T, h *runHarness, sha string) {
	t.Helper()
	before := len(issue158Anchors(h.gitAdapter))
	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: issue157RealNode, Reason: issue158Reason, ExpectedCheckpointSHA: sha, AllowUnverifiedGatekeeper: true,
	})
	require.NoError(t, err)
	require.True(t, resp.Succeeded, resp.ErrorMessage)
	require.False(t, resp.GatekeeperVerified)
	require.Equal(t, sha, resp.CommitSHA)
	require.Contains(t, issue158Anchors(h.gitAdapter)[before:], issue197PlanRepo+"\x00"+resp.WorkBranch+"\x00"+sha)
}

type issue197Workflow struct {
	h       *runHarness
	srv     *realNibTestServer
	spec    model.TaskSpec
	adapter *issue197LocalGit
}

func newIssue197Workflow(t *testing.T, id string, decision bool) issue197Workflow {
	t.Helper()
	remote := t.TempDir()
	issue197Git(t, remote, "", "init", "--bare")
	issue197Git(t, remote, "commit refs/heads/main\ncommitter Sofa Fixture <test@example.com> 1 +0000\ndata 4\nbase\nM 100644 inline work.txt\ndata 5\nbase\n\n", "fast-import", "--quiet")
	base := issue197Git(t, remote, "", "rev-parse", "refs/heads/main")
	srv := newRealNibTestServer(t)
	h := newRealNibRunHarness(t, id, srv)
	h.gitAdapter.setBranchSHA(issue197PlanRepo, "main", base)
	settings := `max_qc_rounds = 2
    max_gatekeeper_reworks = 0
    gatekeeper "test" {
      command = ["fixture-gatekeeper"]
      require_clean_worktree = false
    }`
	if decision {
		settings += "\n    max_qc_negotiation_rounds = 1"
	} else {
		settings += "\n    max_qc_negotiation_rounds = 0"
	}
	startRealNibPlan(t, h, strings.Replace(issue157RealHostPlan, "max_qc_rounds = 4", settings, 1))
	return issue197Workflow{h: h, srv: srv, spec: issue157WaitSubmittedSpec(t, srv, issue157RealNode, 1),
		adapter: &issue197LocalGit{CLIAdapter: git.NewCLIAdapter(git.CLIAdapterOptions{}), remote: remote}}
}

func issue197Git(t *testing.T, dir, input string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

type issue197LocalGit struct {
	*git.CLIAdapter
	remote string
}

func (g *issue197LocalGit) PrepareWorkspace(ctx context.Context, _, branch, sha, dir string, auth git.AuthConfig) error {
	return g.CLIAdapter.PrepareWorkspace(ctx, g.remote, branch, sha, dir, auth)
}

func (g *issue197LocalGit) CommitAllAndPush(ctx context.Context, dir, _, branch, msg string, auth git.AuthConfig) (string, bool, error) {
	return g.CLIAdapter.CommitAllAndPush(ctx, dir, g.remote, branch, msg, auth)
}

func (g *issue197LocalGit) BranchContainsSHA(ctx context.Context, _, branch, sha string, auth git.AuthConfig) (string, bool, error) {
	return g.CLIAdapter.BranchContainsSHA(ctx, g.remote, branch, sha, auth)
}

func (g *issue197LocalGit) ResolveBranchSHA(ctx context.Context, _, branch string, auth git.AuthConfig) (string, error) {
	return g.CLIAdapter.ResolveBranchSHA(ctx, g.remote, branch, auth)
}

func (f issue197Workflow) worker(t *testing.T, launcher runner.SessionLauncher, engine sandboxruntime.Engine) *worker.TaskWorker {
	t.Helper()
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register(f.spec.Executor, &runner.SofaWorkerExecutor{
		GitAdapter: f.adapter, SandboxEngine: engine, SessionLauncher: launcher,
	}))
	return issue197TaskWorker(t, f.h, builtin, &issue197WorkflowTaskClient{recordingWorkerTaskClient{store: f.srv.store}})
}

func (f issue197Workflow) reload(t *testing.T) {
	t.Helper()
	h := f.h
	fresh := run.NewRunActor(run.RunOptions{
		BlobStore: h.blobStore, BundleCacheRoot: t.TempDir(), NibClient: nibclient.New(f.srv.ts.URL, ""),
		MergeController: h.mergeCtrl, OperatorIndex: &operatorAdapter{op: h.opActor}, ConfigManager: h.cfgMgr,
		EventPublisher: h.events, ReminderScheduler: h.remSched, GitAdapter: h.gitAdapter,
		ProcessLister: h.procLister, ActionDispatcher: h.actionDisp, Clock: h.clock.Now,
		Hooks: sofahooks.SofaRunHooks{},
	})
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)
	h.runActor = fresh
}

type issue197Launcher struct {
	work      func(harnessruntime.SessionConfig, string, int) error
	qc        func(harnessruntime.SessionConfig) error
	negotiate func(harnessruntime.SessionConfig) error
	workCount atomic.Int32
}

func (l *issue197Launcher) Launch(_ context.Context, req runner.SessionLaunchRequest) (runner.SessionHandle, error) {
	var turn func(harnessruntime.SessionConfig) error
	switch req.Phase {
	case "work":
		n := int(l.workCount.Add(1))
		turn = func(cfg harnessruntime.SessionConfig) error { return l.work(cfg, req.MountLayout.HostWorkspaceDir, n) }
	case "qc":
		turn = l.qc
	case "work-negotiation":
		turn = l.negotiate
	}
	if turn == nil {
		return nil, fmt.Errorf("unexpected session %s", req.Phase)
	}
	opener := &issue157Opener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
		return &issue157Session{id: req.Phase, cfg: cfg, run: func(_ string, cfg harnessruntime.SessionConfig, _ int) (harnessruntime.TurnSummary, error) {
			return harnessruntime.TurnSummary{FinalContent: "done"}, turn(cfg)
		}}, nil
	}}
	return &issue157SessionHandle{phase: req.Phase, cid: req.Phase + "-ctr", opener: opener}, nil
}

type issue197Gatekeeper struct {
	issue157SandboxEngine
	calls        atomic.Int32
	failSecond   bool
	expectedFile string
}

func (g *issue197Gatekeeper) RunCommands(_ context.Context, batch sandboxruntime.CommandBatchSpec) (*sandboxruntime.CommandFailure, error) {
	if g.expectedFile != "" {
		data, err := os.ReadFile(filepath.Join(batch.HostWorkspaceDir, "work.txt"))
		if err != nil {
			return nil, fmt.Errorf("read gatekeeper worktree: %w", err)
		}
		if string(data) != g.expectedFile || batch.Commands[0].RequireCleanWorktree {
			return nil, fmt.Errorf("gatekeeper did not receive the allowed dirty tree: %q", data)
		}
	}
	if g.calls.Add(1) == 2 && g.failSecond {
		return &sandboxruntime.CommandFailure{CommandName: "test", ExitCode: 1, Message: "fixture rejected B"}, nil
	}
	return nil, nil
}

func issue197WorkCheckpoint(cfg harnessruntime.SessionConfig) error {
	return issue157InvokeTool(cfg, session.ToolSofaCheckpoint, map[string]any{"completed": []string{"saved work"}, "next_steps": []string{"continue"}})
}

func issue197OpenBlocker(cfg harnessruntime.SessionConfig) error {
	if err := issue157InvokeTool(cfg, session.ToolSofaQCOpenIssues, map[string]any{"issues": []map[string]any{{
		"criterion": "correctness", "code": "not_repaired", "message": "blocker remains", "severity": "blocker",
		"realistic_trigger": "the supported call executes the fixture", "repair_hint": "repair the fixture caller", "repro_snippet": "callFixture()",
	}}}); err != nil {
		return err
	}
	return issue157InvokeTool(cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "revise", "summary": "kept blocker"})
}

type issue197WorkflowTaskClient struct{ recordingWorkerTaskClient }

func (c *issue197WorkflowTaskClient) WaitForHuman(ctx context.Context, req *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	res, err := c.store.WaitHuman(ctx, &task.WaitHumanReq{TaskID: req.TaskID, Generation: req.Generation, DecisionID: "issue197-decision"})
	if err != nil {
		return nil, err
	}
	return &task.WaitForHumanResp{Accepted: res.Accepted, Reason: res.Reason}, nil
}

func TestIssue197_DirtyDecisionCheckpointSurvivesColdResume(t *testing.T) {
	t.Run("same checked SHA", func(t *testing.T) { issue197DirtyDecisionResume(t, false) })
	t.Run("changed unchecked SHA", func(t *testing.T) { issue197DirtyDecisionResume(t, true) })
}

func issue197DirtyDecisionResume(t *testing.T, edit bool) {
	t.Helper()
	f := newIssue197Workflow(t, "run-197-dirty", true)
	const content = "dirty but tested\n"
	phase := &issue197Launcher{
		work: func(cfg harnessruntime.SessionConfig, dir string, _ int) error {
			if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte(content), 0o600); err != nil {
				return err
			}
			return issue157InvokeTool(cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "ready for gatekeeper"})
		},
		qc: issue197OpenBlocker,
		negotiate: func(cfg harnessruntime.SessionConfig) error {
			return issue157InvokeTool(cfg, session.ToolSofaRequestDecision, map[string]any{
				"question": "Should this commit be retained?", "context": "QC requires an operator decision before further edits.",
				"options": []string{"Retain", "Revise"},
			})
		},
	}
	gate := &issue197Gatekeeper{expectedFile: content}
	prior := f.startAndPark(t, f.worker(t, phase, gate))
	require.EqualValues(t, 1, gate.calls.Load())
	require.Len(t, prior.CheckpointHistory, 1, "the pause commits the tested worktree for the first time")
	a, pauseMirror := issue197ReadMirror(t, f.h, prior.CheckpointBlobKey, prior.CheckpointDigest)
	tree := runner.GatekeeperTreeFromMirror(pauseMirror, a)
	require.NotEmpty(t, tree)
	require.NotEqual(t, a.InitialSHA, a.FinalSHA)
	require.Equal(t, tree, issue197Git(t, f.adapter.remote, "", "rev-parse", a.FinalSHA+"^{tree}"))
	f.answerDecision(t)

	phase = &issue197Launcher{work: func(cfg harnessruntime.SessionConfig, dir string, _ int) error {
		if edit {
			if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte("untested B\n"), 0o600); err != nil {
				return err
			}
		}
		if err := issue197WorkCheckpoint(cfg); err != nil {
			return err
		}
		return errors.New("resume Work provider failed before gatekeeper")
	}}
	coldGate := &issue197Gatekeeper{}
	end := f.runResumed(t, f.worker(t, phase, coldGate))
	require.Equal(t, model.TaskStatusFailed, end.Terminal.Status)
	require.Contains(t, end.Terminal.ErrorMessage, "resume Work provider failed before gatekeeper")
	require.Zero(t, coldGate.calls.Load())
	require.EqualValues(t, 2, end.Attempt)
	resumed, data := issue197ReadMirror(t, f.h, end.CheckpointBlobKey, end.CheckpointDigest)
	if edit {
		require.NotEqual(t, a.FinalSHA, resumed.FinalSHA)
		require.Empty(t, runner.GatekeeperTreeFromMirror(data, resumed))
	} else {
		require.Equal(t, a.FinalSHA, resumed.FinalSHA)
		require.Equal(t, tree, runner.GatekeeperTreeFromMirror(data, resumed))
	}
	issue197AdoptFailure(t, f.h, "adopt resumed Work failure")
	f.reload(t)
	issue197AssertPromotion(t, f.h, resumed.FinalSHA, !edit)
}

func (f issue197Workflow) startAndPark(t *testing.T, wk *worker.TaskWorker) task.GetTaskResp {
	t.Helper()
	const leaseID, leaseKey = "dirty-decision-lease", "dirty-decision-key"
	bound, err := f.srv.store.BindLease(f.h.ctx, &task.BindLeaseReq{TaskID: f.spec.TaskID, Generation: 1, LeaseID: leaseID, LeaseKey: leaseKey})
	require.NoError(t, err)
	require.True(t, bound.Accepted, bound.Reason)
	req := worker.StartTaskReq{TaskID: f.spec.TaskID, Spec: f.spec, Generation: 1, Attempt: bound.Attempt,
		LeaseID: leaseID, LeaseKey: leaseKey, ProcessID: "proc-issue197"}
	issue197StartTask(t, wk, req)
	var snap task.GetTaskResp
	require.Eventually(t, func() bool {
		snap = f.srv.store.snapshot(f.spec.TaskID)
		return snap.Status == model.TaskStatusWaitingHuman || snap.Terminal != nil
	}, 3*time.Second, 5*time.Millisecond)
	require.Equal(t, model.TaskStatusWaitingHuman, snap.Status, "%+v", snap.Terminal)
	return snap
}

func (f issue197Workflow) answerDecision(t *testing.T) {
	t.Helper()
	store := f.srv.store
	store.mu.Lock()
	defer store.mu.Unlock()
	state := store.states[f.spec.TaskID]
	_, answered := taskdomain.SubmitDecision(&state, &task.SubmitDecisionReq{TaskID: f.spec.TaskID, Generation: 1,
		DecisionID: "issue197-decision", Answer: json.RawMessage(`"Retain"`)}, store.now())
	require.True(t, answered.Accepted, answered.Reason)
	_, resumed := taskdomain.Resume(&state, &task.ResumeTaskReq{TaskID: f.spec.TaskID, Generation: 1, ControlVersion: 1,
		DecisionID: "issue197-decision"}, store.now())
	require.True(t, resumed.Accepted, resumed.Reason)
	store.states[f.spec.TaskID] = state
}

func (f issue197Workflow) runResumed(t *testing.T, wk *worker.TaskWorker) task.GetTaskResp {
	t.Helper()
	before := f.srv.store.snapshot(f.spec.TaskID)
	const leaseID, leaseKey = "resume-decision-lease", "resume-decision-key"
	bound, err := f.srv.store.BindLease(f.h.ctx, &task.BindLeaseReq{TaskID: f.spec.TaskID, Generation: 1, LeaseID: leaseID, LeaseKey: leaseKey})
	require.NoError(t, err)
	require.True(t, bound.Accepted, bound.Reason)
	issue197StartTask(t, wk, worker.StartTaskReq{TaskID: f.spec.TaskID, Spec: f.spec, Generation: 1, Attempt: bound.Attempt,
		LeaseID: leaseID, LeaseKey: leaseKey, ProcessID: "proc-issue197", CheckpointSeq: before.CheckpointSeq,
		CheckpointDigest: before.CheckpointDigest, CheckpointBlobKey: before.CheckpointBlobKey, DecisionAnswer: before.DecisionAnswer})
	var snap task.GetTaskResp
	require.Eventually(t, func() bool {
		snap = f.srv.store.snapshot(f.spec.TaskID)
		return snap.Terminal != nil
	}, 3*time.Second, 5*time.Millisecond)
	return snap
}

func issue197StartTask(t *testing.T, wk *worker.TaskWorker, req worker.StartTaskReq) {
	t.Helper()
	body, err := json.Marshal(req)
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	wk.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var ack worker.StartTaskResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ack))
	require.True(t, ack.Accepted, ack.Reason)
}

func TestIssue197_FirstPassOnAssignedCheckpointIsDurable(t *testing.T) {
	f := newIssue197Workflow(t, "run-197-first-pass-resume", false)
	first := &issue197Launcher{work: func(cfg harnessruntime.SessionConfig, _ string, _ int) error {
		return issue157InvokeTool(cfg, session.ToolSofaRequestDecision, map[string]any{
			"question": "Should work continue?", "context": "Park before the first gatekeeper run.", "options": []string{"Retain", "Revise"},
		})
	}}
	firstGate := &issue197Gatekeeper{}
	prior := f.startAndPark(t, f.worker(t, first, firstGate))
	require.Zero(t, firstGate.calls.Load())
	a, data := issue197ReadMirror(t, f.h, prior.CheckpointBlobKey, prior.CheckpointDigest)
	require.Empty(t, runner.GatekeeperTreeFromMirror(data, a))
	f.answerDecision(t)
	second := &issue197Launcher{work: func(cfg harnessruntime.SessionConfig, _ string, _ int) error {
		if err := issue157InvokeTool(cfg, session.ToolSofaPostMessage, map[string]any{"message": "I will keep the checkpoint"}); err != nil {
			return err
		}
		return issue157InvokeTool(cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "no edits"})
	}, qc: func(harnessruntime.SessionConfig) error { return errors.New("QC stopped after first pass") }}
	end := f.runResumed(t, f.worker(t, second, &issue197Gatekeeper{}))
	require.Contains(t, end.Terminal.ErrorMessage, "QC stopped after first pass")
	require.NotEqual(t, prior.CheckpointBlobKey, end.CheckpointBlobKey)
	checked, data := issue197ReadMirror(t, f.h, end.CheckpointBlobKey, end.CheckpointDigest)
	require.Equal(t, a.Seq, checked.Seq)
	require.Equal(t, a.FinalSHA, checked.FinalSHA)
	require.NotEmpty(t, runner.GatekeeperTreeFromMirror(data, checked))
	issue197AdoptFailure(t, f.h, "adopt failed QC after first pass")
	f.reload(t)
	issue197AssertPromotion(t, f.h, a.FinalSHA, true)
}
