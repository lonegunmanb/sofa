package session_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func invokeIssue54Handler(t *testing.T, handler runtime.ToolHandler, toolName string, args any) runtime.ToolOutput {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	out, err := handler(context.Background(), runtime.ToolInvocation{
		ToolCallID:    "tc-" + toolName,
		ToolName:      toolName,
		ArgumentsJSON: raw,
	})
	require.NoError(t, err)
	return out
}

// TestIssue54AnonymousToolUseReleasedByMismatchedHookIDs reproduces the Claude harness bug: PreToolUse
// and PostToolUse carry different per-RPC hook IDs, so an empty ToolCallID must use anonByTool instead
// of keying inFlightNonHost by the never-matching hook IDs.
func TestIssue54AnonymousToolUseReleasedByMismatchedHookIDs(t *testing.T) {
	ctx := context.Background()

	releaseAnonymousToolUse := func(t *testing.T, gates *session.GateController) {
		t.Helper()
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			HookCallID: "hk-pre-1",
			ToolName:   "bash",
		})
		require.NoError(t, err)
		require.True(t, pre.Allow)
		require.Equal(t, 1, gates.ActiveToolCalls())

		require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
			HookCallID: "hk-post-2",
			ToolName:   "bash",
			Succeeded:  true,
		}))
		assert.Equal(t, 0, gates.ActiveToolCalls(), "anonymous tool reservation must be released despite mismatched hook IDs")
	}

	t.Run("sofa_complete_work remains callable", func(t *testing.T) {
		gates := session.NewGateController(session.GateControllerConfig{})
		releaseAnonymousToolUse(t, gates)

		_, handlers := session.WorkProtocolTools(gates, session.WorkProtocolOptions{})
		complete := handlers[session.ToolSofaCompleteWork]
		require.NotNil(t, complete)

		out := invokeIssue54Handler(t, complete, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
		assert.True(t, gates.RoundComplete())
	})

	t.Run("sofa_qc_submit_verdict remains callable", func(t *testing.T) {
		gates := session.NewGateController(session.GateControllerConfig{})
		releaseAnonymousToolUse(t, gates)

		ledger, err := session.NewQCLedger(map[string]string{"quality": "quality gate"})
		require.NoError(t, err)
		_, handlers := session.QCProtocolTools(gates, ledger)
		submit := handlers[session.ToolSofaQCSubmitVerdict]
		require.NotNil(t, submit)

		out := invokeIssue54Handler(t, submit, session.ToolSofaQCSubmitVerdict, map[string]any{
			"decision": "pass",
			"summary":  "clean",
		})
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
		assert.True(t, gates.RoundComplete())
	})
}

// TestIssue54PostToolUseAnonymousCallWithNilQuotaDoesNotPanic pins the nil quota guard on the
// anonymous release path.
func TestIssue54PostToolUseAnonymousCallWithNilQuotaDoesNotPanic(t *testing.T) {
	ctx := context.Background()
	gates := session.NewGateController(session.GateControllerConfig{})

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{ToolName: "bash"})
	require.NoError(t, err)
	require.True(t, pre.Allow)

	var postErr error
	require.NotPanics(t, func() {
		postErr = gates.PostToolUse(ctx, runtime.PostToolUseInput{ToolName: "bash", Succeeded: true})
	})
	require.NoError(t, postErr)
	assert.Equal(t, 0, gates.ActiveToolCalls())
}
