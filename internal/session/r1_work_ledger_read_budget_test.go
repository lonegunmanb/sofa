package session

import (
	"context"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"testing"
)

func TestQC280bWorkLedgerProtocolDoesNotSpendReadToken(t *testing.T) {
	gates := newTestGateController(GateControllerConfig{ReadOnlyCallCap: 1, Policy: SofaSessionPolicy()})
	ledger, err := NewQCLedger(map[string]string{"quality": "review the change"})
	if err != nil {
		t.Fatal(err)
	}
	_, handlers := WorkProtocolTools(gates, WorkProtocolOptions{SessionRole: "worker", ExtraTools: QCListIssuesWorkExtraTools(ledger, false)})
	out := invokeQCListIssuesRaw(t, handlers[ToolSofaQCListIssues], []byte(`{"status":"open"}`))
	if decodeQCListIssues(t, out).Issues == nil {
		t.Fatalf("ledger listing failed: %s", out.TextResultForLLM)
	}
	const reader = "inspect_workspace_file"
	gates.RegisterHostToolSpec(runtime.HostToolSpec{Name: reader})
	read := gates.WrapReadOnlyHostTool(reader, func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess}, nil
	})
	out, err = read(t.Context(), runtime.ToolInvocation{ToolName: reader, ToolCallID: "inspect", ArgumentsJSON: []byte(`{"path":"docs/readme.md"}`)})
	if err != nil || out.ResultType != runtime.HostToolResultSuccess {
		t.Fatalf("first workspace read after an exempt ledger lookup failed: output=%+v, err=%v", out, err)
	}
}
