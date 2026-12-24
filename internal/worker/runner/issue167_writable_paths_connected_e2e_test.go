package runner_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	sofaserver "github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	registrypkg "github.com/lonegunmanb/sofa/nib/actor/registry"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	nibworkerctl "github.com/lonegunmanb/sofa/nib/worker"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

const issue167ConnectedToken = "issue-167-connected-operator-token"

// TestIssue167ConnectedOperatorToWorkerE2E connects the real operator HTTP surface to the real
// worker executor through the real TaskActor and nib decision lifecycle. Phase 1 is a read-only
// Work attempt that is rejected, requests writable scope, and produces a real pause checkpoint.
// The operator answers the same persisted card over the sofa REST API, the real nib decision
// store and TaskActor park/resume the task, and the real executor consumes the resumed assignment
// to mount the granted path :rw, write, checkpoint, and pass QC's scope check.
func TestIssue167ConnectedOperatorToWorkerE2E(t *testing.T) {
	t.Run("decision grant widens resumed mount", func(t *testing.T) {
		t.Parallel()
		h := newIssue167ConnectedHarness(t, "decision-grant")
		rec := h.postDecision([]string{"docs/guide.md"}, "Granted docs/** for this node.")
		issue167ConnectedJSON(t, rec, http.StatusOK)
		assigned := h.assertResumedTask(t, []string{"docs/guide.md"})
		h.runPhase2(t, assigned, "Granted docs/** for this node.")
	})

	t.Run("ad-hoc grant before ordinary answer survives resume", func(t *testing.T) {
		t.Parallel()
		h := newIssue167ConnectedHarness(t, "ad-hoc-before-answer")
		adHoc := issue167ConnectedRequest(t, h.http, http.MethodPost, h.nodePath()+"/writable-paths", issue167ConnectedToken, map[string]any{
			"paths":  []string{"docs/guide.md"},
			"reason": "Operator adds an ad-hoc scope while the worker waits",
		})
		adHocPayload := issue167ConnectedJSON(t, adHoc, http.StatusOK)
		issue167ConnectedAssertPaths(t, adHocPayload, "initial_writable_paths", []string{})
		issue167ConnectedAssertPaths(t, adHocPayload, "granted_writable_paths", []string{"docs/guide.md"})
		issue167ConnectedAssertPaths(t, adHocPayload, "effective_writable_paths", []string{"docs/guide.md"})

		// The ordinary answer adds no grant of its own. The cumulative active grant must still be
		// forwarded on the resumed task answer so the executor widens the mount.
		rec := h.postDecision(nil, "Scope was approved from the node panel.")
		issue167ConnectedJSON(t, rec, http.StatusOK)
		assigned := h.assertResumedTask(t, []string{"docs/guide.md"})
		h.runPhase2(t, assigned, "Scope was approved from the node panel.")
	})

	t.Run("invalid decision grant rejected then corrected retry succeeds", func(t *testing.T) {
		t.Parallel()
		h := newIssue167ConnectedHarness(t, "invalid-grant")
		rec := h.postDecision([]string{"/var/tmp/docs"}, "Grant docs.")
		issue167ConnectedJSON(t, rec, http.StatusBadRequest)

		stillWaiting, err := h.router.GetTask(t.Context(), &tasktypes.GetTaskReq{TaskID: h.taskID})
		require.NoError(t, err)
		require.Equal(t, model.TaskStatusWaitingHuman, stillWaiting.Status)
		assert.Equal(t, h.decisionID, stillWaiting.PendingDecisionID)
		assert.Empty(t, stillWaiting.DecisionAnswer)
		assert.Equal(t, uint64(1), stillWaiting.Attempt)

		corrected := h.postDecision([]string{"docs/guide.md"}, "Granted docs/** for this node.")
		issue167ConnectedJSON(t, corrected, http.StatusOK)
		assigned := h.assertResumedTask(t, []string{"docs/guide.md"})
		h.runPhase2(t, assigned, "Granted docs/** for this node.")
	})
}

