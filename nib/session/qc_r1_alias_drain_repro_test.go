package session_test

import (
	"context"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/session"
)

func TestQCPauseAliasUsesOwnDrainPolicy(t *testing.T) {
	var mu sync.Mutex
	var order []string
	flushes := 0
	hooks := &protocolPauseRegressionHooks{
		onCheckpoint: func() {
			mu.Lock()
			order = append(order, "checkpoint")
			mu.Unlock()
		},
	}
	g := session.NewGateController(session.GateControllerConfig{
		Hooks:          hooks,
		PauseRequested: func() bool { return true },
		FlushHook: func(context.Context) error {
			mu.Lock()
			flushes++
			order = append(order, "flush")
			mu.Unlock()
			return nil
		},
	})
	g.RegisterHostToolSpec(runtime.HostToolSpec{Name: "pause"})
	spec, handler := session.NewPauseTool("pause_task", "", g, nil)
	if !spec.RequiresNonHostDrain {
		t.Fatal("cooperative pause advertises no drain")
	}
	out, err := handler(t.Context(), runtime.ToolInvocation{
		ToolCallID:    "pause-after-request",
		ToolName:      spec.Name,
		ArgumentsJSON: []byte(`{"completed":["saved work"],"next_steps":["continue"]}`),
	})
	if err != nil || out.ResultType != runtime.HostToolResultSuccess || hooks.checkpointCount() != 1 {
		t.Fatalf("cooperative pause did not persist its checkpoint: out=%+v err=%v checkpoints=%d", out, err, hooks.checkpointCount())
	}
	mu.Lock()
	gotOrder := append([]string(nil), order...)
	gotFlushes := flushes
	mu.Unlock()
	if gotFlushes != 1 {
		t.Fatalf("cooperative pause used another tool's barrier policy: flushes=%d, want 1", gotFlushes)
	}
	if len(gotOrder) != 2 || gotOrder[0] != "flush" || gotOrder[1] != "checkpoint" {
		t.Fatalf("cooperative pause must flush before persisting its checkpoint: order=%v", gotOrder)
	}
	outcome, done := g.Outcome()
	if !done || outcome.Status != session.OutcomePaused {
		t.Fatalf("cooperative pause must end with OutcomePaused, got done=%t outcome=%+v", done, outcome)
	}
}
