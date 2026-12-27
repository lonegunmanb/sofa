package session

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadBudget280bToolExemptionsAdversarial(t *testing.T) {
	// Probe 1: interleave harness hooks and wrapped host calls against the same budget.
	// Probe 2: exhaust the single token and verify only protocol traffic can still run.
	// Probe 3: count actual host handler executions and check admission at the quota boundary.
	// Probe 4: a denied payload never executes or releases capacity for another read.
	// Probe 5: construct the production gate, register tool specs, and submit JSON arguments.
	t.Parallel()
	t.Run("injected name during admission and settlement", test280bInjectedExemption)
	t.Run("registered payloads and control kinds at limit", test280bRegisteredToolsAtLimit)
}

func test280bInjectedExemption(t *testing.T) {
	const exempt = "report_control_status"
	cfg := GateControllerConfig{ReadOnlyCallCap: 1}
	configured := set280bConfigField(&cfg, "ExemptProtocolTools", []string{exempt})
	gates := NewGateController(cfg)
	first := pre280bRead(t, gates, exempt, "before-cap")
	require.True(t, first.Allow, first.DenyReason)
	settle280bRead(t, gates, exempt, "before-cap")
	if !configured {
		require.Zero(t, gates.readBucket.Tokens(), "pre-slice an uninjected read spends the token")
		denied := pre280bRead(t, gates, exempt, "at-cap")
		require.False(t, denied.Allow)
		require.Contains(t, denied.DenyReason, "Read-only exploration quota exhausted")
		t.Skip("PENDING_IMPL: the configured protocol name is exempt in both pre and post tool hooks")
	}
	assert.Equal(t, 1, gates.readBucket.Tokens())
	ordinary := pre280bRead(t, gates, exempt+"_detail", "consume")
	require.True(t, ordinary.Allow, ordinary.DenyReason)
	settle280bRead(t, gates, exempt+"_detail", "consume")
	require.Zero(t, gates.readBucket.Tokens())
	allowed := pre280bRead(t, gates, exempt, "at-cap")
	require.True(t, allowed.Allow, allowed.DenyReason)
	settle280bRead(t, gates, exempt, "at-cap")
	assert.Equal(t, 1, gates.readBucket.CallsSinceLastMutation())
	denied := pre280bRead(t, gates, exempt+"_detail", "over-cap")
	assert.False(t, denied.Allow)
	assert.Contains(t, denied.DenyReason, "Read-only exploration quota exhausted")
}

func test280bRegisteredToolsAtLimit(t *testing.T) {
	gates := NewGateController(GateControllerConfig{ReadOnlyCallCap: 1, FlushHook: func(context.Context) error { return nil }})
	calls := make(map[string]int)
	read := wrap280bHost(t, gates, "lookup_entry", HostToolReadOnly, calls)
	business := wrap280bHost(t, gates, "lookup_entry_detail", HostToolBusiness, calls)
	require.Equal(t, runtime.HostToolResultSuccess, read("fill").ResultType)
	require.Zero(t, gates.readBucket.Tokens())
	for i := 0; i < DefaultProbationPassesPerDigest; i++ {
		require.Equal(t, runtime.HostToolResultSuccess, business("probation").ResultType)
	}
	for _, tc := range []struct {
		name string
		kind HostToolKind
	}{
		{"save_progress", HostToolCheckpoint}, {"handoff_progress", HostToolHandoff},
		{"finish_progress", HostToolCompleteWork}, {"close_progress", HostToolCustomTerminate},
		{"reply_to_operator", HostToolBoardReply}, {"review_response", HostToolLockedPhase},
	} {
		run := wrap280bHost(t, gates, tc.name, tc.kind, calls)
		out := run("control")
		require.Equal(t, runtime.HostToolResultSuccess, out.ResultType, "%s: %s", tc.name, out.TextResultForLLM)
		assert.Equal(t, 1, calls[tc.name])
	}
	for _, run := range []func(string) runtime.ToolOutput{read, business} {
		denied := run("after-control")
		assert.Equal(t, runtime.HostToolResultFailure, denied.ResultType)
		assert.Contains(t, denied.TextResultForLLM, "Read-only exploration quota exhausted")
	}
	assert.Equal(t, 1, calls["lookup_entry"])
	assert.Equal(t, DefaultProbationPassesPerDigest, calls["lookup_entry_detail"])
	assert.Equal(t, 1+DefaultProbationPassesPerDigest, gates.readBucket.CallsSinceLastMutation())
	assert.Zero(t, gates.readBucket.Tokens())
}

