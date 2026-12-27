package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
)

type slice238QCOp struct {
	kind, id, tool, args, child string
	channel                     runtime.ObservationChannel
}

type slice238QCCase struct {
	name                       string
	flushFailure, missingFlush bool
	ops                        []slice238QCOp
	wantBefore, wantAfter      int
	wantAccepted               bool
	factContains, factExcludes string
}

func TestSlice238DrainBarrierAndCorrelationRegression(t *testing.T) {
	const cmd = `{"command":"printf audit"}`
	const wrapped = `{"command":["bash","-lc","printf audit"]}`
	const a = `{"file_path":"a.txt"}`
	const b = `{"file_path":"b.txt"}`
	hook, perm := runtime.ObservationChannelHook, runtime.ObservationChannelPermission
	cases := []slice238QCCase{
		{name: "control_empty_successful_flush", wantAccepted: true},
		{name: "failed_flush_must_block_even_empty_ledger", flushFailure: true},
		{name: "v2_missing_flush_must_not_ack", missingFlush: true},
		{name: "control_successful_flush_reclaims_true_orphan", ops: []slice238QCOp{
			{kind: "pre", id: "hook-a", tool: "shell", args: cmd, channel: hook}, {kind: "step"},
		}, wantBefore: 1, wantAccepted: true},
		{name: "failed_flush_must_not_reclaim_orphan", flushFailure: true, ops: []slice238QCOp{
			{kind: "pre", id: "hook-a", tool: "shell", args: cmd, channel: hook}, {kind: "step"},
		}, wantBefore: 1, wantAfter: 1},
		{name: "control_matching_native_stream_stays_active", ops: []slice238QCOp{
			{kind: "pre", id: "native-a", tool: "shell", args: cmd, channel: hook},
			{kind: "start", id: "native-a", tool: "shell", args: wrapped}, {kind: "step"},
		}, wantBefore: 1, wantAfter: 1},
		{name: "cross_id_normalized_command_stream_stays_active", ops: []slice238QCOp{
			{kind: "pre", id: "hook-a", tool: "shell", args: cmd, channel: hook},
			{kind: "start", id: "item-a", tool: "shell", args: wrapped}, {kind: "step"},
		}, wantBefore: 1, wantAfter: 1},
		{name: "no_id_hook_binds_native_stream", ops: []slice238QCOp{
			{kind: "pre", tool: "shell", args: cmd, channel: hook},
			{kind: "start", id: "item-a", tool: "shell", args: wrapped}, {kind: "step"},
		}, wantBefore: 1, wantAfter: 1},
		{name: "empty_subject_unique_family_stream_binds", ops: []slice238QCOp{
			{kind: "pre", id: "hook-a", tool: "shell", args: cmd, channel: hook},
			{kind: "start", id: "item-a", tool: "shell"}, {kind: "step"},
		}, wantBefore: 1, wantAfter: 1},
		{name: "subagent_native_stream_stays_active", ops: []slice238QCOp{
			{kind: "pre", id: "child-call", tool: "shell", args: cmd, child: "child", channel: hook},
			{kind: "start", id: "child-call", tool: "shell", args: cmd, child: "child"}, {kind: "step"},
		}, wantBefore: 1, wantAfter: 1},
		{name: "no_id_hook_permission_are_one_invocation", ops: []slice238QCOp{
			{kind: "pre", tool: "Read", args: a, channel: hook},
			{kind: "pre", tool: "Read", args: a, channel: perm},
			{kind: "post", tool: "Read", args: a, channel: hook},
		}, wantAccepted: true},
		{name: "anonymous_hook_completed_by_runtime_event_fallback", ops: []slice238QCOp{
			{kind: "pre", tool: "Read", args: a, channel: hook},
			{kind: "start", id: "item-a", tool: "Read", args: a},
			{kind: "complete", id: "item-a", tool: "Read"},
		}, wantAccepted: true},
		{name: "reverse_anonymous_completion_records_actual_path", ops: []slice238QCOp{
			{kind: "pre", tool: "Read", args: a, channel: hook},
			{kind: "pre", tool: "Read", args: b, channel: hook},
			{kind: "post", tool: "Read", args: b, channel: hook},
		}, wantBefore: 1, wantAfter: 1, factContains: "b.txt", factExcludes: "a.txt"},
		{name: "unmatched_subject_post_cannot_take_named_slot", ops: []slice238QCOp{
			{kind: "pre", id: "live-a", tool: "Read", args: a, channel: hook},
			{kind: "post", id: "completed-b", tool: "Read", args: b, channel: perm},
		}, wantBefore: 1, wantAfter: 1},
		{name: "unmatched_subject_post_cannot_take_anonymous_slot", ops: []slice238QCOp{
			{kind: "pre", tool: "Read", args: a, channel: hook},
			{kind: "post", tool: "Read", args: b, channel: perm},
		}, wantBefore: 1, wantAfter: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runSlice238QCCase(t, tc)
		})
	}
}

