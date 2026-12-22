package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

const (
	uiDecisionTask2     = "task-2"
	uiDecisionCard2Gen  = uint64(6)
	uiDecisionCard2Try  = uint64(2)
	uiDecisionCard2Leas = "lease-2"
	uiDecisionFixedAt   = "2026-01-02T03:04:05Z"
)

func TestUIContractParity_DecisionCenterArbitrationLifecycle(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)
	conn := uiDialBrowserWS(t, h, uiParityToken, "topics=sofa.run.events,sofa-events")
	uiWaitHubClients(t, h, 1)
	stream := uiStreamWS(t, conn)
	uiWaitNibBridgeReady(t, h, stream)
	uiMarkNodeWaitingHuman(h)

	cardID := uiEmitDecisionOutcome(t, h, uiArbitrationOutcomeEvent(t, h))
	uiWaitDecisionRequested(t, stream, cardID)

	card := uiDecisionDetail(t, h, cardID, "run="+uiRunID+"&node="+uiNodeAddr)
	assertArbitrationDecisionCard(t, card, cardID)
	assertDecisionDiscoveryAndFilters(t, h, cardID, "P2", "release-gate", "duo-review")

	resp := uiRespondDecision(t, h, cardID, map[string]any{
		"run_id": uiRunID, "node_addr": uiNodeAddr, "selected_option": "adopt_expert1",
	})
	uiAssertDecisionResponse(t, resp, cardID, "arbitration", "adopt_expert1", "")
	uiAssertTaskResumed(t, h, uiTaskID, 5, 1, cardID)
	uiAssertDecisionPostAnswer(t, h, cardID, "arbitration", "adopt_expert1", "run="+uiRunID+"&node="+uiNodeAddr)
}

func TestUIContractParity_DecisionCenterRequestAndBlastRadius(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)
	conn := uiDialBrowserWS(t, h, uiParityToken, "topics=sofa.run.events,sofa-events")
	uiWaitHubClients(t, h, 1)
	stream := uiStreamWS(t, conn)
	uiWaitNibBridgeReady(t, h, stream)
	uiMarkNodeWaitingHuman(h)

	h.backend.appendDependents(uiNodeAddr, "worker.b", "worker.c", "worker.d")
	h.tasks.setForTask(uiDecisionTask2, task.GetTaskResp{
		Found: true, Status: model.TaskStatusRunning, Generation: uiDecisionCard2Gen, Attempt: uiDecisionCard2Try,
		LeaseID: uiDecisionCard2Leas, ProcessID: "proc-2", AppID: "app-2", ControlVersion: 1,
	})
	cardID := uiEmitDecisionOutcome(t, h, uiRequestOutcomeEvent(t, h))
	uiWaitDecisionRequested(t, stream, cardID)

	card := uiDecisionDetail(t, h, cardID, "run="+uiRunID+"&node="+uiNodeAddr)
	assertRequestDecisionCard(t, card, cardID)
	assertRequestDecisionBlastRadius(t, card)
	assertRequestDecisionDiscovery(t, h, cardID)

	resp := uiRespondDecision(t, h, cardID, map[string]any{
		"run_id": uiRunID, "node_addr": uiNodeAddr, "selected_option": "allow", "answer_text": "ship it",
	})
	uiAssertDecisionResponse(t, resp, cardID, "request_decision", "allow", "ship it")
	uiAssertTaskResumed(t, h, uiDecisionTask2, uiDecisionCard2Gen, uiDecisionCard2Try, cardID)
	uiAssertDecisionPostAnswer(t, h, cardID, "request_decision", "allow", "run="+uiRunID+"&node="+uiNodeAddr)
	require.Equal(t, 0, uiDecisionCount(t, h, "status=PENDING&run="+uiRunID))
}

func uiExpectedWorkerDecisionID(taskID string, generation, attempt uint64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:g%d:a%d", strings.TrimSpace(taskID), generation, attempt)))
	return "dec-w-" + hex.EncodeToString(sum[:12])
}

