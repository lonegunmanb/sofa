package session

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
)

func TestGateController_AgyCrossChannelNativeIDCorrelation(t *testing.T) {
	ctx := context.Background()
	args := []byte(`{"path":"README.md"}`)
	tools := []runtime.BuiltinToolSpec{
		{Name: "file_tool", Category: runtime.ToolCategoryRead, PathArgKeys: []string{"path"}},
	}

	t.Run("distinct cross-channel native IDs share one quota reservation", func(t *testing.T) {
		quota, err := NewQuotaTracker(map[string]int{"file_tool": 1})
		if err != nil {
			t.Fatal(err)
		}
		gates := NewGateController(GateControllerConfig{
			SessionRole:     "qc",
			ProtocolVersion: 2,
			BuiltinTools:    tools,
			Quota:           quota,
		})
		t.Cleanup(func() {
			if gates.turnGate != nil && gates.turnGate.actor != nil {
				gates.turnGate.actor.Close()
			}
		})

		hook, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:    "hook-native-1",
			ToolName:      "file_tool",
			Category:      runtime.ToolCategoryRead,
			ArgumentsJSON: args,
			Channel:       runtime.ObservationChannelHook,
		})
		if err != nil {
			t.Fatalf("hook PreToolUse: %v", err)
		}
		if !hook.Allow {
			t.Fatalf("hook denied: %s", hook.DenyReason)
		}

		for _, channel := range []runtime.ObservationChannel{
			runtime.ObservationChannelPermission,
			runtime.ObservationChannelStream,
		} {
			out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
				ToolCallID:    "acp-native-1",
				ToolName:      "file_tool",
				Category:      runtime.ToolCategoryRead,
				ArgumentsJSON: args,
				Channel:       channel,
			})
			if err != nil {
				t.Fatalf("channel %v PreToolUse: %v", channel, err)
			}
			if !out.Allow {
				t.Fatalf("channel %v denied the same physical read: %s", channel, out.DenyReason)
			}
			remaining, limited := quota.Remaining("file_tool")
			if !limited || remaining != 0 {
				t.Fatalf("channel %v consumed a second quota ticket: remaining=%d limited=%v", channel, remaining, limited)
			}
		}

		if err := gates.PostToolUse(ctx, runtime.PostToolUseInput{
			ToolCallID: "hook-native-1",
			ToolName:   "file_tool",
			Succeeded:  true,
			Channel:    runtime.ObservationChannelHook,
		}); err != nil {
			t.Fatalf("PostToolUse: %v", err)
		}
		if active := gates.ActiveToolCalls(); active != 0 {
			t.Fatalf("active calls=%d want 0", active)
		}
	})

	t.Run("separate same-arguments physical invocation is charged independently", func(t *testing.T) {
		quota, err := NewQuotaTracker(map[string]int{"file_tool": 2})
		if err != nil {
			t.Fatal(err)
		}
		gates := NewGateController(GateControllerConfig{
			SessionRole:     "qc",
			ProtocolVersion: 2,
			BuiltinTools:    tools,
			Quota:           quota,
		})
		t.Cleanup(func() {
			if gates.turnGate != nil && gates.turnGate.actor != nil {
				gates.turnGate.actor.Close()
			}
		})
		pre := func(id string, channel runtime.ObservationChannel) bool {
			out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
				ToolCallID:    id,
				ToolName:      "file_tool",
				Category:      runtime.ToolCategoryRead,
				ArgumentsJSON: args,
				Channel:       channel,
			})
			if err != nil {
				t.Fatalf("PreToolUse %s: %v", id, err)
			}
			return out.Allow
		}

		if !pre("hook-native-1", runtime.ObservationChannelHook) {
			t.Fatal("first hook call denied")
		}
		if !pre("acp-native-1", runtime.ObservationChannelPermission) {
			t.Fatal("cross-channel observation denied")
		}
		if remaining, _ := quota.Remaining("file_tool"); remaining != 1 {
			t.Fatalf("cross-channel observation charged twice: remaining=%d want 1", remaining)
		}
		if !pre("hook-native-2", runtime.ObservationChannelHook) {
			t.Fatal("second physical same-argument hook call denied with quota available")
		}
		if remaining, _ := quota.Remaining("file_tool"); remaining != 0 {
			t.Fatalf("separate same-argument call did not consume quota: remaining=%d want 0", remaining)
		}
		if pre("hook-native-3", runtime.ObservationChannelHook) {
			t.Fatal("exhausted separate same-argument call should be denied")
		}
	})

	t.Run("legacy v1 protocol does not cross-channel alias distinct native IDs", func(t *testing.T) {
		quota, err := NewQuotaTracker(map[string]int{"bash": 2})
		if err != nil {
			t.Fatal(err)
		}
		gates := NewGateController(GateControllerConfig{
			SessionRole:     "qc",
			ProtocolVersion: 1,
			Quota:           quota,
		})
		t.Cleanup(func() {
			if gates.turnGate != nil && gates.turnGate.actor != nil {
				gates.turnGate.actor.Close()
			}
		})
		v1Args := []byte(`{"command":"cat README.md"}`)
		hook, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:    "hook-v1-1",
			ToolName:      "bash",
			Category:      runtime.ToolCategoryExec,
			ArgumentsJSON: v1Args,
			Channel:       runtime.ObservationChannelHook,
		})
		if err != nil {
			t.Fatalf("hook PreToolUse: %v", err)
		}
		if !hook.Allow {
			t.Fatalf("hook denied: %s", hook.DenyReason)
		}
		permission, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:    "acp-v1-2",
			ToolName:      "bash",
			Category:      runtime.ToolCategoryExec,
			ArgumentsJSON: v1Args,
			Channel:       runtime.ObservationChannelPermission,
		})
		if err != nil {
			t.Fatalf("permission PreToolUse: %v", err)
		}
		if !permission.Allow {
			t.Fatalf("permission denied: %s", permission.DenyReason)
		}
		if remaining, limited := quota.Remaining("bash"); !limited || remaining != 0 {
			t.Fatalf("v1 distinct native IDs must reserve independently: remaining=%d limited=%v", remaining, limited)
		}
		if active := gates.ActiveToolCalls(); active != 2 {
			t.Fatalf("active calls=%d want 2 distinct v1 reservations", active)
		}
	})

	t.Run("disjoint line ranges reserve independently", func(t *testing.T) {
		quota, err := NewQuotaTracker(map[string]int{"file_tool": 2})
		if err != nil {
			t.Fatal(err)
		}
		gates := NewGateController(GateControllerConfig{
			SessionRole:     "qc",
			ProtocolVersion: 2,
			BuiltinTools:    tools,
			Quota:           quota,
		})
		t.Cleanup(func() {
			if gates.turnGate != nil && gates.turnGate.actor != nil {
				gates.turnGate.actor.Close()
			}
		})
		first := []byte(`{"path":"README.md","start_line":1,"end_line":15}`)
		second := []byte(`{"path":"README.md","start_line":41,"end_line":55}`)
		hook, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:    "hook-range-1",
			ToolName:      "file_tool",
			Category:      runtime.ToolCategoryRead,
			ArgumentsJSON: first,
			Channel:       runtime.ObservationChannelHook,
		})
		if err != nil {
			t.Fatalf("hook PreToolUse: %v", err)
		}
		if !hook.Allow {
			t.Fatalf("hook denied: %s", hook.DenyReason)
		}
		permission, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:    "acp-range-2",
			ToolName:      "file_tool",
			Category:      runtime.ToolCategoryRead,
			ArgumentsJSON: second,
			Channel:       runtime.ObservationChannelPermission,
		})
		if err != nil {
			t.Fatalf("permission PreToolUse: %v", err)
		}
		if !permission.Allow {
			t.Fatalf("disjoint line-range read denied: %s", permission.DenyReason)
		}
		if remaining, limited := quota.Remaining("file_tool"); !limited || remaining != 0 {
			t.Fatalf("disjoint reads did not reserve independently: remaining=%d limited=%v", remaining, limited)
		}
		if active := gates.ActiveToolCalls(); active != 2 {
			t.Fatalf("active calls=%d want 2 distinct reservations", active)
		}
	})
}

