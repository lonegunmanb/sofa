package session

import (
	"context"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPolicy280aHandoffPolicyResolveDefaults(t *testing.T) {
	resolved := resolveHandoffPolicy(&HandoffPolicy{})
	assert.Equal(t, DefaultMaxHandoffRotations, resolved.MaxRotations)
	assert.Equal(t, handoffDrainingAdvisory, resolved.DrainingAdvisory)
	assert.Equal(t, resolved.DrainingAdvisory, resolved.TurnPromptGuidance)
	assert.Equal(t, handoffReadOnlyDenyReason, resolved.ReadOnlyDenyReason)
	assert.Equal(t, handoffGraceExhaustedDenyReason, resolved.GraceExhaustedDenyReason)
	assert.Equal(t, handoffCheckpointReadyDenyReason, resolved.CheckpointReadyDenyReason)

	for _, text := range []string{
		resolved.DrainingAdvisory,
		resolved.TurnPromptGuidance,
		resolved.ReadOnlyDenyReason,
		resolved.GraceExhaustedDenyReason,
		resolved.CheckpointReadyDenyReason,
	} {
		lower := strings.ToLower(text)
		assert.NotContains(t, lower, "sofa_")
		assert.NotContains(t, lower, "qc")
	}
}

func TestPolicy280aHandoffPromptGuidanceAndGraceEscalation(t *testing.T) {
	gates := newTestGateController(GateControllerConfig{
		HandoffPolicy: HandoffPolicy{
			StructuredHandoffOnly:     true,
			MaxRotations:              2,
			DrainingAdvisory:          "drain advisory",
			TurnPromptGuidance:        "turn guidance",
			GraceExhaustedDenyReason:  "grace exhausted",
			CheckpointReadyDenyReason: "checkpoint ready",
		},
	})
	setDraining := func(grace int, ready bool) {
		gates.mu.Lock()
		gates.handoffDraining = true
		gates.governor.SetHandoffDraining(true)
		gates.governor.handoffGraceRemaining = grace
		gates.governor.handoffCheckpointReady = ready
		gates.mu.Unlock()
	}

	setDraining(3, false)
	assert.Equal(t, "turn guidance", gates.HandoffPromptGuidance())
	assert.True(t, gates.StructuredHandoffOnly())

	setDraining(0, false)
	assert.Equal(t, "turn guidance\ngrace exhausted", gates.HandoffPromptGuidance())

	setDraining(3, true)
	assert.Empty(t, gates.HandoffPromptGuidance())

	fallback := newTestGateController(GateControllerConfig{
		HandoffPolicy: HandoffPolicy{StructuredHandoffOnly: true, DrainingAdvisory: "drain only"},
	})
	fallback.mu.Lock()
	fallback.handoffDraining = true
	fallback.governor.SetHandoffDraining(true)
	fallback.governor.handoffGraceRemaining = 2
	fallback.mu.Unlock()
	assert.Equal(t, "drain only", fallback.HandoffPromptGuidance())

	var nilGates *GateController
	assert.False(t, nilGates.IsReadOnlyCheckpointRole())
	assert.False(t, nilGates.StructuredHandoffOnly())
	assert.Empty(t, nilGates.HandoffPromptGuidance())
	nilGates.SetReadOnlyCheckpointRole(true)
	nilGates.SetNoChangeGuidanceNote("ignored")
}

func TestPolicy280aStructuredHandoffOverridesReadOnlyExemption(t *testing.T) {
	plain := newTestGateController(GateControllerConfig{
		ReadOnlyCheckpointRole: true,
		PermissionMode:         readOnlyPermissionMode,
	})
	assert.True(t, plain.governor.exemptReadOnly)

	structured := newTestGateController(GateControllerConfig{
		ReadOnlyCheckpointRole: true,
		PermissionMode:         readOnlyPermissionMode,
		HandoffPolicy:          HandoffPolicy{StructuredHandoffOnly: true},
	})
	assert.False(t, structured.governor.exemptReadOnly)
	assert.True(t, structured.governor.HandoffDraining() == false)
}

func TestPolicy280aLockedPhasePolicyEmptyAllowListNeverAllowsHandoffKind(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{LockedPhasePolicy: &LockedPhasePolicy{}})
	require.True(t, gates.LockedPhaseActive())

	allowed := gates.WrapHostTool("locked_phase_tool", HostToolLockedPhase, "", func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "allowed"}, nil
	})
	out, err := allowed(ctx, runtime.ToolInvocation{ToolCallID: "call-allowed", ToolName: "locked_phase_tool"})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultSuccess, out.ResultType)

	denied := gates.WrapHostTool("pause_for_human", HostToolHandoff, "", func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "unexpected"}, nil
	})
	out, err = denied(ctx, runtime.ToolInvocation{ToolCallID: "call-denied", ToolName: "pause_for_human"})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultFailure, out.ResultType)
	assert.Contains(t, out.TextResultForLLM, "negotiation phase active")

	policy := LockedPhasePolicy{
		AllowedHostTools:         []string{"explicit_tool"},
		ToolLockDenialReason:     "custom lock",
		HostToolLockDenialReason: "host %q locked",
	}
	assert.True(t, policy.AllowsHostToolKind("explicit_tool", HostToolBusiness))
	assert.False(t, policy.AllowsHostToolKind("other", HostToolHandoff))
	assert.Equal(t, "custom lock", policy.DenyReason())
	assert.Equal(t, `host "other" locked`, policy.HostDenyReason("other"))
	assert.Equal(t, defaultLockedPhaseDenyReason, (LockedPhasePolicy{}).DenyReason())
	assert.Contains(t, (LockedPhasePolicy{}).HostDenyReason("other"), "negotiation phase active")
}