func uiTaskOutcomeEvent(
	t *testing.T,
	h *uiContractHarness,
	taskID string,
	generation, attempt uint64,
	lease, processID, appID, outcome string,
	payload map[string]any,
) task.TaskEvent {
	t.Helper()
	copied := make(map[string]any, len(payload)+6)
	for k, v := range payload {
		copied[k] = v
	}
	copied["status"] = model.TaskStatusWaitingHuman
	copied["outcome_status"] = outcome
	copied["task_id"] = taskID
	copied["generation"] = generation
	copied["attempt"] = attempt
	raw, err := json.Marshal(copied)
	require.NoError(t, err, "marshal outcome payload")
	sum := sha256.Sum256(append([]byte(fmt.Sprintf("%s:%d:%d:%s:", taskID, generation, attempt, outcome)), raw...))
	return task.TaskEvent{
		EventID: fmt.Sprintf("evt-%s-%d-%d-%s", taskID, generation, attempt, hex.EncodeToString(sum[:4])),
		TaskID:  taskID, Generation: generation, Attempt: attempt, LeaseID: lease,
		ProcessID: processID, AppID: appID, RunID: uiRunID, NodeAddr: uiNodeAddr,
		Epoch: 5, Type: "sofa.worker.outcome", Payload: raw, CreatedAt: h.fixed,
	}
}

func uiEmitDecisionOutcome(t *testing.T, h *uiContractHarness, event task.TaskEvent) string {
	t.Helper()
	require.NoError(t, h.nibSrv.EmitTaskEvent(context.Background(), event))
	return uiExpectedWorkerDecisionID(event.TaskID, event.Generation, event.Attempt)
}

func uiArbitrationOutcomeEvent(t *testing.T, h *uiContractHarness) task.TaskEvent {
	t.Helper()
	payload := map[string]any{
		"pause_reason": "duo_review split on behavior_and_tests",
		"arbitration_decision": map[string]any{
			"trigger_round": 2, "route_reason": "qc_revise_after_round_2",
			"split_reason":    "experts disagree on whether tests cover lifecycle",
			"failed_criteria": []string{"behavior_and_tests"},
			"qc_summary":      "QC requires lifecycle REST assertions.",
			"expert1": map[string]any{
				"expert_role": "expert1", "verdict": "uphold_qc",
				"failed_criteria": []string{"behavior_and_tests"},
				"evidence": []map[string]any{{
					"file": "internal/server/ui_contract_parity_test.go", "line": 396,
					"quote": "only the initial RUNNING fixture is asserted",
				}},
				"root_cause":       "The REST assertions hard-code the initial snapshot.",
				"remediation_plan": "Drive distinct lifecycle snapshots and query REST after each live frame.",
				"summary":          "Expert 1 upholds QC because lifecycle transitions are unverified.",
			},
			"expert2": map[string]any{
				"expert_role": "expert2", "verdict": "overrule_qc",
				"evidence": []map[string]any{{
					"file": "internal/server/ui_contract_parity_fixtures_test.go", "line": 210,
					"quote": "stateful backend fixture",
				}},
				"root_cause":       "The fixture already models the lifecycle in memory.",
				"remediation_plan": "Add targeted assertions without rewriting the harness.",
				"summary":          "Expert 2 would accept the existing coverage.",
			},
			"arbitrations_used": 1, "max_arbitrations": 2,
			"result_json":    map[string]any{"verdict": "split"},
			"checkpoint_seq": 7, "final_sha": strings.Repeat("b", 40),
			"has_artifacts": true, "artifacts_sha256": strings.Repeat("c", 64),
		},
	}
	return uiTaskOutcomeEvent(t, h, uiTaskID, 5, 1, "lease-1", "proc-1", "app-1", "waiting_human", payload)
}

