package session_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/session"
)

func TestQCBusinessToolNamedPauseWaitsForCooperativePause(t *testing.T) {
	calls := 0
	g := session.NewGateController(session.GateControllerConfig{
		PauseRequested: func() bool { return true },
	})
	g.RegisterHostToolSpec(runtime.HostToolSpec{Name: "pause"})
	session.NewPauseTool("pause_task", "", g, nil)
	handler := g.WrapHostTool("pause", session.HostToolBusiness, "", func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		calls++
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess}, nil
	})
	out, err := handler(t.Context(), runtime.ToolInvocation{ToolCallID: "business-pause", ToolName: "pause"})
	if err != nil || calls != 0 || out.ResultType != runtime.HostToolResultFailure {
		t.Fatalf("business tool must wait while a cooperative pause is pending: calls=%d out=%+v err=%v", calls, out, err)
	}
	if !strings.Contains(out.TextResultForLLM, "pause") {
		t.Fatalf("business pause denial must explain the pause gate, got %s", out.TextResultForLLM)
	}
}

func TestQCReadOnlyToolNamedCheckpointConsumesReadBudget(t *testing.T) {
	g := session.NewGateController(session.GateControllerConfig{ReadOnlyCallCap: 1})
	for _, name := range []string{"read_catalog", "checkpoint"} {
		g.RegisterHostToolSpec(runtime.HostToolSpec{Name: name})
	}
	calls := 0
	handler := func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		calls++
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess}, nil
	}
	read := g.WrapReadOnlyHostTool("read_catalog", handler)
	out, err := read(t.Context(), runtime.ToolInvocation{ToolCallID: "first-read", ToolName: "read_catalog"})
	if err != nil || calls != 1 || out.ResultType != runtime.HostToolResultSuccess {
		t.Fatalf("first read should consume the only token: calls=%d out=%+v err=%v", calls, out, err)
	}
	read = g.WrapReadOnlyHostTool("checkpoint", handler)
	out, err = read(t.Context(), runtime.ToolInvocation{ToolCallID: "second-read", ToolName: "checkpoint"})
	if err != nil || calls != 1 || out.ResultType != runtime.HostToolResultFailure {
		t.Fatalf("second read should be denied at cap regardless of name: calls=%d out=%+v err=%v", calls, out, err)
	}
	if !strings.Contains(strings.ToLower(out.TextResultForLLM), "quota exhausted") {
		t.Fatalf("ordinary read-only checkpoint must be denied by read quota, got %s", out.TextResultForLLM)
	}
}

func TestQCHostProtocolToolsKeepPositiveAdmission(t *testing.T) {
	hooks := &protocolPauseRegressionHooks{}
	var paused bool
	g := session.NewGateController(session.GateControllerConfig{
		Hooks:           hooks,
		ReadOnlyCallCap: 1,
		FlushHook:       func(context.Context) error { return nil },
		PauseRequested:  func() bool { return paused },
	})
	checkpointSpec, checkpoint := session.NewCheckpointTool("checkpoint", "", g, nil)
	out, err := checkpoint(t.Context(), runtime.ToolInvocation{
		ToolCallID:    "native-checkpoint",
		ToolName:      checkpointSpec.Name,
		ArgumentsJSON: []byte(`{"completed":["saved work"],"next_steps":["continue"]}`),
	})
	if err != nil || out.ResultType != runtime.HostToolResultSuccess || hooks.checkpointCount() != 1 {
		t.Fatalf("native checkpoint must stay admitted: out=%+v err=%v checkpoints=%d", out, err, hooks.checkpointCount())
	}

	paused = true
	pauseSpec, pause := session.NewPauseTool("pause_task", "", g, nil)
	out, err = pause(t.Context(), runtime.ToolInvocation{
		ToolCallID:    "cooperative-pause",
		ToolName:      pauseSpec.Name,
		ArgumentsJSON: []byte(`{"completed":["saved work"],"next_steps":["continue"]}`),
	})
	if err != nil || out.ResultType != runtime.HostToolResultSuccess || hooks.checkpointCount() != 2 {
		t.Fatalf("cooperative pause must stay admitted when requested: out=%+v err=%v checkpoints=%d", out, err, hooks.checkpointCount())
	}
	outcome, done := g.Outcome()
	if !done || outcome.Status != session.OutcomePaused {
		t.Fatalf("cooperative pause must end with OutcomePaused, got done=%t outcome=%+v", done, outcome)
	}
}
