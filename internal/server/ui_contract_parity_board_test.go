package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	sofasession "github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

type uiPersistedBoard struct {
	Interjections         []sofasession.HumanInterjection `json:"interjections"`
	Conversation          []sofasession.ConversationEntry `json:"conversation"`
	NextTimelineSeq       uint64                          `json:"next_timeline_seq"`
	PendingUnrepliedCount int                             `json:"pending_unreplied_count"`
	InterjectionLog       []run.InterjectionRecord        `json:"interjection_log"`
}

type uiBoardExecutor struct {
	generation   uint64
	attempt      uint64
	started      chan struct{}
	roleRequests chan string
	deliveries   chan []sofasession.HumanInterjection
	errCh        chan error
}

func (e *uiBoardExecutor) Execute(ctx context.Context, _ nibexecutor.AssignedTask, rt nibexecutor.Runtime) (nibexecutor.Outcome, error) {
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 5})
	if err != nil {
		e.errCh <- err
		return nibexecutor.Outcome{Status: model.TaskStatusFailed}, err
	}
	close(e.started)
	for {
		select {
		case role := <-e.roleRequests:
			scoped := runner.NewAttemptScopedControlPlane(
				cp, uiRunID, uiNodeAddr, uiTaskID, e.generation, e.attempt, rt.Decisions(), rt.Checkpoints(), nil,
			)
			items, err := scoped.DrainInterjectionsForRole(ctx, role)
			if err != nil {
				e.errCh <- err
				return nibexecutor.Outcome{Status: model.TaskStatusFailed}, err
			}
			e.deliveries <- items
		case <-ctx.Done():
			return nibexecutor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
	}
}

func TestUIContractParity_BoardPersistenceDeliveryAndProjection(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)
	uiSeedCheckpointTimeline(t, h, 10)
	exec := uiStartBoardWorker(t, h)

	first := uiPostBoardMessage(t, h, map[string]any{
		"message": "please inspect artifacts", "wait_for_confirmation": true,
	})
	uiAssertBoardPostResp(t, first, "worker", true, 1, 5)
	firstID := uiStringField(t, first, "id")
	require.NotEmpty(t, firstID)
	delivered := uiDrainBoardRole(t, exec, sofasession.InterjectionTargetWorker)
	uiAssertSingleDelivery(t, delivered, firstID, "worker", "please inspect artifacts", true)
	require.Empty(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetWorker),
		"same role must not consume a message twice")

	_, board := uiReadPersistedBoard(t, h)
	uiAssertPersistedWorkerMessage(t, board, firstID, h.fixed)
	uiAssertBoardProjection(t, h, 1, firstID, 1)

	qc := uiPostBoardMessage(t, h, map[string]any{"message": "QC only note", "target": "qc"})
	uiAssertBoardPostResp(t, qc, "qc", false, 2, 5)
	qcID := uiStringField(t, qc, "id")
	require.NotEmpty(t, qcID)
	uiAssertSingleDelivery(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetQC),
		qcID, "qc", "QC only note", false)
	require.Empty(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetQC))

	both := uiPostBoardMessage(t, h, map[string]any{
		"message": "both sessions note", "target": "both", "wait_for_confirmation": true,
	})
	uiAssertBoardPostResp(t, both, "both", true, 3, 5)
	bothID := uiStringField(t, both, "id")
	require.NotEmpty(t, bothID)
	uiAssertSingleDelivery(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetWorker),
		bothID, "both", "both sessions note", true)
	require.Empty(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetWorker))
	uiAssertSingleDelivery(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetQC),
		bothID, "both", "both sessions note", true)
	require.Empty(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetQC))

	_, board = uiReadPersistedBoard(t, h)
	uiAssertPersistedTargets(t, board, firstID, h.fixed)
	uiAssertBoardProjection(t, h, 2, firstID, 3)
	uiAssertMessagesEndpoint(t, h, firstID, h.fixed)
}

type uiBoardWorkerSpec struct {
	generation uint64
	attempt    uint64
	leaseID    string
	leaseKey   string
	processID  string
	appID      string
}