func uiRequestOutcomeEvent(t *testing.T, h *uiContractHarness) task.TaskEvent {
	t.Helper()
	payload := map[string]any{
		"pause_reason": "scope confirmation",
		"decision_request": map[string]any{
			"question":    "Allow the scoped token change?",
			"context":     "The worker widened token scope to finish the parity test.",
			"options":     []string{"allow", "deny"},
			"recommended": "allow", "recommended_reason": "keeps changes minimal",
			"option_hints": map[string]string{"allow": "continue with scoped token", "deny": "request rework"},
			"category":     "security",
			"tags":         []string{"auth", "scope"},
		},
	}
	return uiTaskOutcomeEvent(t, h, uiDecisionTask2, uiDecisionCard2Gen, uiDecisionCard2Try,
		uiDecisionCard2Leas, "proc-2", "app-2", "waiting_human", payload)
}

func uiWaitDecisionRequested(t *testing.T, stream *uiWSFrameStream, cardID string) map[string]any {
	t.Helper()
	return stream.nextMatching(t, func(f map[string]any) bool {
		if f["type"] != "decision_requested" {
			return false
		}
		body, ok := f["payload"].(map[string]any)
		return ok && body["card_id"] == cardID
	})
}

func uiDecisionGetRaw(t *testing.T, h *uiContractHarness, path string) map[string]any {
	t.Helper()
	code, raw := uiRequest(t, h, http.MethodGet, path, "", true)
	require.Equal(t, http.StatusOK, code, "GET %s raw=%s", path, string(raw))
	return uiJSONMap(t, raw)
}

func uiDecisionCards(t *testing.T, h *uiContractHarness, query string) []map[string]any {
	t.Helper()
	path := "/api/v1/decisions"
	if query != "" {
		path += "?" + query
	}
	body := uiDecisionGetRaw(t, h, path)
	items, ok := body["decisions"].([]any)
	require.True(t, ok, "decisions must be a JSON array: %#v (raw=%v)", body["decisions"], body)
	cards := make([]map[string]any, 0, len(items))
	for idx, item := range items {
		card, ok := item.(map[string]any)
		require.True(t, ok, "decisions[%d] must be an object: %#v", idx, item)
		cards = append(cards, card)
	}
	return cards
}

func uiDecisionCount(t *testing.T, h *uiContractHarness, query string) int {
	t.Helper()
	body := uiDecisionGetRaw(t, h, "/api/v1/decisions?count_only=true&"+query)
	count, ok := body["count"].(float64)
	require.True(t, ok, "count must be a JSON number: %#v", body["count"])
	return int(count)
}

func uiDecisionDetail(t *testing.T, h *uiContractHarness, cardID, query string) map[string]any {
	t.Helper()
	path := "/api/v1/decisions/" + cardID
	if query != "" {
		path += "?" + query
	}
	return uiDecisionGetRaw(t, h, path)
}

func uiRespondDecision(t *testing.T, h *uiContractHarness, cardID string, body map[string]any) map[string]any {
	t.Helper()
	rawBody, err := json.Marshal(body)
	require.NoError(t, err, "marshal respond body")
	code, raw := uiRequest(t, h, http.MethodPost, "/api/v1/decisions/"+cardID+"/respond", string(rawBody), true)
	require.Equal(t, http.StatusOK, code, "respond raw=%s", string(raw))
	return uiJSONMap(t, raw)
}

