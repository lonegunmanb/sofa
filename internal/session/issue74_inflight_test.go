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

func TestIssue74StaleReservationRejectionExplainsTurnReset(t *testing.T) {
	ctx := context.Background()
	gates := session.NewGateController(session.GateControllerConfig{})
	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "stale-call",
		ToolName:   "bash",
	})
	require.NoError(t, err)
	require.True(t, pre.Allow)

	_, handlers := session.WorkProtocolTools(gates, session.WorkProtocolOptions{})
	complete := handlers[session.ToolSofaCompleteWork]
	require.NotNil(t, complete)
	args, err := json.Marshal(map[string]any{"summary": "done"})
	require.NoError(t, err)
	out, err := complete(ctx, runtime.ToolInvocation{
		ToolCallID:    "complete-call",
		ToolName:      session.ToolSofaCompleteWork,
		ArgumentsJSON: args,
	})
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
	assert.Contains(t, out.TextResultForLLM, "finish the current turn without calling any more tools")
	assert.Contains(t, out.TextResultForLLM, "next turn")
}

func TestIssue74DuplicatePreToolUseDoesNotReserveQuotaTwice(t *testing.T) {
	ctx := context.Background()
	quota, err := session.NewQuotaTracker(map[string]int{"bash": 2})
	require.NoError(t, err)
	gates := session.NewGateController(session.GateControllerConfig{Quota: quota})
	input := runtime.PreToolUseInput{ToolCallID: "duplicate-call", ToolName: "bash"}

	first, err := gates.PreToolUse(ctx, input)
	require.NoError(t, err)
	require.True(t, first.Allow)
	second, err := gates.PreToolUse(ctx, input)
	require.NoError(t, err)
	require.True(t, second.Allow)
	remaining, limited := quota.Remaining("bash")
	require.True(t, limited)
	assert.Equal(t, 1, remaining)
	assert.Equal(t, 1, gates.ActiveToolCalls())

	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
		ToolCallID: "duplicate-call",
		ToolName:   "bash",
		Succeeded:  false,
	}))
	remaining, _ = quota.Remaining("bash")
	assert.Equal(t, 2, remaining)
	assert.Equal(t, 0, gates.ActiveToolCalls())
}

// TestIssue74EventFallbackThenFailedPostRollsBackQuota pins the PR #75
// second-round finding: a TOOL_EXECUTION_COMPLETE event (ErrorMessage == "")
// releases the reservation as a guessed success first, then the definitive
// PostToolUse(Succeeded=false) arrives. The quota must still roll back exactly
// once even though the reservation is already gone.
func TestIssue74EventFallbackThenFailedPostRollsBackQuota(t *testing.T) {
	ctx := context.Background()
	quota, err := session.NewQuotaTracker(map[string]int{"bash": 1})
	require.NoError(t, err)
	gates := session.NewGateController(session.GateControllerConfig{Quota: quota})

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{ToolCallID: "call-x", ToolName: "bash"})
	require.NoError(t, err)
	require.True(t, pre.Allow)
	remaining, _ := quota.Remaining("bash")
	assert.Equal(t, 0, remaining)

	// Event fallback guesses success and releases the reservation.
	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
		ToolCallID: "call-x",
		ToolName:   "bash",
		Succeeded:  true,
	}))
	assert.Equal(t, 0, gates.ActiveToolCalls())
	remaining, _ = quota.Remaining("bash")
	assert.Equal(t, 0, remaining, "success consumes quota, no rollback yet")

	// The definitive failed post arrives after the reservation is gone.
	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
		ToolCallID: "call-x",
		ToolName:   "bash",
		Succeeded:  false,
	}))
	remaining, _ = quota.Remaining("bash")
	assert.Equal(t, 1, remaining, "failed definitive outcome must roll back quota once")

	// A further duplicate failure must not roll back a second time.
	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
		ToolCallID: "call-x",
		ToolName:   "bash",
		Succeeded:  false,
	}))
	remaining, _ = quota.Remaining("bash")
	assert.Equal(t, 1, remaining, "quota must not over-roll back")
}
