package session

import (
	"context"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
)

func TestGateController_ApplyPatchMoveCompletionReleasesHookReservation(t *testing.T) {
	ctx := context.Background()
	tools := []runtime.BuiltinToolSpec{
		{Name: "apply_patch", Category: runtime.ToolCategoryWrite, PathArgKeys: []string{"path"}, ExpectsStreamStart: true},
	}

	cases := []struct {
		name     string
		hookArgs string
		itemArgs string
	}{
		{
			name:     "hook_patch_text_and_list_change_move_path",
			hookArgs: `{"input":"*** Begin Patch\n*** Update File: src/a.go\n*** Move to: src/b.go\n*** End Patch"}`,
			itemArgs: `[{"path":"src/a.go","kind":{"type":"update","movePath":"src/b.go"}}]`,
		},
		{
			name:     "hook_patch_text_and_map_change_move_path",
			hookArgs: `{"input":"*** Begin Patch\n*** Update File: src/a.go\n*** Move to: src/b.go\n*** End Patch"}`,
			itemArgs: `{"src/a.go":{"type":"update","movePath":"src/b.go"}}`,
		},
		{
			name:     "hook_structured_move_and_list_change_move_path",
			hookArgs: `{"path":"src/a.go","kind":{"type":"update","movePath":"src/b.go"}}`,
			itemArgs: `[{"path":"src/a.go","kind":{"type":"update","movePath":"src/b.go"}}]`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newTestGateController(GateControllerConfig{
				SessionRole:     "worker",
				ProtocolVersion: 2,
				BuiltinTools:    tools,
				FlushHook:       func(context.Context) error { return nil },
			})
			t.Cleanup(func() {
				if g.turnGate != nil && g.turnGate.actor != nil {
					g.turnGate.actor.Close()
				}
			})

			pre, err := g.PreToolUse(ctx, runtime.PreToolUseInput{
				HookCallID:    "hook-pre-1",
				ToolCallID:    "hook-move-1",
				ToolName:      "apply_patch",
				ArgumentsJSON: []byte(tc.hookArgs),
				Category:      runtime.ToolCategoryWrite,
				Channel:       runtime.ObservationChannelHook,
			})
			if err != nil {
				t.Fatalf("PreToolUse: %v", err)
			}
			if !pre.Allow {
				t.Fatalf("PreToolUse denied: %s", pre.DenyReason)
			}

			g.ObserveSessionEvent(g.SessionGeneration(), runtime.Event{
				Kind:          runtime.EventToolExecutionStart,
				ToolCallID:    "item-move-1",
				ToolName:      "apply_patch",
				ArgumentsJSON: []byte(tc.itemArgs),
			})
			if active := g.ActiveToolCalls(); active != 1 {
				t.Fatalf("active calls after item start=%d want 1", active)
			}

			// Codex fileChange completion arrives as an app-server item id with no
			// PostToolUse hook and no arguments on the synthesized completion.
			if _, err := g.PostToolUseContext(ctx, runtime.PostToolUseInput{
				HookCallID: "event-item-move-1",
				ToolCallID: "item-move-1",
				ToolName:   "apply_patch",
				Succeeded:  true,
			}); err != nil {
				t.Fatalf("PostToolUseContext: %v", err)
			}
			g.ObserveSessionEvent(g.SessionGeneration(), runtime.Event{
				Kind:       runtime.EventToolExecutionComplete,
				ToolCallID: "item-move-1",
				ToolName:   "apply_patch",
			})
			if active := g.ActiveToolCalls(); active != 0 {
				t.Fatalf("active calls after item completion=%d want 0", active)
			}

			_, completeWork := NewCompleteTool(DefaultProtocolToolNames().Complete, "", g, nil)
			out, err := completeWork(ctx, runtime.ToolInvocation{
				ToolCallID:    "complete-move",
				ToolName:      DefaultProtocolToolNames().Complete,
				ArgumentsJSON: []byte(`{"summary":"move completed"}`),
			})
			if err != nil {
				t.Fatalf("completion handler: %v", err)
			}
			if !strings.Contains(out.TextResultForLLM, `"accepted":true`) {
				t.Fatalf("sofa_complete_work rejected after unique move completion: %s", out.TextResultForLLM)
			}
		})
	}
}