func uiBoardWorkerAttempt1() uiBoardWorkerSpec {
	return uiBoardWorkerSpec{
		generation: 5, attempt: 1, leaseID: "lease-1", leaseKey: "claim-lease-1",
		processID: "proc-1", appID: "app-1",
	}
}

func uiStartBoardWorker(t *testing.T, h *uiContractHarness) *uiBoardExecutor {
	t.Helper()
	return uiStartBoardWorkerAttempt(t, h, uiBoardWorkerAttempt1())
}

func uiStartBoardWorkerAttempt(t *testing.T, h *uiContractHarness, spec uiBoardWorkerSpec) *uiBoardExecutor {
	t.Helper()
	h.registry.setSnapshot(&registry.ListProcessesResp{
		Processes: []registry.ProcessRecord{{
			ProcessID: spec.processID, AppID: spec.appID, Status: registry.StatusHealthy,
		}},
		Leases: []registry.SlotLease{{
			LeaseID: spec.leaseID, LeaseKey: spec.leaseKey, ProcessID: spec.processID,
			AppID: spec.appID, RunID: uiRunID, NodeAddr: uiNodeAddr,
		}},
	})
	exec := &uiBoardExecutor{
		generation:   spec.generation,
		attempt:      spec.attempt,
		started:      make(chan struct{}),
		roleRequests: make(chan string),
		deliveries:   make(chan []sofasession.HumanInterjection),
		errCh:        make(chan error, 1),
	}
	builtin := nibexecutor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("ui.board.exec", exec))
	workerOpts := nibworker.Options{
		ProcessID: spec.processID, AppID: spec.appID, Executors: builtin,
		Capacity: nibworker.Capacity{
			MaxConcurrency: 1, Arch: "amd64", TotalMilliCPU: 4000,
			AllocatableMilliCPU: 4000, TotalMemoryBytes: 8 << 30, AllocatableMemoryBytes: 8 << 30,
		},
		Registry: uiWorkerRegistry{}, Tasks: h.tasks, BlobStore: h.local,
		Clock: func() time.Time { return h.fixed },
	}
	runner.ApplySofaWorkerOptions(&workerOpts, nil)
	worker, err := nibworker.NewTaskWorker(workerOpts)
	require.NoError(t, err)
	h.workers.setHandler(worker.Handler())
	t.Cleanup(worker.Stop)
	payload, err := json.Marshal(map[string]any{"run_id": uiRunID, "node_addr": uiNodeAddr, "epoch": 5})
	require.NoError(t, err)
	body, err := json.Marshal(nibworker.StartTaskReq{
		TaskID: uiTaskID, Generation: spec.generation, Attempt: spec.attempt,
		LeaseID: spec.leaseID, LeaseKey: spec.leaseKey, ProcessID: spec.processID,
		Spec: model.TaskSpec{
			TaskID: uiTaskID, Executor: "ui.board.exec", Generation: spec.generation, Payload: payload,
		},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	worker.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "start_task body=%s", rec.Body.String())
	select {
	case <-exec.started:
	case err := <-exec.errCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("board worker executor did not start")
	}
	return exec
}

func uiDrainBoardRole(t *testing.T, exec *uiBoardExecutor, role string) []sofasession.HumanInterjection {
	t.Helper()
	select {
	case exec.roleRequests <- role:
	case <-time.After(5 * time.Second):
		t.Fatalf("board executor did not accept role drain %s", role)
	}
	select {
	case items := <-exec.deliveries:
		return items
	case err := <-exec.errCh:
		require.NoError(t, err)
		return nil
	case <-time.After(5 * time.Second):
		t.Fatalf("board executor did not drain role %s", role)
		return nil
	}
}

func uiAssertSingleDelivery(t *testing.T, delivered []sofasession.HumanInterjection, id, target, message string, wait bool) {
	t.Helper()
	require.Len(t, delivered, 1)
	require.Equal(t, id, delivered[0].ID)
	require.Equal(t, message, delivered[0].Message)
	require.Equal(t, target, delivered[0].Target)
	require.Equal(t, wait, delivered[0].WaitForConfirmation)
}

