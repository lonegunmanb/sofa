package runner

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertRunnerJSONHasKeys(t *testing.T, raw []byte, keys ...string) {
	t.Helper()
	var obj map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &obj))
	for _, key := range keys {
		_, ok := obj[key]
		assert.True(t, ok, "missing JSON key %q", key)
	}
}

func assertRunnerJSONOmitsKeys(t *testing.T, raw []byte, keys ...string) {
	t.Helper()
	var obj map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &obj))
	for _, key := range keys {
		_, ok := obj[key]
		assert.False(t, ok, "expected JSON key %q to be omitted when empty", key)
	}
}

func TestSlice215bSidecarDTOJSONCompat(t *testing.T) {
	ts := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	req := SidecarAskRequest{
		RunID:       "run-1",
		NodeAddr:    "worker.w1",
		Epoch:       9,
		Question:    "what changed?",
		LLMQuestion: "<mcp_agent_sofa>what changed?</mcp_agent_sofa>",
		SessionRole: SidecarRoleWork,
		Reset:       true,
	}
	rawReq, err := json.Marshal(req)
	require.NoError(t, err)
	assertRunnerJSONHasKeys(t, rawReq, "run_id", "node_addr", "epoch", "question", "llm_question", "session_role", "reset")
	var decodedReq SidecarAskRequest
	require.NoError(t, json.Unmarshal(rawReq, &decodedReq))
	assert.Equal(t, req, decodedReq)

	minimalReq, err := json.Marshal(SidecarAskRequest{RunID: "run-1", NodeAddr: "worker.w1", Question: "q"})
	require.NoError(t, err)
	assertRunnerJSONOmitsKeys(t, minimalReq, "llm_question", "session_role", "reset")

	event := SidecarEvent{
		RunID:            "run-1",
		NodeAddr:         "worker.w1",
		Epoch:            9,
		SidecarSessionID: "ss-1",
		SourceRole:       SidecarRoleWork,
		SourceSessionID:  "sess-1",
		TurnID:           "sturn-1",
		Kind:             SidecarEventDelta,
		Text:             "hello",
		ToolCallID:       "call-1",
		ToolName:         "read_file",
		Timestamp:        ts,
	}
	rawEvent, err := json.Marshal(event)
	require.NoError(t, err)
	assertRunnerJSONHasKeys(t, rawEvent,
		"run_id", "node_addr", "epoch", "sidecar_session_id", "source_role", "source_session_id",
		"turn_id", "kind", "text", "tool_call_id", "tool_name", "timestamp",
	)
	assertRunnerJSONOmitsKeys(t, rawEvent, "error")
	var decodedEvent SidecarEvent
	require.NoError(t, json.Unmarshal(rawEvent, &decodedEvent))
	assert.Equal(t, event, decodedEvent)

	rerunEvent, err := json.Marshal(decodedEvent)
	require.NoError(t, err)
	assert.Equal(t, string(rawEvent), string(rerunEvent), "sidecar event round-trip must be stable")

	status := SidecarGetResponse{
		Running:   true,
		Supported: true,
		SessionID: "ss-1",
		Roles:     []SidecarSessionStatus{{SessionID: "sess-1", Role: SidecarRoleWork, SupportsSessionFork: true}},
	}
	rawStatus, err := json.Marshal(status)
	require.NoError(t, err)
	assertRunnerJSONHasKeys(t, rawStatus, "running", "supported", "session_id", "roles")
	var decodedStatus SidecarGetResponse
	require.NoError(t, json.Unmarshal(rawStatus, &decodedStatus))
	assert.Equal(t, status, decodedStatus)
}

