package session

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
)

type slice238R2Op struct {
	kind, id, tool, args string
	failure              bool
	channel              runtime.ObservationChannel
}

func TestSlice238Round2CorrelationRegression(t *testing.T) {
	const (
		cmd     = `{"command":"printf audit"}`
		wrapped = `{"command":["bash","-lc","printf audit"]}`
		a       = `{"file_path":"a.txt"}`
		b       = `{"file_path":"b.txt"}`
	)
	hook, perm := runtime.ObservationChannelHook, runtime.ObservationChannelPermission
	cases := []struct {
		name                       string
		ops                        []slice238R2Op
		wantBefore, wantAfter      int
		wantAccepted               bool
		factContains, factExcludes string
		legacy, quota              bool
		wantQuota                  int
	}{
		{
			name: "same_channel_anonymous_calls_are_distinct_invocations",
			ops: []slice238R2Op{
				{kind: "pre", tool: "Read", args: a, channel: hook},
				{kind: "pre", tool: "Read", args: a, channel: hook},
				{kind: "post", tool: "Read", args: a, channel: hook},
			},
			wantBefore: 1, wantAfter: 1,
		},
		{
			name: "cross_channel_merge_reserves_only_one_quota",
			ops: []slice238R2Op{
				{kind: "pre", tool: "Read", args: a, channel: hook},
				{kind: "pre", tool: "Read", args: a, channel: perm},
				{kind: "post", tool: "Read", args: a, channel: hook},
			},
			wantAccepted: true, quota: true, wantQuota: 1,
		},
		{
			name: "definitive_hook_alias_can_refund_provisional_native_success",
			ops: []slice238R2Op{
				{kind: "pre", id: "hook-a", tool: "Read", args: a, channel: hook},
				{kind: "start", id: "native-a", tool: "Read", args: a},
				{kind: "complete", id: "native-a", tool: "Read"},
				{kind: "post", id: "hook-a", tool: "Read", args: a, channel: hook, failure: true},
			},
			wantAccepted: true, quota: true, wantQuota: 2,
		},
		{
			name: "late_definitive_hook_cannot_steal_named_sibling_with_same_subject",
			ops: []slice238R2Op{
				{kind: "pre", id: "hook-a", tool: "Read", args: a, channel: hook},
				{kind: "start", id: "item-a", tool: "Read", args: a},
				{kind: "complete", id: "item-a", tool: "Read"},
				{kind: "pre", id: "hook-b", tool: "Read", args: a, channel: hook},
				{kind: "post", id: "hook-a", tool: "Read", args: a, channel: hook, failure: true},
			},
			wantBefore: 1, wantAfter: 1, quota: true, wantQuota: 1,
		},
		{
			name: "late_definitive_hook_reconciles_before_sibling_post",
			ops: []slice238R2Op{
				{kind: "pre", id: "hook-a", tool: "Read", args: a, channel: hook},
				{kind: "start", id: "item-a", tool: "Read", args: a},
				{kind: "complete", id: "item-a", tool: "Read"},
				{kind: "pre", id: "hook-b", tool: "Read", args: a, channel: hook},
				{kind: "post", id: "hook-a", tool: "Read", args: a, channel: hook, failure: true},
				{kind: "post", id: "hook-b", tool: "Read", args: a, channel: hook},
			},
			wantAccepted: true, quota: true, wantQuota: 1,
			factContains: "a.txt", factExcludes: "never-read.txt",
		},
		{
			name: "second_anonymous_call_stays_started_after_first_finishes",
			ops: []slice238R2Op{
				{kind: "pre", tool: "shell", args: cmd, channel: hook},
				{kind: "start", id: "item-a", tool: "shell", args: wrapped},
				{kind: "complete", id: "item-a", tool: "shell"},
				{kind: "pre", tool: "shell", args: cmd, channel: hook},
				{kind: "start", id: "item-b", tool: "shell", args: wrapped},
				{kind: "step"},
			},
			wantBefore: 1, wantAfter: 1,
		},
		{
			name: "workspace_relative_and_absolute_paths_are_one_subject",
			ops: []slice238R2Op{
				{kind: "pre", id: "patch-hook", tool: "apply_patch", args: `{"path":"a.txt"}`, channel: hook},
				{kind: "start", id: "patch-item", tool: "apply_patch", args: `{"path":"/workspace/a.txt"}`},
				{kind: "step"},
			},
			wantBefore: 1, wantAfter: 1,
		},
		{
			name:       "legacy_empty_subject_posts_settle_in_admission_order",
			ops:        slice238R2LegacyCalls(),
			wantBefore: 8, wantAfter: 8, factContains: "file02.txt", factExcludes: "file10.txt",
			legacy: true,
		},
		{
			name: "unmatched_subject_post_cannot_take_anonymous_slot",
			ops: []slice238R2Op{
				{kind: "pre", tool: "Read", args: a, channel: hook},
				{kind: "post", tool: "Read", args: b, channel: perm},
			},
			wantBefore: 1, wantAfter: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := GateControllerConfig{
				ProtocolVersion: 2,
				BuiltinTools: []runtime.BuiltinToolSpec{
					{Name: "Read", Category: runtime.ToolCategoryRead, PathArgKeys: []string{"file_path"}},
					{Name: "shell", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
					{Name: "apply_patch", Category: runtime.ToolCategoryWrite, PathArgKeys: []string{"path"}, ExpectsStreamStart: true},
				},
				FlushHook: func(context.Context) error { return nil },
			}
			if tc.legacy {
				cfg.ProtocolVersion = 1
				cfg.BuiltinTools = nil
			}
			if tc.quota {
				var err error
				cfg.Quota, err = NewQuotaTracker(map[string]int{"Read": 2})
				if err != nil {
					t.Fatal(err)
				}
			}
			g := NewGateController(cfg)
			t.Cleanup(func() {
				if g.turnGate != nil && g.turnGate.actor != nil {
					g.turnGate.actor.Close()
				}
			})
			for i, op := range tc.ops {
				if err := applySlice238R2Op(ctx, g, i, op); err != nil {
					t.Fatalf("op %d: %v", i, err)
				}
			}
			if n := g.ActiveToolCalls(); n != tc.wantBefore {
				t.Errorf("active before barrier=%d want %d", n, tc.wantBefore)
			}
			if tc.quota {
				if remaining, _ := cfg.Quota.Remaining("Read"); remaining != tc.wantQuota {
					t.Errorf("Read quota remaining=%d want %d", remaining, tc.wantQuota)
				}
			}
			if tc.factContains != "" {
				fact := g.FactLedgerSnapshot()
				if !strings.Contains(fact, tc.factContains) || strings.Contains(fact, tc.factExcludes) {
					t.Errorf("completed read fact should contain %s and exclude %s: %s",
						tc.factContains, tc.factExcludes, fact)
				}
			}
			_, handlers := WorkProtocolTools(g, WorkProtocolOptions{})
			out, err := handlers[ToolSofaCompleteWork](ctx, runtime.ToolInvocation{
				ToolCallID: "complete", ToolName: ToolSofaCompleteWork,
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
		})
	}
}

func slice238R2LegacyCalls() []slice238R2Op {
	calls := make([]slice238R2Op, 0, 12)
	for i := 1; i <= 10; i++ {
		calls = append(calls, slice238R2Op{
			kind: "pre", tool: "Read", args: fmt.Sprintf(`{"file_path":"file%02d.txt"}`, i),
		})
	}
	return append(calls, slice238R2Op{kind: "post", tool: "Read"}, slice238R2Op{kind: "post", tool: "Read"})
}

func applySlice238R2Op(ctx context.Context, g *GateController, i int, op slice238R2Op) error {
	cat := runtime.ToolCategoryRead
	switch op.tool {
	case "shell":
		cat = runtime.ToolCategoryExec
	case "apply_patch":
		cat = runtime.ToolCategoryWrite
	}
	switch op.kind {
	case "pre":
		out, err := g.PreToolUse(ctx, runtime.PreToolUseInput{
			HookCallID: fmt.Sprintf("pre-%d", i), ToolCallID: op.id, ToolName: op.tool,
			ArgumentsJSON: []byte(op.args), Category: cat, Channel: op.channel,
		})
		if err != nil {
			return err
		}
		if !out.Allow {
			return fmt.Errorf("pre-tool denied: %s", out.DenyReason)
		}
	case "post":
		return g.PostToolUse(ctx, runtime.PostToolUseInput{
			HookCallID: fmt.Sprintf("post-%d", i), ToolCallID: op.id, ToolName: op.tool,
			ArgumentsJSON: []byte(op.args), Succeeded: !op.failure, Channel: op.channel,
		})
	case "start":
		g.ObserveSessionEvent(g.SessionGeneration(), runtime.Event{
			Kind: runtime.EventToolExecutionStart, ToolCallID: op.id, ToolName: op.tool,
			ArgumentsJSON: []byte(op.args),
		})
	case "step":
		g.ObserveSessionEvent(g.SessionGeneration(), runtime.Event{Kind: runtime.EventModelStepStarted})
	case "complete":
		if _, err := g.PostToolUseContext(ctx, runtime.PostToolUseInput{
			HookCallID: "event-" + op.id, ToolCallID: op.id, ToolName: op.tool, Succeeded: true,
		}); err != nil {
			return err
		}
		g.ObserveSessionEvent(g.SessionGeneration(), runtime.Event{
			Kind: runtime.EventToolExecutionComplete, ToolCallID: op.id, ToolName: op.tool,
		})
	default:
		return fmt.Errorf("unknown op %q", op.kind)
	}
	return nil
}
