package node_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// arbitrationDecisionFixture builds the frozen duo_review payload slice 156 hands to the node.
func arbitrationDecisionFixture(override bool) *runner.ArbitrationDecisionPayload {
	payload := &runner.ArbitrationDecisionPayload{
		TriggerRound:      2,
		FailedCriteria:    []string{"tests_pass"},
		QCSummary:         "QC round 2 returned revise",
		IsOverrideConfirm: override,
		Expert1: &session.ArbitratorOpinion{
			ExpertRole:      "expert1",
			Verdict:         session.ArbitratorVerdictUpholdQC,
			FailedCriteria:  []string{"tests_pass"},
			RootCause:       "no table tests",
			RemediationPlan: "add table-driven tests",
			Summary:         "QC is right",
		},
		Expert2: &session.ArbitratorOpinion{
			ExpertRole: "expert2",
			Verdict:    session.ArbitratorVerdictOverruleQC,
			Evidence: []session.ArbitratorEvidence{
				{File: "internal/worker/runner/worker_runner.go", Line: 42, Quote: "covered"},
			},
			RootCause:       "QC misread the diff",
			RemediationPlan: "ship e2 unchanged",
			Summary:         "QC is wrong",
		},
		ResultJSON:      json.RawMessage(`{"status":"e2","summary":"work complete"}`),
		CheckpointSeq:   2,
		FinalSHA:        strings.Repeat("6", 40),
		HasArtifacts:    true,
		ArtifactsSHA256: strings.Repeat("a", 64),
	}
	if override {
		payload.RouteReason = string(session.ArbitrationActionConfirmOverrideHuman)
	} else {
		payload.RouteReason = string(session.ArbitrationActionEscalateSplitHuman)
		payload.SplitReason = session.ArbitrationSplitReasonVerdictConflict
	}
	return payload
}

// pauseForArbitration drives one dispatched node into WAITING_HUMAN with an arbitration payload and
// returns the created card plus the persisted state snapshot.
func pauseForArbitration(t *testing.T, rig *testRig, runID, nodeAddr string, override bool) (node.DecisionCard, *node.GetNodeStateResp) {
	t.Helper()
	return pauseForArbitrationWithPayload(t, rig, runID, nodeAddr, arbitrationDecisionFixture(override))
}

func pauseForArbitrationWithPayload(
	t *testing.T,
	rig *testRig,
	runID, nodeAddr string,
	payload *runner.ArbitrationDecisionPayload,
) (node.DecisionCard, *node.GetNodeStateResp) {
	t.Helper()
	ctx := context.Background()
	start, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, start.Status)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)

	resp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     start.Epoch,
		LeaseID:   state.LeaseID,
		ProcessID: state.WorkerProcessID,
		Outcome: runner.NodeOutcome{
			Status:              runner.StatusWaitingHuman,
			PauseReason:         "duo_review paused",
			ArbitrationDecision: payload,
		},
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	require.NotNil(t, resp.DecisionCard)

	state, err = rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	return *resp.DecisionCard, state
}

func exhaustedArbitrationDecisionFixture() *runner.ArbitrationDecisionPayload {
	return &runner.ArbitrationDecisionPayload{
		TriggerRound:      4,
		RouteReason:       "duo_review arbitration budget exhausted after 2 of 2 consultations",
		IsBudgetExhausted: true,
		ArbitrationsUsed:  2,
		MaxArbitrations:   2,
		FailedCriteria:    []string{"quality"},
		QCSummary:         "QC round 4 returned revise",
		ResultJSON:        json.RawMessage(`{"status":"e2","summary":"work complete"}`),
		CheckpointSeq:     2,
		FinalSHA:          strings.Repeat("6", 40),
	}
}

func lastStartRequest(t *testing.T, rig *testRig) daemon.StartNodeRequest {
	t.Helper()
	rig.workers.mu.Lock()
	defer rig.workers.mu.Unlock()
	require.NotEmpty(t, rig.workers.startCalls)
	return rig.workers.startCalls[len(rig.workers.startCalls)-1].Req
}

