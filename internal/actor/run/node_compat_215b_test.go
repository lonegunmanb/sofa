package run_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/legacybridge"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertJSONHasKeys(t *testing.T, raw []byte, keys ...string) {
	t.Helper()
	var obj map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &obj))
	for _, key := range keys {
		_, ok := obj[key]
		assert.True(t, ok, "missing JSON key %q", key)
	}
}

func assertJSONOmitsKeys(t *testing.T, raw []byte, keys ...string) {
	t.Helper()
	var obj map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &obj))
	for _, key := range keys {
		_, ok := obj[key]
		assert.False(t, ok, "expected JSON key %q to be omitted when empty", key)
	}
}

func TestSlice215bDecisionCardJSONCompat(t *testing.T) {
	createdAt := time.Date(2026, 2, 3, 4, 5, 6, 789, time.UTC)
	updatedAt := createdAt.Add(2 * time.Minute)
	answeredAt := updatedAt.Add(30 * time.Second)
	card := run.DecisionCard{
		CardID:            "card-1",
		RunID:             "run-1",
		NodeAddr:          "worker.w1",
		Epoch:             2,
		Kind:              run.DecisionKindTrapHuman,
		Status:            run.DecisionStatusAnswered,
		Question:          "Approve?",
		Context:           "release gate",
		Options:           []string{"approve", "reject"},
		TrapOptions:       []run.TrapOption{{ID: "approve", Label: "Approve", RequireFeedback: true}},
		TrapType:          "human",
		TrapName:          "release",
		Recommended:       "approve",
		RecommendedReason: "tests pass",
		PauseReason:       "waiting operator",
		CommitSHA:         strings.Repeat("a", 40),
		ArtifactIDs:       []string{"art-1"},
		Artifacts:         []artifact.PublishedArtifact{{ID: "art-1", Name: "out.txt", Type: "text"}},
		ResultJSON:        json.RawMessage(`{"ok":true}`),
		SelectedOption:    "approve",
		AnswerText:        "LGTM",
		Category:          session.DecisionCategoryReleaseGate,
		Tags:              []string{"release-gate"},
		OptionHints:       map[string]string{"approve": "safe"},
		Questions:         []session.DecisionQuestion{{ID: "q1", Question: "Approve?"}},
		Answers:           map[string]run.DecisionAnswer{"q1": {Text: "yes"}},
		HasWidget:         true,
		WidgetBlobKey:     "widgets/card-1.html",
		WidgetSHA256:      "sha256-abc",
		Snapshot:          &run.DecisionContextSnapshot{NodeKind: "worker", WorkBranch: "sofa/work/run-1/worker.w1", LastCheckpointSeq: 3},
		Arbitration:       &run.ArbitrationDecisionContext{TriggerRound: 2, RouteReason: "split"},
		CreatedAt:         createdAt,
		UpdatedAt:         updatedAt,
		AnsweredAt:        &answeredAt,
	}

	raw, err := json.Marshal(card)
	require.NoError(t, err)
	assertJSONHasKeys(t, raw,
		"card_id", "run_id", "node_addr", "epoch", "kind", "status", "question", "context",
		"options", "trap_options", "trap_type", "trap_name", "recommended", "recommended_reason",
		"pause_reason", "commit_sha", "artifact_ids", "artifacts", "result_json", "selected_option",
		"answer_text", "category", "tags", "option_hints", "questions", "answers", "has_widget",
		"widget_blob_key", "widget_sha256", "snapshot", "arbitration", "created_at", "updated_at",
		"answered_at",
	)

	var decoded run.DecisionCard
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.Equal(t, card.CardID, decoded.CardID)
	assert.Equal(t, card.TrapOptions, decoded.TrapOptions)
	assert.Equal(t, card.Answers, decoded.Answers)
	assert.Equal(t, card.Category, decoded.Category)
	assert.Equal(t, card.WidgetBlobKey, decoded.WidgetBlobKey)
	assert.Equal(t, card.Arbitration, decoded.Arbitration)
	assert.True(t, card.CreatedAt.Equal(decoded.CreatedAt))
	assert.True(t, card.AnsweredAt.Equal(*decoded.AnsweredAt))

	rerun, err := json.Marshal(decoded)
	require.NoError(t, err)
	assert.Equal(t, string(raw), string(rerun), "repeated canonical round-trip must be stable")

	minimal, err := json.Marshal(run.DecisionCard{CardID: "c", RunID: "r", NodeAddr: "n"})
	require.NoError(t, err)
	assertJSONHasKeys(t, minimal, "card_id", "run_id", "node_addr", "epoch", "kind", "status", "created_at", "updated_at")
	assertJSONOmitsKeys(t, minimal,
		"question", "options", "trap_options", "answers", "has_widget", "widget_blob_key",
		"snapshot", "arbitration", "answered_at", "tags", "category", "invalidated_reason",
	)
}

