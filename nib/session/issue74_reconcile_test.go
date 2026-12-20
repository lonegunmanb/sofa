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
	gates := newTestGateController(GateControllerConfig{})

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
	gates := newTestGateController(GateControllerConfig{})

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
	gates := newTestGateController(GateControllerConfig{Quota: quota})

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

func TestIssue74TurnGateFlushReclaimsOrphanButKeepsConcurrentCallBlocking(t *testing.T) {
	ctx := context.Background()
	flushCalls := 0
	quota, err := NewQuotaTracker(map[string]int{"shell_probe": 2, "read_probe": 2})
	require.NoError(t, err)
	gates := newSlice238Gate(GateControllerConfig{
		Quota: quota,
		FlushHook: func(context.Context) error {
			flushCalls++
			return nil
		},
	})
	_, handlers := WorkProtocolTools(gates, WorkProtocolOptions{})
	completeWork := handlers[ToolSofaCompleteWork]
	require.NotNil(t, completeWork)

	orphan, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "shell-orphan",
		ToolName:   "shell_probe",
		Category:   runtime.ToolCategoryExec,
	})
	require.NoError(t, err)
	require.True(t, orphan.Allow, orphan.DenyReason)
	concurrent, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "read-concurrent",
		ToolName:   "read_probe",
		Category:   runtime.ToolCategoryRead,
	})
	require.NoError(t, err)
	require.True(t, concurrent.Allow, concurrent.DenyReason)
	remaining, limited := quota.Remaining("shell_probe")
	require.True(t, limited)
	assert.Equal(t, 1, remaining)

	gen := gates.governor.Generation()
	gates.ObserveSessionEvent(gen, runtime.Event{Kind: runtime.EventModelStepStarted})
	gates.ObserveSessionEvent(gen, runtime.Event{Kind: runtime.EventModelStepStarted})

	out, err := completeWork(ctx, runtime.ToolInvocation{
		ToolCallID:    "done-blocked",
		ToolName:      ToolSofaCompleteWork,
		ArgumentsJSON: []byte(`{"summary":"done"}`),
	})
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, "still in flight")
	assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
	assert.GreaterOrEqual(t, flushCalls, 1)
	_, orphanPresent := gates.turnGate.slotFor(correlationKey("shell-orphan"))
	assert.False(t, orphanPresent)
	_, concurrentPresent := gates.turnGate.slotFor(correlationKey("read-concurrent"))
	assert.True(t, concurrentPresent)
	assert.Equal(t, 1, gates.turnGate.activeCount())
	remaining, _ = quota.Remaining("shell_probe")
	assert.Equal(t, 2, remaining)

	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID: "read-concurrent",
		ToolName:   "read_probe",
		Succeeded:  true,
	})
	require.NoError(t, err)
	out, err = completeWork(ctx, runtime.ToolInvocation{
		ToolCallID:    "done-ok",
		ToolName:      ToolSofaCompleteWork,
		ArgumentsJSON: []byte(`{"summary":"done"}`),
	})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultSuccess, out.ResultType, out.TextResultForLLM)
	assert.NotContains(t, out.TextResultForLLM, "still in flight")
}