func TestPolicy280aNonEmptyAllowListIsExhaustive(t *testing.T) {
	ctx := context.Background()
	policy := LockedPhasePolicy{AllowedHostTools: []string{"allowed_review"}}
	gates := newTestGateController(GateControllerConfig{LockedPhasePolicy: &policy})
	allowedRuns, otherRuns := 0, 0
	allowed := gates.WrapHostTool("allowed_review", HostToolLockedPhase, "", func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		allowedRuns++
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "allowed"}, nil
	})
	other := gates.WrapHostTool("other_review", HostToolLockedPhase, "", func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		otherRuns++
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "other"}, nil
	})
	out, err := allowed(ctx, runtime.ToolInvocation{ToolCallID: "call-allowed", ToolName: "allowed_review"})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
	out, err = other(ctx, runtime.ToolInvocation{ToolCallID: "call-other", ToolName: "other_review"})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultFailure, out.ResultType)
	assert.Contains(t, out.TextResultForLLM, "negotiation phase active")
	assert.Equal(t, 1, allowedRuns)
	assert.Zero(t, otherRuns)

	handoffPolicy := LockedPhasePolicy{AllowedHostTools: []string{"explicit_handoff"}}
	gates = newTestGateController(GateControllerConfig{LockedPhasePolicy: &handoffPolicy})
	handoff := gates.WrapHostTool("explicit_handoff", HostToolHandoff, "", func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "handoff allowed"}, nil
	})
	out, err = handoff(ctx, runtime.ToolInvocation{ToolCallID: "call-handoff", ToolName: "explicit_handoff"})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultSuccess, out.ResultType)

	empty := LockedPhasePolicy{}
	assert.True(t, empty.AllowsHostToolKind("any_locked", HostToolLockedPhase))
	assert.False(t, empty.AllowsHostToolKind("pause_for_human", HostToolHandoff))
}

func TestPolicy280aHandoffExemptToolsApplyToPreToolAndHostToolGates(t *testing.T) {
	gates := newTestGateController(GateControllerConfig{
		HandoffPolicy: HandoffPolicy{
			StructuredHandoffOnly: true,
			ExemptTools:           []string{"exempt_tool"},
		},
	})
	gates.mu.Lock()
	gates.handoffDraining = true
	gates.governor.SetHandoffDraining(true)
	gates.governor.handoffGraceRemaining = 3
	gates.mu.Unlock()

	assert.True(t, gates.handoffExemptToolLocked("exempt_tool"))
	assert.True(t, gates.isHostToolExemptFromHandoffLocked("exempt_tool", HostToolBusiness))
	assert.False(t, gates.isHostToolExemptFromHandoffLocked("ordinary_tool", HostToolBusiness))

	gates.mu.Lock()
	out, _, _ := gates.preToolHandoffGateLocked(runtime.PreToolUseInput{ToolName: "exempt_tool"}, "")
	gates.mu.Unlock()
	assert.Nil(t, out)
}