// TestNodeActor_ReportNodeOutcomeBuildsArbitrationCard pins slice 157's card contract: the duo_review
// payload becomes a release-gate arbitration card with a fixed option set and the payload mirrored
// for the dashboard, even when a free-text decision request rides along.
func TestNodeActor_ReportNodeOutcomeBuildsArbitrationCard(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		override    bool
		wantOptions []string
		wantRec     string
	}{
		{
			name:        "override confirmation",
			override:    true,
			wantOptions: []string{"approve_e2", "clarify_and_rework"},
			wantRec:     "approve_e2",
		},
		{
			name:        "split verdict",
			override:    false,
			wantOptions: []string{"approve_e2", "adopt_expert1", "adopt_expert2", "clarify_and_rework"},
			wantRec:     "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runID := "run-arb-card-" + strings.ReplaceAll(tc.name, " ", "-")
			nodeAddr := "worker.arb"
			rig := newTestRig(t, runID, nodeAddr)

			card, state := pauseForArbitration(t, rig, runID, nodeAddr, tc.override)

			assert.Equal(t, node.StatusWaitingHuman, state.Status)
			assert.Equal(t, node.DecisionKindArbitration, card.Kind)
			assert.Equal(t, node.DecisionStatusPending, card.Status)
			assert.Equal(t, tc.wantOptions, card.Options)
			assert.Equal(t, tc.wantRec, card.Recommended)
			assert.Equal(t, session.DecisionCategoryReleaseGate, card.Category)
			assert.Equal(t, []string{"qc", "duo-review"}, card.Tags)
			assert.NotEmpty(t, card.Question)
			assert.NotEmpty(t, card.Context)
			assert.Contains(t, card.Context, "round 2")
			assert.NotEmpty(t, card.PauseReason)
			require.NotNil(t, card.Arbitration)
			assert.Equal(t, uint64(2), card.Arbitration.CheckpointSeq)
			assert.Equal(t, strings.Repeat("6", 40), card.Arbitration.FinalSHA)
			assert.True(t, card.Arbitration.HasArtifacts)
			assert.Equal(t, strings.Repeat("a", 64), card.Arbitration.ArtifactsSHA256)

			require.NotNil(t, card.Arbitration)
			payload := arbitrationDecisionFixture(tc.override)
			assert.Equal(t, payload.TriggerRound, card.Arbitration.TriggerRound)
			assert.Equal(t, payload.RouteReason, card.Arbitration.RouteReason)
			assert.Equal(t, payload.SplitReason, card.Arbitration.SplitReason)
			assert.Equal(t, payload.IsOverrideConfirm, card.Arbitration.IsOverrideConfirm)
			assert.Equal(t, payload.FailedCriteria, card.Arbitration.FailedCriteria)
			assert.Equal(t, payload.QCSummary, card.Arbitration.QCSummary)
			assert.Equal(t, payload.ResultJSON, card.Arbitration.ResultJSON)
			require.NotNil(t, card.Arbitration.Expert1)
			require.NotNil(t, card.Arbitration.Expert2)
			assert.Equal(t, "expert1", card.Arbitration.Expert1.ExpertRole)
			assert.Equal(t, "expert2", card.Arbitration.Expert2.ExpertRole)
			assert.Equal(t, "ship e2 unchanged", card.Arbitration.Expert2.RemediationPlan)

			require.Len(t, state.DecisionCards, 1)
			assert.Equal(t, node.DecisionKindArbitration, state.DecisionCards[0].Kind)
			require.NotEmpty(t, state.Conversation)
			last := state.Conversation[len(state.Conversation)-1]
			assert.Equal(t, string(node.DecisionKindArbitration), last.DecisionKind)
			assert.Equal(t, card.CardID, last.CardID)
		})
	}
}

func TestNodeActor_ReportNodeOutcomeBuildsExhaustedArbitrationCard(t *testing.T) {
	t.Parallel()

	runID := "run-arb-card-exhausted"
	nodeAddr := "worker.arb"
	rig := newTestRig(t, runID, nodeAddr)
	card, state := pauseForArbitrationWithPayload(t, rig, runID, nodeAddr, exhaustedArbitrationDecisionFixture())

	assert.Equal(t, node.StatusWaitingHuman, state.Status)
	assert.Equal(t, node.DecisionKindArbitration, card.Kind)
	assert.Equal(t, []string{"approve_e2", "clarify_and_rework", "fail"}, card.Options)
	assert.Empty(t, card.Recommended)
	assert.Contains(t, card.Question, "2/2")
	assert.Contains(t, card.Context, "arbitration budget exhausted (2/2)")
	require.NotNil(t, card.Arbitration)
	assert.True(t, card.Arbitration.IsBudgetExhausted)
	assert.Equal(t, 2, card.Arbitration.ArbitrationsUsed)
	assert.Equal(t, 2, card.Arbitration.MaxArbitrations)
}

