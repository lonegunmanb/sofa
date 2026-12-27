package session_test

import (
	"context"
	"encoding/json"
	"sort"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNegotiationOnlyGateLocksWorkspaceShellAndNonNegotiationHostTools(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(session.GateControllerConfig{LockedPhasePolicy: session.SofaWorkNegotiationPolicy()})

	for _, toolName := range []string{"bash", "powershell", "edit", "create", "view", "grep", "glob", "mcp__repo__search"} {
		out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			HookCallID: "hook-" + toolName,
			ToolCallID: "call-" + toolName,
			ToolName:   toolName,
		})
		require.NoError(t, err)
		assert.False(t, out.Allow, "tool %q must be denied during negotiation", toolName)
		assert.Equal(t, session.NegotiationToolLockDenialReason, out.DenyReason)
	}

	hostCases := []struct {
		name string
		kind session.HostToolKind
	}{
		{name: session.ToolSofaCheckpoint, kind: session.HostToolCheckpoint},
		{name: session.ToolSofaCompleteWork, kind: session.HostToolCompleteWork},
		{name: session.ToolSofaPauseForHuman, kind: session.HostToolHandoff},
		{name: "custom_tool", kind: session.HostToolBusiness},
	}
	for _, tc := range hostCases {
		wrapped := gates.WrapHostTool(tc.name, tc.kind, "", func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
			return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "unexpected"}, nil
		})
		out, err := wrapped(ctx, runtime.ToolInvocation{ToolCallID: "host-" + tc.name, ToolName: tc.name})
		require.NoError(t, err)
		assert.Equal(t, runtime.HostToolResultFailure, out.ResultType, "host tool %q must be locked", tc.name)
		assert.Contains(t, out.TextResultForLLM, session.ToolSofaQCRespondReview)
	}

	wrapped := gates.WrapHostTool(session.ToolSofaQCRespondReview, session.HostToolNegotiation, "", func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "allowed"}, nil
	})
	out, err := wrapped(ctx, runtime.ToolInvocation{
		ToolCallID: "respond",
		ToolName:   session.ToolSofaQCRespondReview,
	})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
	assert.Equal(t, "allowed", out.TextResultForLLM)

	decision := gates.WrapHostTool(session.ToolSofaRequestDecision, session.HostToolHandoff, "", func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "scope-request"}, nil
	})
	decisionOut, err := decision(ctx, runtime.ToolInvocation{
		ToolCallID: "decision",
		ToolName:   session.ToolSofaRequestDecision,
	})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultSuccess, decisionOut.ResultType)
	assert.Equal(t, "scope-request", decisionOut.TextResultForLLM)

	gates.SetLockedPhaseActive(false)
	preOut, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		HookCallID: "hook-bash-after",
		ToolCallID: "call-bash-after",
		ToolName:   "bash",
	})
	require.NoError(t, err)
	assert.True(t, preOut.Allow)
	assert.Empty(t, preOut.DenyReason)
}

func TestWorkNegotiationProtocolRequiresExactPendingBlockerSetAndCompletes(t *testing.T) {
	ledger := newNegotiationLedger(t, 2)
	gates := newTestGateController(session.GateControllerConfig{LockedPhasePolicy: session.SofaWorkNegotiationPolicy()})
	specs, handlers, state := session.WorkNegotiationProtocolTools(
		gates,
		ledger,
		[]string{"QC-001", "QC-002"},
		1,
	)

	require.Len(t, specs, 2)
	assert.Equal(t, session.ToolSofaQCRespondReview, specs[0].Name)
	assert.Equal(t, session.ToolSofaRequestDecision, specs[1].Name)
	assert.Equal(t, []string{session.ToolSofaQCRespondReview, session.ToolSofaRequestDecision}, mapKeys(handlers))
	assertJSONSchemaHasStrictDecisions(t, specs[0].ParametersJSONSchema)
	require.NotNil(t, handlers[session.ToolSofaRequestDecision])

	handler := handlers[session.ToolSofaQCRespondReview]
	require.NotNil(t, handler)

	missing := invokeNegotiationTool(t, handler, map[string]any{
		"decisions": []map[string]any{
			{"issue_id": "QC-001", "action": "accept", "rationale": "confirmed defect"},
		},
	})
	assert.Contains(t, missing.TextResultForLLM, `"accepted":false`)
	assert.Contains(t, missing.TextResultForLLM, "QC-002")
	assert.False(t, state.TurnDone())
	assert.False(t, gates.RoundComplete())

	invalidAction := invokeNegotiationTool(t, handler, map[string]any{
		"decisions": []map[string]any{
			{"issue_id": "QC-001", "action": "ignore", "rationale": "invalid"},
			{"issue_id": "QC-002", "action": "accept", "rationale": "confirmed"},
		},
	})
	assert.Contains(t, invalidAction.TextResultForLLM, `"accepted":false`)
	assert.Contains(t, invalidAction.TextResultForLLM, "action")
	assert.False(t, state.TurnDone())
	assert.False(t, gates.RoundComplete())

	blankRationale := invokeNegotiationTool(t, handler, map[string]any{
		"decisions": []map[string]any{
			{"issue_id": "QC-001", "action": "accept", "rationale": "  \t "},
			{"issue_id": "QC-002", "action": "dispute", "rationale": "contradicts round 1"},
		},
	})
	assert.Contains(t, blankRationale.TextResultForLLM, `"accepted":false`)
	assert.Contains(t, blankRationale.TextResultForLLM, "rationale")
	assert.False(t, state.TurnDone())

	valid := invokeNegotiationTool(t, handler, map[string]any{
		"decisions": []map[string]any{
			{"issue_id": "QC-001", "action": "accept", "rationale": "real missing test"},
			{"issue_id": "QC-002", "action": "dispute", "rationale": "contradicts the frozen contract"},
		},
	})
	assert.Contains(t, valid.TextResultForLLM, `"accepted":true`)
	assert.True(t, state.TurnDone())
	assert.True(t, gates.RoundComplete())
	assert.Equal(t, []string{"QC-001"}, state.AcceptedIDs())
	assert.Equal(t, []string{"QC-002"}, state.DisputedIDs())

	issues := ledger.AllIssues()
	require.Len(t, issues, 2)
	require.Len(t, issues[0].NegotiationHistory, 1)
	assert.Equal(t, "worker", issues[0].NegotiationHistory[0].Actor)
	assert.Equal(t, "accept", issues[0].NegotiationHistory[0].Action)
	assert.Equal(t, 1, issues[0].NegotiationHistory[0].Round)
	require.Len(t, issues[1].NegotiationHistory, 1)
	assert.Equal(t, "dispute", issues[1].NegotiationHistory[0].Action)
}