func TestSlice215bLegacySidecarPayloadDecodesIntoCanonicalDTOs(t *testing.T) {
	askPayload := `{"run_id":"run-legacy","node_addr":"worker.w1","epoch":4,"question":"why?","llm_question":"fenced","session_role":"qc","reset":true}`
	var ask SidecarAskRequest
	require.NoError(t, json.Unmarshal([]byte(askPayload), &ask))
	assert.Equal(t, int64(4), ask.Epoch)
	assert.Equal(t, "why?", ask.Question)
	assert.Equal(t, "fenced", ask.LLMQuestion)
	assert.Equal(t, SidecarRoleQC, ask.SessionRole)
	assert.True(t, ask.Reset)

	eventPayload := `{"run_id":"run-legacy","node_addr":"worker.w1","epoch":4,"sidecar_session_id":"ss-1","turn_id":"sturn-1","kind":"sidecar.turn_failed","error":"boom","timestamp":"2026-03-04T05:06:07Z"}`
	var event SidecarEvent
	require.NoError(t, json.Unmarshal([]byte(eventPayload), &event))
	assert.Equal(t, SidecarEventTurnFailed, event.Kind)
	assert.Equal(t, "boom", event.Error)
	assert.Equal(t, int64(4), event.Epoch)
	assert.False(t, event.Timestamp.IsZero())
}

func TestSlice215bSidecarBusinessErrorCompat(t *testing.T) {
	err := NewSidecarError(SidecarErrorBusy, ErrSidecarBusy, "turn %s busy", "sturn-1")
	require.ErrorIs(t, err, ErrSidecarBusy)
	code, ok := SidecarErrorCode(err)
	require.True(t, ok)
	assert.Equal(t, SidecarErrorBusy, code)

	plain := errors.New("plain error")
	_, ok = SidecarErrorCode(plain)
	assert.False(t, ok)

	_, err = ClosedSidecarOpener{}.Open(context.Background(), LiveSessionRecord{})
	require.ErrorIs(t, err, ErrSidecarUnsupported)
	code, ok = SidecarErrorCode(err)
	require.True(t, ok)
	assert.Equal(t, SidecarErrorUnsupported, code)
}

func TestSlice215bExecutorDTOJSONCompat(t *testing.T) {
	outcome := NodeOutcome{
		Status:            StatusWaitingHuman,
		WorkBranch:        "sofa/work/run-1/worker.w1",
		CommitSHA:         strings.Repeat("b", 40),
		ResultJSON:        json.RawMessage(`{"result":"ok"}`),
		Artifacts:         []artifact.PublishedArtifact{{ID: "art-1", Name: "out.txt", Type: "text"}},
		FallbackName:      "cheap",
		FallbackTarget:    "worker.w2",
		FallbackReason:    "timeout",
		FallbackArtifacts: []artifact.PublishedArtifact{{ID: "art-2"}},
		DecisionRequest:   &session.DecisionRequest{Question: "Proceed?", Options: []string{"yes", "no"}},
		PauseReason:       "human",
		FailureReason:     "none",
		ArbitrationDecision: &ArbitrationDecisionPayload{
			TriggerRound: 2,
			RouteReason:  "split",
			FinalSHA:     strings.Repeat("c", 40),
		},
	}
	rawOutcome, err := json.Marshal(outcome)
	require.NoError(t, err)
	assertRunnerJSONHasKeys(t, rawOutcome,
		"status", "work_branch", "commit_sha", "result_json", "artifacts", "fallback_name",
		"fallback_target", "fallback_reason", "fallback_artifacts", "decision_request",
		"pause_reason", "failure_reason", "arbitration_decision",
	)
	var decodedOutcome NodeOutcome
	require.NoError(t, json.Unmarshal(rawOutcome, &decodedOutcome))
	assert.Equal(t, outcome.Status, decodedOutcome.Status)
	assert.Equal(t, outcome.DecisionRequest, decodedOutcome.DecisionRequest)
	assert.Equal(t, outcome.ArbitrationDecision, decodedOutcome.ArbitrationDecision)
	rerunOutcome, err := json.Marshal(decodedOutcome)
	require.NoError(t, err)
	assert.Equal(t, string(rawOutcome), string(rerunOutcome), "outcome round-trip must be stable")

	minimalOutcome, err := json.Marshal(NodeOutcome{Status: StatusSucceeded})
	require.NoError(t, err)
	assertRunnerJSONOmitsKeys(t, minimalOutcome,
		"work_branch", "commit_sha", "result_json", "artifacts", "fallback_name",
		"decision_request", "pause_reason", "failure_reason", "arbitration_decision",
	)

	req := ExecuteNodeRequest{
		ProcessID:    "proc-1",
		LeaseID:      "lease-1",
		LeaseKey:     "lease-key-1",
		RunID:        "run-1",
		NodeAddr:     "worker.w1",
		Epoch:        2,
		RepoURL:      "https://example.com/repo.git",
		BasedSource:  "main",
		BaseSHA:      strings.Repeat("1", 40),
		Worker:       json.RawMessage(`{"model":"gpt-5"}`),
		SystemPrompt: "system",
		Prompt:       "prompt",
		QCPrompt:     "qc",
		ResolvedEnv:  map[string]string{"A": "1"},
		SecretKeys:   []string{"SECRET_KEY"},
		PlanBlobKey:  "plans/run-1.json",
		PlanSHA256:   "sha-256",
	}
	rawReq, err := json.Marshal(req)
	require.NoError(t, err)
	assertRunnerJSONHasKeys(t, rawReq,
		"process_id", "lease_id", "lease_key", "run_id", "node_addr", "epoch", "repo_url",
		"based_source", "base_sha", "worker", "system_prompt", "prompt", "qc_prompt",
		"resolved_env", "secret_keys", "plan_blob_key", "plan_sha256",
	)
	var decodedReq ExecuteNodeRequest
	require.NoError(t, json.Unmarshal(rawReq, &decodedReq))
	assert.Equal(t, req.ProcessID, decodedReq.ProcessID)
	assert.Equal(t, req.Worker, decodedReq.Worker)
	assert.Equal(t, req.SecretKeys, decodedReq.SecretKeys)
	assert.Equal(t, req.Epoch, decodedReq.Epoch)
}

