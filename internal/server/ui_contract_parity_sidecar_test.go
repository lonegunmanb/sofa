package server

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

const uiSidecarPath = "/api/v1/runs/" + uiRunID + "/nodes/" + uiNodeAddr + "/sidecar-ask"

func TestUIContractParity_SidecarHistoryCapabilitiesResetRouting(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)
	conn := uiDialBrowserWS(t, h, uiParityToken, "run_id="+uiRunID+"&topics="+runner.SidecarEventsTopic)
	uiWaitHubClients(t, h, 1)
	stream := uiStreamWS(t, conn)

	initial := uiSidecarGet(t, h)
	assertSidecarEmptyWire(t, initial, true)

	askResp := uiSidecarAsk(t, h, map[string]any{
		"question": "Why is the build red?", "llm_question": "Extra worker context",
		"session_role": "qc", "reset": false,
	})
	assertSidecarAskResponse(t, askResp)
	uiAssertSidecarRoutes(t, h, 1, 0)
	assertSidecarPopulatedWire(t, uiSidecarGet(t, h))
	uiAssertSidecarRoutes(t, h, 2, 0)

	uiAssertSidecarWSFrame(t, h, stream)

	reset := uiSidecarReset(t, h)
	require.Equal(t, map[string]any{"closed": true}, reset)
	uiAssertSidecarRoutes(t, h, 2, 1)
	uiAssertSidecarPostResetWire(t, h)
}

func uiSidecarGet(t *testing.T, h *uiContractHarness) map[string]any {
	t.Helper()
	code, raw := uiRequest(t, h, http.MethodGet, uiSidecarPath, "", true)
	require.Equal(t, http.StatusOK, code, "GET sidecar raw=%s", string(raw))
	return uiJSONMap(t, raw)
}

func uiSidecarAsk(t *testing.T, h *uiContractHarness, body map[string]any) map[string]any {
	t.Helper()
	rawBody, err := json.Marshal(body)
	require.NoError(t, err, "marshal sidecar ask body")
	code, raw := uiRequest(t, h, http.MethodPost, uiSidecarPath, string(rawBody), true)
	require.Equal(t, http.StatusAccepted, code, "POST sidecar raw=%s", string(raw))
	return uiJSONMap(t, raw)
}

func uiSidecarReset(t *testing.T, h *uiContractHarness) map[string]any {
	t.Helper()
	code, raw := uiRequest(t, h, http.MethodDelete, uiSidecarPath, "", true)
	require.Equal(t, http.StatusOK, code, "DELETE sidecar raw=%s", string(raw))
	return uiJSONMap(t, raw)
}

func assertSidecarEmptyWire(t *testing.T, body map[string]any, supported bool) {
	t.Helper()
	require.Equal(t, false, body["running"])
	require.Equal(t, supported, body["supported"])
	roles, ok := body["roles"].([]any)
	require.True(t, ok, "roles must be a JSON array: %#v", body["roles"])
	require.Empty(t, roles)
	for _, key := range []string{"session_id", "active_role", "turns", "error_code", "error"} {
		_, present := body[key]
		require.False(t, present, "%s must be absent on an empty sidecar: %#v", key, body)
	}
}

func assertSidecarAskResponse(t *testing.T, body map[string]any) {
	t.Helper()
	require.Equal(t, "turn-1", uiStringField(t, body, "turn_id"))
	require.Equal(t, "side-1", uiStringField(t, body, "sidecar_session_id"))
	require.Equal(t, "qc", uiStringField(t, body, "source_role"))
	require.Equal(t, "sess-qc", uiStringField(t, body, "source_session_id"))
}

func assertSidecarPopulatedWire(t *testing.T, body map[string]any) {
	t.Helper()
	require.Equal(t, true, body["running"])
	require.Equal(t, true, body["supported"])
	require.Equal(t, "side-1", uiStringField(t, body, "session_id"))
	require.Equal(t, "qc", uiStringField(t, body, "active_role"))
	roles, ok := body["roles"].([]any)
	require.True(t, ok, "roles must be an array: %#v", body["roles"])
	require.Len(t, roles, 2)
	assertSidecarRoleWire(t, roles[0], "sess-work", "work", false)
	assertSidecarRoleWire(t, roles[1], "sess-qc", "qc", true)
	turns, ok := body["turns"].([]any)
	require.True(t, ok, "turns must be an array: %#v", body["turns"])
	require.Len(t, turns, 1)
	turn, ok := turns[0].(map[string]any)
	require.True(t, ok, "turns[0] must be an object: %#v", turns[0])
	assertSidecarTurnWire(t, turn)
}