func uiPostBoardMessage(t *testing.T, h *uiContractHarness, payload map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	code, body := uiRequest(t, h, http.MethodPost,
		"/api/v1/runs/"+uiRunID+"/nodes/"+uiNodeAddr+"/messages", string(raw), true)
	require.Equal(t, http.StatusOK, code, "post board message raw=%s", body)
	return uiJSONMap(t, body)
}

func uiAssertBoardPostResp(t *testing.T, resp map[string]any, target string, wait bool, queued int, epoch uint64) {
	t.Helper()
	require.Equal(t, target, uiStringField(t, resp, "target"))
	require.Equal(t, wait, uiBoolField(t, resp, "wait_for_confirmation"))
	require.Equal(t, string(run.InterjectionStatusPending), uiStringField(t, resp, "status"))
	require.EqualValues(t, queued, resp["queued_count"])
	require.EqualValues(t, epoch, resp["epoch"])
	require.Equal(t, false, uiBoolField(t, resp, "auto_resumed"))
}

func uiReadPersistedBoard(t *testing.T, h *uiContractHarness) ([]byte, uiPersistedBoard) {
	t.Helper()
	raw, ok := h.local.raw(nibBoardBlobKey(uiRunID, uiNodeAddr))
	require.True(t, ok, "durable board blob missing from control-plane store")
	var board uiPersistedBoard
	require.NoError(t, json.Unmarshal(raw, &board))
	return raw, board
}

func uiAssertPersistedWorkerMessage(t *testing.T, board uiPersistedBoard, wantID string, fixed time.Time) {
	t.Helper()
	require.Len(t, board.Interjections, 1)
	item := board.Interjections[0]
	require.Equal(t, wantID, item.ID)
	require.Equal(t, "please inspect artifacts", item.Message)
	require.Equal(t, "worker", item.Target)
	require.True(t, item.WaitForConfirmation)
	require.Len(t, board.Conversation, 1)
	entry := board.Conversation[0]
	require.Equal(t, wantID, entry.ID)
	require.Equal(t, uint64(11), entry.TimelineSeq)
	require.Equal(t, uint64(5), entry.Epoch)
	require.Equal(t, sofasession.ConversationKindHumanMessage, entry.Kind)
	require.Equal(t, "please inspect artifacts", entry.Text)
	require.Equal(t, "worker", entry.Target)
	require.True(t, entry.WaitForConfirmation)
	require.True(t, entry.CreatedAt.Equal(fixed))
	require.Equal(t, uint64(11), board.NextTimelineSeq)
	require.Equal(t, 1, board.PendingUnrepliedCount)
	require.Len(t, board.InterjectionLog, 1)
	require.Equal(t, wantID, board.InterjectionLog[0].ID)
	require.Equal(t, run.InterjectionStatusPending, board.InterjectionLog[0].Status)
}

func uiAssertPersistedTargets(t *testing.T, board uiPersistedBoard, firstID string, fixed time.Time) {
	t.Helper()
	require.Len(t, board.Interjections, 3)
	require.Equal(t, []string{"worker", "qc", "both"}, []string{
		board.Interjections[0].Target, board.Interjections[1].Target, board.Interjections[2].Target,
	})
	require.Equal(t, firstID, board.Interjections[0].ID)
	require.Len(t, board.Conversation, 3)
	require.Equal(t, uint64(13), board.Conversation[2].TimelineSeq)
	require.Equal(t, sofasession.ConversationKindHumanMessage, board.Conversation[2].Kind)
	require.Equal(t, "both sessions note", board.Conversation[2].Text)
	require.True(t, board.Conversation[2].WaitForConfirmation)
	require.True(t, board.Conversation[2].CreatedAt.Equal(fixed))
	require.Equal(t, uint64(13), board.NextTimelineSeq)
	require.Equal(t, 2, board.PendingUnrepliedCount)
	require.Len(t, board.InterjectionLog, 3)
}