func TestWorkNegotiationProtocolAssembledDecisionHandlerCompletes(t *testing.T) {
	ctx := context.Background()
	flushes := 0
	gates := newTestGateController(session.GateControllerConfig{
		LockedPhasePolicy: session.SofaWorkNegotiationPolicy(),
		FlushHook: func(context.Context) error {
			flushes++
			return nil
		},
	})
	gates.SetLockedPhaseActive(true)
	require.True(t, gates.LockedPhaseActive(), "negotiation policy must lock the phase")

	ledger := newNegotiationLedger(t, 1)
	_, handlers, _ := session.WorkNegotiationProtocolTools(gates, ledger, []string{"QC-001"}, 1)
	handler := handlers[session.ToolSofaRequestDecision]
	require.NotNil(t, handler)

	raw, err := json.Marshal(map[string]any{
		"question": "May we expand the frozen repair scope?",
		"context":  "The remaining QC blocker requires editing a file outside the frozen writable scope.",
		"category": "architecture",
	})
	require.NoError(t, err)

	out, err := handler(ctx, runtime.ToolInvocation{
		ToolCallID:    "negotiation-decision-1",
		ToolName:      session.ToolSofaRequestDecision,
		ArgumentsJSON: raw,
	})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultSuccess, out.ResultType, out.TextResultForLLM)
	assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
	assert.GreaterOrEqual(t, flushes, 1, "handoff must execute an acknowledged drain flush")

	outcome, ok := gates.Outcome()
	require.True(t, ok, "assembled decision handler must complete instead of deadlocking on double wrapping")
	assert.Equal(t, session.OutcomeWaitingHuman, outcome.Status)
	require.NotNil(t, outcome.DecisionRequest)
	assert.Equal(t, "architecture", string(outcome.DecisionRequest.Category))
}

