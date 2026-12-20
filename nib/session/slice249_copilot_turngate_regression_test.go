package session

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func slice249CopilotManifest() []runtime.BuiltinToolSpec {
	return []runtime.BuiltinToolSpec{
		{Name: "bash", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "view", Category: runtime.ToolCategoryRead, PathArgKeys: []string{"path"}, ExpectsStreamStart: true},
		{Name: "edit", Category: runtime.ToolCategoryWrite, PathArgKeys: []string{"path"}, ExpectsStreamStart: true},
	}
}

func TestSlice249Copilot_RealTurnGateConcurrentBashOutOfOrderAndRefill(t *testing.T) {
	ctx := context.Background()
	probe := &stubWorkspaceProbe{digest: "snap-1"}
	gates := newTestGateController(GateControllerConfig{
		ProtocolVersion: 2,
		BuiltinTools:    slice249CopilotManifest(),
		ReadOnlyCallCap: 4,
		WorkspaceProbe:  probe,
		FlushHook:       func(context.Context) error { return nil },
	})
	t.Cleanup(func() {
		if gates.turnGate != nil && gates.turnGate.actor != nil {
			gates.turnGate.actor.Close()
		}
	})

	// Drain two read-budget tokens through ordinary anonymous HOOK calls.
	runDistinctReads(t, gates, 2)
	require.Equal(t, 2, gates.readBucket.Tokens())

	readArgs := []byte(`{"command":"cat a.txt"}`)
	writeArgs := []byte(`{"command":"write mutated.txt"}`)
	for _, args := range [][]byte{readArgs, writeArgs} {
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			HookCallID:    "pre-hook",
			ToolName:      "bash",
			Category:      runtime.ToolCategoryExec,
			ArgumentsJSON: args,
			Channel:       runtime.ObservationChannelHook,
		})
		require.NoError(t, err)
		require.True(t, pre.Allow, pre.DenyReason)
	}
	require.Equal(t, 2, gates.ActiveToolCalls())

	// Real STREAM_START frames arrive with native IDs and wrap both commands in a
	// shell launcher; neither slot may be stolen by the other command's subject.
	for _, tc := range []struct {
		id   string
		args []byte
	}{
		{id: "tc-read", args: []byte(`{"command":["bash","-lc","cat a.txt"]}`)},
		{id: "tc-write", args: []byte(`{"command":["bash","-lc","write mutated.txt"]}`)},
	} {
		gates.ObserveSessionEvent(gates.SessionGeneration(), runtime.Event{
			Kind: runtime.EventToolExecutionStart, ToolCallID: tc.id, ToolName: "bash", ArgumentsJSON: tc.args,
		})
	}
	require.Equal(t, 2, gates.ActiveToolCalls(), "out-of-order stream starts must bind one slot each")

	// The slow write completes first: its probe digest change must refill the
	// workspace read budget while the read slot stays in flight.
	probe.setDigest("snap-2")
	_, err := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID:    "event-tc-write",
		ToolCallID:    "tc-write",
		ToolName:      "bash",
		ArgumentsJSON: writeArgs,
		Succeeded:     true,
		Channel:       runtime.ObservationChannelStream,
	})
	require.NoError(t, err)
	require.Equal(t, 1, gates.ActiveToolCalls(), "write completion must release only its own slot")
	require.Equal(t, 4, gates.readBucket.Tokens(), "slow write workspace change must refill tokens")
	require.Equal(t, 0, gates.readBucket.CallsSinceLastMutation())

	// A duplicate late completion for the already-finished write cannot release
	// the still-running read slot.
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID:    "event-tc-write-dup",
		ToolCallID:    "tc-write",
		ToolName:      "bash",
		ArgumentsJSON: writeArgs,
		Succeeded:     true,
		Channel:       runtime.ObservationChannelStream,
	})
	require.NoError(t, err)
	require.Equal(t, 1, gates.ActiveToolCalls())

	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID:    "event-tc-read",
		ToolCallID:    "tc-read",
		ToolName:      "bash",
		ArgumentsJSON: readArgs,
		Succeeded:     true,
		Channel:       runtime.ObservationChannelStream,
	})
	require.NoError(t, err)
	require.Equal(t, 0, gates.ActiveToolCalls())
}

func TestSlice249Copilot_ModifiedArgumentsDualFingerprintPostMatch(t *testing.T) {
	manifest := domain.ToolManifest{
		Builtins: []domain.BuiltinToolSpec{
			{Name: "bash", Category: domain.CategoryExec, ExpectsStreamStart: true},
			{Name: "view", Category: domain.CategoryRead, PathArgKeys: []string{"path"}, ExpectsStreamStart: true},
			{Name: "edit", Category: domain.CategoryWrite, PathArgKeys: []string{"path"}, ExpectsStreamStart: true},
		},
	}
	domainCfg := domain.TurnGateDomain{Manifest: manifest, WorkDir: "/workspace"}
	original := []byte(`{"command":"cat a.txt"}`)
	modified := []byte(`{"command":"sed -n '1,5p' a.txt"}`)

	slots, pre := domain.CorrelateObservation(domainCfg, nil, domain.ToolObservation{
		Kind:                  domain.ObservationKindPreTool,
		Channel:               domain.ObservationChannelHook,
		ToolName:              "bash",
		ArgumentsJSON:         original,
		ModifiedArgumentsJSON: modified,
	})
	require.True(t, pre.Matched || pre.Created)
	require.Len(t, slots, 1)
	require.Len(t, slots[0].SubjectKeys, 2, "A and A' must both bind the slot")

	// Real Copilot plugin stream start carries A' and the native tool_call_id.
	slots, start := domain.CorrelateObservation(domainCfg, slots, domain.ToolObservation{
		Kind:          domain.ObservationKindStreamStart,
		Channel:       domain.ObservationChannelStream,
		ToolCallID:    "call_copilot_1",
		ToolName:      "bash",
		ArgumentsJSON: modified,
	})
	require.True(t, start.Matched, "stream start with A' must match the dual-fingerprinted slot")
	require.Equal(t, domain.MatchTierSubject, start.Tier)

	// Anonymous HOOK PostToolUse arrives with args=A' (no native ID) and must
	// settle the exact slot rather than leaking it.
	slots, post := domain.CorrelateObservation(domainCfg, slots, domain.ToolObservation{
		Kind:          domain.ObservationKindStreamComplete,
		Channel:       domain.ObservationChannelHook,
		ToolName:      "bash",
		ArgumentsJSON: modified,
	})
	require.True(t, post.Matched, "empty-ID post with A' must match via dual fingerprint")
	require.Len(t, slots, 1)
	assert.True(t, slots[0].Completed)
}
