package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	turngate "github.com/lonegunmanb/sofa/nib/session/gen/turngate"
	turngatedomain "github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func turnGateRegressionManifest() []runtime.BuiltinToolSpec {
	return []runtime.BuiltinToolSpec{
		{Name: "bash", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "shell", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "Read", Category: runtime.ToolCategoryRead, PathArgKeys: []string{"file_path"}},
		{Name: "read_probe", Category: runtime.ToolCategoryRead},
		{Name: "write_probe", Category: runtime.ToolCategoryWrite},
		{Name: "write", Category: runtime.ToolCategoryWrite},
		{Name: "edit", Category: runtime.ToolCategoryWrite, PathArgKeys: []string{"path"}, ExpectsStreamStart: true},
	}
}

func newTurnGateRegressionTrace(t *testing.T) (string, bool) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "turngate-trace.ndjson")
	t.Setenv("SOFA_TLA_TRACE_FILE", path)
	return path, buildHasWithTLATag()
}

func buildHasWithTLATag() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, setting := range info.Settings {
		if setting.Key != "-tags" {
			continue
		}
		for _, tag := range strings.FieldsFunc(setting.Value, func(r rune) bool {
			return r == ',' || unicode.IsSpace(r)
		}) {
			if tag == "with_tla" {
				return true
			}
		}
	}
	return false
}

func newTurnGateRegressionController(t *testing.T, cfg GateControllerConfig) *GateController {
	t.Helper()
	cfg.ProtocolVersion = 2
	cfg.BuiltinTools = turnGateRegressionManifest()
	gates := newTestGateController(cfg)
	t.Cleanup(func() {
		if gates.turnGate != nil && gates.turnGate.actor != nil {
			gates.turnGate.actor.Close()
		}
	})
	return gates
}

func TestTurnGateRegression_92ToolDriftAndSubagentLeak(t *testing.T) {
	tracePath, requireTrace := newTurnGateRegressionTrace(t)
	ctx := context.Background()

	t.Run("drift_denied_in_read_only", func(t *testing.T) {
		gate := newTurnGateRegressionController(t, GateControllerConfig{
			SessionRole:            "qc",
			Policy:                 testReadOnlyPolicy("qc"),
			ReadOnlyCheckpointRole: true,
			ReadOnlyExecMode:       turngatedomain.ReadOnlyExecDeny,
		})
		unknown, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: "drift-unknown", ToolName: "mystery_probe",
			Category: runtime.ToolCategoryRead, ArgumentsJSON: []byte(`{}`),
			Channel: runtime.ObservationChannelHook,
		})
		require.NoError(t, err)
		assert.False(t, unknown.Allow)
		assert.Contains(t, unknown.DenyReason, "unregistered")

		drift, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: "drift-exec", ToolName: "read_probe",
			Category: runtime.ToolCategoryExec, ArgumentsJSON: []byte(`{}`),
			Channel: runtime.ObservationChannelHook,
		})
		require.NoError(t, err)
		assert.False(t, drift.Allow)
		assert.Contains(t, strings.ToLower(drift.DenyReason), "read-only")

		allowed, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: "drift-read", ToolName: "read_probe",
			Category: runtime.ToolCategoryRead, ArgumentsJSON: []byte(`{}`),
			Channel: runtime.ObservationChannelHook,
		})
		require.NoError(t, err)
		require.True(t, allowed.Allow, allowed.DenyReason)
		require.Equal(t, 1, gate.ActiveToolCalls())
		_, err = gate.PostToolUseContext(ctx, runtime.PostToolUseInput{
			HookCallID: "drift-read-done", ToolCallID: "drift-read",
			ToolName: "read_probe", ArgumentsJSON: []byte(`{}`), Succeeded: true,
			Channel: runtime.ObservationChannelHook,
		})
		require.NoError(t, err)
		assert.Equal(t, 0, gate.ActiveToolCalls())
	})

	t.Run("subagent_in_flight_not_leaked_into_main", func(t *testing.T) {
		var flushCalls int
		gate := newTurnGateRegressionController(t, GateControllerConfig{
			FlushHook: func(context.Context) error {
				flushCalls++
				return nil
			},
		})
		args := []byte(`{"command":"echo subagent"}`)
		pre, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
			HookCallID: "subagent-pre", ToolName: "bash", Category: runtime.ToolCategoryExec,
			ArgumentsJSON: args, Channel: runtime.ObservationChannelHook, SubagentID: "sub-1",
		})
		require.NoError(t, err)
		require.True(t, pre.Allow, pre.DenyReason)
		assert.Equal(t, 1, gate.ActiveToolCalls())

		gate.ObserveSessionEvent(gate.SessionGeneration(), runtime.Event{
			Kind: runtime.EventSubagentStarted, SubagentName: "sub-1",
		})

		_, invoke := NewCompleteTool(DefaultProtocolToolNames().Complete, "", gate, nil)
		out, err := invoke(ctx, runtime.ToolInvocation{
			ToolCallID: "complete", ToolName: DefaultProtocolToolNames().Complete,
			ArgumentsJSON: []byte(`{"summary":"done"}`),
		})
		require.NoError(t, err)
		assert.NotContains(t, out.TextResultForLLM, `"accepted":true`,
			"subagent in-flight slot must block main completion")
		assert.GreaterOrEqual(t, flushCalls, 1,
			"the drain flush must succeed before the subagent gate determines completion")
		assert.Equal(t, 1, gate.ActiveToolCalls())

		_, err = gate.PostToolUseContext(ctx, runtime.PostToolUseInput{
			HookCallID: "subagent-post", ToolName: "bash", ArgumentsJSON: args,
			Succeeded: true, Channel: runtime.ObservationChannelHook, SubagentID: "sub-1",
		})
		require.NoError(t, err)
		assert.Equal(t, 0, gate.ActiveToolCalls())

		after, err := invoke(ctx, runtime.ToolInvocation{
			ToolCallID: "complete-after", ToolName: DefaultProtocolToolNames().Complete,
			ArgumentsJSON: []byte(`{"summary":"done"}`),
		})
		require.NoError(t, err)
		assert.Contains(t, after.TextResultForLLM, `"accepted":true`,
			"completion must succeed after the subagent settles: %s", after.TextResultForLLM)
		assert.Equal(t, 0, gate.ActiveToolCalls())
	})

	assertTurnGateTraceInvariants(t, tracePath, requireTrace)
}

