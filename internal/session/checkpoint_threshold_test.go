package session_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/require"
)

func newCheckpointThresholdGates(t *testing.T, cfg session.GateControllerConfig) (*session.GateController, runtime.ToolHandler) {
	t.Helper()
	gates := session.NewGateController(cfg)
	_, handlers := session.WorkProtocolTools(gates, session.WorkProtocolOptions{HasCustomTerminate: true})
	checkpoint := handlers[session.ToolSofaCheckpoint]
	require.NotNil(t, checkpoint)
	return gates, checkpoint
}

func callCheckpointBusinessTool(t *testing.T, gates *session.GateController, id string) runtime.PreToolUseOutput {
	t.Helper()
	ctx := context.Background()
	out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		HookCallID: id,
		ToolCallID: id,
		ToolName:   "bash",
	})
	require.NoError(t, err)
	if out.Allow {
		require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
			HookCallID: id,
			ToolCallID: id,
			ToolName:   "bash",
			Succeeded:  true,
		}))
	}
	return out
}

func requireAllowedCheckpointBusinessTools(t *testing.T, gates *session.GateController, prefix string, count int) {
	t.Helper()
	for i := 0; i < count; i++ {
		out := callCheckpointBusinessTool(t, gates, fmt.Sprintf("%s-%d", prefix, i))
		require.True(t, out.Allow, "business tool %d must be allowed", i+1)
	}
}

func completeCheckpointThreshold(t *testing.T, checkpoint runtime.ToolHandler) {
	t.Helper()
	out, err := checkpoint(context.Background(), runtime.ToolInvocation{
		ToolCallID:    "checkpoint",
		ToolName:      session.ToolSofaCheckpoint,
		ArgumentsJSON: []byte(`{"completed":["work"],"next_steps":["continue"]}`),
	})
	require.NoError(t, err)
	require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
	require.Contains(t, out.TextResultForLLM, `"accepted":true`)
}

func TestCheckpointThresholdToolCallCountTriggersAtFiftyAndResets(t *testing.T) {
	gates, checkpoint := newCheckpointThresholdGates(t, session.GateControllerConfig{
		CheckpointToolCalls: 50,
		CheckpointInterval:  20 * time.Minute,
	})

	requireAllowedCheckpointBusinessTools(t, gates, "pre-checkpoint", 49)
	require.False(t, gates.CheckpointPending())

	fiftieth := callCheckpointBusinessTool(t, gates, "fiftieth")
	require.True(t, fiftieth.Allow)
	require.True(t, gates.CheckpointPending())

	fiftyFirst := callCheckpointBusinessTool(t, gates, "fifty-first")
	require.False(t, fiftyFirst.Allow)
	require.Contains(t, fiftyFirst.DenyReason, session.ToolSofaCheckpoint)

	completeCheckpointThreshold(t, checkpoint)
	require.False(t, gates.CheckpointPending())

	requireAllowedCheckpointBusinessTools(t, gates, "post-checkpoint", 49)
	require.False(t, gates.CheckpointPending())
}

func TestCheckpointThresholdToolCallsAccumulateAcrossTurns(t *testing.T) {
	gates, _ := newCheckpointThresholdGates(t, session.GateControllerConfig{
		CheckpointToolCalls: 50,
		CheckpointInterval:  20 * time.Minute,
	})

	gates.BeginTurn()
	requireAllowedCheckpointBusinessTools(t, gates, "turn-one", 30)
	gates.EndTurn()
	require.False(t, gates.CheckpointPending())

	gates.BeginTurn()
	requireAllowedCheckpointBusinessTools(t, gates, "turn-two", 19)
	require.False(t, gates.CheckpointPending())

	fiftieth := callCheckpointBusinessTool(t, gates, "turn-two-fiftieth")
	require.True(t, fiftieth.Allow)
	require.True(t, gates.CheckpointPending())
}

func TestCheckpointThresholdIntervalUsesInjectedClockAndResets(t *testing.T) {
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	gates, checkpoint := newCheckpointThresholdGates(t, session.GateControllerConfig{
		CheckpointToolCalls: 50,
		CheckpointInterval:  20 * time.Minute,
		Now:                 func() time.Time { return now },
	})

	requireAllowedCheckpointBusinessTools(t, gates, "before-interval", 2)
	now = now.Add(19*time.Minute + 59*time.Second)
	requireAllowedCheckpointBusinessTools(t, gates, "under-interval", 1)
	require.False(t, gates.CheckpointPending())

	now = now.Add(time.Second)
	blocked := callCheckpointBusinessTool(t, gates, "at-interval")
	require.False(t, blocked.Allow)
	require.Contains(t, blocked.DenyReason, session.ToolSofaCheckpoint)
	require.True(t, gates.CheckpointPending())

	completeCheckpointThreshold(t, checkpoint)
	require.False(t, gates.CheckpointPending())

	now = now.Add(19*time.Minute + 59*time.Second)
	requireAllowedCheckpointBusinessTools(t, gates, "after-reset", 1)
	require.False(t, gates.CheckpointPending())
}

func TestCheckpointThresholdCheckpointResetsBothCounters(t *testing.T) {
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	gates, checkpoint := newCheckpointThresholdGates(t, session.GateControllerConfig{
		CheckpointToolCalls: 50,
		CheckpointInterval:  20 * time.Minute,
		Now:                 func() time.Time { return now },
	})

	requireAllowedCheckpointBusinessTools(t, gates, "before-time-trigger", 30)
	now = now.Add(20 * time.Minute)

	blocked := callCheckpointBusinessTool(t, gates, "time-trigger")
	require.False(t, blocked.Allow)
	require.True(t, gates.CheckpointPending())

	completeCheckpointThreshold(t, checkpoint)
	require.False(t, gates.CheckpointPending())

	requireAllowedCheckpointBusinessTools(t, gates, "after-dual-reset", 49)
	require.False(t, gates.CheckpointPending())

	fiftieth := callCheckpointBusinessTool(t, gates, "after-dual-reset-fiftieth")
	require.True(t, fiftieth.Allow)
	require.True(t, gates.CheckpointPending())
}