func runSlice238QCCase(t *testing.T, tc slice238QCCase) {
	t.Helper()
	ctx := context.Background()
	cfg := GateControllerConfig{ProtocolVersion: 2, BuiltinTools: []runtime.BuiltinToolSpec{
		{Name: "Read", Category: runtime.ToolCategoryRead, PathArgKeys: []string{"file_path"}},
		{Name: "shell", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
	}}
	if !tc.missingFlush {
		cfg.FlushHook = func(context.Context) error {
			if tc.flushFailure {
				return errors.New("flush transport timed out before acknowledgement")
			}
			return nil
		}
	}
	g := newTestGateController(cfg)
	t.Cleanup(func() {
		if g.turnGate != nil && g.turnGate.actor != nil {
			g.turnGate.actor.Close()
		}
	})
	for i, op := range tc.ops {
		if err := applySlice238QCOp(ctx, g, i, op); err != nil {
			t.Fatal(err)
		}
	}
	if n := g.ActiveToolCalls(); n != tc.wantBefore {
		t.Errorf("active before barrier=%d want %d", n, tc.wantBefore)
	}
	if tc.factContains != "" {
		fact := g.FactLedgerSnapshot()
		if !strings.Contains(fact, tc.factContains) || strings.Contains(fact, tc.factExcludes) {
			t.Errorf("completed read fact should contain %s and exclude unfinished %s: %s",
				tc.factContains, tc.factExcludes, fact)
		}
	}
	_, completeWork := NewCompleteTool(DefaultProtocolToolNames().Complete, "", g, nil)
	out, err := completeWork(ctx, runtime.ToolInvocation{
		ToolCallID: "complete", ToolName: DefaultProtocolToolNames().Complete,
		ArgumentsJSON: []byte(`{"summary":"done"}`),
	})
	if err != nil {
		t.Fatalf("completion handler: %v", err)
	}
	accepted := strings.Contains(out.TextResultForLLM, `"accepted":true`)
	if accepted != tc.wantAccepted {
		t.Errorf("completion accepted=%v want %v: %s", accepted, tc.wantAccepted, out.TextResultForLLM)
	}
	if n := g.ActiveToolCalls(); n != tc.wantAfter {
		t.Errorf("active after barrier=%d want %d", n, tc.wantAfter)
	}
}

func applySlice238QCOp(ctx context.Context, g *GateController, i int, op slice238QCOp) error {
	cat := runtime.ToolCategoryRead
	if op.tool == "shell" {
		cat = runtime.ToolCategoryExec
	}
	switch op.kind {
	case "pre":
		out, err := g.PreToolUse(ctx, runtime.PreToolUseInput{
			HookCallID: "pre", ToolCallID: op.id, ToolName: op.tool,
			ArgumentsJSON: []byte(op.args), Category: cat, Channel: op.channel, SubagentID: op.child,
		})
		if err != nil {
			return err
		}
		if !out.Allow {
			return errors.New("pre-tool call denied")
		}
	case "post":
		if err := g.PostToolUse(ctx, runtime.PostToolUseInput{
			HookCallID: "post", ToolCallID: op.id, ToolName: op.tool,
			ArgumentsJSON: []byte(op.args), Succeeded: true, Channel: op.channel,
		}); err != nil {
			return err
		}
	case "start":
		g.ObserveSessionEvent(g.SessionGeneration(), runtime.Event{
			Kind: runtime.EventToolExecutionStart, ToolCallID: op.id, ToolName: op.tool,
			ArgumentsJSON: []byte(op.args), SubagentName: op.child,
		})
	case "step":
		g.ObserveSessionEvent(g.SessionGeneration(), runtime.Event{Kind: runtime.EventModelStepStarted})
	case "complete":
		g.ObserveSessionEvent(g.SessionGeneration(), runtime.Event{
			Kind: runtime.EventToolExecutionComplete, ToolCallID: op.id, ToolName: op.tool,
		})
		return g.PostToolUse(ctx, runtime.PostToolUseInput{
			HookCallID: "event-" + op.id, ToolCallID: op.id, ToolName: op.tool, Succeeded: true,
		})
	default:
		return fmt.Errorf("unknown op %s at %d", op.kind, i)
	}
	return nil
}