func TestTurnGateRegression_93ConcurrentAnonymousOutOfOrderAndModifiedArgsStealing(t *testing.T) {
	tracePath, requireTrace := newTurnGateRegressionTrace(t)
	ctx := context.Background()
	gate := newTurnGateRegressionController(t, GateControllerConfig{
		ReadOnlyCallCap: 4,
		FlushHook:       func(context.Context) error { return nil },
	})
	origRead := []byte(`{"command":"cat a.txt"}`)
	origWrite := []byte(`{"command":"write mutated.txt"}`)
	modRead := []byte(`{"command":"sed -n '1,5p' a.txt"}`)
	modWrite := []byte(`{"command":"printf mutated > mutated.txt"}`)

	inputRead := runtime.PreToolUseInput{
		HookCallID: "pre-read", ToolName: "bash", Category: runtime.ToolCategoryExec,
		ArgumentsJSON: origRead, Channel: runtime.ObservationChannelHook,
	}
	inputWrite := runtime.PreToolUseInput{
		HookCallID: "pre-write", ToolName: "bash", Category: runtime.ToolCategoryExec,
		ArgumentsJSON: origWrite, Channel: runtime.ObservationChannelHook,
	}
	for _, input := range []runtime.PreToolUseInput{inputRead, inputWrite} {
		pre, err := gate.PreToolUse(ctx, input)
		require.NoError(t, err)
		require.True(t, pre.Allow, pre.DenyReason)
	}
	require.Equal(t, 2, gate.ActiveToolCalls())
	gate.BindModifiedPreToolArguments(ctx, inputRead, modRead)
	gate.BindModifiedPreToolArguments(ctx, inputWrite, modWrite)

	gen := gate.SessionGeneration()
	for _, tc := range []struct {
		id   string
		args []byte
	}{
		{id: "tc-write", args: modWrite},
		{id: "tc-read", args: modRead},
	} {
		gate.ObserveSessionEvent(gen, runtime.Event{
			Kind: runtime.EventToolExecutionStart, ToolCallID: tc.id, ToolName: "bash", ArgumentsJSON: tc.args,
		})
	}
	require.Equal(t, 2, gate.ActiveToolCalls())

	_, err := gate.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID: "write-done", ToolName: "bash", ArgumentsJSON: modWrite,
		Succeeded: true, Channel: runtime.ObservationChannelHook,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, gate.ActiveToolCalls(), "write completion must release only write slot")

	_, err = gate.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID: "write-done-dup", ToolName: "bash", ArgumentsJSON: modWrite,
		Succeeded: true, Channel: runtime.ObservationChannelHook,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, gate.ActiveToolCalls(), "duplicate write completion must not steal read slot")

	_, err = gate.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID: "read-done", ToolName: "bash", ArgumentsJSON: modRead,
		Succeeded: true, Channel: runtime.ObservationChannelHook,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, gate.ActiveToolCalls())

	assertTurnGateTraceInvariants(t, tracePath, requireTrace)
}