func TestNodeActor_SubmitDecisionArbitrationFailPersistsDirective(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	runID := "run-arb-fail"
	nodeAddr := "worker.arb"
	rig := newTestRig(t, runID, nodeAddr)
	card, state := pauseForArbitrationWithPayload(t, rig, runID, nodeAddr, exhaustedArbitrationDecisionFixture())

	answered, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "fail",
	})
	require.NoError(t, err)
	require.NotNil(t, answered.Card)
	assert.Equal(t, node.DecisionStatusAnswered, answered.Card.Status)
	assert.Equal(t, state.CurrentEpoch+1, answered.Epoch)
	assert.Equal(t, node.StatusRunning, answered.Status)
	assert.True(t, answered.AutoResumed)

	req := lastStartRequest(t, rig)
	require.NotNil(t, req.ArbitrationDirective)
	assert.Equal(t, runner.ArbitrationDirectiveFail, req.ArbitrationDirective.Action)
	assert.Equal(t, 4, req.ArbitrationDirective.TriggerRound)
	assert.Empty(t, req.ArbitrationDirective.SelectedExpertRole)
	assert.Empty(t, req.ArbitrationDirective.SelectedPlan)
	assert.True(t, req.ArbitrationCompleted)
}

func TestNodeActor_SubmitDecisionExhaustedArbitrationApproveE2PersistsFingerprint(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	runID := "run-arb-exhausted-approve"
	nodeAddr := "worker.arb"
	rig := newTestRig(t, runID, nodeAddr)
	card, state := pauseForArbitrationWithPayload(t, rig, runID, nodeAddr, exhaustedArbitrationDecisionFixture())

	answered, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "approve_e2",
	})
	require.NoError(t, err)
	require.NotNil(t, answered.Card)
	assert.Equal(t, state.CurrentEpoch+1, answered.Epoch)

	req := lastStartRequest(t, rig)
	require.NotNil(t, req.ArbitrationDirective)
	assert.Equal(t, runner.ArbitrationDirectiveApproveE2, req.ArbitrationDirective.Action)
	assert.JSONEq(t, string(exhaustedArbitrationDecisionFixture().ResultJSON), string(req.ArbitrationDirective.ResultJSON))
	assert.Equal(t, uint64(2), req.ArbitrationDirective.CheckpointSeq)
	assert.Equal(t, strings.Repeat("6", 40), req.ArbitrationDirective.FinalSHA)
	assert.True(t, req.ArbitrationCompleted)
}

// TestNodeActor_ArbitrationCardWinsOverDecisionRequest proves a payload can never degrade into a
// free-text request_decision card when both fields are present.
func TestNodeActor_ArbitrationCardWinsOverDecisionRequest(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	runID := "run-arb-precedence"
	nodeAddr := "worker.arb"
	rig := newTestRig(t, runID, nodeAddr)

	start, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)

	resp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     start.Epoch,
		LeaseID:   state.LeaseID,
		ProcessID: state.WorkerProcessID,
		Outcome: runner.NodeOutcome{
			Status:              runner.StatusWaitingHuman,
			DecisionRequest:     &session.DecisionRequest{Question: "free text?"},
			ArbitrationDecision: arbitrationDecisionFixture(false),
		},
	})
	require.NoError(t, err)
	require.NotNil(t, resp.DecisionCard)
	assert.Equal(t, node.DecisionKindArbitration, resp.DecisionCard.Kind)
	assert.Equal(t, []string{"approve_e2", "adopt_expert1", "adopt_expert2", "clarify_and_rework"}, resp.DecisionCard.Options)
}