func uiAssertBoardProjection(t *testing.T, h *uiContractHarness, wantPending int, humanID string, wantMessages int) {
	t.Helper()
	code, raw := uiRequest(t, h, http.MethodGet,
		"/api/v1/runs/"+uiRunID+"/nodes/"+uiNodeAddr+"?projection=board", "", true)
	require.Equal(t, http.StatusOK, code, "board projection raw=%s", raw)
	detail := uiJSONMap(t, raw)
	require.EqualValues(t, wantPending, detail["pending_unreplied_human_count"])
	conversation := uiSliceField(t, detail, "conversation")
	require.Len(t, conversation, wantMessages+1)
	checkpoint := uiFindMap(conversation, "kind", "checkpoint")
	require.NotNil(t, checkpoint, "checkpoint entry missing: %s", detail["conversation"])
	require.Equal(t, "checkpoint-5-1", uiStringField(t, checkpoint, "id"))
	require.EqualValues(t, 10, checkpoint["timeline_seq"])
	require.EqualValues(t, 1, checkpoint["checkpoint_seq"])
	human := uiFindMap(conversation, "id", humanID)
	require.NotNil(t, human, "human message missing: %s", detail["conversation"])
	require.Equal(t, "human_message", uiStringField(t, human, "kind"))
	require.EqualValues(t, 11, human["timeline_seq"])
	require.Equal(t, humanID, uiSliceMap(t, uiSliceField(t, detail, "pending_interjections"), 0)["id"])
	require.Len(t, uiSliceField(t, detail, "interjection_log"), wantMessages)
	_, hasVerdicts := detail["qc_verdicts"]
	require.False(t, hasVerdicts, "board projection should not open QC log archive")
}

func uiAssertMessagesEndpoint(t *testing.T, h *uiContractHarness, humanID string, fixed time.Time) {
	t.Helper()
	code, raw := uiRequest(t, h, http.MethodGet,
		"/api/v1/runs/"+uiRunID+"/nodes/"+uiNodeAddr+"/messages", "", true)
	require.Equal(t, http.StatusOK, code, "messages raw=%s", raw)
	body := uiJSONMap(t, raw)
	conversation := uiSliceField(t, body, "conversation")
	require.Len(t, conversation, 3)
	for i, want := range []string{"worker", "qc", "both"} {
		entry := uiSliceMap(t, conversation, i)
		require.Equal(t, "human_message", uiStringField(t, entry, "kind"))
		require.Equal(t, want, uiStringField(t, entry, "target"))
		require.EqualValues(t, 11+i, entry["timeline_seq"])
	}
	first := uiSliceMap(t, conversation, 0)
	require.Equal(t, humanID, uiStringField(t, first, "id"))
	require.Equal(t, "please inspect artifacts", uiStringField(t, first, "text"))
	require.True(t, uiBoolField(t, first, "wait_for_confirmation"))
	created, err := time.Parse(time.RFC3339Nano, uiStringField(t, first, "created_at"))
	require.NoError(t, err)
	require.True(t, created.Equal(fixed))
	require.EqualValues(t, 2, body["pending_unreplied_human_count"])
}

func TestUIContractParity_BoardBrowserPostRecoversFromTransientDeliveryFailure(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)
	uiSeedCheckpointTimeline(t, h, 10)
	exec := uiStartBoardWorker(t, h)

	h.workers.setEnqueueFailure(1)
	payload := map[string]any{"message": "retry me", "wait_for_confirmation": true}
	first := uiPostBoardMessage(t, h, payload)
	uiAssertBoardPostResp(t, first, "worker", true, 1, 5)
	id := uiStringField(t, first, "id")
	require.NotEmpty(t, id)
	uiAssertSinglePersistedInterjection(t, h, id, "retry me", "worker")

	uiWaitBoardEnqueueAccepted(t, h, 1)
	uiAssertBoardEnqueueRecovered(t, h)
	uiAssertSingleDelivery(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetWorker),
		id, "worker", "retry me", true)
	require.Empty(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetWorker))
	uiAssertSinglePersistedInterjection(t, h, id, "retry me", "worker")
}