func TestTurnGateRegression_94DualObserverOrderAndReadOnlyPoisoning(t *testing.T) {
	tracePath, requireTrace := newTurnGateRegressionTrace(t)
	ctx := context.Background()
	quota, err := NewQuotaTracker(map[string]int{"read_probe": 3})
	require.NoError(t, err)
	gate := newTurnGateRegressionController(t, GateControllerConfig{
		SessionRole:            "qc",
		Policy:                 testReadOnlyPolicy("qc"),
		ReadOnlyCheckpointRole: true,
		Quota:                  quota,
		ReadOnlyExecMode:       turngatedomain.ReadOnlyExecDeny,
	})
	remainingAfter := func(t *testing.T, want int) {
		t.Helper()
		remaining, limited := quota.Remaining("read_probe")
		require.True(t, limited)
		assert.Equal(t, want, remaining)
	}

	// Order A: lenient HOOK READ first, strict PERMISSION WRITE escalates the same call.
	first, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "dual-a", ToolName: "read_probe", Category: runtime.ToolCategoryRead,
		ArgumentsJSON: []byte(`{}`), Channel: runtime.ObservationChannelHook, SubagentID: "sub-1",
	})
	require.NoError(t, err)
	require.True(t, first.Allow, first.DenyReason)
	remainingAfter(t, 2)
	escalate, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "dual-a", ToolName: "read_probe", Category: runtime.ToolCategoryWrite,
		ArgumentsJSON: []byte(`{}`), Channel: runtime.ObservationChannelPermission,
	})
	require.NoError(t, err)
	assert.False(t, escalate.Allow, "strict PERMISSION WRITE must deny the READ slot")
	assert.Contains(t, escalate.DenyReason, "write tools are denied")
	remainingAfter(t, 3)
	assert.Equal(t, 0, gate.turnGate.activeCount())

	// A later less-informative HOOK READ must stay denied monotonically.
	replay, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "dual-a", ToolName: "read_probe", Category: runtime.ToolCategoryRead,
		ArgumentsJSON: []byte(`{}`), Channel: runtime.ObservationChannelHook,
	})
	require.NoError(t, err)
	assert.False(t, replay.Allow, "monotonic denial must survive a later less-informative observation")
	assert.Contains(t, replay.DenyReason, "dual-observer read-only policy")
	remainingAfter(t, 3)
	assert.Equal(t, 0, gate.turnGate.activeCount())

	// Order B: strict PERMISSION WRITE first, then lenient HOOK READ.
	strictFirst, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "dual-b", ToolName: "read_probe", Category: runtime.ToolCategoryWrite,
		ArgumentsJSON: []byte(`{}`), Channel: runtime.ObservationChannelPermission,
	})
	require.NoError(t, err)
	assert.False(t, strictFirst.Allow, "strict PERMISSION WRITE must deny without a prior slot")
	assert.Contains(t, strictFirst.DenyReason, "write tools are denied")
	remainingAfter(t, 3)
	assert.Equal(t, 0, gate.turnGate.activeCount())

	lenientAfter, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "dual-b", ToolName: "read_probe", Category: runtime.ToolCategoryRead,
		ArgumentsJSON: []byte(`{}`), Channel: runtime.ObservationChannelHook,
	})
	require.NoError(t, err)
	assert.False(t, lenientAfter.Allow, "later HOOK READ must stay denied after strict PERMISSION denial")
	assert.Contains(t, lenientAfter.DenyReason, "dual-observer read-only policy")
	remainingAfter(t, 3)
	assert.Equal(t, 0, gate.turnGate.activeCount())

	frames := assertTurnGateTraceInvariants(t, tracePath, requireTrace)
	if requireTrace {
		denyWitnesses := 0
		for _, frame := range frames {
			if frame.Action == "OnObservePre" && frame.Ctrl.DenySeen && frame.Ctrl.Decision == "DENY" {
				denyWitnesses++
			}
		}
		assert.GreaterOrEqual(t, denyWitnesses, 4,
			"every denial observation across both observer orders must emit a DENY trace witness")
		last := frames[len(frames)-1].Ctrl
		assert.True(t, last.DenySeen, "trace must preserve deny_seen after all later observations")
		assert.Equal(t, "DENY", last.Decision, "trace must preserve monotonic DENY decision")
	}
}

func TestTurnGateRegression_94DeniedCallLifecycleScopedToTurn(t *testing.T) {
	ctx := context.Background()
	newGate := func(t *testing.T) *GateController {
		t.Helper()
		return newTurnGateRegressionController(t, GateControllerConfig{
			SessionRole:            "qc",
			Policy:                 testReadOnlyPolicy("qc"),
			ReadOnlyCheckpointRole: true,
			ReadOnlyExecMode:       turngatedomain.ReadOnlyExecDeny,
		})
	}
	denyWrite := func(t *testing.T, gate *GateController, callID string) {
		t.Helper()
		out, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: callID, ToolName: "read_probe", Category: runtime.ToolCategoryWrite,
			ArgumentsJSON: []byte(`{}`), Channel: runtime.ObservationChannelPermission,
		})
		require.NoError(t, err)
		assert.False(t, out.Allow, "strict PERMISSION WRITE must be denied")
		assert.Contains(t, out.DenyReason, "write tools are denied")
	}
	assertReadDenied := func(t *testing.T, gate *GateController, callID string) {
		t.Helper()
		out, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: callID, ToolName: "read_probe", Category: runtime.ToolCategoryRead,
			ArgumentsJSON: []byte(`{}`), Channel: runtime.ObservationChannelHook,
		})
		require.NoError(t, err)
		assert.False(t, out.Allow, "same-turn monotonic denial must survive a later less-informative observation")
		assert.Contains(t, out.DenyReason, "dual-observer read-only policy")
	}
	assertReadAllowed := func(t *testing.T, gate *GateController, callID string) {
		t.Helper()
		out, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: callID, ToolName: "read_probe", Category: runtime.ToolCategoryRead,
			ArgumentsJSON: []byte(`{}`), Channel: runtime.ObservationChannelHook,
		})
		require.NoError(t, err)
		require.True(t, out.Allow, out.DenyReason)
		require.Equal(t, 1, gate.turnGate.activeCount())
		require.NoError(t, gate.PostToolUse(ctx, runtime.PostToolUseInput{
			HookCallID: "complete-" + callID, ToolCallID: callID, ToolName: "read_probe",
			ArgumentsJSON: []byte(`{}`), Succeeded: true, Channel: runtime.ObservationChannelHook,
		}))
		require.Equal(t, 0, gate.turnGate.activeCount())
	}

	t.Run("begin_turn_resets_denial_for_reused_id", func(t *testing.T) {
		gate := newGate(t)
		denyWrite(t, gate, "call_1")
		assertReadDenied(t, gate, "call_1")
		gate.BeginTurn()
		assertReadAllowed(t, gate, "call_1")
	})

	t.Run("end_turn_and_abort_cleanup_reset_denied_cache", func(t *testing.T) {
		gate := newGate(t)
		denyWrite(t, gate, "call_end")
		gate.EndTurn()
		assertReadAllowed(t, gate, "call_end")

		denyWrite(t, gate, "call_abort")
		gate.AbortTurnCleanup(true)
		assertReadAllowed(t, gate, "call_abort")
	})

	t.Run("session_bind_resets_denied_cache", func(t *testing.T) {
		gate := newGate(t)
		denyWrite(t, gate, "call_bind")
		gate.BindSessionTransport(nil, "mcp__sofa__")
		assertReadAllowed(t, gate, "call_bind")
	})

	t.Run("completion_reports_do_not_clear_same_turn_denial", func(t *testing.T) {
		gate := newGate(t)
		denyWrite(t, gate, "call_complete")
		_, err := gate.PostToolUseContext(ctx, runtime.PostToolUseInput{
			HookCallID: "post-stream", ToolCallID: "call_complete", ToolName: "read_probe",
			ArgumentsJSON: []byte(`{}`), Succeeded: false, Channel: runtime.ObservationChannelStream,
		})
		require.NoError(t, err)
		assertReadDenied(t, gate, "call_complete")

		denyWrite(t, gate, "call_event")
		require.NoError(t, gate.PostToolUse(ctx, runtime.PostToolUseInput{
			HookCallID: eventFallbackHookPrefix + "call_event", ToolCallID: "call_event", ToolName: "read_probe",
			ArgumentsJSON: []byte(`{}`), Succeeded: false, Channel: runtime.ObservationChannelStream,
		}))
		assertReadDenied(t, gate, "call_event")

		gate.BeginTurn()
		assertReadAllowed(t, gate, "call_complete")
		assertReadAllowed(t, gate, "call_event")
	})
}