// TestNodeActor_SubmitDecisionArbitrationRejectsInvalidOptions pins the fail-closed validation:
// every rejection wraps both ErrInvalidInput and ErrInvalidDecision, which the REST layer maps to
// HTTP 400, and mutates nothing.
func TestNodeActor_SubmitDecisionArbitrationRejectsInvalidOptions(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	runID := "run-arb-invalid"
	nodeAddr := "worker.arb"
	rig := newTestRig(t, runID, nodeAddr)
	card, state := pauseForArbitration(t, rig, runID, nodeAddr, true)
	baselineEpoch := state.CurrentEpoch

	for _, option := range []string{"adopt_expert1", "adopt_expert2", "bogus"} {
		resp, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
			CardID:         card.CardID,
			SelectedOption: option,
		})
		require.Error(t, err, "option %q must be rejected on an override-confirm card", option)
		assert.Nil(t, resp)
		assert.ErrorIs(t, err, node.ErrInvalidInput)
		assert.ErrorIs(t, err, node.ErrInvalidDecision)
		assert.Contains(t, err.Error(), "invalid arbitration option")

		current, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
		require.NoError(t, err)
		assert.Equal(t, baselineEpoch, current.CurrentEpoch)
		assert.Equal(t, node.StatusWaitingHuman, current.Status)
		require.Len(t, current.DecisionCards, 1)
		assert.Equal(t, node.DecisionStatusPending, current.DecisionCards[0].Status)
	}
}

// TestNodeActor_SubmitDecisionArbitrationClarifyRequiresAnswerText proves clarify_and_rework is the
// only option with a mandatory answer_text and that the trimmed text becomes human feedback.
func TestNodeActor_SubmitDecisionArbitrationClarifyRequiresAnswerText(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	runID := "run-arb-clarify"
	nodeAddr := "worker.arb"
	rig := newTestRig(t, runID, nodeAddr)
	card, childState := pauseForArbitration(t, rig, runID, nodeAddr, false)

	_, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "clarify_and_rework",
		AnswerText:     "   ",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, node.ErrInvalidInput)
	assert.ErrorIs(t, err, node.ErrInvalidDecision)
	assert.Contains(t, err.Error(), "clarify_and_rework requires non-empty answer_text")

	answered, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "clarify_and_rework",
		AnswerText:     "  the spec allows either shape  ",
	})
	require.NoError(t, err)
	require.NotNil(t, answered.Card)
	assert.Equal(t, node.DecisionStatusAnswered, answered.Card.Status)
	assert.Equal(t, "clarify_and_rework", answered.Card.SelectedOption)
	assert.Equal(t, "the spec allows either shape", answered.Card.AnswerText)
	assert.Equal(t, childState.CurrentEpoch+1, answered.Epoch)
	assert.Equal(t, node.StatusRunning, answered.Status)
	assert.True(t, answered.AutoResumed)

	req := lastStartRequest(t, rig)
	require.NotNil(t, req.ArbitrationDirective)
	assert.Equal(t, runner.ArbitrationDirectiveClarifyAndRework, req.ArbitrationDirective.Action)
	assert.Equal(t, "the spec allows either shape", req.ArbitrationDirective.HumanFeedback)
	assert.Equal(t, 2, req.ArbitrationDirective.TriggerRound)
	assert.Empty(t, req.ArbitrationDirective.SelectedExpertRole)
	assert.Empty(t, req.ArbitrationDirective.SelectedPlan)
	assert.True(t, req.ArbitrationCompleted)
}

// TestNodeActor_SubmitDecisionArbitrationAdoptExpertPersistsDirective covers both adopt options.
func TestNodeActor_SubmitDecisionArbitrationAdoptExpertPersistsDirective(t *testing.T) {
	t.Parallel()

	tests := []struct {
		option       string
		wantRole     string
		wantPlan     string
		wantAction   runner.ArbitrationDirectiveAction
		wantEpochAdd uint64
	}{
		{
			option:       "adopt_expert1",
			wantRole:     "expert1",
			wantPlan:     "add table-driven tests",
			wantAction:   runner.ArbitrationDirectiveAdoptExpert1,
			wantEpochAdd: 1,
		},
		{
			option:       "adopt_expert2",
			wantRole:     "expert2",
			wantPlan:     "ship e2 unchanged",
			wantAction:   runner.ArbitrationDirectiveAdoptExpert2,
			wantEpochAdd: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.option, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			runID := "run-arb-" + tc.option
			nodeAddr := "worker.arb"
			rig := newTestRig(t, runID, nodeAddr)
			card, state := pauseForArbitration(t, rig, runID, nodeAddr, false)

			answered, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
				CardID:         card.CardID,
				SelectedOption: tc.option,
				AnswerText:     "  keep it minimal  ",
			})
			require.NoError(t, err)
			require.NotNil(t, answered.Card)
			assert.Equal(t, node.DecisionStatusAnswered, answered.Card.Status)
			assert.Equal(t, state.CurrentEpoch+tc.wantEpochAdd, answered.Epoch)

			req := lastStartRequest(t, rig)
			require.NotNil(t, req.ArbitrationDirective)
			assert.Equal(t, tc.wantAction, req.ArbitrationDirective.Action)
			assert.Equal(t, tc.wantRole, req.ArbitrationDirective.SelectedExpertRole)
			assert.Equal(t, tc.wantPlan, req.ArbitrationDirective.SelectedPlan)
			assert.Equal(t, "keep it minimal", req.ArbitrationDirective.HumanFeedback)
			assert.Equal(t, 2, req.ArbitrationDirective.TriggerRound)
			assert.Nil(t, req.ArbitrationDirective.ResultJSON)
			assert.True(t, req.ArbitrationCompleted)
		})
	}
}