func TestSlice215bLegacyNodePayloadDecodesIntoCanonicalDTOs(t *testing.T) {
	statePayload := `{
		"run_id": "run-legacy",
		"node_addr": "worker.w1",
		"current_epoch": 7,
		"status": "WAITING_HUMAN",
		"manual_paused": false,
		"lease_id": "lease-1",
		"worker_session": {"model": "gpt-5", "harness": "copilot", "sandbox": "podman"},
		"worker_config": {"source": "dispatch", "model": "gpt-5", "reasoning_effort": "high", "system_prompt_masked": true, "qc": {"max_qc_rounds": 2}},
		"decision_cards": [{
			"card_id": "card-7", "run_id": "run-legacy", "node_addr": "worker.w1", "epoch": 7,
			"kind": "request_decision", "status": "PENDING", "question": "Choose", "options": ["a", "b"],
			"category": "architecture", "tags": ["api"],
			"created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z"
		}],
		"pending_unreplied_human_count": 2,
		"reused_from": {"source_run_id": "run-parent", "source_epoch": 3},
		"after_steps": [{"index": 0, "address": "action.a", "kind": "action", "status": "SUCCEEDED", "outcome": "ok"}],
		"registered_branches": [{
			"repo_url": "https://example.com/repo.git", "branch": "sofa/base/run-legacy/worker.w1",
			"base_sha": "1111111111111111111111111111111111111111", "kind": "base_branch",
			"owner_node": "worker.w1", "epoch": 7, "registered": true
		}]
	}`
	var state run.GetNodeStateResp
	require.NoError(t, json.Unmarshal([]byte(statePayload), &state))
	assert.Equal(t, "run-legacy", state.RunID)
	assert.Equal(t, run.StatusWaitingHuman, state.Status)
	assert.Equal(t, uint64(7), state.CurrentEpoch)
	require.NotNil(t, state.WorkerSession)
	assert.Equal(t, "gpt-5", state.WorkerSession.Model)
	require.NotNil(t, state.WorkerConfig)
	assert.Equal(t, "dispatch", state.WorkerConfig.Source)
	require.NotNil(t, state.WorkerConfig.QC)
	assert.Equal(t, 2, state.WorkerConfig.QC.MaxQCRounds)
	require.Len(t, state.DecisionCards, 1)
	assert.Equal(t, "card-7", state.DecisionCards[0].CardID)
	assert.Equal(t, session.DecisionCategoryArchitecture, state.DecisionCards[0].Category)
	require.Len(t, state.AfterSteps, 1)
	assert.Equal(t, "action.a", state.AfterSteps[0].Address)
	require.Len(t, state.RegisteredBranches, 1)
	assert.Equal(t, run.RefKindBase, state.RegisteredBranches[0].Kind)
	require.NotNil(t, state.ReusedFrom)
	assert.Equal(t, "run-parent", state.ReusedFrom.SourceRunID)

	rawState, err := json.Marshal(state)
	require.NoError(t, err)
	var stateAgain run.GetNodeStateResp
	require.NoError(t, json.Unmarshal(rawState, &stateAgain))
	rawStateAgain, err := json.Marshal(stateAgain)
	require.NoError(t, err)
	assert.Equal(t, string(rawState), string(rawStateAgain), "state DTO round-trip must be idempotent")

	decisionJSON := `{"card_id":"card-7","selected_option":"a","answer_text":"go","answers":{"q1":{"selected_options":["a"],"text":"go"}},"source":{"kind":"mcp","client_name":"sofa-mcp"}}`
	var decision run.SubmitDecisionReq
	require.NoError(t, json.Unmarshal([]byte(decisionJSON), &decision))
	assert.Equal(t, "card-7", decision.CardID)
	assert.Equal(t, "a", decision.SelectedOption)
	assert.Equal(t, session.CallerKindMCP, decision.Source.Kind)
	assert.Equal(t, "sofa-mcp", decision.Source.ClientName)

	interjectionJSON := `{"id":"int-1","message":"please fix","wait_for_confirmation":true,"target":"both","run_paused":true,"source":{"kind":"mcp","client_name":"sofa-mcp"}}`
	var interjection run.EnqueueInterjectionReq
	require.NoError(t, json.Unmarshal([]byte(interjectionJSON), &interjection))
	assert.Equal(t, "int-1", interjection.ID)
	assert.Equal(t, "both", interjection.Target)
	assert.True(t, interjection.WaitForConfirmation)
	assert.True(t, interjection.RunPaused)
}

