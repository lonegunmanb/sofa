package session

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQCListIssuesWorkProtocolLeavesReadBudgetForRepairs(t *testing.T) {
	t.Parallel()
	gates := newTestGateController(GateControllerConfig{ReadOnlyCallCap: 1, Policy: SofaSessionPolicy()})
	ledger, err := NewQCLedger(map[string]string{"quality": "review the change"})
	require.NoError(t, err)
	_, handlers := WorkProtocolTools(gates, WorkProtocolOptions{
		SessionRole: "worker",
		ExtraTools:  QCListIssuesWorkExtraTools(ledger, false),
	})
	out := invokeQCListIssuesRaw(t, handlers[ToolSofaQCListIssues], []byte(`{"status":"open"}`))
	require.NotNil(t, decodeQCListIssues(t, out).Issues)

	const reader = "inspect_workspace_file"
	gates.RegisterHostToolSpec(runtime.HostToolSpec{Name: reader})
	read := gates.WrapReadOnlyHostTool(reader, func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess}, nil
	})
	first, err := read(t.Context(), runtime.ToolInvocation{
		ToolName:      reader,
		ToolCallID:    "inspect-1",
		ArgumentsJSON: []byte(`{"path":"docs/readme.md"}`),
	})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultSuccess, first.ResultType, first.TextResultForLLM)
	second, err := read(t.Context(), runtime.ToolInvocation{
		ToolName:      reader,
		ToolCallID:    "inspect-2",
		ArgumentsJSON: []byte(`{"path":"docs/other.md"}`),
	})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultFailure, second.ResultType)
	assert.Contains(t, second.TextResultForLLM, "Read-only exploration quota exhausted")
}