func TestReadBudget280bCheckpointRoleSwitch(t *testing.T) {
	t.Parallel()
	gates := NewGateController(read280bSessionConfig(""))
	const tool = "Read"
	first := pre280bRead(t, gates, tool, "fill")
	require.True(t, first.Allow, first.DenyReason)
	settle280bRead(t, gates, tool, "fill")
	require.Zero(t, gates.readBucket.Tokens())
	gates.SetSessionRole("qc-negotiation")
	require.False(t, pre280bRead(t, gates, tool, "role-only").Allow)
	gates.SetReadOnlyCheckpointRole(true)
	require.True(t, gates.IsReadOnlyCheckpointRole())
	require.True(t, gates.turnGate.readOnlyEnabled())
	exempt := pre280bRead(t, gates, tool, "explicit")
	if _, configured := any(IsExemptSession).(func(string, bool) bool); !configured {
		require.False(t, exempt.Allow, "pre-slice the checkpoint flag did not change the read bucket")
		require.Contains(t, exempt.DenyReason, "Read-only exploration quota exhausted")
		t.Skip("PENDING_IMPL: the explicit checkpoint-role switch updates both the turn gate and the read bucket")
	}
	require.True(t, exempt.Allow, exempt.DenyReason)
	settle280bRead(t, gates, tool, "explicit")
	assert.Equal(t, 1, gates.readBucket.CallsSinceLastMutation())
	gates.SetReadOnlyCheckpointRole(false)
	assert.False(t, gates.IsReadOnlyCheckpointRole())
	assert.False(t, gates.turnGate.readOnlyEnabled())
	denied := pre280bRead(t, gates, tool, "restored")
	assert.False(t, denied.Allow)
	assert.Contains(t, denied.DenyReason, "Read-only exploration quota exhausted")
}

func TestReadBudget280bExplicitSessionConfig(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mode string
		explicit   bool
	}{
		{"permission mode", "  READ_ONLY  ", false}, {"explicit config", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := read280bSessionConfig(tc.mode)
			hasField := set280bConfigField(&cfg, "ReadOnlyBudgetExempt", tc.explicit)
			gates := NewGateController(cfg)
			pre := pre280bRead(t, gates, "Read", "first")
			require.True(t, pre.Allow, pre.DenyReason)
			settle280bRead(t, gates, "Read", "first")
			if tc.explicit && !hasField {
				require.Zero(t, gates.readBucket.Tokens(), "pre-slice the config could not exempt this session")
				t.Skip("PENDING_IMPL: explicit budget exemption initializes both read-only mechanisms")
			}
			assert.Equal(t, 1, gates.readBucket.Tokens())
			assert.True(t, gates.turnGate.readOnlyEnabled())
			assert.False(t, gates.IsReadOnlyCheckpointRole())
		})
	}
}

func read280bSessionConfig(mode string) GateControllerConfig {
	return GateControllerConfig{
		ReadOnlyCallCap: 1, PermissionMode: mode,
		BuiltinTools: []runtime.BuiltinToolSpec{{Name: "Read", Category: runtime.ToolCategoryRead}},
	}
}

func wrap280bHost(t *testing.T, gates *GateController, name string, kind HostToolKind, calls map[string]int) func(string) runtime.ToolOutput {
	t.Helper()
	gates.RegisterHostToolSpec(runtime.HostToolSpec{Name: name})
	wrapped := gates.WrapHostTool(name, kind, "", func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		calls[name]++
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess}, nil
	})
	return func(id string) runtime.ToolOutput {
		t.Helper()
		out, err := wrapped(t.Context(), runtime.ToolInvocation{ToolName: name, ToolCallID: name + "-" + id, ArgumentsJSON: []byte(`{"path":"docs/readme"}`)})
		require.NoError(t, err)
		return out
	}
}

func pre280bRead(t *testing.T, gates *GateController, name, id string) runtime.PreToolUseOutput {
	t.Helper()
	pre, err := gates.PreToolUse(t.Context(), runtime.PreToolUseInput{
		ToolName: name, ToolCallID: id, Category: runtime.ToolCategoryRead, ArgumentsJSON: []byte(`{"path":"docs/readme"}`),
	})
	require.NoError(t, err)
	return pre
}

func settle280bRead(t *testing.T, gates *GateController, name, id string) {
	t.Helper()
	_, err := gates.PostToolUseContext(t.Context(), runtime.PostToolUseInput{ToolName: name, ToolCallID: id, Succeeded: true})
	require.NoError(t, err)
}

func TestReadBudget280bGenericPhaseConfig(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		field string
		value any
	}{
		{"ExemptProtocolTools", []string{"report_control_status"}},
		{"ReadOnlyBudgetExempt", true},
	} {
		t.Run(tc.field, func(t *testing.T) {
			const tool = "report_control_status"
			cfg := GenericPhaseConfig{ReadOnlyCallCap: 1}
			configured := set280bConfigField(&cfg, tc.field, tc.value)
			setup, err := prepareGenericPhase(cfg, &sessionHolder{})
			require.NoError(t, err)
			if tc.field == "ExemptProtocolTools" {
				pre := pre280bRead(t, setup.gates, tool, "first")
				require.True(t, pre.Allow, pre.DenyReason)
				settle280bRead(t, setup.gates, tool, "first")
			} else {
				calls := make(map[string]int)
				read := wrap280bHost(t, setup.gates, "lookup_entry", HostToolReadOnly, calls)
				out := read("first")
				require.Equal(t, runtime.HostToolResultSuccess, out.ResultType, out.TextResultForLLM)
				require.Equal(t, 1, calls["lookup_entry"])
			}
			if !configured {
				require.Zero(t, setup.gates.readBucket.Tokens(), "pre-slice the generic phase config could not exempt this read")
				t.Skip("PENDING_IMPL: generic phase passes the configured exemption into its production gate")
			}
			assert.Equal(t, 1, setup.gates.readBucket.Tokens())
			assert.Equal(t, tc.field == "ReadOnlyBudgetExempt", setup.gates.turnGate.readOnlyEnabled())
		})
	}
}