func assertArbitrationDecisionCard(t *testing.T, card map[string]any, cardID string) {
	t.Helper()
	require.Equal(t, cardID, uiStringField(t, card, "card_id"))
	require.Equal(t, uiRunID, uiStringField(t, card, "run_id"))
	require.Equal(t, uiNodeAddr, uiStringField(t, card, "node_addr"))
	require.Equal(t, "default", uiStringField(t, card, "namespace"))
	require.Equal(t, "arbitration", uiStringField(t, card, "kind"))
	require.Equal(t, "PENDING", uiStringField(t, card, "status"))
	require.EqualValues(t, 5, card["epoch"])
	require.Equal(t, "release-gate", uiStringField(t, card, "category"))
	require.Equal(t, []any{"qc", "duo-review"}, card["tags"])
	require.Equal(t, []any{"approve_e2", "adopt_expert1", "adopt_expert2", "clarify_and_rework"}, card["options"])
	require.Equal(t, "P2", uiStringField(t, card, "priority"))
	require.EqualValues(t, 0, card["blocking_count"])
	_, hasBlockingNodes := card["blocking_nodes"]
	require.False(t, hasBlockingNodes, "zero blocking nodes must be absent: %#v", card)
	require.Equal(t, uiDecisionFixedAt, uiStringField(t, card, "created_at"))
	require.Equal(t, uiAgentQuestionForArbitration(), uiStringField(t, card, "question"))

	expectedContext := "duo_review round 2 · arbitrations used 1/2 · route=qc_revise_after_round_2 · " +
		"split=experts disagree on whether tests cover lifecycle · failed_criteria=behavior_and_tests · " +
		"QC: QC requires lifecycle REST assertions."
	require.Equal(t, expectedContext, uiStringField(t, card, "context"))
	arb := uiMapField(t, card, "arbitration")
	assertArbitrationContextWire(t, arb)
}

func uiAgentQuestionForArbitration() string {
	return "Duo-review experts disagree. Approve e2, adopt one expert remediation plan, or clarify and rework?"
}

func assertArbitrationContextWire(t *testing.T, arb map[string]any) {
	t.Helper()
	require.EqualValues(t, 2, arb["trigger_round"])
	require.Equal(t, "qc_revise_after_round_2", uiStringField(t, arb, "route_reason"))
	require.Equal(t, "experts disagree on whether tests cover lifecycle", uiStringField(t, arb, "split_reason"))
	require.Equal(t, []any{"behavior_and_tests"}, arb["failed_criteria"])
	require.Equal(t, "QC requires lifecycle REST assertions.", uiStringField(t, arb, "qc_summary"))
	require.EqualValues(t, 1, arb["arbitrations_used"])
	require.EqualValues(t, 2, arb["max_arbitrations"])
	require.EqualValues(t, 7, arb["checkpoint_seq"])
	require.Equal(t, strings.Repeat("b", 40), uiStringField(t, arb, "final_sha"))
	require.Equal(t, true, arb["has_artifacts"])
	require.Equal(t, strings.Repeat("c", 64), uiStringField(t, arb, "artifacts_sha256"))
	require.Equal(t, "split", uiStringField(t, uiMapField(t, arb, "result_json"), "verdict"))
	assertArbitrationExpertWire(t, uiMapField(t, arb, "expert1"), "expert1", "uphold_qc",
		"Expert 1 upholds QC because lifecycle transitions are unverified.")
	assertArbitrationExpertWire(t, uiMapField(t, arb, "expert2"), "expert2", "overrule_qc",
		"Expert 2 would accept the existing coverage.")
}

func assertArbitrationExpertWire(t *testing.T, expert map[string]any, role, verdict, summary string) {
	t.Helper()
	require.Equal(t, role, uiStringField(t, expert, "expert_role"))
	require.Equal(t, verdict, uiStringField(t, expert, "verdict"))
	require.Equal(t, summary, uiStringField(t, expert, "summary"))
	require.NotEmpty(t, uiStringField(t, expert, "root_cause"))
	require.NotEmpty(t, uiStringField(t, expert, "remediation_plan"))
	evidence, ok := expert["evidence"].([]any)
	require.True(t, ok, "evidence must be an array: %#v", expert["evidence"])
	require.NotEmpty(t, evidence)
	first, ok := evidence[0].(map[string]any)
	require.True(t, ok, "evidence[0] must be an object: %#v", evidence[0])
	require.NotEmpty(t, uiStringField(t, first, "file"))
	require.NotEmpty(t, uiStringField(t, first, "quote"))
	_, hasLine := first["line"]
	require.True(t, hasLine, "evidence line must be rendered: %#v", first)
	if verdict == "uphold_qc" {
		require.Equal(t, []any{"behavior_and_tests"}, expert["failed_criteria"])
	}
}