func TestUIContractParity_BoardBrowserPostRecoversAfterWorkerFailover(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)
	uiSeedCheckpointTimeline(t, h, 10)
	uiStartBoardWorker(t, h)

	replacementSpec := uiBoardWorkerSpec{
		generation: 5, attempt: 2, leaseID: "lease-2", leaseKey: "claim-lease-2",
		processID: "proc-2", appID: "app-2",
	}
	replacementCh := make(chan *uiBoardExecutor, 1)
	h.workers.setEnqueueFailure(1)
	h.workers.setEnqueueFailureHook(func() {
		h.tasks.update(uiTaskID, 5, func(resp *task.GetTaskResp) {
			resp.Status = model.TaskStatusRunning
			resp.Attempt = replacementSpec.attempt
			resp.LeaseID = replacementSpec.leaseID
			resp.LeaseKey = replacementSpec.leaseKey
			resp.ProcessID = replacementSpec.processID
			resp.AppID = replacementSpec.appID
			resp.Found = true
		})
		replacementCh <- uiStartBoardWorkerAttempt(t, h, replacementSpec)
	})

	payload := map[string]any{"message": "survive worker failover", "wait_for_confirmation": true}
	first := uiPostBoardMessage(t, h, payload)
	uiAssertBoardPostResp(t, first, "worker", true, 1, 5)
	id := uiStringField(t, first, "id")
	require.NotEmpty(t, id)
	uiAssertSinglePersistedInterjection(t, h, id, "survive worker failover", "worker")

	replacement := <-replacementCh
	uiWaitBoardEnqueueAccepted(t, h, 1)
	uiAssertBoardEnqueueRecovered(t, h)
	uiAssertSingleDelivery(t, uiDrainBoardRole(t, replacement, sofasession.InterjectionTargetWorker),
		id, "worker", "survive worker failover", true)
	require.Empty(t, uiDrainBoardRole(t, replacement, sofasession.InterjectionTargetWorker))
	uiAssertSinglePersistedInterjection(t, h, id, "survive worker failover", "worker")
}

func TestUIContractParity_BoardRetryTargetRefreshesAndFences(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)
	ctx := context.Background()

	h.tasks.update(uiTaskID, 5, func(resp *task.GetTaskResp) {
		resp.Attempt = 2
		resp.LeaseID = "lease-2"
		resp.ProcessID = "proc-2"
		resp.AppID = "app-2"
	})
	target, keep := h.srv.resolveNibBoardRetryTarget(ctx, uiTaskID, 5)
	require.False(t, keep)
	require.NotNil(t, target)
	require.Equal(t, uint64(5), target.Generation)
	require.Equal(t, uint64(2), target.Attempt)
	require.Equal(t, "lease-2", target.LeaseID)
	require.Equal(t, "proc-2", target.ProcessID)
	require.Equal(t, "app-2", target.AppID)

	h.tasks.update(uiTaskID, 5, func(resp *task.GetTaskResp) { resp.LeaseID = "" })
	target, keep = h.srv.resolveNibBoardRetryTarget(ctx, uiTaskID, 5)
	require.True(t, keep)
	require.Nil(t, target)

	h.tasks.update(uiTaskID, 5, func(resp *task.GetTaskResp) {
		resp.LeaseID = "lease-2"
		resp.Status = model.TaskStatusSucceeded
	})
	target, keep = h.srv.resolveNibBoardRetryTarget(ctx, uiTaskID, 5)
	require.False(t, keep)
	require.Nil(t, target)

	h.tasks.removeForTask(uiTaskID, 5)
	h.tasks.set(task.GetTaskResp{
		Found: true, Status: model.TaskStatusRunning, Generation: 6, Attempt: 1, LeaseID: "lease-9",
	})
	target, keep = h.srv.resolveNibBoardRetryTarget(ctx, uiTaskID, 5)
	require.False(t, keep)
	require.Nil(t, target)
}

