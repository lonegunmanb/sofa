package session

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGateControllerMaxNonHostToolCalls(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	gates := NewGateController(GateControllerConfig{
		MaxNonHostToolCalls: 3,
		SessionRole:         "qc",
		PermissionMode:      readOnlyPermissionMode,
		ProtocolVersion:     2,
		BuiltinTools: []runtime.BuiltinToolSpec{
			{Name: "read_file", Category: runtime.ToolCategoryRead},
		},
		FlushHook: func(context.Context) error { return nil },
	})

	for i := 1; i <= 3; i++ {
		callID := "read-" + string(rune('0'+i))
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: callID,
			ToolName:   "read_file",
			Category:   runtime.ToolCategoryRead,
		})
		require.NoError(t, err)
		require.True(t, pre.Allow, "call %d must be allowed: %s", i, pre.DenyReason)
		require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
			ToolCallID: callID,
			ToolName:   "read_file",
			Succeeded:  true,
		}))
	}

	// 4th non-host tool call must be denied by MaxNonHostToolCalls.
	denied, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "read-4",
		ToolName:   "read_file",
		Category:   runtime.ToolCategoryRead,
	})
	require.NoError(t, err)
	assert.False(t, denied.Allow)
	assert.Contains(t, denied.DenyReason, "non-host tool call cap (3) reached")

	// Host tools remain callable even after non-host cap is reached.
	hostCalled := false
	handler := gates.WrapHostTool("sofa_qc_submit_verdict", HostToolHandoff, "", func(_ context.Context, _ runtime.ToolInvocation) (runtime.ToolOutput, error) {
		hostCalled = true
		return modelAcceptedJSON(map[string]any{"accepted": true}), nil
	})
	out, err := handler(ctx, runtime.ToolInvocation{
		ToolCallID:    "host-verdict",
		ToolName:      "sofa_qc_submit_verdict",
		ArgumentsJSON: []byte(`{}`),
	})
	require.NoError(t, err)
	assert.True(t, hostCalled)
	assert.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
}