func assertDecisionDiscoveryAndFilters(t *testing.T, h *uiContractHarness, cardID, priority, category, tag string) {
	t.Helper()
	cards := uiDecisionCards(t, h, "status=PENDING")
	require.Len(t, cards, 1)
	require.Equal(t, cardID, uiStringField(t, cards[0], "card_id"))
	require.Equal(t, 1, uiDecisionCount(t, h, "status=PENDING"))
	require.Equal(t, 0, uiDecisionCount(t, h, "status=ANSWERED"))
	require.Equal(t, 1, uiDecisionCount(t, h, "status=PENDING&category="+category))
	require.Equal(t, 1, uiDecisionCount(t, h, "status=PENDING&tag="+tag))
	require.Equal(t, 1, uiDecisionCount(t, h, "status=PENDING&priority="+priority))
	require.Equal(t, 1, uiDecisionCount(t, h, "run="+uiRunID))
}

func assertRequestDecisionCard(t *testing.T, card map[string]any, cardID string) {
	t.Helper()
	require.Equal(t, cardID, uiStringField(t, card, "card_id"))
	require.Equal(t, uiRunID, uiStringField(t, card, "run_id"))
	require.Equal(t, uiNodeAddr, uiStringField(t, card, "node_addr"))
	require.Equal(t, "default", uiStringField(t, card, "namespace"))
	require.Equal(t, "request_decision", uiStringField(t, card, "kind"))
	require.Equal(t, "PENDING", uiStringField(t, card, "status"))
	require.EqualValues(t, 5, card["epoch"])
	require.Equal(t, "Allow the scoped token change?", uiStringField(t, card, "question"))
	require.Equal(t, "The worker widened token scope to finish the parity test.", uiStringField(t, card, "context"))
	require.Equal(t, "security", uiStringField(t, card, "category"))
	require.Equal(t, []any{"auth", "scope"}, card["tags"])
	require.Equal(t, []any{"allow", "deny"}, card["options"])
	require.Equal(t, "allow", uiStringField(t, card, "recommended"))
	require.Equal(t, "keeps changes minimal", uiStringField(t, card, "recommended_reason"))
	require.Equal(t, map[string]any{
		"allow": "continue with scoped token", "deny": "request rework",
	}, uiMapField(t, card, "option_hints"))
	require.Equal(t, uiDecisionFixedAt, uiStringField(t, card, "created_at"))
}

func assertRequestDecisionBlastRadius(t *testing.T, card map[string]any) {
	t.Helper()
	require.Equal(t, "P0", uiStringField(t, card, "priority"))
	require.EqualValues(t, 3, card["blocking_count"])
	require.Equal(t, []any{"worker.b", "worker.c", "worker.d"}, card["blocking_nodes"])
}

func assertRequestDecisionDiscovery(t *testing.T, h *uiContractHarness, cardID string) {
	t.Helper()
	cards := uiDecisionCards(t, h, "status=PENDING")
	require.Len(t, cards, 1)
	require.Equal(t, cardID, uiStringField(t, cards[0], "card_id"))
	require.Equal(t, 1, uiDecisionCount(t, h, "status=PENDING"))
	require.Equal(t, 1, uiDecisionCount(t, h, "status=PENDING&category=security"))
	require.Equal(t, 1, uiDecisionCount(t, h, "status=PENDING&priority=P0"))
	require.Equal(t, 0, uiDecisionCount(t, h, "status=PENDING&priority=P2"))
	require.Equal(t, 1, uiDecisionCount(t, h, "status=PENDING&run="+uiRunID))
}