func TestUIContractParity_BoardPostRetryAndIdempotentDelivery(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)
	uiSeedCheckpointTimeline(t, h, 10)
	exec := uiStartBoardWorker(t, h)

	h.workers.setEnqueueFailure(1)
	payload := map[string]any{"id": "msg-retry-1", "message": "retry me", "wait_for_confirmation": true}
	first := uiPostBoardMessage(t, h, payload)
	uiAssertBoardPostResp(t, first, "worker", true, 1, 5)
	require.Equal(t, "msg-retry-1", uiStringField(t, first, "id"))
	uiAssertSinglePersistedInterjection(t, h, "msg-retry-1", "retry me", "worker")

	uiWaitBoardEnqueueAccepted(t, h, 1)
	uiAssertBoardEnqueueRecovered(t, h)
	uiAssertSingleDelivery(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetWorker),
		"msg-retry-1", "worker", "retry me", true)
	require.Empty(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetWorker))

	replay := uiPostBoardMessage(t, h, payload)
	uiAssertBoardPostResp(t, replay, "worker", true, 1, 5)
	require.Empty(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetWorker),
		"same-ID replay after delivery must not deliver twice")
	require.Empty(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetQC))
	uiAssertSinglePersistedInterjection(t, h, "msg-retry-1", "retry me", "worker")
}

func uiWaitBoardEnqueueAccepted(t *testing.T, h *uiContractHarness, want int) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, _, accepted := h.workers.enqueueStats()
		return accepted == want
	}, 5*time.Second, 10*time.Millisecond, "board message did not reach the worker after recovery")
}

func uiAssertBoardEnqueueRecovered(t *testing.T, h *uiContractHarness) {
	t.Helper()
	attempts, failures, accepted := h.workers.enqueueStats()
	require.Equal(t, 1, failures, "the first delivery attempt must fail")
	require.Equal(t, 1, accepted, "recovery must deliver the original message exactly once")
	require.GreaterOrEqual(t, attempts, 2, "a server-side retry must follow the failed delivery")
}

func TestUIContractParity_BoardBothReplayIsPerRoleIdempotent(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)
	uiSeedCheckpointTimeline(t, h, 10)
	exec := uiStartBoardWorker(t, h)

	payload := map[string]any{
		"id": "msg-both-1", "message": "both retry", "target": "both", "wait_for_confirmation": true,
	}
	first := uiPostBoardMessage(t, h, payload)
	uiAssertBoardPostResp(t, first, "both", true, 1, 5)
	uiAssertSingleDelivery(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetWorker),
		"msg-both-1", "both", "both retry", true)
	require.Empty(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetWorker))

	replayBeforeQC := uiPostBoardMessage(t, h, payload)
	uiAssertBoardPostResp(t, replayBeforeQC, "both", true, 1, 5)
	require.Empty(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetWorker),
		"worker role must not receive the replayed message twice")
	uiAssertSingleDelivery(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetQC),
		"msg-both-1", "both", "both retry", true)
	require.Empty(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetQC))

	replayAfterBoth := uiPostBoardMessage(t, h, payload)
	uiAssertBoardPostResp(t, replayAfterBoth, "both", true, 1, 5)
	require.Empty(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetWorker))
	require.Empty(t, uiDrainBoardRole(t, exec, sofasession.InterjectionTargetQC))
	uiAssertSinglePersistedInterjection(t, h, "msg-both-1", "both retry", "both")
}

func uiAssertSinglePersistedInterjection(t *testing.T, h *uiContractHarness, id, message, target string) {
	t.Helper()
	_, board := uiReadPersistedBoard(t, h)
	require.Len(t, board.Interjections, 1)
	require.Equal(t, id, board.Interjections[0].ID)
	require.Equal(t, message, board.Interjections[0].Message)
	require.Equal(t, target, board.Interjections[0].Target)
	require.True(t, board.Interjections[0].WaitForConfirmation)
	require.Len(t, board.Conversation, 1)
	require.Equal(t, id, board.Conversation[0].ID)
	require.Equal(t, uint64(11), board.Conversation[0].TimelineSeq)
	require.Equal(t, uint64(11), board.NextTimelineSeq)
	require.Len(t, board.InterjectionLog, 1)
}