func TestTurnGateRegression_97PrecheckBrokenChainCrossPipelineAndHandoff(t *testing.T) {
	tracePath, requireTrace := newTurnGateRegressionTrace(t)
	ctx := context.Background()

	t.Run("live_in_flight_blocks_cross_pipeline_completion", func(t *testing.T) {
		gate := newTurnGateRegressionController(t, GateControllerConfig{
			FlushHook: func(context.Context) error { return nil },
		})
		args := []byte(`{"command":"cat live.txt"}`)
		pre, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: "tc-live", ToolName: "bash", Category: runtime.ToolCategoryExec,
			ArgumentsJSON: args, Channel: runtime.ObservationChannelHook,
		})
		require.NoError(t, err)
		require.True(t, pre.Allow, pre.DenyReason)
		gate.ObserveSessionEvent(gate.SessionGeneration(), runtime.Event{
			Kind: runtime.EventToolExecutionStart, ToolCallID: "tc-live", ToolName: "bash", ArgumentsJSON: args,
		})
		require.Equal(t, 1, gate.ActiveToolCalls())

		_, invoke := NewCompleteTool(DefaultProtocolToolNames().Complete, "", gate, nil)
		out, err := invoke(ctx, runtime.ToolInvocation{
			ToolCallID: "complete-live", ToolName: DefaultProtocolToolNames().Complete,
			ArgumentsJSON: []byte(`{"summary":"premature"}`),
		})
		require.NoError(t, err)
		assert.NotContains(t, out.TextResultForLLM, `"accepted":true`)
		assert.Equal(t, 1, gate.ActiveToolCalls())

		_, err = gate.PostToolUseContext(ctx, runtime.PostToolUseInput{
			HookCallID: "live-done", ToolCallID: "tc-live", ToolName: "bash",
			ArgumentsJSON: args, Succeeded: true, Channel: runtime.ObservationChannelStream,
		})
		require.NoError(t, err)
		assert.Equal(t, 0, gate.ActiveToolCalls())
	})

	t.Run("watermark_checkpoint_reclaims_orphan_and_delivers_queued_completion", func(t *testing.T) {
		hooks := &handoffTestHooks{checkpointResult: CheckpointResult{NoChanges: true}}
		liveArgs := []byte(`{"command":"cat live.txt"}`)
		brokenArgs := []byte(`{"command":"printf orphan"}`)
		var (
			gate                   *GateController
			flushCalls             int
			liveSettledDuringFlush bool
		)
		gate = newTurnGateRegressionController(t, GateControllerConfig{
			Hooks: hooks,
			FlushHook: func(fctx context.Context) error {
				flushCalls++
				_, err := gate.PostToolUseContext(fctx, runtime.PostToolUseInput{
					HookCallID: "live-done", ToolCallID: "tc-live", ToolName: "bash",
					ArgumentsJSON: liveArgs, Succeeded: true, Channel: runtime.ObservationChannelStream,
				})
				liveSettledDuringFlush = err == nil
				return err
			},
		})
		gate.BeginTurn()

		orphanPre, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
			HookCallID: "orphan-pre", ToolCallID: "tc-orphan", ToolName: "bash",
			Category: runtime.ToolCategoryExec, ArgumentsJSON: brokenArgs,
			Channel: runtime.ObservationChannelHook,
		})
		require.NoError(t, err)
		require.True(t, orphanPre.Allow, orphanPre.DenyReason)
		livePre, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
			HookCallID: "live-pre", ToolCallID: "tc-live", ToolName: "bash",
			Category: runtime.ToolCategoryExec, ArgumentsJSON: liveArgs,
			Channel: runtime.ObservationChannelHook,
		})
		require.NoError(t, err)
		require.True(t, livePre.Allow, livePre.DenyReason)
		gate.ObserveSessionEvent(gate.SessionGeneration(), runtime.Event{
			Kind: runtime.EventToolExecutionStart, ToolCallID: "tc-live", ToolName: "bash", ArgumentsJSON: liveArgs,
		})
		require.Equal(t, 2, gate.ActiveToolCalls())

		gate.ObserveSessionEvent(gate.SessionGeneration(), runtime.Event{Kind: runtime.EventModelStepStarted})
		gate.ObserveSessionEvent(gate.SessionGeneration(), handoffPressureEvent(164000, 200000, 0.82))
		_, invoke := NewCheckpointTool(DefaultProtocolToolNames().Checkpoint, "", gate, nil)
		out, err := invoke(ctx, runtime.ToolInvocation{
			ToolCallID: "checkpoint-97", ToolName: DefaultProtocolToolNames().Checkpoint,
			ArgumentsJSON: []byte(`{"completed":["saved orphan flush"],"next_steps":["continue in fresh session"]}`),
		})
		require.NoError(t, err)
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`, out.TextResultForLLM)
		assert.Equal(t, 1, hooks.diaryCount(), "sofa_checkpoint must persist the diary through hooks")
		assert.GreaterOrEqual(t, flushCalls, 1, "host tool execution must flush before running")
		assert.True(t, liveSettledDuringFlush, "queued completion observation must settle during the flush callback")
		assert.Equal(t, 0, gate.ActiveToolCalls(), "flush ack must reclaim orphan and settle queued completion")
		require.Equal(t, TurnPreemptContextHandoff, requirePreemptSignal(t, gate))
		if requireTrace {
			require.Eventually(t, func() bool {
				data, err := os.ReadFile(tracePath)
				if err != nil {
					return false
				}
				trace := string(data)
				return strings.Contains(trace, `"handoff_checkpoint_ready":true`) &&
					strings.Contains(trace, `"handoff_preempted":true`)
			}, 3*time.Second, 5*time.Millisecond, "controlled handoff must emit checkpoint-ready and preempted trace frames")
		}
	})

	t.Run("watermark_checkpoint_opens_fresh_session", func(t *testing.T) {
		hooks := &handoffTestHooks{checkpointResult: CheckpointResult{NoChanges: true}}
		sess1 := newHandoffTestSession("tg97-1", func(
			tctx context.Context, s *handoffTestSession, cfg runtime.SessionConfig,
			_ string, onEvent func(runtime.Event),
		) (runtime.TurnSummary, error) {
			if s.turns() > 1 {
				return s.waitAborted(tctx)
			}
			pre, err := handoffInvokePreTool(tctx, cfg, "tg97-orphan", "apply_patch", runtime.ToolCategoryWrite, "edit")
			if err != nil {
				return runtime.TurnSummary{}, err
			}
			if !pre.Allow {
				return runtime.TurnSummary{}, handoffTestFailure("apply_patch must be approved before watermark: %s", pre.DenyReason)
			}
			onEvent(runtime.Event{Kind: runtime.EventModelStepStarted})
			onEvent(handoffPressureEvent(164000, 200000, 0.82))
			out, err := handoffInvokeHost(tctx, cfg, "tg97-checkpoint", DefaultProtocolToolNames().Checkpoint, map[string]any{
				"completed":  []string{"saved turn gate handoff"},
				"next_steps": []string{"continue in fresh session"},
			})
			if err != nil {
				return runtime.TurnSummary{}, err
			}
			if out.ResultType != runtime.HostToolResultSuccess {
				return runtime.TurnSummary{}, handoffTestFailure("checkpoint failed: %s", out.TextResultForLLM)
			}
			return runtime.TurnSummary{TurnID: "tg97-turn-1", FinalContent: "checkpointed"}, nil
		})
		sess2 := newHandoffTestSession("tg97-2", func(
			tctx context.Context, _ *handoffTestSession, cfg runtime.SessionConfig,
			_ string, _ func(runtime.Event),
		) (runtime.TurnSummary, error) {
			out, err := handoffInvokeHost(tctx, cfg, "tg97-complete", DefaultProtocolToolNames().Complete, map[string]any{
				"summary": "turn gate issue 97 complete",
			})
			if err != nil {
				return runtime.TurnSummary{}, err
			}
			if out.ResultType != runtime.HostToolResultSuccess {
				return runtime.TurnSummary{}, handoffTestFailure("complete failed: %s", out.TextResultForLLM)
			}
			return runtime.TurnSummary{TurnID: "tg97-turn-2", FinalContent: "done"}, nil
		})
		opener := &handoffTestOpener{
			caps: withV2TestCapabilities(runtime.Capabilities{
				ProtocolVersion:         2,
				DenyFeedbackMode:        runtime.DenyFeedbackInline,
				SupportsPostToolContext: true,
				BuiltinTools: []runtime.BuiltinToolSpec{
					{Name: "apply_patch", Category: runtime.ToolCategoryWrite, PathArgKeys: []string{"path"}, ExpectsStreamStart: true},
					{Name: "shell", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
					{Name: "read_file", Category: runtime.ToolCategoryRead},
				},
			}),
			sessions: []*handoffTestSession{sess1, sess2},
		}
		result, gates, err := runGenericPhaseWithGates(ctx, GenericPhaseConfig{
			Opener:              opener,
			Prompt:              "turn gate issue 97 handoff",
			Hooks:               hooks,
			SessionRole:         "worker",
			SessionCloseTimeout: time.Second,
		})
		require.NoError(t, err)
		assert.Equal(t, OutcomeSucceeded, result.Outcome.Status)
		assert.Equal(t, 1, sess1.turns(), "the old session must not receive a continuation turn")
		assert.Equal(t, 1, sess1.closes(), "the old session must close before the fresh session runs")
		assert.Equal(t, 1, sess1.flushes(), "sofa_checkpoint must Flush to reclaim the orphaned apply_patch")
		assert.Equal(t, 2, opener.openCount())
		assert.Zero(t, sess2.aborts(), "the immediate preempt must not abort the fresh session")
		assert.Zero(t, gates.turnGate.activeCount(), "Flush reclaim must remove the orphaned apply_patch slot")
	})

	frames := assertTurnGateTraceInvariants(t, tracePath, requireTrace)
	if requireTrace {
		require.NotEmpty(t, frames)
		var witnessed bool
		for _, frame := range frames {
			if frame.Ctrl.HandoffCheckpointReady && frame.Ctrl.HandoffPreempted && frame.Ctrl.HostExecuted {
				witnessed = true
			}
		}
		assert.True(t, witnessed, "trace must witness controlled handoff execution")
	}
}

type turnGateTraceFrame struct {
	MachineID string
	Line      int
	Action    string
	Ctrl      turngate.TurnGateCtrl
}

func assertTurnGateTraceInvariants(t *testing.T, path string, requireTrace bool) []turnGateTraceFrame {
	t.Helper()
	frames := parseTurnGateTrace(t, path, requireTrace)
	for _, frame := range frames {
		assertTurnGateCtrlInvariants(t, frame.Line, frame.Action, &frame.Ctrl)
	}
	assertTurnGateTraceProgress(t, frames)
	return frames
}

func parseTurnGateTrace(t *testing.T, path string, requireTrace bool) []turnGateTraceFrame {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && !requireTrace {
			return nil
		}
		require.NoError(t, err)
	}
	var frames []turnGateTraceFrame
	for i, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record struct {
			MachineType string          `json:"machine_type"`
			MachineID   string          `json:"machine_id"`
			Action      string          `json:"action"`
			Fields      json.RawMessage `json:"fields"`
		}
		require.NoErrorf(t, json.Unmarshal([]byte(line), &record), "trace line %d: %s", i+1, line)
		if record.MachineType != "TurnGate" {
			continue
		}
		require.NotEmpty(t, record.Action, "trace frame %d missing action", i+1)
		var fields struct {
			Ctrl turngate.TurnGateCtrl `json:"ctrl"`
		}
		require.NoErrorf(t, json.Unmarshal(record.Fields, &fields), "trace frame %d fields: %s", i+1, string(record.Fields))
		frames = append(frames, turnGateTraceFrame{
			MachineID: record.MachineID,
			Line:      i + 1,
			Action:    record.Action,
			Ctrl:      fields.Ctrl,
		})
	}
	if requireTrace {
		require.NotEmpty(t, frames, "with_tla build must emit at least one TurnGate trace frame")
	}
	return frames
}

func assertTurnGateCtrlInvariants(t *testing.T, line int, action string, ctrl *turngate.TurnGateCtrl) {
	t.Helper()
	where := fmt.Sprintf("line %d action %s", line, action)
	// TLA StateSet / TypeOK bounded scalar domains.
	assert.GreaterOrEqual(t, ctrl.ModelStepSeq, int64(0), "TypeOK model_step_seq %s", where)
	assert.LessOrEqual(t, ctrl.ModelStepSeq, int64(2), "TypeOK model_step_seq %s", where)
	assert.Contains(t, []string{"IDLE", "NEED_FLUSH", "READY_TO_EXEC"}, ctrl.HostPhase, "TypeOK host_phase %s", where)
	assert.Contains(t, []string{"ALLOW", "DENY"}, ctrl.Decision, "TypeOK decision %s", where)
	assert.GreaterOrEqual(t, ctrl.ActiveReservations, int64(0), "TypeOK active_reservations %s", where)
	assert.LessOrEqual(t, ctrl.ActiveReservations, int64(2), "TypeOK active_reservations %s", where)
	assert.GreaterOrEqual(t, ctrl.QuotaCharges, int64(0), "TypeOK quota_charges %s", where)
	assert.LessOrEqual(t, ctrl.QuotaCharges, int64(2), "TypeOK quota_charges %s", where)
	assert.GreaterOrEqual(t, ctrl.InFlightNonHost, int64(0), "TypeOK in_flight_non_host %s", where)
	assert.LessOrEqual(t, ctrl.InFlightNonHost, int64(2), "TypeOK in_flight_non_host %s", where)

	// TypeOK pending_host_tools sequence bounds, uniqueness and FIFO head slot ownership.
	assert.LessOrEqual(t, len(ctrl.PendingHostTools), 2, "TypeOK pending_host_tools length %s", where)
	seenPending := map[string]struct{}{}
	for _, hostCall := range ctrl.PendingHostTools {
		assert.NotEmpty(t, hostCall, "TypeOK pending_host_tools entry %s", where)
		_, duplicate := seenPending[hostCall]
		assert.False(t, duplicate, "pending_host_tools duplicate %q %s", hostCall, where)
		seenPending[hostCall] = struct{}{}
		assert.Contains(t, ctrl.Slots, hostCall, "pending host tool %q must own a slot %s", hostCall, where)
		assert.Equal(t, 1, ctrl.Slots[hostCall], "pending host tool %q slot state %s", hostCall, where)
		_, present := ctrl.DrainRequired[hostCall]
		assert.True(t, present, "pending host tool %q must be present in drain_required %s", hostCall, where)
	}
	if ctrl.HostPhase == "IDLE" {
		assert.Empty(t, ctrl.PendingHostTools, "IDLE host_phase requires empty pending_host_tools %s", where)
	} else {
		assert.NotEmpty(t, ctrl.PendingHostTools, "host_phase %s requires pending_host_tools %s", ctrl.HostPhase, where)
	}
	if ctrl.HostPhase == "NEED_FLUSH" && len(ctrl.PendingHostTools) > 0 {
		assert.True(t, ctrl.DrainRequired[ctrl.PendingHostTools[0]],
			"NEED_FLUSH head %q must require drain %s", ctrl.PendingHostTools[0], where)
	}
	if ctrl.HostPhase == "READY_TO_EXEC" {
		assert.True(t, ctrl.Flushed, "READY_TO_EXEC requires Flushed %s", where)
	}

	// TypeOK slots map and every dependent map key domain.
	for slotKey, slotState := range ctrl.Slots {
		assert.NotEmpty(t, slotKey, "TypeOK slots key %s", where)
		assert.GreaterOrEqual(t, slotState, 0, "TypeOK slot %q %s", slotKey, where)
		assert.LessOrEqual(t, slotState, 4, "TypeOK slot %q %s", slotKey, where)
	}
	for key := range ctrl.DrainRequired {
		assert.NotEmpty(t, key, "TypeOK drain_required key %s", where)
		assert.Contains(t, ctrl.Slots, key, "drain_required key %q outside slots domain %s", key, where)
	}
	countedAccounted := int64(0)
	for key, accounted := range ctrl.Accounted {
		assert.NotEmpty(t, key, "TypeOK accounted key %s", where)
		assert.Contains(t, ctrl.Slots, key, "accounted key %q outside slots domain %s", key, where)
		if accounted {
			countedAccounted++
			assert.Contains(t, []int{1, 2, 3}, ctrl.Slots[key], "accounted key %q slot state %s", key, where)
		}
	}
	for key, step := range ctrl.ApprovedSteps {
		assert.NotEmpty(t, key, "TypeOK approved_steps key %s", where)
		assert.Contains(t, ctrl.Slots, key, "approved_steps key %q outside slots domain %s", key, where)
		assert.GreaterOrEqual(t, step, int64(0), "TypeOK approved_steps %q %s", key, where)
		assert.LessOrEqual(t, step, int64(2), "TypeOK approved_steps %q %s", key, where)
		assert.LessOrEqual(t, step, ctrl.ModelStepSeq, "approved_steps %q cannot exceed model_step_seq %s", key, where)
		expects, present := ctrl.ExpectsStream[key]
		assert.True(t, present && expects, "approved_steps key %q must expect stream %s", key, where)
	}
	for key, expects := range ctrl.ExpectsStream {
		assert.NotEmpty(t, key, "TypeOK expects_stream key %s", where)
		assert.Contains(t, ctrl.Slots, key, "expects_stream key %q outside slots domain %s", key, where)
		if expects {
			_, approved := ctrl.ApprovedSteps[key]
			assert.True(t, approved, "expects_stream key %q missing approved_steps entry %s", key, where)
		}
	}
	for key, started := range ctrl.StreamStarted {
		assert.NotEmpty(t, key, "TypeOK stream_started key %s", where)
		assert.Contains(t, ctrl.Slots, key, "stream_started key %q outside slots domain %s", key, where)
		if started {
			assert.True(t, ctrl.ExpectsStream[key], "stream_started key %q must expect stream %s", key, where)
			assert.Contains(t, []int{3, 4}, ctrl.Slots[key], "stream_started key %q slot state %s", key, where)
		}
	}

	// TurnGate.tla committed invariants, evaluated frame-by-frame.
	assert.LessOrEqual(t, ctrl.ActiveReservations, int64(1), "Inv_NoReservationStealing %s", where)
	assert.Equal(t, countedAccounted, ctrl.InFlightNonHost, "Inv_InFlightAccounting %s", where)
	if ctrl.DenySeen {
		assert.Equal(t, "DENY", ctrl.Decision, "Inv_DualObserverMonotonicDeny %s", where)
	}
	assert.Equal(t, ctrl.DenySeen, ctrl.Decision == "DENY", "Decision DENY iff DenySeen %s", where)
	assert.LessOrEqual(t, ctrl.QuotaCharges, int64(1), "Inv_AtMostOnceQuotaCharge %s", where)
	if ctrl.HostExecuted {
		assert.True(t, ctrl.Flushed, "Inv_HostToolCausalBarrier %s", where)
	}

	// Handoff and stream state consistency from the committed model.
	if ctrl.HandoffCheckpointReady {
		assert.GreaterOrEqual(t, ctrl.ModelStepSeq, int64(1), "handoff_checkpoint_ready requires model step %s", where)
	}
	if ctrl.HandoffPreempted {
		assert.True(t, ctrl.HandoffCheckpointReady, "handoff_preempted requires handoff_checkpoint_ready %s", where)
		assert.True(t, ctrl.HostExecuted, "handoff_preempted requires host_executed %s", where)
		assert.True(t, ctrl.Flushed, "handoff_preempted requires flushed %s", where)
	}
}

func assertTurnGateTraceProgress(t *testing.T, frames []turnGateTraceFrame) {
	t.Helper()
	groups := map[string][]turnGateTraceFrame{}
	var machineOrder []string
	for _, frame := range frames {
		require.NotEmpty(t, frame.MachineID, "TurnGate trace frame line %d missing machine_id", frame.Line)
		if _, seen := groups[frame.MachineID]; !seen {
			machineOrder = append(machineOrder, frame.MachineID)
		}
		groups[frame.MachineID] = append(groups[frame.MachineID], frame)
	}
	for _, machineID := range machineOrder {
		assertTurnGateMachineProgress(t, machineID, groups[machineID])
	}
}

func assertTurnGateMachineProgress(t *testing.T, machineID string, frames []turnGateTraceFrame) {
	t.Helper()
	for index := range frames {
		frame := frames[index]
		ctrl := &frame.Ctrl
		where := fmt.Sprintf("machine %s line %d action %s", machineID, frame.Line, frame.Action)
		// Production hardcodes MachineID "session-gate", so multiple test
		// GateController instances in one trace file appear under one ID. A
		// fresh controller's first allowed observation starts a new sequence.
		if index > 0 && !isFreshTurnGateControllerFrame(ctrl) {
			prev := &frames[index-1].Ctrl
			if prev.DenySeen && !isFreshTurnGateControllerFrame(prev) {
				assert.True(t, ctrl.DenySeen, "Inv_DualObserverMonotonicDeny sequence cleared %s", where)
				assert.Equal(t, "DENY", ctrl.Decision, "Inv_DualObserverMonotonicDeny sequence decision %s", where)
			}
			assert.True(t, validPendingHostTransition(prev.PendingHostTools, ctrl.PendingHostTools),
				"pending_host_tools FIFO ordering violated %s: %v -> %v", where, prev.PendingHostTools, ctrl.PendingHostTools)
		}
		if ctrl.HostPhase == "NEED_FLUSH" && len(ctrl.PendingHostTools) > 0 {
			assert.True(t, eventuallyTurnGateFrame(frames, index, func(candidate *turngate.TurnGateCtrl) bool {
				return candidate.HostPhase != "NEED_FLUSH" || len(candidate.PendingHostTools) == 0
			}), "Live_FlushHostBarrierProgress stalled %s", where)
			head := ctrl.PendingHostTools[0]
			for key, slot := range ctrl.Slots {
				if slot != 2 || !ctrl.ExpectsStream[key] || ctrl.StreamStarted[key] || key == head ||
					ctrl.ApprovedSteps[key] >= ctrl.ModelStepSeq {
					continue
				}
				assert.True(t, eventuallyTurnGateFrame(frames, index, func(candidate *turngate.TurnGateCtrl) bool {
					return candidate.Slots[key] != 2
				}), "Live_OrphanReclaimAndHandoffProgress orphan %q not reclaimed %s", key, where)
			}
		}
		if ctrl.HostPhase == "READY_TO_EXEC" && len(ctrl.PendingHostTools) > 0 {
			assert.True(t, eventuallyTurnGateFrame(frames, index, func(candidate *turngate.TurnGateCtrl) bool {
				return candidate.HostPhase != "READY_TO_EXEC" || len(candidate.PendingHostTools) == 0
			}), "Live_RunHostToolProgress stalled %s", where)
			if ctrl.HandoffCheckpointReady && ctrl.InFlightNonHost == 0 {
				assert.True(t, eventuallyTurnGateFrame(frames, index, func(candidate *turngate.TurnGateCtrl) bool {
					return candidate.HandoffPreempted || candidate.InFlightNonHost != 0
				}), "Live_OrphanReclaimAndHandoffProgress handoff stalled %s", where)
			}
		}
	}
}

func isFreshTurnGateControllerFrame(ctrl *turngate.TurnGateCtrl) bool {
	return ctrl.ModelStepSeq == 0 &&
		!ctrl.DenySeen &&
		ctrl.Decision == "ALLOW" &&
		ctrl.HostPhase == "IDLE" &&
		len(ctrl.PendingHostTools) == 0 &&
		!ctrl.Flushed &&
		!ctrl.HostExecuted &&
		!ctrl.HandoffCheckpointReady &&
		!ctrl.HandoffPreempted &&
		ctrl.InFlightNonHost == 1 &&
		ctrl.ActiveReservations == 1 &&
		ctrl.QuotaCharges == 1
}

func eventuallyTurnGateFrame(
	frames []turnGateTraceFrame,
	from int,
	predicate func(*turngate.TurnGateCtrl) bool,
) bool {
	for index := from; index < len(frames); index++ {
		if predicate(&frames[index].Ctrl) {
			return true
		}
	}
	return false
}

func validPendingHostTransition(prev, next []string) bool {
	if slices.Equal(prev, next) {
		return true
	}
	if len(next) == len(prev)+1 && slices.Equal(next[:len(prev)], prev) {
		return true
	}
	if len(prev) > 0 && slices.Equal(next, prev[1:]) {
		return true
	}
	return false
}