func TestSlice215bDaemonDTOJSONCompat(t *testing.T) {
	report := NodeOutcomeReport{
		RunID:      "run-1",
		NodeAddr:   "worker.w1",
		Epoch:      5,
		LeaseID:    "lease-1",
		ProcessID:  "proc-1",
		Outcome:    NodeOutcome{Status: StatusSucceeded, CommitSHA: strings.Repeat("d", 40)},
		ErrMessage: "none",
	}
	rawReport, err := json.Marshal(report)
	require.NoError(t, err)
	assertRunnerJSONHasKeys(t, rawReport, "run_id", "node_addr", "epoch", "lease_id", "process_id", "outcome", "err_message")
	var decodedReport NodeOutcomeReport
	require.NoError(t, json.Unmarshal(rawReport, &decodedReport))
	assert.Equal(t, report, decodedReport)

	event := LogEvent{
		Timestamp:   time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC),
		RunID:       "run-1",
		NodeAddr:    "worker.w1",
		Epoch:       5,
		ProcessID:   "proc-1",
		EventID:     "evt-1",
		Kind:        "assistant_message",
		ToolCallID:  "call-1",
		ToolName:    "read_file",
		Text:        "hello",
		SessionRole: SidecarRoleWork,
		Round:       1,
		SessionID:   "sess-1",
		Model:       "gpt-5",
	}
	rawEvent, err := json.Marshal(event)
	require.NoError(t, err)
	assertRunnerJSONHasKeys(t, rawEvent,
		"timestamp", "run_id", "node_addr", "epoch", "process_id", "event_id", "kind",
		"tool_call_id", "tool_name", "text", "session_role", "round", "session_id", "model",
	)
	var decodedEvent LogEvent
	require.NoError(t, json.Unmarshal(rawEvent, &decodedEvent))
	assert.Equal(t, event, decodedEvent)
}

func TestSlice215bWireConstantsPreserved(t *testing.T) {
	assert.Equal(t, "sofa-events", EventsTopic)
	assert.Equal(t, "sofa.node.sidecar", SidecarEventsTopic)
	assert.Equal(t, "sidecar.delta", SidecarEventDelta)
	assert.Equal(t, "sidecar.turn_failed", SidecarEventTurnFailed)
	assert.Equal(t, "work", SidecarRoleWork)
	assert.Equal(t, "qc", SidecarRoleQC)
	assert.Equal(t, "succeeded", string(StatusSucceeded))
	assert.Equal(t, "waiting_human", string(StatusWaitingHuman))
	assert.Equal(t, "paused", string(StatusPaused))
	assert.Equal(t, "failed", string(StatusFailed))
}