func uiAssertDecisionResponse(t *testing.T, resp map[string]any, cardID, kind, option, answer string) {
	t.Helper()
	require.Equal(t, true, resp["accepted"])
	require.Equal(t, true, resp["auto_resumed"])
	require.EqualValues(t, 5, resp["epoch"])
	require.Equal(t, "RUNNING", uiStringField(t, resp, "status"))
	card := uiMapField(t, resp, "card")
	require.Equal(t, cardID, uiStringField(t, card, "card_id"))
	require.Equal(t, kind, uiStringField(t, card, "kind"))
	require.Equal(t, "ANSWERED", uiStringField(t, card, "status"))
	require.Equal(t, option, uiStringField(t, card, "selected_option"))
	if answer == "" {
		_, present := card["answer_text"]
		require.False(t, present, "empty answer_text must be absent: %#v", card)
	} else {
		require.Equal(t, answer, uiStringField(t, card, "answer_text"))
	}
	answeredAt := uiStringField(t, card, "answered_at")
	require.NotEmpty(t, answeredAt)
	parsed, err := time.Parse(time.RFC3339Nano, answeredAt)
	require.NoError(t, err, "answered_at must be RFC3339: %q", answeredAt)
	require.Equal(t, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), parsed.UTC())
}

func uiAssertTaskResumed(t *testing.T, h *uiContractHarness, taskID string, generation, attempt uint64, cardID string) {
	t.Helper()
	calls := h.tasks.resumeRecords()
	require.Len(t, calls, 1)
	require.Equal(t, taskID, calls[0].TaskID)
	require.Equal(t, generation, calls[0].Generation)
	require.Equal(t, cardID, calls[0].DecisionID)
	require.Equal(t, uint64(2), calls[0].ControlVersion)
	decisions := h.tasks.decisionRecords()
	require.Len(t, decisions, 1)
	require.Equal(t, taskID, decisions[0].TaskID)
	require.Equal(t, generation, decisions[0].Generation)
	require.Equal(t, cardID, decisions[0].DecisionID)
	snapshot, ok := h.tasks.snapshot(taskID, generation)
	require.True(t, ok, "task snapshot must exist for %s generation %d", taskID, generation)
	require.Equal(t, attempt, snapshot.Attempt)
	require.Equal(t, model.TaskStatusRunning, snapshot.Status)
	require.Empty(t, snapshot.PendingDecisionID)
	require.Equal(t, uint64(2), snapshot.ControlVersion)
	require.NotEmpty(t, snapshot.DecisionAnswer)
	var answer map[string]any
	require.NoError(t, json.Unmarshal(snapshot.DecisionAnswer, &answer), "decision answer must decode")
}

func uiAssertDecisionPostAnswer(t *testing.T, h *uiContractHarness, cardID, kind, option, query string) {
	t.Helper()
	require.Equal(t, 0, uiDecisionCount(t, h, "status=PENDING&run="+uiRunID))
	require.Equal(t, 1, uiDecisionCount(t, h, "status=ANSWERED&run="+uiRunID))
	answered := uiDecisionCards(t, h, "status=ANSWERED&run="+uiRunID)
	require.Len(t, answered, 1)
	require.Equal(t, cardID, uiStringField(t, answered[0], "card_id"))
	detail := uiDecisionDetail(t, h, cardID, query)
	require.Equal(t, "ANSWERED", uiStringField(t, detail, "status"))
	require.Equal(t, kind, uiStringField(t, detail, "kind"))
	require.Equal(t, option, uiStringField(t, detail, "selected_option"))
	answeredAt := uiStringField(t, detail, "answered_at")
	require.NotEmpty(t, answeredAt)
	require.Equal(t, answeredAt, uiStringField(t, detail, "updated_at"))
	result := uiMapField(t, detail, "result_json")
	require.Equal(t, option, uiStringField(t, result, "selected_option"))
}
