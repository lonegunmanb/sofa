package session_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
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

// TestIssue54StableToolCallIDReleasedAcrossMismatchedHookIDs verifies v2 correlation uses the
// stable harness ToolCallID, never the per-RPC HookCallID that differs between PreToolUse and
// PostToolUse.
func TestIssue54StableToolCallIDReleasedAcrossMismatchedHookIDs(t *testing.T) {
	ctx := context.Background()

	releaseToolUse := func(t *testing.T, gates *session.GateController) {
		t.Helper()
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			HookCallID: "hk-pre-1",
			ToolCallID: "call-1",
			ToolName:   "bash",
		})
		require.NoError(t, err)
		require.True(t, pre.Allow)
		require.Equal(t, 1, gates.ActiveToolCalls())

		require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
			HookCallID: "hk-post-2",
			ToolCallID: "call-1",
			ToolName:   "bash",
			Succeeded:  true,
		}))
		assert.Equal(t, 0, gates.ActiveToolCalls(), "stable ToolCallID must release despite mismatched hook IDs")
	}

	t.Run("sofa_complete_work remains callable", func(t *testing.T) {
		gates := newTestGateController(session.GateControllerConfig{})
		releaseToolUse(t, gates)

		_, handlers := session.WorkProtocolTools(gates, session.WorkProtocolOptions{})
		complete := handlers[session.ToolSofaCompleteWork]
		require.NotNil(t, complete)

		out := invokeIssue54Handler(t, complete, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
		assert.True(t, gates.RoundComplete())
	})

	t.Run("sofa_qc_submit_verdict remains callable", func(t *testing.T) {
		gates := newTestGateController(session.GateControllerConfig{})
		releaseToolUse(t, gates)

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

// TestIssue54AnonymousMismatchedHookIDsStayFailClosed pins the removed v1 anonymous FIFO
// fallback: without a stable ToolCallID or subject metadata, a mismatched hook pair must not
// silently release an unrelated reservation.
func TestIssue54AnonymousMismatchedHookIDsStayFailClosed(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(session.GateControllerConfig{})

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
	assert.Equal(t, 1, gates.ActiveToolCalls(), "anonymous mismatched hook IDs must stay fail-closed in v2")
}

// TestIssue54PostToolUseAnonymousCallWithNilQuotaDoesNotPanic pins the nil quota guard on the
// anonymous subject-matched release path.
func TestIssue54PostToolUseAnonymousCallWithNilQuotaDoesNotPanic(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(session.GateControllerConfig{})
	args := []byte(`{"command":"echo hi"}`)

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolName:      "bash",
		ArgumentsJSON: args,
	})
	require.NoError(t, err)
	require.True(t, pre.Allow)

	var postErr error
	require.NotPanics(t, func() {
		postErr = gates.PostToolUse(ctx, runtime.PostToolUseInput{
			ToolName:      "bash",
			ArgumentsJSON: args,
			Succeeded:     true,
		})
	})
	require.NoError(t, postErr)
	assert.Equal(t, 0, gates.ActiveToolCalls())
}