func assertSidecarRoleWire(t *testing.T, raw any, sessionID, role string, active bool) {
	t.Helper()
	item, ok := raw.(map[string]any)
	require.True(t, ok, "role record must be an object: %#v", raw)
	require.Equal(t, sessionID, uiStringField(t, item, "session_id"))
	require.Equal(t, role, uiStringField(t, item, "role"))
	require.Equal(t, true, item["supports_session_fork"])
	require.Equal(t, active, item["active"])
}

func assertSidecarTurnWire(t *testing.T, turn map[string]any) {
	t.Helper()
	require.Equal(t, "turn-1", uiStringField(t, turn, "turn_id"))
	require.Equal(t, "side-1", uiStringField(t, turn, "sidecar_session_id"))
	require.Equal(t, "qc", uiStringField(t, turn, "source_role"))
	require.Equal(t, "sess-qc", uiStringField(t, turn, "source_session_id"))
	require.Equal(t, "Why is the build red?", uiStringField(t, turn, "question"))
	require.Equal(t, "scripted sidecar answer", uiStringField(t, turn, "answer"))
	require.Equal(t, "completed", uiStringField(t, turn, "status"))
	require.Equal(t, uiDecisionFixedAt, uiStringField(t, turn, "started_at"))
	require.Equal(t, "2026-01-02T03:04:06Z", uiStringField(t, turn, "completed_at"))
	_, hasError := turn["error"]
	require.False(t, hasError, "completed turn must omit error: %#v", turn)
}

func uiAssertSidecarRoutes(t *testing.T, h *uiContractHarness, wantGets, wantResets int) {
	t.Helper()
	_, askRoutes, getRoutes, resetRoutes, askWorkers, getWorkers, resetWorkers := h.backend.sidecarSnapshot()
	want := uiSidecarRoute{RunID: uiRunID, NodeAddr: uiNodeAddr, Epoch: 5}
	require.Equal(t, []string{"app-1"}, askWorkers)
	require.Equal(t, []uiSidecarRoute{want}, askRoutes)
	require.Len(t, getWorkers, wantGets)
	require.Len(t, getRoutes, wantGets)
	for _, worker := range getWorkers {
		require.Equal(t, "app-1", worker)
	}
	for _, route := range getRoutes {
		require.Equal(t, want, route)
	}
	require.Len(t, resetWorkers, wantResets)
	require.Len(t, resetRoutes, wantResets)
	for _, worker := range resetWorkers {
		require.Equal(t, "app-1", worker)
	}
	for _, route := range resetRoutes {
		require.Equal(t, want, route)
	}
}

func uiAssertSidecarPostResetWire(t *testing.T, h *uiContractHarness) {
	t.Helper()
	postReset := uiSidecarGet(t, h)
	assertSidecarEmptyWire(t, postReset, true)
	uiAssertSidecarRoutes(t, h, 3, 1)
	secondReset := uiSidecarReset(t, h)
	require.Equal(t, map[string]any{"closed": false}, secondReset)
	uiAssertSidecarRoutes(t, h, 3, 2)
}

func uiAssertSidecarWSFrame(t *testing.T, h *uiContractHarness, stream *uiWSFrameStream) {
	t.Helper()
	ev := runner.SidecarEvent{
		RunID: uiRunID, NodeAddr: uiNodeAddr, Epoch: 5, TurnID: "turn-1",
		SidecarSessionID: "side-1", SourceRole: "qc", SourceSessionID: "sess-qc",
		Kind: runner.SidecarEventTurnCompleted, Text: "scripted sidecar answer",
		Timestamp: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC),
	}
	raw, err := json.Marshal(ev)
	require.NoError(t, err, "marshal sidecar event")
	require.NoError(t, h.srv.hub.handleSidecarEvent(runner.SidecarEventsTopic, string(raw)))
	frame := stream.nextMatching(t, func(f map[string]any) bool {
		return f["topic"] == runner.SidecarEventsTopic && f["type"] == runner.SidecarEventTurnCompleted
	})
	require.Equal(t, uiRunID, uiStringField(t, frame, "run_id"))
	require.Equal(t, uiNodeAddr, uiStringField(t, frame, "node_addr"))
	require.EqualValues(t, 5, frame["epoch"])
	require.Equal(t, "2026-01-02T03:04:06Z", uiStringField(t, frame, "timestamp"))
	payload := uiMapField(t, frame, "payload")
	require.Equal(t, "turn-1", uiStringField(t, payload, "turn_id"))
	require.Equal(t, "side-1", uiStringField(t, payload, "sidecar_session_id"))
	require.Equal(t, "qc", uiStringField(t, payload, "source_role"))
	require.Equal(t, "scripted sidecar answer", uiStringField(t, payload, "text"))
}