type issue167ConnectedHarness struct {
	t                *testing.T
	runID            string
	nodeAddr         string
	taskID           string
	decisionID       string
	now              time.Time
	router           *issue167TaskRouter
	http             http.Handler
	rig              *sofaExecRig
	record           checkpoint.CheckpointRecord
	checkpointKey    string
	checkpointDigest string
}

func newIssue167ConnectedHarness(t *testing.T, name string) *issue167ConnectedHarness {
	t.Helper()
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	runID := "run-167-connected-" + name
	nodeAddr := "worker.docs-" + name
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: runID, SubID: nodeAddr}
	taskID := model.TaskID(owner, 1)

	router := &issue167TaskRouter{}
	actor := gentask.NewTaskActor(gentask.Options{
		Clock:                 clock,
		ReminderScheduler:     issue167NoopReminderScheduler{},
		SuppressNonDaprOutbox: true,
	})
	actor.SetID(taskID)
	actor.SetStateManager(actorrt.NewMemStateManager())
	router.actor = actor

	nibSrv, err := nibserver.New(nibserver.Config{
		PublicAddr:   "127.0.0.1:0",
		InternalAddr: "127.0.0.1:0",
		DevMode:      true,
		Tasks:        router,
		Decisions:    nibserver.NewMemoryDecisionStore(clock),
		Clock:        clock,
	})
	require.NoError(t, err)
	nibHTTP := httptest.NewServer(nibSrv.PublicHandler())
	t.Cleanup(nibHTTP.Close)
	client := nibclient.New(nibHTTP.URL, "")

	sm := actorrt.NewMemStateManager()
	record := map[string]any{
		"address": nodeAddr, "canonical_address": nodeAddr, "kind": "worker",
		"status": run.StatusWaitingHuman, "current_epoch": uint64(1), "generation": uint64(1),
		"initial_writable_paths": []string{}, "initial_writable_paths_resolved": true,
		"initial_writable_paths_restricted": true,
		"granted_writable_paths":            []string{}, "granted_writable_paths_epoch": uint64(1),
	}
	require.NoError(t, sm.Set(ctx, "run_actor_v1", map[string]any{
		"run_id": runID, "namespace": "default", "status": run.RunStatusRunning,
		"nodes": map[string]any{nodeAddr: record},
	}))
	require.NoError(t, sm.Save(ctx))
	runActor := run.NewRunActor(run.RunOptions{})
	runActor.SetID(runID)
	runActor.SetStateManager(sm)
	backend := &issue167ConnectedBackend{actor: runActor, runID: runID}
	sofaSrv, err := sofaserver.New(sofaserver.Config{
		APIToken:  issue167ConnectedToken,
		Backend:   backend,
		NibClient: client,
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, sofaSrv.Stop(context.Background())) })

	req := newSofaExecWorkerRequest(t, runID, nodeAddr)
	req.Worker.WritablePaths = []string{}
	req.Worker.QC = &workerspec.QCConfig{
		Criteria:    cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("files are valid")}),
		Harness:     baseHarnessRef("antigravity"),
		MaxQCRounds: 2,
	}
	phase1 := &scriptedSessionLauncher{}
	rig := newSofaExecRig(t, phase1)

	spec := model.TaskSpec{
		TaskID:     taskID,
		Owner:      owner,
		Generation: 1,
		Executor:   runner.SofaWorkerExecutorName,
	}
	payload := runner.NewSofaWorkerTaskPayload(nibworker.AssignedTask{
		TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: "lease-1", Spec: spec,
	}, req)
	raw, err := runner.EncodeSofaWorkerTaskPayload(payload)
	require.NoError(t, err)
	spec.Payload = raw
	submitResp, err := router.SubmitTask(ctx, &tasktypes.SubmitTaskReq{
		Spec: spec, IssuedAt: now, SubmitDeadline: now.Add(10 * time.Minute),
	})
	require.NoError(t, err)
	require.True(t, submitResp.Accepted, submitResp.Reason)

	_, err = router.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: taskID, Generation: 1, Attempt: 0, LeaseID: "lease-1", LeaseKey: "key-1",
	})
	require.NoError(t, err)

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
			rig.fakeGit.setStatusPaths(nil)

			accepted := issue167ToolOutput(t, cfg, "scope-request", session.ToolSofaRequestDecision, map[string]any{
				"question":                 "Allow temporary writes under docs?",
				"context":                  "The docs page must be updated before QC can inspect it.",
				"category":                 "architecture",
				"requested_writable_paths": []string{"docs/**", "private/**"},
			})
			assert.Contains(t, accepted, `"accepted":true`)
			return harnessruntime.TurnSummary{FinalContent: "waiting on the operator scope decision"}, nil
		}),
	}
	task1 := nibworker.AssignedTask{
		TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: "lease-1", Spec: spec,
	}
	outcome1, err := rig.executor.Execute(ctx, task1, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusWaitingHuman, outcome1.Status, outcome1.ErrorMessage)
	request := issue167ConnectedDecisionRequest(t, rig)
	requestedPaths := request.RequestedWritablePaths
	require.NotEmpty(t, requestedPaths)
	assert.Contains(t, requestedPaths, "docs/**")

	saved := rig.checkpoints.snapshot()
	require.Len(t, saved, 1, "waiting-human must persist one pause checkpoint")
	record2 := sofaExecDecodeRecord(t, saved[0].Data)
	require.Equal(t, checkpoint.StatusComplete, record2.Status)
	require.NotZero(t, record2.Seq)
	require.NotEmpty(t, saved[0].BlobKey)
	sofaExecSeedBranch(rig.fakeGit, record2.Branch, record2.FinalSHA)
	checkpointKey := saved[0].BlobKey
	digest := sha256.Sum256(saved[0].Data)
	checkpointDigest := hex.EncodeToString(digest[:])
	_, err = rig.artifacts.inner.Put(ctx, checkpointKey, strings.NewReader(string(saved[0].Data)), "")
	require.NoError(t, err)

	_, err = actor.Checkpoint(ctx, &tasktypes.CheckpointReq{
		TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		CheckpointSeq: record2.Seq, OutcomeDigest: checkpointDigest, BlobKey: checkpointKey, SavedAt: now,
	})
	require.NoError(t, err)

	outcomeRaw := issue167ConnectedOutcomePayload(t, rig)
	taskEvent, err := json.Marshal(tasktypes.TaskEvent{
		TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		RunID: runID, NodeAddr: nodeAddr, Epoch: 1,
		Type: "sofa.worker.outcome", Payload: outcomeRaw, CreatedAt: now,
	})
	require.NoError(t, err)
	require.NoError(t, sofaSrv.HandlePubSubEvent(ctx, tasktypes.TopicTaskLogs, taskEvent))

	waiting, err := router.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: taskID})
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusWaitingHuman, waiting.Status)
	require.NotEmpty(t, waiting.PendingDecisionID, "the real worker outcome route must create and persist the decision card")

	return &issue167ConnectedHarness{
		t: t, runID: runID, nodeAddr: nodeAddr, taskID: taskID, decisionID: waiting.PendingDecisionID,
		now:    now,
		router: router, http: sofaSrv.PublicHandler(), rig: rig,
		record: record2, checkpointKey: checkpointKey, checkpointDigest: checkpointDigest,
	}
}