// TestNodeActor_SubmitDecisionArbitrationApproveE2PersistsResultJSON proves the approve shortcut
// carries the exact e2 ResultJSON the runner must replay.
func TestNodeActor_SubmitDecisionArbitrationApproveE2PersistsResultJSON(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	runID := "run-arb-approve"
	nodeAddr := "worker.arb"
	rig := newTestRig(t, runID, nodeAddr)
	card, state := pauseForArbitration(t, rig, runID, nodeAddr, true)

	answered, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "approve_e2",
	})
	require.NoError(t, err)
	require.NotNil(t, answered.Card)
	assert.Equal(t, node.DecisionStatusAnswered, answered.Card.Status)
	assert.Equal(t, "approve_e2", answered.Card.SelectedOption)
	assert.Equal(t, state.CurrentEpoch+1, answered.Epoch)

	req := lastStartRequest(t, rig)
	require.NotNil(t, req.ArbitrationDirective)
	assert.Equal(t, runner.ArbitrationDirectiveApproveE2, req.ArbitrationDirective.Action)
	assert.JSONEq(t, string(arbitrationDecisionFixture(true).ResultJSON), string(req.ArbitrationDirective.ResultJSON))
	assert.Equal(t, uint64(2), req.ArbitrationDirective.CheckpointSeq)
	assert.Equal(t, strings.Repeat("6", 40), req.ArbitrationDirective.FinalSHA)
	assert.True(t, req.ArbitrationDirective.HasArtifacts)
	assert.Equal(t, strings.Repeat("a", 64), req.ArbitrationDirective.ArtifactsSHA256)
	assert.True(t, req.ArbitrationCompleted)
}

// TestNodeActor_ApproveE2RejectsLegacyCardMissingFingerprint proves a card persisted before the
// strict checkpoint binding existed cannot approve e2: SubmitDecision rejects it before any epoch
// bump or dispatch.
func TestNodeActor_ApproveE2RejectsLegacyCardMissingFingerprint(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	runID := "run-arb-legacy"
	nodeAddr := "worker.arb"
	rig := newTestRig(t, runID, nodeAddr)
	start, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)

	legacy := arbitrationDecisionFixture(true)
	legacy.CheckpointSeq = 0
	legacy.FinalSHA = ""
	legacy.HasArtifacts = false
	legacy.ArtifactsSHA256 = ""
	outcome, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     start.Epoch,
		LeaseID:   state.LeaseID,
		ProcessID: state.WorkerProcessID,
		Outcome: runner.NodeOutcome{
			Status:              runner.StatusWaitingHuman,
			PauseReason:         "legacy arbitration pause",
			ArbitrationDecision: legacy,
		},
	})
	require.NoError(t, err)
	require.NotNil(t, outcome.DecisionCard)

	_, err = rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         outcome.DecisionCard.CardID,
		SelectedOption: "approve_e2",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fingerprint")

	after, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, node.StatusWaitingHuman, after.Status)
	assert.Equal(t, start.Epoch, after.CurrentEpoch, "a rejected legacy directive must not bump the epoch")
	require.Len(t, after.DecisionCards, 1)
	assert.Equal(t, node.DecisionStatusPending, after.DecisionCards[0].Status)
}