func TestGateController_AgyCrossChannelNormalizedArguments(t *testing.T) {
	ctx := context.Background()
	agyTools := []runtime.BuiltinToolSpec{
		{
			Name:        "read_file",
			Category:    runtime.ToolCategoryRead,
			PathArgKeys: []string{"path", "Path", "AbsolutePath", "file_path", "filePath", "target_file"},
		},
		{
			Name:        "move",
			Category:    runtime.ToolCategoryWrite,
			PathArgKeys: []string{"Source", "Destination", "path", "Path", "AbsolutePath"},
		},
	}
	newGatesForRole := func(t *testing.T, role, toolName string, limit int) (*GateController, *QuotaTracker) {
		t.Helper()
		quota, err := NewQuotaTracker(map[string]int{toolName: limit})
		if err != nil {
			t.Fatal(err)
		}
		gates := NewGateController(GateControllerConfig{
			SessionRole:     role,
			ProtocolVersion: 2,
			BuiltinTools:    agyTools,
			Quota:           quota,
		})
		t.Cleanup(func() {
			if gates.turnGate != nil && gates.turnGate.actor != nil {
				gates.turnGate.actor.Close()
			}
		})
		return gates, quota
	}
	newGates := func(t *testing.T, limit int) (*GateController, *QuotaTracker) {
		t.Helper()
		return newGatesForRole(t, "qc", "read_file", limit)
	}
	runTool := func(t *testing.T, gates *GateController, id, toolName string, category runtime.ToolCategory, channel runtime.ObservationChannel, args string) runtime.PreToolUseOutput {
		t.Helper()
		out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:    id,
			ToolName:      toolName,
			Category:      category,
			ArgumentsJSON: []byte(args),
			Channel:       channel,
		})
		if err != nil {
			t.Fatalf("PreToolUse %s: %v", id, err)
		}
		return out
	}
	run := func(t *testing.T, gates *GateController, id string, channel runtime.ObservationChannel, args string) {
		t.Helper()
		out := runTool(t, gates, id, "read_file", runtime.ToolCategoryRead, channel, args)
		if !out.Allow {
			t.Fatalf("PreToolUse %s denied: %s", id, out.DenyReason)
		}
	}

	t.Run("relative and absolute Path share one reservation", func(t *testing.T) {
		gates, quota := newGates(t, 1)
		run(t, gates, "hook-rel-1", runtime.ObservationChannelHook, `{"Path":"README.md"}`)
		run(t, gates, "acp-abs-2", runtime.ObservationChannelPermission, `{"Path":"/workspace/README.md"}`)
		if remaining, limited := quota.Remaining("read_file"); !limited || remaining != 0 {
			t.Fatalf("relative/absolute Path charged twice: remaining=%d limited=%v", remaining, limited)
		}
		if active := gates.ActiveToolCalls(); active != 1 {
			t.Fatalf("active calls=%d want 1 aliased reservation", active)
		}
	})

	t.Run("Path and AbsolutePath aliases share one reservation", func(t *testing.T) {
		gates, quota := newGates(t, 1)
		run(t, gates, "hook-path-1", runtime.ObservationChannelHook, `{"Path":"/workspace/README.md"}`)
		run(t, gates, "acp-abs-2", runtime.ObservationChannelPermission, `{"AbsolutePath":"/workspace/README.md"}`)
		if remaining, limited := quota.Remaining("read_file"); !limited || remaining != 0 {
			t.Fatalf("Path/AbsolutePath aliases charged twice: remaining=%d limited=%v", remaining, limited)
		}
		if active := gates.ActiveToolCalls(); active != 1 {
			t.Fatalf("active calls=%d want 1 aliased reservation", active)
		}
	})

	t.Run("normalized path with disjoint ranges remains independent", func(t *testing.T) {
		gates, quota := newGates(t, 2)
		run(t, gates, "hook-range-1", runtime.ObservationChannelHook,
			`{"Path":"README.md","start_line":1,"end_line":15}`)
		run(t, gates, "acp-range-2", runtime.ObservationChannelPermission,
			`{"Path":"/workspace/README.md","start_line":41,"end_line":55}`)
		if remaining, limited := quota.Remaining("read_file"); !limited || remaining != 0 {
			t.Fatalf("disjoint normalized-range reads did not reserve independently: remaining=%d limited=%v", remaining, limited)
		}
		if active := gates.ActiveToolCalls(); active != 2 {
			t.Fatalf("active calls=%d want 2 distinct reservations", active)
		}
	})

	t.Run("opposite-direction moves remain distinct under depleted quota", func(t *testing.T) {
		gates, quota := newGatesForRole(t, "worker", "move", 1)
		first := runTool(t, gates, "hook-move-1", "move", runtime.ToolCategoryWrite,
			runtime.ObservationChannelHook, `{"Source":"one.md","Destination":"two.md"}`)
		if !first.Allow {
			t.Fatalf("first move denied: %s", first.DenyReason)
		}
		second := runTool(t, gates, "acp-move-2", "move", runtime.ToolCategoryWrite,
			runtime.ObservationChannelPermission, `{"Source":"two.md","Destination":"one.md"}`)
		if second.Allow {
			t.Fatalf("opposite-direction move aliased onto the first reservation; deny reason=%q", second.DenyReason)
		}
		if remaining, limited := quota.Remaining("move"); !limited || remaining != 0 {
			t.Fatalf("opposite-direction move quota mismatch: remaining=%d limited=%v", remaining, limited)
		}
		if active := gates.ActiveToolCalls(); active != 1 {
			t.Fatalf("active calls=%d want 1 reservation", active)
		}
	})

	t.Run("same-direction relative and absolute move paths share one reservation", func(t *testing.T) {
		gates, quota := newGatesForRole(t, "worker", "move", 1)
		first := runTool(t, gates, "hook-move-rel-1", "move", runtime.ToolCategoryWrite,
			runtime.ObservationChannelHook, `{"Source":"one.md","Destination":"two.md"}`)
		if !first.Allow {
			t.Fatalf("first relative move denied: %s", first.DenyReason)
		}
		second := runTool(t, gates, "acp-move-abs-2", "move", runtime.ToolCategoryWrite,
			runtime.ObservationChannelPermission,
			`{"Source":"/workspace/one.md","Destination":"/workspace/two.md"}`)
		if !second.Allow {
			t.Fatalf("same-direction absolute move aliased incorrectly: %s", second.DenyReason)
		}
		if remaining, limited := quota.Remaining("move"); !limited || remaining != 0 {
			t.Fatalf("same-direction move charged twice: remaining=%d limited=%v", remaining, limited)
		}
		if active := gates.ActiveToolCalls(); active != 1 {
			t.Fatalf("active calls=%d want 1 aliased reservation", active)
		}
	})
}
