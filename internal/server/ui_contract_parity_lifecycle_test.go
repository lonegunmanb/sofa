package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestUIContractParity_RESTLifecycleAndBrowserHandshake(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)
	conn := uiDialBrowserWS(t, h, uiParityToken, "topics=sofa.run.events,sofa-events")
	uiWaitHubClients(t, h, 1)
	stream := uiStreamWS(t, conn)
	uiWaitNibBridgeReady(t, h, stream)

	uiEmitLifecycleEvent(t, h, 5, 1, "lease-1", "task_started", nil)
	uiWaitNodeStatusFrame(t, stream, run.StatusRunning, 5)
	uiAssertRunNodeSnapshot(t, h, run.StatusRunning, 5, "")

	uiSetLifecycleTask(t, h, 5, 1, "lease-1", model.TaskStatusRunning, "")
	waiting := uiOutcomePayload(model.TaskStatusWaitingHuman, "waiting_human", "needs approval", 5, 1)
	waiting["decision_request"] = map[string]any{
		"question": "Approve deployment?", "options": []string{"approve", "reject"},
		"category": "architecture", "tags": []string{"deploy"},
	}
	uiEmitLifecycleEvent(t, h, 5, 1, "lease-1", "sofa.worker.outcome", waiting)
	uiWaitNodeStatusFrame(t, stream, run.StatusWaitingHuman, 5)
	uiAssertRunNodeSnapshot(t, h, run.StatusWaitingHuman, 5, "")

	uiSetLifecycleTask(t, h, 5, 1, "lease-1", model.TaskStatusPaused, "")
	uiEmitLifecycleEvent(t, h, 5, 1, "lease-1", "sofa.worker.outcome",
		uiOutcomePayload(model.TaskStatusPaused, "paused", "manual pause", 5, 1))
	uiWaitNodeStatusFrame(t, stream, run.StatusPaused, 5)
	uiAssertRunNodeSnapshot(t, h, run.StatusPaused, 5, "")

	uiSetLifecycleTask(t, h, 5, 1, "lease-1", model.TaskStatusSucceeded, "")
	uiEmitLifecycleEvent(t, h, 5, 1, "lease-1", "sofa.worker.outcome",
		uiOutcomePayload(model.TaskStatusSucceeded, "succeeded", "", 5, 1))
	uiWaitNodeStatusFrame(t, stream, run.StatusSucceeded, 5)
	uiAssertRunNodeSnapshot(t, h, run.StatusSucceeded, 5, "")

	uiAssertSeparateFailedExecution(t, h, stream)
}

func uiAssertSeparateFailedExecution(t *testing.T, h *uiContractHarness, stream *uiWSFrameStream) {
	t.Helper()
	// New execution generation/attempt/lease; the RunActor summary deliberately lags as RUNNING.
	h.backend.setRunNode(6, 2, run.StatusRunning, run.RunStatus(run.StatusRunning), "")
	uiSetLifecycleTask(t, h, 6, 2, "lease-2", model.TaskStatusFailed, "")
	h.tasks.update(uiTaskID, 6, func(resp *task.GetTaskResp) {
		resp.Reason = "build failed: exit status 2"
	})
	uiEmitLifecycleEvent(t, h, 6, 2, "lease-2", "sofa.worker.outcome",
		uiOutcomePayload(model.TaskStatusFailed, "failed", "build failed: exit status 2", 6, 2))
	uiWaitNodeStatusFrame(t, stream, run.StatusFailed, 6)
	uiAssertRunNodeSnapshot(t, h, run.StatusFailed, 6, "build failed: exit status 2")
}

func uiEmitLifecycleEvent(t *testing.T, h *uiContractHarness, gen, attempt uint64, lease, eventType string, payload map[string]any) {
	t.Helper()
	require.NoError(t, h.nibSrv.EmitTaskEvent(context.Background(),
		uiTaskEvent(t, h, gen, attempt, lease, eventType, payload)))
}

func uiSetLifecycleTask(t *testing.T, h *uiContractHarness, gen, attempt uint64, lease string, status model.TaskStatus, decisionID string) {
	t.Helper()
	uiEnsureLifecycleTask(t, h, gen, attempt, lease, status, decisionID)
}

func uiEnsureLifecycleTask(t *testing.T, h *uiContractHarness, gen, attempt uint64, lease string, status model.TaskStatus, decisionID string) {
	t.Helper()
	h.tasks.setForTask(uiTaskID, task.GetTaskResp{
		Found: true, Status: status, Generation: gen, Attempt: attempt,
		LeaseID: lease, ProcessID: "proc-1", AppID: "app-1", ControlVersion: gen,
		PendingDecisionID: decisionID,
	})
}

func uiWaitNodeStatusFrame(t *testing.T, stream *uiWSFrameStream, status run.NodeStatus, epoch uint64) map[string]any {
	t.Helper()
	frame := stream.nextMatching(t, func(f map[string]any) bool {
		return f["topic"] == run.DefaultRunEventsTopic && f["type"] == "node_status"
	})
	payload := uiMapField(t, frame, "payload")
	require.Equal(t, string(status), payload["status"])
	require.EqualValues(t, epoch, payload["epoch"])
	require.Equal(t, uiRunID, payload["run_id"])
	require.Equal(t, uiNodeAddr, payload["node_addr"])
	return frame
}

func uiAssertRunNodeSnapshot(t *testing.T, h *uiContractHarness, status run.NodeStatus, epoch uint64, errText string) {
	t.Helper()
	code, raw := uiRequest(t, h, http.MethodGet, "/api/v1/runs/"+uiRunID, "", true)
	require.Equal(t, http.StatusOK, code, "run detail raw=%s", string(raw))
	runMap := uiJSONMap(t, raw)
	node := uiFindMap(uiSliceField(t, runMap, "nodes"), "address", uiNodeAddr)
	require.NotNil(t, node, "node snapshot missing from run detail; raw=%s", string(raw))
	require.Equal(t, string(status), node["status"])
	require.EqualValues(t, epoch, node["generation"])
	require.EqualValues(t, epoch, node["current_epoch"])
	if errText != "" {
		require.Equal(t, errText, node["error_message"])
	}

	code, raw = uiRequest(t, h, http.MethodGet, "/api/v1/runs/"+uiRunID+"/nodes/"+uiNodeAddr, "", true)
	require.Equal(t, http.StatusOK, code, "node detail raw=%s", string(raw))
	nodeMap := uiJSONMap(t, raw)
	require.Equal(t, string(status), nodeMap["status"])
	require.EqualValues(t, epoch, nodeMap["current_epoch"])
	if errText != "" {
		require.Equal(t, errText, nodeMap["last_error"])
	}
}

func TestUIContractParity_BrowserWSRejectsMissingAndWrongCredentials(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)
	cases := []struct {
		name  string
		token string
	}{
		{name: "missing", token: ""},
		{name: "wrong", token: "wrong-token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uiAssertBrowserWS401(t, h, tc.token)
		})
	}
}

func uiAssertBrowserWS401(t *testing.T, h *uiContractHarness, token string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	protocols := uiBrowserWSProtocols(token)
	if token == "" {
		protocols = []string{WebSocketSubprotocol, WebSocketBearerPrefix}
	}
	conn, resp, err := websocket.Dial(ctx, uiBrowserWSURL(h, ""), &websocket.DialOptions{Subprotocols: protocols})
	if conn != nil {
		_ = conn.CloseNow()
	}
	require.Error(t, err, "unauthenticated browser socket must be rejected")
	require.NotNil(t, resp, "expected HTTP rejection response")
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}