func (h *issue167ConnectedHarness) nodePath() string {
	return "/api/v1/runs/" + url.PathEscape(h.runID) + "/nodes/" + url.PathEscape(h.nodeAddr)
}

func (h *issue167ConnectedHarness) postDecision(grantPaths []string, answerText string) *httptest.ResponseRecorder {
	h.t.Helper()
	body := map[string]any{"run_id": h.runID, "node_addr": h.nodeAddr, "answer_text": answerText}
	if grantPaths != nil {
		body["grant_writable_paths"] = grantPaths
	}
	return issue167ConnectedRequest(h.t, h.http, http.MethodPost,
		"/api/v1/decisions/"+url.PathEscape(h.decisionID)+"/respond", issue167ConnectedToken, body)
}

func (h *issue167ConnectedHarness) assertResumedTask(t *testing.T, wantGrants []string) nibworker.AssignedTask {
	t.Helper()
	ctx := t.Context()
	resumed, err := h.router.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: h.taskID})
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusQueued, resumed.Status)
	assert.Equal(t, uint64(2), resumed.Attempt)
	assert.Equal(t, uint64(1), resumed.ControlVersion)
	assert.Equal(t, h.record.Seq, resumed.CheckpointSeq)
	assert.Equal(t, h.checkpointKey, resumed.CheckpointBlobKey)
	assert.Equal(t, h.checkpointDigest, resumed.CheckpointDigest)
	var answer map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(resumed.DecisionAnswer, &answer))
	issue167ConnectedAssertPaths(t, answer, "granted_writable_paths", wantGrants)

	registry := &issue167CapturingRegistry{
		claimResp: &registrypkg.ClaimSlotResp{
			Granted: true, LeaseID: "lease-2", ProcessID: "proc-1", AppID: "app-1",
		},
	}
	workers := &issue167CapturingWorkerInvoker{}
	dispatcher := &nibserver.Dispatcher{
		Tasks:    h.router,
		Registry: registry,
		Workers:  workers,
		Clock:    func() time.Time { return h.now },
		Interval: 5 * time.Millisecond,
	}
	dispatcher.TrackTask(h.taskID, 1)
	require.NoError(t, dispatcher.Step(ctx))

	require.Len(t, workers.startReqs, 1, "the real dispatcher must issue exactly one resume start_task")
	startReq := workers.startReqs[0]
	assert.Equal(t, h.taskID, startReq.TaskID)
	assert.Equal(t, uint64(1), startReq.Generation)
	assert.Equal(t, uint64(2), startReq.Attempt)
	assert.Equal(t, "lease-2", startReq.LeaseID)
	assert.Equal(t, "proc-1", startReq.ProcessID)
	assert.Equal(t, h.record.Seq, startReq.CheckpointSeq)
	assert.Equal(t, h.checkpointKey, startReq.CheckpointBlobKey)
	assert.Equal(t, h.checkpointDigest, startReq.CheckpointDigest)
	var dispatchedAnswer map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(startReq.DecisionAnswer, &dispatchedAnswer))
	issue167ConnectedAssertPaths(t, dispatchedAnswer, "granted_writable_paths", wantGrants)
	require.Len(t, registry.claims, 1)
	assert.Equal(t, tasktypes.ActorType, registry.claims[0].OwnerActorType)
	assert.Equal(t, h.taskID, registry.claims[0].OwnerActorID)

	bound, err := h.router.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: h.taskID})
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusLaunching, bound.Status)
	require.Equal(t, uint64(2), bound.Attempt)
	require.Equal(t, "lease-2", bound.LeaseID)

	// Mirrors nib/worker/handlers.go assignedTaskFromReq, consuming the exact payload the real
	// dispatcher produced rather than reconstructing it from GetTask.
	return nibworker.AssignedTask{
		TaskID:            startReq.TaskID,
		Spec:              startReq.Spec,
		Generation:        startReq.Generation,
		Attempt:           startReq.Attempt,
		LeaseID:           startReq.LeaseID,
		LeaseKey:          startReq.LeaseKey,
		ProcessID:         startReq.ProcessID,
		AppID:             "app-1",
		CheckpointSeq:     startReq.CheckpointSeq,
		CheckpointDigest:  startReq.CheckpointDigest,
		CheckpointBlobKey: startReq.CheckpointBlobKey,
		DecisionAnswer:    append(json.RawMessage(nil), startReq.DecisionAnswer...),
	}
}