func TestSlice215bWorkerConfigSummaryJSONCompat(t *testing.T) {
	summary := run.WorkerConfigSummary{
		Source:             "dispatch",
		Model:              "gpt-5",
		Profile:            "default",
		ReasoningEffort:    "high",
		Harness:            &run.ResolvedHarnessSummary{Name: "copilot", Source: "local", Version: "1.0"},
		Sandbox:            &run.ResolvedSandboxSummary{Address: "sandbox.default", Runtime: "podman", Image: "alpine"},
		ModelProvider:      &run.ResolvedProviderSummary{Type: "openai", APIKeyRef: "SOFA_API_KEY", HeaderKeys: []string{"x-api-key"}},
		UpstreamRef:        "source.project",
		Permission:         "workspace-write",
		ToolIDs:            []string{"tool.1"},
		SystemPrompt:       "secret-ish prompt",
		SystemPromptMasked: true,
		QC:                 &run.WorkerQCSummary{Model: "gpt-5", MaxQCRounds: 3, MaxQCNegotiationRounds: 2},
		Fallbacks:          []run.FallbackSummary{{Name: "cheap", On: []string{"timeout"}, Target: "worker.w2"}},
	}

	raw, err := json.Marshal(summary)
	require.NoError(t, err)
	assertJSONHasKeys(t, raw,
		"source", "model", "profile", "reasoning_effort", "harness", "sandbox", "model_provider",
		"upstream_ref", "permission", "tool_ids", "system_prompt", "system_prompt_masked", "qc", "fallbacks",
	)
	assertJSONOmitsKeys(t, raw, "prompt", "prompt_masked", "imports", "artifacts", "retry")

	var decoded run.WorkerConfigSummary
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.Equal(t, summary.Source, decoded.Source)
	assert.Equal(t, summary.Harness, decoded.Harness)
	assert.Equal(t, summary.Sandbox, decoded.Sandbox)
	assert.Equal(t, summary.ModelProvider, decoded.ModelProvider)
	assert.Equal(t, summary.QC, decoded.QC)
	assert.Equal(t, summary.Fallbacks, decoded.Fallbacks)

	rerun, err := json.Marshal(decoded)
	require.NoError(t, err)
	assert.Equal(t, string(raw), string(rerun))
}

func TestSlice215bNodeActorIDEncodingNegativeAndRerun(t *testing.T) {
	actorID, err := run.EncodeNodeActorID("run-1", "worker.w1")
	require.NoError(t, err)
	runID, nodeAddr, err := run.DecodeNodeActorID(actorID)
	require.NoError(t, err)
	assert.Equal(t, "run-1", runID)
	assert.Equal(t, "worker.w1", nodeAddr)

	again, err := run.EncodeNodeActorID("run-1", "worker.w1")
	require.NoError(t, err)
	assert.Equal(t, actorID, again, "actor ID encoding must be deterministic for retries")

	_, err = run.EncodeNodeActorID("", "worker.w1")
	require.ErrorIs(t, err, run.ErrInvalidActorID)
	_, err = run.EncodeNodeActorID("run-1", "   ")
	require.ErrorIs(t, err, run.ErrInvalidActorID)

	badIDs := []string{
		"",
		"na-run-node",
		"na-run-node__",
		"na-run-node__!!!",
		"na-run-node__" + base64.RawURLEncoding.EncodeToString([]byte("no-colon")),
		"na-run-node__" + base64.RawURLEncoding.EncodeToString([]byte("0:abc")),
		"na-run-node__" + base64.RawURLEncoding.EncodeToString([]byte("5:abc")),
	}
	for _, bad := range badIDs {
		_, _, err := run.DecodeNodeActorID(bad)
		require.ErrorIs(t, err, run.ErrInvalidActorID, "decode %q", bad)
	}
}