func TestGateController_ApplyPatchMoveConcurrentAmbiguityStaysFailClosed(t *testing.T) {
	ctx := context.Background()
	tools := []runtime.BuiltinToolSpec{
		{Name: "apply_patch", Category: runtime.ToolCategoryWrite, PathArgKeys: []string{"path"}, ExpectsStreamStart: true},
	}
	newGates := func(t *testing.T) *GateController {
		t.Helper()
		g := newTestGateController(GateControllerConfig{
			SessionRole:     "worker",
			ProtocolVersion: 2,
			BuiltinTools:    tools,
			FlushHook:       func(context.Context) error { return nil },
		})
		t.Cleanup(func() {
			if g.turnGate != nil && g.turnGate.actor != nil {
				g.turnGate.actor.Close()
			}
		})
		return g
	}
	pre := func(t *testing.T, g *GateController, id, patch string) {
		t.Helper()
		out, err := g.PreToolUse(ctx, runtime.PreToolUseInput{
			HookCallID:    "pre-" + id,
			ToolCallID:    id,
			ToolName:      "apply_patch",
			ArgumentsJSON: []byte(`{"input":` + patch + `}`),
			Category:      runtime.ToolCategoryWrite,
			Channel:       runtime.ObservationChannelHook,
		})
		if err != nil {
			t.Fatalf("PreToolUse %s: %v", id, err)
		}
		if !out.Allow {
			t.Fatalf("PreToolUse %s denied: %s", id, out.DenyReason)
		}
	}

	t.Run("distinct concurrent moves release only the completed operation", func(t *testing.T) {
		g := newGates(t)
		pre(t, g, "hook-move-a", `"*** Begin Patch\n*** Update File: src/a.go\n*** Move to: src/b.go\n*** End Patch"`)
		pre(t, g, "hook-move-b", `"*** Begin Patch\n*** Update File: src/c.go\n*** Move to: src/d.go\n*** End Patch"`)

		g.ObserveSessionEvent(g.SessionGeneration(), runtime.Event{
			Kind:          runtime.EventToolExecutionStart,
			ToolCallID:    "item-move-b",
			ToolName:      "apply_patch",
			ArgumentsJSON: []byte(`[{"path":"src/c.go","kind":{"type":"update","movePath":"src/d.go"}}]`),
		})
		if _, err := g.PostToolUseContext(ctx, runtime.PostToolUseInput{
			HookCallID: "event-item-move-b",
			ToolCallID: "item-move-b",
			ToolName:   "apply_patch",
			Succeeded:  true,
		}); err != nil {
			t.Fatalf("PostToolUseContext: %v", err)
		}
		if active := g.ActiveToolCalls(); active != 1 {
			t.Fatalf("active calls after completing one of two moves=%d want 1", active)
		}
	})

	t.Run("mismatched move destination does not release another reservation", func(t *testing.T) {
		g := newGates(t)
		pre(t, g, "hook-move-a", `"*** Begin Patch\n*** Update File: src/a.go\n*** Move to: src/b.go\n*** End Patch"`)

		g.ObserveSessionEvent(g.SessionGeneration(), runtime.Event{
			Kind:          runtime.EventToolExecutionStart,
			ToolCallID:    "item-move-wrong",
			ToolName:      "apply_patch",
			ArgumentsJSON: []byte(`[{"path":"src/a.go","kind":{"type":"update","movePath":"src/other.go"}}]`),
		})
		if _, err := g.PostToolUseContext(ctx, runtime.PostToolUseInput{
			HookCallID: "event-item-move-wrong",
			ToolCallID: "item-move-wrong",
			ToolName:   "apply_patch",
			Succeeded:  true,
		}); err != nil {
			t.Fatalf("PostToolUseContext: %v", err)
		}
		if active := g.ActiveToolCalls(); active != 1 {
			t.Fatalf("different-destination move released original reservation: active=%d want 1", active)
		}
	})
}