func TestQCDisputeNegotiationProtocolRequiresExactSetAndAppliesEveryRuling(t *testing.T) {
	ledger := newNegotiationLedger(t, 3)
	for _, id := range []string{"QC-001", "QC-002", "QC-003"} {
		require.NoError(t, ledger.AppendNegotiation(id, session.QCNegotiationEntry{
			Round:     1,
			Actor:     "worker",
			Action:    "dispute",
			Rationale: "worker evidence for " + id,
		}))
	}

	gates := newTestGateController(session.GateControllerConfig{})
	specs, handlers, state := session.QCNegotiationProtocolTools(
		gates,
		ledger,
		[]string{"QC-001", "QC-002", "QC-003"},
		1,
	)
	require.Len(t, specs, 1)
	assert.Equal(t, session.ToolSofaQCResolveDisputes, specs[0].Name)
	assertJSONSchemaHasStrictRulings(t, specs[0].ParametersJSONSchema)

	handler := handlers[session.ToolSofaQCResolveDisputes]
	require.NotNil(t, handler)

	outside := invokeNegotiationTool(t, handler, map[string]any{
		"rulings": []map[string]any{
			{"issue_id": "QC-001", "ruling": "withdraw", "rationale": "valid"},
			{"issue_id": "QC-999", "ruling": "uphold", "rationale": "outside"},
			{"issue_id": "QC-003", "ruling": "uphold", "rationale": "valid"},
		},
	})
	assert.Contains(t, outside.TextResultForLLM, `"accepted":false`)
	assert.Contains(t, outside.TextResultForLLM, "QC-999")
	assert.False(t, state.TurnDone())
	assert.False(t, gates.RoundComplete())

	valid := invokeNegotiationTool(t, handler, map[string]any{
		"rulings": []map[string]any{
			{"issue_id": "QC-001", "ruling": "withdraw", "rationale": "worker evidence disproves the finding"},
			{"issue_id": "QC-002", "ruling": "downgrade", "rationale": "wording is non-blocking"},
			{"issue_id": "QC-003", "ruling": "uphold", "rationale": "real contract violation remains"},
		},
	})
	assert.Contains(t, valid.TextResultForLLM, `"accepted":true`)
	assert.True(t, state.TurnDone())
	assert.True(t, gates.RoundComplete())
	assert.Equal(t, []string{"QC-003"}, state.UpheldIDs())

	all := ledger.AllIssues()
	require.Len(t, all, 3)
	assert.True(t, all[0].Resolved)
	assert.Equal(t, session.QCSeverityBlocker, all[0].Severity)
	assert.Equal(t, session.QCSeveritySuggestion, all[1].Severity)
	assert.Equal(t, []string{"QC-003"}, issueIDs(ledger.OpenBlockerIssuesSnapshot()))

	issues := all
	require.Len(t, issues[0].NegotiationHistory, 2)
	assert.Equal(t, "withdraw", issues[0].NegotiationHistory[1].Action)
	assert.Contains(t, issues[0].ResolutionEvidence, "withdrawn during negotiation")
	require.Len(t, issues[1].NegotiationHistory, 2)
	assert.Equal(t, "downgrade", issues[1].NegotiationHistory[1].Action)
	require.Len(t, issues[2].NegotiationHistory, 2)
	assert.Equal(t, "uphold", issues[2].NegotiationHistory[1].Action)
}

func newNegotiationLedger(t *testing.T, count int) *session.QCLedger {
	t.Helper()
	ledger, err := session.NewQCLedger(map[string]string{"quality": "quality"})
	require.NoError(t, err)
	ledger.SetCurrentRound(1)
	inputs := make([]session.QCIssueInput, 0, count)
	for i := 0; i < count; i++ {
		inputs = append(inputs, session.QCIssueInput{
			Criterion:        "quality",
			Code:             "defect",
			Message:          "defect",
			Severity:         session.QCSeverityBlocker,
			RealisticTrigger: "A production caller reaches the defective path.",
			ReproSnippet:     "defect(input)",
			RepairHint:       "Validate input in the production path so defect(input) cannot panic.",
		})
	}
	_, err = ledger.OpenIssues(inputs)
	require.NoError(t, err)
	return ledger
}

func invokeNegotiationTool(t *testing.T, handler runtime.ToolHandler, payload any) runtime.ToolOutput {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	out, err := handler(context.Background(), runtime.ToolInvocation{
		ToolCallID:    "negotiation-call",
		ToolName:      session.ToolSofaQCRespondReview,
		ArgumentsJSON: raw,
	})
	require.NoError(t, err)
	return out
}

func assertJSONSchemaHasStrictDecisions(t *testing.T, raw []byte) {
	t.Helper()
	var schema map[string]any
	require.NoError(t, json.Unmarshal(raw, &schema))
	assert.Equal(t, false, schema["additionalProperties"])
	props := schema["properties"].(map[string]any)
	decisions := props["decisions"].(map[string]any)
	assert.EqualValues(t, 1, decisions["minItems"])
	items := decisions["items"].(map[string]any)
	assert.Equal(t, false, items["additionalProperties"])
	action := items["properties"].(map[string]any)["action"].(map[string]any)
	assert.Equal(t, []any{"accept", "dispute"}, action["enum"])
}

func assertJSONSchemaHasStrictRulings(t *testing.T, raw []byte) {
	t.Helper()
	var schema map[string]any
	require.NoError(t, json.Unmarshal(raw, &schema))
	assert.Equal(t, false, schema["additionalProperties"])
	props := schema["properties"].(map[string]any)
	rulings := props["rulings"].(map[string]any)
	assert.EqualValues(t, 1, rulings["minItems"])
	items := rulings["items"].(map[string]any)
	assert.Equal(t, false, items["additionalProperties"])
	ruling := items["properties"].(map[string]any)["ruling"].(map[string]any)
	assert.Equal(t, []any{"withdraw", "downgrade", "uphold"}, ruling["enum"])
}

func mapKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func issueIDs(issues []session.QCIssue) []string {
	out := make([]string, len(issues))
	for i, issue := range issues {
		out[i] = issue.ID
	}
	return out
}