func (h *issue167ConnectedHarness) runPhase2(t *testing.T, assigned nibworker.AssignedTask, wantAnswerText string) {
	t.Helper()
	phase2 := &scriptedSessionLauncher{}
	h.rig.executor.SessionLauncher = phase2
	want := []string{"docs/guide.md"}
	phase2.openers = []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		issue167ConnectedWorkOpener(t, h.rig, want, wantAnswerText),
		issue167E2EQCWorkOpener(t, want),
	}
	outcome, err := h.rig.executor.Execute(t.Context(), assigned, h.rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status, outcome.ErrorMessage)
	assert.Equal(t, []string{"work", "qc"}, launchPhases(phase2))
	assertIssue167E2ECheckpointContinuity(t, h.rig, assigned, h.record)
}

func issue167ConnectedWorkOpener(
	t *testing.T, rig *sofaExecRig, want []string, wantAnswer string,
) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
	t.Helper()
	return sofaExecWorkOpener("connected-granted-work", func(_ runner.SessionLaunchRequest, prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		if !assert.NotEmpty(t, rig.sandbox.nodeContainers, "the expanded work mount must exist before Work starts") {
			return harnessruntime.TurnSummary{}, errors.New("missing Work container")
		}
		spec := rig.sandbox.nodeContainers[len(rig.sandbox.nodeContainers)-1]
		assert.Equal(t, want, spec.WritablePaths)
		assertIssue167E2EDocsMount(t, spec)
		assert.Contains(t, cfg.SystemPrompt, "  - `docs/guide.md`")
		assert.Contains(t, prompt, wantAnswer)
		assert.Contains(t, prompt, "Allow temporary writes under docs?")
		assert.Contains(t, prompt, "paused for human input", "the pause diary must survive the resume")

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

// issue167ConnectedBackend adapts the real RunActor to the sofa server Backend boundary for the
// connected test. It does not compute or persist writable-path grants itself.
type issue167ConnectedBackend struct {
	sofaserver.Backend
	actor *run.RunActor
	runID string
}

func (b *issue167ConnectedBackend) GetRunState(ctx context.Context, id string) (*run.GetRunStateResp, error) {
	if id != b.runID {
		return nil, run.ErrRunNotFound
	}
	return b.actor.GetRunState(ctx, &run.GetRunStateReq{})
}

func (b *issue167ConnectedBackend) GetSystemPauseStatus(context.Context) (*run.SystemPauseResp, error) {
	return &run.SystemPauseResp{}, nil
}

func (b *issue167ConnectedBackend) GetNodeState(context.Context, string, string) (*run.GetNodeStateResp, error) {
	return nil, run.ErrNodeNotFound
}

func (b *issue167ConnectedBackend) ListDecisions(context.Context, string, *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	return &run.ListDecisionsResp{}, nil
}

func (b *issue167ConnectedBackend) ListNodeTrapDecisions(ctx context.Context, id, addr string) (*run.ListDecisionsResp, error) {
	return b.ListDecisions(ctx, id, &run.ListDecisionsReq{NodeAddr: addr})
}

func (b *issue167ConnectedBackend) SubmitTrapDecision(context.Context, string, *run.SubmitTrapDecisionReq) (*run.SubmitTrapDecisionResp, error) {
	return &run.SubmitTrapDecisionResp{Accepted: true}, nil
}

func (b *issue167ConnectedBackend) GrantNodeWritablePaths(ctx context.Context, id string, req *run.GrantNodeWritablePathsReq) (*run.GrantNodeWritablePathsResp, error) {
	if id != b.runID {
		return nil, run.ErrRunNotFound
	}
	return b.actor.GrantNodeWritablePaths(ctx, req)
}

// issue167TaskRouter routes the nib server TaskClient boundary to one real generated TaskActor.
type issue167TaskRouter struct {
	actor *gentask.TaskActor
}

func (r *issue167TaskRouter) SubmitTask(ctx context.Context, req *tasktypes.SubmitTaskReq) (*tasktypes.SubmitTaskResp, error) {
	return r.actor.SubmitTask(ctx, req)
}

func (r *issue167TaskRouter) GetTask(ctx context.Context, req *tasktypes.GetTaskReq) (*tasktypes.GetTaskResp, error) {
	return r.actor.GetTask(ctx, req)
}

func (r *issue167TaskRouter) PauseTask(ctx context.Context, req *tasktypes.PauseTaskReq) (*tasktypes.PauseTaskResp, error) {
	return r.actor.PauseTask(ctx, req)
}

func (r *issue167TaskRouter) ResumeTask(ctx context.Context, req *tasktypes.ResumeTaskReq) (*tasktypes.ResumeTaskResp, error) {
	return r.actor.ResumeTask(ctx, req)
}

func (r *issue167TaskRouter) CancelTask(ctx context.Context, req *tasktypes.CancelTaskReq) (*tasktypes.CancelTaskResp, error) {
	return r.actor.CancelTask(ctx, req)
}

func (r *issue167TaskRouter) AckTaskTerminal(ctx context.Context, req *tasktypes.AckTaskTerminalReq) (*tasktypes.AckTaskTerminalResp, error) {
	return r.actor.AckTaskTerminal(ctx, req)
}

func (r *issue167TaskRouter) SubmitDecision(ctx context.Context, req *tasktypes.SubmitDecisionReq) (*tasktypes.SubmitDecisionResp, error) {
	return r.actor.SubmitDecision(ctx, req)
}

func (r *issue167TaskRouter) WaitHuman(ctx context.Context, req *tasktypes.WaitHumanReq) (*tasktypes.WaitHumanResp, error) {
	return r.actor.WaitHuman(ctx, req)
}

func (r *issue167TaskRouter) BindLease(ctx context.Context, req *tasktypes.BindLeaseReq) (*tasktypes.BindLeaseResp, error) {
	return r.actor.BindLease(ctx, req)
}

func (r *issue167TaskRouter) RecordPendingClaim(ctx context.Context, req *tasktypes.RecordPendingClaimReq) (*tasktypes.RecordPendingClaimResp, error) {
	return r.actor.RecordPendingClaim(ctx, req)
}

func (r *issue167TaskRouter) ClearPendingClaim(ctx context.Context, req *tasktypes.ClearPendingClaimReq) (*tasktypes.ClearPendingClaimResp, error) {
	return r.actor.ClearPendingClaim(ctx, req)
}

func (r *issue167TaskRouter) WorkerDead(ctx context.Context, taskID string, req *tasktypes.WorkerDeadReq) (*tasktypes.WorkerDeadResp, error) {
	return r.actor.OnWorkerDead(ctx, req)
}

type issue167CapturingRegistry struct {
	claimResp *registrypkg.ClaimSlotResp
	claims    []*registrypkg.ClaimSlotReq
}

func (r *issue167CapturingRegistry) ClaimSlot(_ context.Context, req *registrypkg.ClaimSlotReq) (*registrypkg.ClaimSlotResp, error) {
	r.claims = append(r.claims, req)
	resp := *r.claimResp
	return &resp, nil
}

func (r *issue167CapturingRegistry) ReleaseSlot(context.Context, *registrypkg.ReleaseSlotReq) (*registrypkg.ReleaseSlotResp, error) {
	return &registrypkg.ReleaseSlotResp{Released: true}, nil
}

func (r *issue167CapturingRegistry) ReportSuspect(context.Context, *registrypkg.ReportSuspectReq) (*registrypkg.ReportSuspectResp, error) {
	return &registrypkg.ReportSuspectResp{Status: registrypkg.StatusSuspect}, nil
}

func (r *issue167CapturingRegistry) ListProcesses(context.Context, *registrypkg.ListProcessesReq) (*registrypkg.ListProcessesResp, error) {
	return &registrypkg.ListProcessesResp{}, nil
}

func (r *issue167CapturingRegistry) UpdateTaints(_ context.Context, req *registrypkg.UpdateTaintsReq) (*registrypkg.UpdateTaintsResp, error) {
	return &registrypkg.UpdateTaintsResp{
		ProcessID: req.ProcessID, Taints: req.Taints, Tainted: len(req.Taints) > 0, Updated: true,
	}, nil
}

type issue167CapturingWorkerInvoker struct {
	startReqs []*nibworkerctl.StartTaskReq
}

func (w *issue167CapturingWorkerInvoker) StartTask(_ context.Context, _ string, req *nibworkerctl.StartTaskReq) (*nibworkerctl.StartTaskResp, error) {
	w.startReqs = append(w.startReqs, req)
	return &nibworkerctl.StartTaskResp{Accepted: true, ProcessID: req.ProcessID}, nil
}

func (w *issue167CapturingWorkerInvoker) PauseTask(_ context.Context, _ string, req *nibworkerctl.ControlTaskReq) (*nibworkerctl.ControlTaskResp, error) {
	return &nibworkerctl.ControlTaskResp{Accepted: true, Found: true, ProcessID: req.ProcessID}, nil
}

func (w *issue167CapturingWorkerInvoker) AbortTask(_ context.Context, _ string, req *nibworkerctl.ControlTaskReq) (*nibworkerctl.ControlTaskResp, error) {
	return &nibworkerctl.ControlTaskResp{Accepted: true, Found: true, ProcessID: req.ProcessID}, nil
}

func (w *issue167CapturingWorkerInvoker) EnqueueDecision(_ context.Context, _ string, _ *nibworkerctl.EnqueueDecisionReq) (*nibworkerctl.EnqueueDecisionResp, error) {
	return &nibworkerctl.EnqueueDecisionResp{Accepted: true, Found: true}, nil
}

type issue167NoopReminderScheduler struct{}

func (issue167NoopReminderScheduler) RegisterReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}

func (issue167NoopReminderScheduler) UnregisterReminder(context.Context, string, string, string) error {
	return nil
}

func issue167ConnectedOutcomePayload(t *testing.T, rig *sofaExecRig) []byte {
	t.Helper()
	var raw []byte
	for _, ev := range rig.events.snapshot() {
		if ev.Type == "sofa.worker.outcome" {
			raw = ev.Payload
		}
	}
	require.NotEmpty(t, raw, "the worker must emit a real sofa.worker.outcome event")
	return raw
}

func issue167ConnectedDecisionRequest(t *testing.T, rig *sofaExecRig) session.DecisionRequest {
	t.Helper()
	var out session.DecisionRequest
	for _, payload := range sofaExecEventPayloads(t, rig.events.snapshot(), "sofa.worker.outcome") {
		raw, ok := payload["decision_request"]
		if !ok || raw == nil {
			continue
		}
		encoded, err := json.Marshal(raw)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(encoded, &out))
	}
	require.NotEmpty(t, out.Question, "the worker must emit its real decision request")
	return out
}

func issue167ConnectedRequest(t *testing.T, h http.Handler, method, endpoint, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw := ""
	if body != nil {
		encoded, err := json.Marshal(body)
		require.NoError(t, err)
		raw = string(encoded)
	}
	request := httptest.NewRequestWithContext(t.Context(), method, endpoint, strings.NewReader(raw))
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, request)
	return rec
}

func issue167ConnectedJSON(t *testing.T, rec *httptest.ResponseRecorder, status int) map[string]json.RawMessage {
	t.Helper()
	require.Equal(t, status, rec.Code, rec.Body.String())
	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
	return payload
}

func issue167ConnectedAssertPaths(t *testing.T, payload map[string]json.RawMessage, key string, paths []string) {
	t.Helper()
	require.Contains(t, payload, key)
	want, err := json.Marshal(paths)
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(payload[key]), key)
}