func newCompatNodeActor(t *testing.T, runID, nodeAddr string) (*legacybridge.NodeActor, uint64) {
	t.Helper()
	actorID, err := run.EncodeNodeActorID(runID, nodeAddr)
	require.NoError(t, err)
	nodeActor := legacybridge.NewNodeActor(legacybridge.NodeOptions{
		ConfigResolver:    noopNodeConfigResolver{},
		SlotManager:       noopNodeSlotManager{},
		WorkerDispatcher:  &noopNodeWorkerDispatcher{},
		RunNotifier:       noopNodeRunNotifier{},
		ReminderScheduler: noopNodeReminderScheduler{},
		Hooks:             sofahooks.New(),
		Domain:            sofahooks.New(),
	})
	nodeActor.SetID(actorID)
	nodeActor.SetStateManager(newMemoryStateManager())
	start, err := nodeActor.StartOrResume(context.Background(), &run.StartOrResumeReq{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Namespace:   "default",
		RepoURL:     "https://example.com/repo.git",
		BasedSource: "main",
		BaseSHA:     shaBase,
	})
	require.NoError(t, err)
	require.True(t, start.Accepted)
	return nodeActor, start.Epoch
}

func TestSlice215bNodeDecisionAndInterjectionNegativePaths(t *testing.T) {
	ctx := context.Background()
	const (
		runID    = "run-215b-negative"
		nodeAddr = "worker.w1"
	)
	nodeActor, epoch := newCompatNodeActor(t, runID, nodeAddr)

	_, err := nodeActor.EnqueueInterjection(ctx, &run.EnqueueInterjectionReq{Message: "   "})
	require.Error(t, err)
	_, err = nodeActor.EnqueueInterjection(ctx, &run.EnqueueInterjectionReq{Message: "hello", Target: "unknown-scope"})
	require.Error(t, err)

	_, err = nodeActor.RaiseTrapDecision(ctx, &run.RaiseTrapDecisionReq{CardID: "card-1", TrapType: "human"})
	require.ErrorIs(t, err, run.ErrInvalidInput)
	_, err = nodeActor.RaiseTrapDecision(ctx, &run.RaiseTrapDecisionReq{CardID: "card-1", Prompt: "Approve?", TrapType: "timer"})
	require.ErrorIs(t, err, run.ErrInvalidInput)

	raised, err := nodeActor.RaiseTrapDecision(ctx, &run.RaiseTrapDecisionReq{
		CardID:   "card-1",
		Prompt:   "Approve release?",
		TrapType: "human",
		TrapName: "release",
		TrapOptions: []run.TrapOption{
			{ID: "approve", Label: "Approve", RequireFeedback: true},
			{ID: "reject", Label: "Reject"},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, run.StatusWaitingHuman, raised.Status)

	_, err = nodeActor.EnqueueInterjection(ctx, &run.EnqueueInterjectionReq{Message: "just approve it"})
	require.ErrorIs(t, err, run.ErrInvalidDecision)

	_, err = nodeActor.SubmitDecision(ctx, &run.SubmitDecisionReq{CardID: "card-1", SelectedOption: "maybe"})
	require.ErrorIs(t, err, run.ErrInvalidDecision)
	_, err = nodeActor.SubmitDecision(ctx, &run.SubmitDecisionReq{CardID: "card-1", SelectedOption: "approve"})
	require.ErrorIs(t, err, run.ErrInvalidInput)
	require.ErrorIs(t, err, run.ErrInvalidDecision)

	answered, err := nodeActor.SubmitDecision(ctx, &run.SubmitDecisionReq{
		CardID:         "card-1",
		SelectedOption: "approve",
		AnswerText:     "LGTM",
	})
	require.NoError(t, err)
	require.True(t, answered.Accepted)
	require.Equal(t, run.DecisionStatusAnswered, answered.Card.Status)

	_, err = nodeActor.SubmitDecision(ctx, &run.SubmitDecisionReq{
		CardID:         "card-1",
		SelectedOption: "approve",
		AnswerText:     "LGTM",
	})
	require.ErrorIs(t, err, run.ErrInvalidDecision, "duplicate/stale decision replay must be rejected")

	staleReport, err := nodeActor.ReportNodeOutcome(ctx, &runner.NodeOutcomeReport{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    epoch - 1,
		Outcome:  runner.NodeOutcome{Status: runner.StatusSucceeded},
	})
	require.NoError(t, err)
	assert.False(t, staleReport.Accepted, "stale-epoch outcome must not be accepted")
	assert.True(t, staleReport.StaleEpoch, "stale-epoch outcome must report StaleEpoch")

	report, err := nodeActor.ReportNodeOutcome(ctx, &runner.NodeOutcomeReport{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    epoch,
		Outcome:  runner.NodeOutcome{Status: runner.StatusSucceeded},
	})
	require.NoError(t, err)
	require.True(t, report.Accepted, "outcome report rejected: %+v", report)
	_, err = nodeActor.EnqueueInterjection(ctx, &run.EnqueueInterjectionReq{Message: "retry please"})
	require.ErrorIs(t, err, run.ErrInvalidState)
}