// TestNodeActor_ArbitrationPendingBlocksBoardChat proves free-form board chat can never answer the
// arbitration gate: both ingress paths refuse and nothing is persisted.
func TestNodeActor_ArbitrationPendingBlocksBoardChat(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	runID := "run-arb-chat"
	nodeAddr := "worker.arb"
	rig := newTestRig(t, runID, nodeAddr)
	card, state := pauseForArbitration(t, rig, runID, nodeAddr, false)

	resp, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{
		ID:      "human-1",
		Message: "just approve it",
		Target:  session.InterjectionTargetWorker,
	})
	require.Error(t, err)
	assert.Nil(t, resp)
	assert.ErrorIs(t, err, node.ErrInvalidDecision)
	assert.Contains(t, err.Error(), string(node.DecisionKindArbitration))

	after, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Empty(t, after.PendingInterjections)
	assert.Equal(t, state.CurrentEpoch, after.CurrentEpoch)
	assert.Equal(t, node.StatusWaitingHuman, after.Status)
	require.Len(t, after.DecisionCards, 1)
	assert.Equal(t, card.CardID, after.DecisionCards[0].CardID)
	assert.Equal(t, node.DecisionStatusPending, after.DecisionCards[0].Status)
	conversationLen := len(after.Conversation)

	posted, err := rig.actor.PostBoardMessage(ctx, &node.PostBoardMessageReq{
		Epoch: after.CurrentEpoch,
		Text:  "agent thinks it is done",
	})
	require.NoError(t, err)
	require.NotNil(t, posted)
	assert.Equal(t, "INVALID_STATE", posted.ErrorCode)
	assert.Contains(t, posted.ErrorMessage, string(node.DecisionKindArbitration))

	after, err = rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Len(t, after.Conversation, conversationLen)
	require.Len(t, after.DecisionCards, 1)
	assert.Equal(t, node.DecisionStatusPending, after.DecisionCards[0].Status)
}

// TestNodeActor_ArbitrationDirectiveClearsOnNewPauseKeepsCompleted pins the cleanup contract: a new
// WAITING_HUMAN (e3 asking its own question) drops the stale directive but remembers that the single
// arbitration already ran.
func TestNodeActor_ArbitrationDirectiveClearsOnNewPauseKeepsCompleted(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	runID := "run-arb-cleanup"
	nodeAddr := "worker.arb"
	rig := newTestRig(t, runID, nodeAddr)
	card, _ := pauseForArbitration(t, rig, runID, nodeAddr, true)

	answered, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "approve_e2",
	})
	require.NoError(t, err)
	require.NotNil(t, lastStartRequest(t, rig).ArbitrationDirective)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, state.Status)

	paused, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     answered.Epoch,
		LeaseID:   state.LeaseID,
		ProcessID: state.WorkerProcessID,
		Outcome: runner.NodeOutcome{
			Status:          runner.StatusWaitingHuman,
			DecisionRequest: &session.DecisionRequest{Question: "e3 follow-up?", Options: []string{"continue"}},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, paused.DecisionCard)
	assert.Equal(t, node.DecisionKindRequestDecision, paused.DecisionCard.Kind)

	answeredFollowUp, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         paused.DecisionCard.CardID,
		SelectedOption: "continue",
	})
	require.NoError(t, err)
	assert.Equal(t, answered.Epoch+1, answeredFollowUp.Epoch)

	req := lastStartRequest(t, rig)
	assert.Nil(t, req.ArbitrationDirective, "a new human pause must drop the consumed directive")
	assert.True(t, req.ArbitrationCompleted, "the single-arbitration marker survives later pauses")
}

// TestNodeActor_ArbitrationDirectiveSurvivesWorkerCrashRetry proves OnWorkerDead re-dispatches the
// same directive instead of silently losing the human ruling.
func TestNodeActor_ArbitrationDirectiveSurvivesWorkerCrashRetry(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	runID := "run-arb-crash"
	nodeAddr := "worker.arb"
	rig := newTestRig(t, runID, nodeAddr)
	card, _ := pauseForArbitration(t, rig, runID, nodeAddr, false)

	answered, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "adopt_expert2",
	})
	require.NoError(t, err)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, state.Status)
	deadLease := state.LeaseID

	dead, err := rig.actor.OnWorkerDead(ctx, &registry.WorkerDeadNotification{
		ProcessID: state.WorkerProcessID,
		AppID:     state.WorkerAppID,
		LeaseID:   deadLease,
		Reason:    "worker crashed",
	})
	require.NoError(t, err)
	assert.True(t, dead.Handled)
	assert.Equal(t, answered.Epoch+1, dead.Epoch)

	req := lastStartRequest(t, rig)
	require.NotNil(t, req.ArbitrationDirective)
	assert.Equal(t, runner.ArbitrationDirectiveAdoptExpert2, req.ArbitrationDirective.Action)
	assert.Equal(t, "expert2", req.ArbitrationDirective.SelectedExpertRole)
	assert.Equal(t, "ship e2 unchanged", req.ArbitrationDirective.SelectedPlan)
	assert.True(t, req.ArbitrationCompleted)
}

