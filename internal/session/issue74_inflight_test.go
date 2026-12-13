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
