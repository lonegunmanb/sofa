package session

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func invokeIssue74Tool(t *testing.T, handler runtime.ToolHandler, name string, args any) runtime.ToolOutput {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	out, err := handler(context.Background(), runtime.ToolInvocation{
		ToolCallID:    "complete-call",
		ToolName:      name,
		ArgumentsJSON: raw,
	})
	require.NoError(t, err)
	return out
}

// TestIssue74MismatchedPostToolUseIDReleasesUniqueReservation reproduces the
// reopened recurrence: PreToolUse reserved the hook tool_use_id while the
// terminal notification used the app-server item id. A unique same-tool
// reservation must still be released so sofa_complete_work is accepted in the
// same turn.
func TestIssue74MismatchedPostToolUseIDReleasesUniqueReservation(t *testing.T) {
	ctx := context.Background()
	gates := NewGateController(GateControllerConfig{})

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "hook-pre-1",
		ToolName:   "Bash",
	})
	require.NoError(t, err)
	require.True(t, pre.Allow)
	require.Equal(t, 1, gates.ActiveToolCalls())

	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
		ToolCallID: "item-99",
		ToolName:   "shell",
		Succeeded:  true,
	}))
	assert.Equal(t, 0, gates.ActiveToolCalls(), "mismatched terminal id must release the unique reservation")

	_, handlers := WorkProtocolTools(gates, WorkProtocolOptions{})
	complete := handlers[ToolSofaCompleteWork]
	require.NotNil(t, complete)
	out := invokeIssue74Tool(t, complete, ToolSofaCompleteWork, map[string]any{"summary": "done"})
	assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
	assert.True(t, gates.RoundComplete())
}

// TestIssue74AmbiguousMismatchedPostToolUseDoesNotReleaseConcurrentTool keeps
// the concurrency barrier honest: when two same-family reservations are live,
// a terminal notification with an unknown id must not guess which one finished.
func TestIssue74AmbiguousMismatchedPostToolUseDoesNotReleaseConcurrentTool(t *testing.T) {
	ctx := context.Background()
	gates := NewGateController(GateControllerConfig{})

	for _, id := range []string{"call-a", "call-b"} {
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{ToolCallID: id, ToolName: "Bash"})
		require.NoError(t, err)
		require.True(t, pre.Allow)
	}
	require.Equal(t, 2, gates.ActiveToolCalls())

	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
		ToolCallID: "item-unknown",
		ToolName:   "shell",
		Succeeded:  true,
	}))
	assert.Equal(t, 2, gates.ActiveToolCalls(), "ambiguous same-tool completions must not release a live call")

	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{ToolCallID: "call-a", ToolName: "Bash", Succeeded: true}))
	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{ToolCallID: "call-b", ToolName: "Bash", Succeeded: true}))
	assert.Equal(t, 0, gates.ActiveToolCalls())
}

// TestIssue74MismatchedFailedPostRollsBackQuotaOnce pins quota safety for the
// alias path: the failed terminal outcome must refund quota exactly once even
// when the harness repeats it under both the item id and the original hook id.
func TestIssue74MismatchedFailedPostRollsBackQuotaOnce(t *testing.T) {
	ctx := context.Background()
	quota, err := NewQuotaTracker(map[string]int{"bash": 1})
	require.NoError(t, err)
	gates := NewGateController(GateControllerConfig{Quota: quota})

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{ToolCallID: "hook-pre-2", ToolName: "bash"})
	require.NoError(t, err)
	require.True(t, pre.Allow)
	remaining, limited := quota.Remaining("bash")
	require.True(t, limited)
	assert.Equal(t, 0, remaining)

	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
		ToolCallID: "item-failed-2",
		ToolName:   "shell",
		Succeeded:  false,
	}))
	remaining, _ = quota.Remaining("bash")
	assert.Equal(t, 1, remaining, "failed alias release must refund quota once")
	assert.Equal(t, 0, gates.ActiveToolCalls())

	// Repeating the failure under either alias must not refund quota again.
	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
		ToolCallID: "item-failed-2",
		ToolName:   "shell",
		Succeeded:  false,
	}))
	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
		ToolCallID: "hook-pre-2",
		ToolName:   "bash",
		Succeeded:  false,
	}))
	remaining, _ = quota.Remaining("bash")
	assert.Equal(t, 1, remaining, "duplicate terminal outcomes must not over-roll back")
}