// TestNodeActor_ResetForRerunClearsArbitrationState proves a rerun can never replay a stale ruling
// and re-arms the single-arbitration budget.
func TestNodeActor_ResetForRerunClearsArbitrationState(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	runID := "run-arb-reset"
	nodeAddr := "worker.arb"
	rig := newTestRig(t, runID, nodeAddr)
	card, _ := pauseForArbitration(t, rig, runID, nodeAddr, true)

	_, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "approve_e2",
	})
	require.NoError(t, err)
	require.NotNil(t, lastStartRequest(t, rig).ArbitrationDirective)

	reset, err := rig.actor.ResetForRerun(ctx, &node.ResetForRerunReq{})
	require.NoError(t, err)
	assert.Equal(t, node.StatusPending, reset.Status)

	_, err = rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)

	req := lastStartRequest(t, rig)
	assert.Nil(t, req.ArbitrationDirective)
	assert.False(t, req.ArbitrationCompleted)
}

// TestNodeActor_AdvanceForReworkClearsArbitrationState proves the rework path drops both the ruling
// and the completed marker, so a fresh arbitration round is possible.
func TestNodeActor_AdvanceForReworkClearsArbitrationState(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	runID := "run-arb-rework"
	nodeAddr := "worker.arb"
	rig := newTestRig(t, runID, nodeAddr)
	card, _ := pauseForArbitration(t, rig, runID, nodeAddr, false)

	_, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "adopt_expert1",
	})
	require.NoError(t, err)
	require.NotNil(t, lastStartRequest(t, rig).ArbitrationDirective)

	rework, err := rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{Reason: "adopt expert1 plan"})
	require.NoError(t, err)
	assert.Equal(t, node.StatusPending, rework.Status)

	_, err = rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)

	req := lastStartRequest(t, rig)
	assert.Nil(t, req.ArbitrationDirective)
	assert.False(t, req.ArbitrationCompleted)
}

// TestNodeActor_TerminalStatusClearsDirectiveKeepsCompleted proves a finished node never carries a
// stale ruling into a later resume while still remembering that the single arbitration already ran.
func TestNodeActor_TerminalStatusClearsDirectiveKeepsCompleted(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	runID := "run-arb-terminal"
	nodeAddr := "worker.arb"
	rig := newTestRig(t, runID, nodeAddr)
	card, _ := pauseForArbitration(t, rig, runID, nodeAddr, true)

	answered, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "approve_e2",
	})
	require.NoError(t, err)
	require.NotNil(t, lastStartRequest(t, rig).ArbitrationDirective)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)

	done, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     answered.Epoch,
		LeaseID:   state.LeaseID,
		ProcessID: state.WorkerProcessID,
		Outcome: runner.NodeOutcome{
			Status:     runner.StatusSucceeded,
			CommitSHA:  strings.Repeat("a", 40),
			ResultJSON: json.RawMessage(`{"ok":true}`),
		},
	})
	require.NoError(t, err)
	require.True(t, done.Accepted)
	assert.Equal(t, node.StatusSucceeded, done.Status)

	_, err = rig.actor.StartOrResume(ctx, &node.StartOrResumeReq{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Namespace:   "default",
		RepoURL:     "https://example.com/repo.git",
		BasedSource: "main",
		BaseSHA:     strings.Repeat("a", 40),
		ForceResume: true,
	})
	require.NoError(t, err)

	req := lastStartRequest(t, rig)
	assert.Nil(t, req.ArbitrationDirective, "a terminal node must not replay its ruling")
	assert.True(t, req.ArbitrationCompleted, "the single-arbitration marker survives the terminal status")
}
