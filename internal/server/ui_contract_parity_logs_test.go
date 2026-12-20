package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
)

// uiWSFrameStream reads browser frames on one goroutine so tests can use real select barriers.
type uiWSFrameStream struct {
	raw chan []byte
}

func uiStreamWS(t *testing.T, conn *websocket.Conn) *uiWSFrameStream {
	t.Helper()
	s := &uiWSFrameStream{raw: make(chan []byte, 64)}
	go func() {
		defer close(s.raw)
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			select {
			case s.raw <- data:
			default:
			}
		}
	}()
	return s
}

func (s *uiWSFrameStream) nextMatching(t *testing.T, pred func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case data, ok := <-s.raw:
			require.True(t, ok, "websocket stream closed before expected frame")
			frame := uiJSONMap(t, data)
			if pred(frame) {
				return frame
			}
		case <-deadline.C:
			t.Fatal("expected websocket frame was not received")
		}
	}
}

func uiEmitTaskEventRecord(t *testing.T, h *uiContractHarness, event task.TaskEvent) task.TaskEvent {
	t.Helper()
	require.NoError(t, h.nibSrv.EmitTaskEvent(context.Background(), event))
	return event
}

// uiWaitNibBridgeReady emits distinct probe events until the production nib event bridge delivers
// one to the browser socket. A frame receipt is the readiness barrier for both live sockets.
func uiWaitNibBridgeReady(t *testing.T, h *uiContractHarness, stream *uiWSFrameStream) {
	t.Helper()
	for seq := 0; seq < 100; seq++ {
		payload := map[string]any{"kind": "bridge_probe", "text": "nib bridge ready", "probe_seq": seq}
		uiEmitTaskEventRecord(t, h, uiTaskEvent(t, h, 5, 1, "lease-1", "harness.assistant", payload))
		select {
		case data, ok := <-stream.raw:
			require.True(t, ok, "websocket stream closed during bridge readiness")
			frame := uiJSONMap(t, data)
			body, ok := frame["payload"].(map[string]any)
			if frame["topic"] == runner.EventsTopic && ok && body["kind"] == "bridge_probe" {
				return
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatal("nib task event bridge did not deliver a live frame")
}

func TestUIContractParity_NibLogEventsAndRetainedHistory(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)
	conn := uiDialBrowserWS(t, h, uiParityToken, "topics=sofa.run.events,sofa-events")
	uiWaitHubClients(t, h, 1)
	stream := uiStreamWS(t, conn)
	uiWaitNibBridgeReady(t, h, stream)

	toolPayload := uiToolLogPayload()
	toolEvent := uiEmitTaskEventRecord(t, h, uiTaskEvent(t, h, 5, 1, "lease-1", "harness.tool_call", toolPayload))
	verdictEvent := uiEmitTaskEventRecord(t, h,
		uiTaskEvent(t, h, 5, 1, "lease-1", "harness.assistant", uiVerdictPayload(t, 1, "revise", "qc")))

	assertLiveLogFrame(t, stream, toolEvent, toolPayload, 2, 5)
	assertLiveLogFrame(t, stream, verdictEvent, uiVerdictPayload(t, 1, "revise", "qc"), 1, 5)

	code, raw := uiRequest(t, h, http.MethodGet, "/api/v1/runs/"+uiRunID+"/nodes/"+uiNodeAddr+"/logs", "", true)
	require.Equal(t, http.StatusOK, code, "logs raw=%s", string(raw))
	lines := uiDecodeNDJSON(t, raw)
	assertToolLogLine(t, uiFindLogLine(t, lines, toolEvent.EventID), h)
	assertVerdictLogLine(t, uiFindLogLine(t, lines, verdictEvent.EventID))

	fresh := uiFreshControlPlane(t, h)
	retainedCode, retainedRaw := uiRequest(t, fresh, http.MethodGet,
		"/api/v1/runs/"+uiRunID+"/nodes/"+uiNodeAddr+"/logs", "", true)
	require.Equal(t, http.StatusOK, retainedCode, "retained logs raw=%s", string(retainedRaw))
	retainedLines := uiDecodeNDJSON(t, retainedRaw)
	assertToolLogLine(t, uiFindLogLine(t, retainedLines, toolEvent.EventID), h)
	assertVerdictLogLine(t, uiFindLogLine(t, retainedLines, verdictEvent.EventID))
	assertQCVerdictProjection(t, h)
}

// uiFreshControlPlane starts an independent control plane sharing only the nib backend. It has
// an empty live event buffer and no archived log shard, so GET /logs can only be served by nib's
// retained task-event history.
func uiFreshControlPlane(t *testing.T, h *uiContractHarness) *uiContractHarness {
	t.Helper()
	return newUIFreshControlPlaneHarness(t, h)
}

func uiToolLogPayload() map[string]any {
	return map[string]any{
		"kind": "tool_call", "text": "reading source", "tool_call_id": "call-1",
		"tool_name": "read_file", "session_role": "worker", "round": 2,
		"session_id": "sess-work", "model": "worker-model",
		"usage": map[string]any{
			"model": "worker-model", "api_call_id": "api-1",
			"input_tokens": 1200, "output_tokens": 300, "reasoning_tokens": 75,
		},
	}
}

func assertLiveLogFrame(t *testing.T, stream *uiWSFrameStream, event task.TaskEvent, wantPayload map[string]any, round int, epoch uint64) {
	t.Helper()
	kind := uiStringField(t, wantPayload, "kind")
	frame := stream.nextMatching(t, func(f map[string]any) bool {
		body, ok := f["payload"].(map[string]any)
		return f["topic"] == runner.EventsTopic && f["type"] == kind && ok && body["event_id"] == event.EventID
	})
	require.Equal(t, runner.EventsTopic, frame["topic"])
	require.Equal(t, kind, frame["type"])
	require.Equal(t, uiRunID, frame["run_id"])
	require.Equal(t, uiNodeAddr, frame["node_addr"])
	require.EqualValues(t, epoch, frame["epoch"])
	body := uiMapField(t, frame, "payload")
	require.Equal(t, event.EventID, uiStringField(t, body, "event_id"))
	require.Equal(t, uiRunID, uiStringField(t, body, "run_id"))
	require.Equal(t, uiNodeAddr, uiStringField(t, body, "node_addr"))
	require.EqualValues(t, epoch, body["epoch"])
	require.EqualValues(t, round, body["round"])
	require.Equal(t, wantPayload["text"], uiStringField(t, body, "text"))
	require.Equal(t, wantPayload["session_role"], uiStringField(t, body, "session_role"))
	require.Equal(t, wantPayload["session_id"], uiStringField(t, body, "session_id"))
	require.Equal(t, wantPayload["model"], uiStringField(t, body, "model"))
	if toolName, ok := wantPayload["tool_name"]; ok {
		require.Equal(t, toolName, uiStringField(t, body, "tool_name"))
		require.Equal(t, wantPayload["tool_call_id"], uiStringField(t, body, "tool_call_id"))
		usage := uiMapField(t, body, "usage")
		require.Equal(t, "worker-model", uiStringField(t, usage, "model"))
		require.Equal(t, float64(1200), usage["input_tokens"])
		require.Equal(t, float64(300), usage["output_tokens"])
		require.Equal(t, float64(75), usage["reasoning_tokens"])
	}
}

func uiFindLogLine(t *testing.T, lines []map[string]any, eventID string) map[string]any {
	t.Helper()
	for _, line := range lines {
		if line["event_id"] == eventID {
			return line
		}
	}
	t.Fatalf("log projection missing event_id %q; lines=%#v", eventID, lines)
	return nil
}

func assertToolLogLine(t *testing.T, line map[string]any, h *uiContractHarness) {
	t.Helper()
	require.Equal(t, "tool_call", uiStringField(t, line, "kind"))
	require.Equal(t, "reading source", uiStringField(t, line, "text"))
	require.Equal(t, uiRunID, uiStringField(t, line, "run_id"))
	require.Equal(t, uiNodeAddr, uiStringField(t, line, "node_addr"))
	require.EqualValues(t, 5, line["epoch"])
	require.Equal(t, "proc-1", uiStringField(t, line, "process_id"))
	require.Equal(t, "call-1", uiStringField(t, line, "tool_call_id"))
	require.Equal(t, "read_file", uiStringField(t, line, "tool_name"))
	require.Equal(t, "worker", uiStringField(t, line, "session_role"))
	require.Equal(t, float64(2), line["round"])
	require.Equal(t, "sess-work", uiStringField(t, line, "session_id"))
	require.Equal(t, "worker-model", uiStringField(t, line, "model"))
	require.Equal(t, h.fixed.UTC().Format(time.RFC3339Nano), uiStringField(t, line, "timestamp"))
	usage := uiMapField(t, line, "usage")
	require.Equal(t, "api-1", uiStringField(t, usage, "api_call_id"))
	require.Equal(t, float64(1200), usage["input_tokens"])
	require.Equal(t, float64(300), usage["output_tokens"])
	require.Equal(t, float64(75), usage["reasoning_tokens"])
}

func assertVerdictLogLine(t *testing.T, line map[string]any) {
	t.Helper()
	require.Equal(t, runner.QCVerdictSummaryKind, uiStringField(t, line, "kind"))
	require.Equal(t, "qc", uiStringField(t, line, "session_role"))
	require.Equal(t, "sess-qc", uiStringField(t, line, "session_id"))
	require.Equal(t, "qc-model", uiStringField(t, line, "model"))
	require.Equal(t, float64(1), line["round"])
	summary, ok := runner.ParseQCRoundVerdictSummary(uiStringField(t, line, "text"))
	require.True(t, ok, "QC verdict text must parse")
	require.Equal(t, 1, summary.Round)
	require.Equal(t, "revise", summary.Decision)
	require.Len(t, summary.Issues, 1)
	require.Equal(t, "B1", summary.Issues[0].ID)
}

func assertQCVerdictProjection(t *testing.T, h *uiContractHarness) {
	t.Helper()
	code, raw := uiRequest(t, h, http.MethodGet, "/api/v1/runs/"+uiRunID+"/nodes/"+uiNodeAddr, "", true)
	require.Equal(t, http.StatusOK, code, "node detail raw=%s", string(raw))
	detail := uiJSONMap(t, raw)
	verdicts := uiSliceField(t, detail, "qc_verdicts")
	require.NotEmpty(t, verdicts)
	verdict := uiFindMap(verdicts, "decision", "revise")
	require.NotNil(t, verdict, "raw=%s", string(raw))
	require.Equal(t, float64(1), verdict["round"])
	require.Equal(t, "QC review findings", uiStringField(t, verdict, "summary"))
	issues := uiSliceField(t, verdict, "issues")
	require.Len(t, issues, 1)
	issue := issues[0].(map[string]any)
	require.Equal(t, "B1", uiStringField(t, issue, "id"))
	require.Equal(t, "behavior_and_tests", uiStringField(t, issue, "criterion"))
	require.Equal(t, "Missing durability assertion", uiStringField(t, issue, "message"))
}

func TestUIContractParity_LogArchiveFallback(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)
	uiSeedArchiveLogShard(t, h)
	h.tasks.removeForTask(uiTaskID, 5)

	code, raw := uiRequest(t, h, http.MethodGet, "/api/v1/runs/"+uiRunID+"/nodes/"+uiNodeAddr+"/logs", "", true)
	require.Equal(t, http.StatusOK, code, "logs raw=%s", string(raw))
	lines := uiDecodeNDJSON(t, raw)
	line := uiFindLogLine(t, lines, "archive-log-1")
	require.Equal(t, "assistant_message", uiStringField(t, line, "kind"))
	require.Equal(t, "archived line", uiStringField(t, line, "text"))
	require.EqualValues(t, 5, line["epoch"])
}

func uiSeedArchiveLogShard(t *testing.T, h *uiContractHarness) {
	t.Helper()
	ev := runner.LogEvent{
		Timestamp: h.fixed, RunID: uiRunID, NodeAddr: uiNodeAddr, Epoch: 5,
		ProcessID: "proc-1", EventID: "archive-log-1", Kind: "assistant_message",
		Text: "archived line", SessionRole: "worker", Round: 2,
		SessionID: "sess-work", Model: "worker-model",
	}
	raw, err := json.Marshal(ev)
	require.NoError(t, err)
	uiPutBlob(t, h.local, runner.NodeLogBlobKey(uiRunID, uiNodeAddr, 5), append(raw, '\n'))
}