func TestPolicy280aRemovePendingHandoffAdvisoryClearsConfiguredAndDefault(t *testing.T) {
	gates := newTestGateController(GateControllerConfig{
		HandoffPolicy: HandoffPolicy{DrainingAdvisory: "custom handoff advisory"},
	})
	gates.mu.Lock()
	gates.queuePendingAdvisoryLocked("custom handoff advisory")
	gates.queuePendingAdvisoryLocked(handoffDrainingAdvisory)
	require.Contains(t, gates.pendingAdvisoryContext, "custom handoff advisory")
	require.Contains(t, gates.pendingAdvisoryContext, handoffDrainingAdvisory)
	gates.removePendingHandoffAdvisoryLocked()
	assert.NotContains(t, gates.pendingAdvisoryContext, "custom handoff advisory")
	assert.NotContains(t, gates.pendingAdvisoryContext, handoffDrainingAdvisory)
	gates.mu.Unlock()
}

func TestPolicy280aNoChangeGuidanceNoteAndSetNoChangeGuidanceNote(t *testing.T) {
	gates := newTestGateController(GateControllerConfig{
		NoChangeCheckpointSoftThreshold: 1,
		NoChangeCheckpointHardThreshold: 1,
		NoChangeGuidanceNote:            "custom no-change note",
	})
	report := gates.completeCheckpoint(DiaryInput{Completed: []string{"one"}}, CheckpointResult{NoChanges: true})
	assert.Contains(t, report.Guidance, "custom no-change note")

	gates.SetNoChangeGuidanceNote("")
	report = gates.completeCheckpoint(DiaryInput{Completed: []string{"two"}}, CheckpointResult{NoChanges: true})
	assert.NotContains(t, report.Guidance, "custom no-change note")

	gates.SetNoChangeGuidanceNote("updated note")
	report = gates.completeCheckpoint(DiaryInput{Completed: []string{"three"}}, CheckpointResult{NoChanges: true})
	assert.Contains(t, report.Guidance, "updated note")
}

func TestPolicy280aPreTurnPromptReplayAndOutputTruncationGuidance(t *testing.T) {
	called := 0
	params := turnLoopParams{
		PreTurnPrompt: func(_ *GateController, prompt string) string {
			called++
			return prompt + "|pre-turn"
		},
	}
	assert.Equal(t, "base|pre-turn", turnPromptWithHandoffGuidance(&params, "base"))
	assert.Equal(t, 1, called)

	params.seedPrompt = "seeded"
	assert.Equal(t, "seeded", turnPromptWithHandoffGuidance(&params, "base"))
	assert.Equal(t, 1, called, "seed replay must bypass PreTurnPrompt")

	assert.Equal(t, "custom truncation guidance", outputTruncationPhaseGuidance(turnLoopParams{
		OutputTruncationGuidance: "custom truncation guidance",
	}))
}

func TestPolicy280aReadOnlyCheckpointRoleClearsDiariesAndSwitchesGovernor(t *testing.T) {
	gates := newTestGateController(GateControllerConfig{
		InitialRecentDiaries: []TimelineCheckpoint{{
			Seq:   1,
			Diary: DiaryInput{Completed: []string{"SECRET_DIARY"}},
		}},
	})
	require.NotEmpty(t, gates.RecentDiarySummary())
	gates.SetReadOnlyCheckpointRole(true)
	assert.True(t, gates.IsReadOnlyCheckpointRole())
	assert.Empty(t, gates.RecentDiarySummary())
	assert.True(t, gates.governor.exemptReadOnly)

	gates.SetReadOnlyCheckpointRole(false)
	assert.False(t, gates.IsReadOnlyCheckpointRole())
	assert.False(t, gates.governor.exemptReadOnly)
}
