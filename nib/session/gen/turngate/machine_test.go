package turngate

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
	"github.com/lonegunmanb/sofa/nib/turnrt"
)

const turnGateTestTimeout = 2 * time.Second

type turnGateTestEffects struct {
	mu           sync.Mutex
	flushes      int
	blockFirst   bool
	flushEntered chan struct{}
	releaseFlush chan struct{}
	executed     chan string
}

func newTurnGateTestEffects(blockFirst bool) *turnGateTestEffects {
	return &turnGateTestEffects{
		blockFirst:   blockFirst,
		flushEntered: make(chan struct{}),
		releaseFlush: make(chan struct{}),
		executed:     make(chan string, 16),
	}
}

func (f *turnGateTestEffects) IsActorEffects() {}

func (f *turnGateTestEffects) Flush() {
	f.mu.Lock()
	f.flushes++
	call := f.flushes
	f.mu.Unlock()
	if call == 1 && f.blockFirst {
		close(f.flushEntered)
		<-f.releaseFlush
	}
}

func (f *turnGateTestEffects) ExecuteHostTool(toolCall string) {
	f.executed <- toolCall
}

func (f *turnGateTestEffects) flushCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.flushes
}

func newTurnGateTestActor(t *testing.T, fx TurnGateEffects) *TurnGateActor {
	t.Helper()
	return newTurnGateTestActorWithLogic(t, fx, NewTurnGateLogic())
}

func newTurnGateTestActorWithLogic(t *testing.T, fx TurnGateEffects, logic TurnGateDomainLogic) *TurnGateActor {
	t.Helper()
	actor, err := NewTurnGateActor(turnrt.Config[TurnGateCtrl, TurnGateDomain]{
		MachineType: "TurnGate",
		MachineID:   t.Name(),
	}, logic, fx)
	require.NoError(t, err)
	t.Cleanup(actor.Close)
	return actor
}

func waitTurnGateSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(turnGateTestTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func waitTurnGateExecuted(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case call := <-ch:
		return call
	case <-time.After(turnGateTestTimeout):
		t.Fatal("timed out waiting for ExecuteHostTool")
		return ""
	}
}

func requireTurnGateNoExecution(t *testing.T, ch <-chan string) {
	t.Helper()
	select {
	case call := <-ch:
		t.Fatalf("unexpected ExecuteHostTool(%q)", call)
	default:
	}
}

func TestTurnGateActor_ConcurrentHostToolsAndBlockedFlush(t *testing.T) {
	fx := newTurnGateTestEffects(true)
	actor := newTurnGateTestActor(t, fx)
	ctx := context.Background()

	resp, err := actor.OnAdmitHostTool(ctx, AdmitHostToolRequest{ToolCall: "call-par-a", RequiresDrain: true})
	require.NoError(t, err)
	require.True(t, resp.Queued)
	waitTurnGateSignal(t, fx.flushEntered, "first Flush blocking cut")

	_, err = actor.OnAdmitHostTool(ctx, AdmitHostToolRequest{ToolCall: "call-par-b", RequiresDrain: true})
	require.NoError(t, err)

	preDone := make(chan ObservePreResponse, 1)
	preErr := make(chan error, 1)
	go func() {
		out, callErr := actor.OnObservePre(ctx, ObservePreRequest{ToolCall: "call-obs", Decision: "ALLOW"})
		preDone <- out
		preErr <- callErr
	}()
	select {
	case out := <-preDone:
		require.NoError(t, <-preErr)
		require.Equal(t, "ALLOW", out.Decision)
	case <-time.After(turnGateTestTimeout):
		t.Fatal("OnObservePre blocked behind Flush")
	}

	postDone := make(chan ObservePostResponse, 1)
	postErr := make(chan error, 1)
	go func() {
		out, callErr := actor.OnObservePost(ctx, ObservePostRequest{ToolCall: "call-obs"})
		postDone <- out
		postErr <- callErr
	}()
	select {
	case out := <-postDone:
		require.NoError(t, <-postErr)
		require.True(t, out.Recorded)
	case <-time.After(turnGateTestTimeout):
		t.Fatal("OnObservePost blocked behind Flush")
	}

	ctrl, _ := actor.Snapshot()
	require.Equal(t, "NEED_FLUSH", ctrl.HostPhase)
	require.Equal(t, []string{"call-par-a", "call-par-b"}, ctrl.PendingHostTools)
	require.False(t, ctrl.Flushed)

	close(fx.releaseFlush)
	require.Equal(t, "call-par-a", waitTurnGateExecuted(t, fx.executed))
	require.Equal(t, "call-par-b", waitTurnGateExecuted(t, fx.executed))

	require.Eventually(t, func() bool {
		snap, _ := actor.Snapshot()
		return snap.HostPhase == "IDLE" && len(snap.PendingHostTools) == 0 && snap.HostExecuted
	}, turnGateTestTimeout, 10*time.Millisecond)
	require.Equal(t, 2, fx.flushCount())
	requireTurnGateNoExecution(t, fx.executed)
}

func TestTurnGateActor_OrphanReclaimAfterFlushAck(t *testing.T) {
	fx := newTurnGateTestEffects(false)
	actor := newTurnGateTestActor(t, fx)
	ctx := context.Background()

	pre, err := actor.OnObservePre(ctx, ObservePreRequest{ToolCall: "call-par-b", Decision: "ALLOW"})
	require.NoError(t, err)
	require.Equal(t, "ALLOW", pre.Decision)

	step, err := actor.OnObserveModelStep(ctx, ObserveModelStepRequest{})
	require.NoError(t, err)
	require.Equal(t, int64(1), step.ModelStepSeq)

	post, err := actor.OnObservePost(ctx, ObservePostRequest{ToolCall: "call-par-b"})
	require.NoError(t, err)
	require.True(t, post.Recorded)

	before, _ := actor.Snapshot()
	require.Equal(t, int64(0), before.InFlightNonHost)
	require.Equal(t, 2, before.Slots["call-par-b"])

	_, err = actor.OnAdmitHostTool(ctx, AdmitHostToolRequest{ToolCall: "call-par-a", RequiresDrain: true})
	require.NoError(t, err)
	require.Equal(t, "call-par-a", waitTurnGateExecuted(t, fx.executed))

	require.Eventually(t, func() bool {
		snap, _ := actor.Snapshot()
		return snap.HostPhase == "IDLE" && snap.Flushed && snap.HostExecuted
	}, turnGateTestTimeout, 10*time.Millisecond)
	after, _ := actor.Snapshot()
	require.Equal(t, 0, after.Slots["call-par-b"])
	require.True(t, after.HandoffPreempted)
}

// holdTurnGateWakeWorker occupies the single wake worker behind a blocking cut
// so a test can invoke an action directly and inspect its response.
func holdTurnGateWakeWorker(t *testing.T, actor *TurnGateActor) func() {
	t.Helper()
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	err := actor.rt.RegisterAction("TestHoldWake", func(_ context.Context, turn *turnrt.Turn[TurnGateCtrl, TurnGateDomain], _ ...any) error {
		defer close(done)
		return turn.Cut(func() error {
			close(entered)
			<-release
			return nil
		})
	})
	require.NoError(t, err)
	require.True(t, actor.rt.PublishWake("TestHoldWake"))
	waitTurnGateSignal(t, entered, "wake worker hold cut")

	var once sync.Once
	releaseFn := func() {
		once.Do(func() {
			close(release)
			waitTurnGateSignal(t, done, "wake worker hold completion")
		})
	}
	t.Cleanup(releaseFn)
	return releaseFn
}

func TestTurnGateActor_QC001DuplicatePostDoesNotReleaseOtherCall(t *testing.T) {
	ctx := context.Background()
	fx := newTurnGateTestEffects(false)
	actor := newTurnGateTestActor(t, fx)
	release := holdTurnGateWakeWorker(t, actor)

	for _, call := range []string{"call-par-a", "call-par-b"} {
		resp, err := actor.OnObservePre(ctx, ObservePreRequest{ToolCall: call, Decision: "ALLOW"})
		require.NoError(t, err)
		require.Equal(t, "ALLOW", resp.Decision)
	}
	for range 2 {
		resp, err := actor.OnObservePost(ctx, ObservePostRequest{ToolCall: "call-par-a"})
		require.NoError(t, err)
		require.True(t, resp.Recorded)
	}
	ctrl, _ := actor.Snapshot()
	require.Equal(t, int64(1), ctrl.InFlightNonHost)
	require.False(t, ctrl.Accounted["call-par-a"])
	require.True(t, ctrl.Accounted["call-par-b"])

	_, err := actor.OnAdmitHostTool(ctx, AdmitHostToolRequest{ToolCall: "call-host", RequiresDrain: true})
	require.NoError(t, err)
	resp, err := actor.OnFlushHostBarrier(ctx, FlushHostBarrierRequest{})
	require.NoError(t, err)
	require.False(t, resp.Ready)
	require.Equal(t, "other tool calls are still in flight", resp.Reason)
	ctrl, _ = actor.Snapshot()
	require.Equal(t, int64(1), ctrl.InFlightNonHost)
	require.False(t, ctrl.HostExecuted)
	requireTurnGateNoExecution(t, fx.executed)
	release()
	requireTurnGateNoExecution(t, fx.executed)
}

func TestTurnGateActor_QC002ReadOnlyPolicyDeniesAndRollsBackExactlyOnce(t *testing.T) {
	ctx := context.Background()
	manifest := domain.ToolManifest{Builtins: []domain.BuiltinToolSpec{
		{Name: "write_file", Category: domain.CategoryWrite},
		{Name: "read_file", Category: domain.CategoryRead},
	}}
	newReadOnlyActor := func(t *testing.T) *TurnGateActor {
		t.Helper()
		logic := NewTurnGateLogicWithConfig(domain.TurnGateDomain{ReadOnly: true, Manifest: manifest})
		return newTurnGateTestActorWithLogic(t, newTurnGateTestEffects(false), logic)
	}

	t.Run("readonly_write_allow_request_denied", func(t *testing.T) {
		actor := newReadOnlyActor(t)
		resp, err := actor.OnObservePre(ctx, ObservePreRequest{ToolCall: "write_file", Decision: "ALLOW"})
		require.NoError(t, err)
		require.Equal(t, "DENY", resp.Decision)
		ctrl, dom := actor.Snapshot()
		require.True(t, ctrl.DenySeen)
		require.Equal(t, int64(0), ctrl.ActiveReservations)
		require.Equal(t, int64(0), ctrl.QuotaCharges)
		require.False(t, dom.LastDecision.Allowed)
	})

	t.Run("allow_to_deny_escalation_releases_reservation_once", func(t *testing.T) {
		actor := newReadOnlyActor(t)
		first, err := actor.OnObservePre(ctx, ObservePreRequest{ToolCall: "read_file", Decision: "ALLOW"})
		require.NoError(t, err)
		require.Equal(t, "ALLOW", first.Decision)
		ctrl, _ := actor.Snapshot()
		require.Equal(t, int64(1), ctrl.ActiveReservations)
		require.Equal(t, int64(1), ctrl.QuotaCharges)
		require.Equal(t, int64(1), ctrl.InFlightNonHost)

		denied, err := actor.OnObservePre(ctx, ObservePreRequest{ToolCall: "read_file", Decision: "DENY"})
		require.NoError(t, err)
		require.Equal(t, "DENY", denied.Decision)
		ctrl, dom := actor.Snapshot()
		require.Equal(t, int64(0), ctrl.ActiveReservations)
		require.Equal(t, int64(0), ctrl.QuotaCharges)
		require.Equal(t, int64(0), ctrl.InFlightNonHost)
		require.False(t, ctrl.Accounted["read_file"])
		require.True(t, dom.LastDecision.RollbackReadOnlyQuota)

		again, err := actor.OnObservePre(ctx, ObservePreRequest{ToolCall: "read_file", Decision: "DENY"})
		require.NoError(t, err)
		require.Equal(t, "DENY", again.Decision)
		ctrl, dom = actor.Snapshot()
		require.Equal(t, int64(0), ctrl.ActiveReservations)
		require.Equal(t, int64(0), ctrl.QuotaCharges)
		require.Equal(t, int64(0), ctrl.InFlightNonHost)
		require.False(t, dom.LastDecision.RollbackReadOnlyQuota)
	})
}

func TestTurnGateActor_Adversarial(t *testing.T) {
	ctx := context.Background()

	t.Run("rejects_host_tool_while_other_calls_in_flight", func(t *testing.T) {
		fx := newTurnGateTestEffects(false)
		actor := newTurnGateTestActor(t, fx)
		release := holdTurnGateWakeWorker(t, actor)

		_, err := actor.OnObservePre(ctx, ObservePreRequest{ToolCall: "call-par-b", Decision: "ALLOW"})
		require.NoError(t, err)
		_, err = actor.OnAdmitHostTool(ctx, AdmitHostToolRequest{ToolCall: "call-par-a", RequiresDrain: true})
		require.NoError(t, err)

		resp, err := actor.OnFlushHostBarrier(ctx, FlushHostBarrierRequest{})
		require.NoError(t, err)
		require.False(t, resp.Ready)
		require.Equal(t, "other tool calls are still in flight", resp.Reason)

		ctrl, _ := actor.Snapshot()
		require.Equal(t, "IDLE", ctrl.HostPhase)
		require.Empty(t, ctrl.PendingHostTools)
		require.False(t, ctrl.HostExecuted)
		requireTurnGateNoExecution(t, fx.executed)
		release()
	})

	t.Run("strict_deny_monotonic", func(t *testing.T) {
		actor := newTurnGateTestActor(t, newTurnGateTestEffects(false))

		first, err := actor.OnObservePre(ctx, ObservePreRequest{ToolCall: "call-par-a", Decision: "ALLOW"})
		require.NoError(t, err)
		require.Equal(t, "ALLOW", first.Decision)

		denied, err := actor.OnObservePre(ctx, ObservePreRequest{ToolCall: "call-par-b", Decision: "DENY"})
		require.NoError(t, err)
		require.Equal(t, "DENY", denied.Decision)

		again, err := actor.OnObservePre(ctx, ObservePreRequest{ToolCall: "call-par-a", Decision: "ALLOW"})
		require.NoError(t, err)
		require.Equal(t, "DENY", again.Decision)

		ctrl, _ := actor.Snapshot()
		require.True(t, ctrl.DenySeen)
		require.Equal(t, "DENY", ctrl.Decision)
	})

	t.Run("duplicate_pre_and_post_at_most_once", func(t *testing.T) {
		actor := newTurnGateTestActor(t, newTurnGateTestEffects(false))

		for range 2 {
			resp, err := actor.OnObservePre(ctx, ObservePreRequest{ToolCall: "call-par-a", Decision: "ALLOW"})
			require.NoError(t, err)
			require.Equal(t, "ALLOW", resp.Decision)
		}
		first, _ := actor.Snapshot()
		require.Equal(t, int64(1), first.ActiveReservations)
		require.Equal(t, int64(1), first.QuotaCharges)
		require.Equal(t, int64(1), first.InFlightNonHost)
		require.Equal(t, 2, first.Slots["call-par-a"])

		for range 2 {
			resp, err := actor.OnObservePost(ctx, ObservePostRequest{ToolCall: "call-par-a"})
			require.NoError(t, err)
			require.True(t, resp.Recorded)
		}
		second, _ := actor.Snapshot()
		require.Equal(t, int64(0), second.InFlightNonHost)
		require.Equal(t, int64(1), second.ActiveReservations)
		require.Equal(t, 2, second.Slots["call-par-a"])
	})

	t.Run("duplicate_stream_events_idempotent", func(t *testing.T) {
		actor := newTurnGateTestActor(t, newTurnGateTestEffects(false))
		_, err := actor.OnObservePre(ctx, ObservePreRequest{ToolCall: "call-par-a", Decision: "ALLOW"})
		require.NoError(t, err)

		start, err := actor.OnObserveStreamStart(ctx, ObserveStreamStartRequest{ToolCall: "call-par-a"})
		require.NoError(t, err)
		require.True(t, start.Accepted)
		dupStart, err := actor.OnObserveStreamStart(ctx, ObserveStreamStartRequest{ToolCall: "call-par-a"})
		require.NoError(t, err)
		require.False(t, dupStart.Accepted)

		complete, err := actor.OnObserveStreamComplete(ctx, ObserveStreamCompleteRequest{ToolCall: "call-par-a"})
		require.NoError(t, err)
		require.True(t, complete.Completed)
		dupComplete, err := actor.OnObserveStreamComplete(ctx, ObserveStreamCompleteRequest{ToolCall: "call-par-a"})
		require.NoError(t, err)
		require.False(t, dupComplete.Completed)

		ctrl, _ := actor.Snapshot()
		require.Equal(t, 4, ctrl.Slots["call-par-a"])
		require.True(t, ctrl.StreamStarted["call-par-a"])
	})

	t.Run("orphan_requires_approved_step_before_model_step", func(t *testing.T) {
		fx := newTurnGateTestEffects(false)
		actor := newTurnGateTestActor(t, fx)
		_, err := actor.OnObservePre(ctx, ObservePreRequest{ToolCall: "call-par-b", Decision: "ALLOW"})
		require.NoError(t, err)
		_, err = actor.OnObservePost(ctx, ObservePostRequest{ToolCall: "call-par-b"})
		require.NoError(t, err)
		_, err = actor.OnAdmitHostTool(ctx, AdmitHostToolRequest{ToolCall: "call-par-a", RequiresDrain: true})
		require.NoError(t, err)
		require.Equal(t, "call-par-a", waitTurnGateExecuted(t, fx.executed))

		require.Eventually(t, func() bool {
			snap, _ := actor.Snapshot()
			return snap.HostPhase == "IDLE" && snap.HostExecuted
		}, turnGateTestTimeout, 10*time.Millisecond)
		ctrl, _ := actor.Snapshot()
		require.Equal(t, 2, ctrl.Slots["call-par-b"])
		require.False(t, ctrl.HandoffPreempted)
	})

	t.Run("turn_result_rejects_pending_host_tools", func(t *testing.T) {
		fx := newTurnGateTestEffects(false)
		actor := newTurnGateTestActor(t, fx)
		release := holdTurnGateWakeWorker(t, actor)

		_, err := actor.OnAdmitHostTool(ctx, AdmitHostToolRequest{ToolCall: "call-par-a", RequiresDrain: false})
		require.NoError(t, err)
		_, err = actor.OnTurnResult(ctx, TurnResultRequest{})
		require.ErrorIs(t, err, actorrt.ErrGuardRejected)

		ctrl, _ := actor.Snapshot()
		require.Equal(t, "READY_TO_EXEC", ctrl.HostPhase)
		require.Equal(t, []string{"call-par-a"}, ctrl.PendingHostTools)
		require.False(t, ctrl.HostExecuted)

		release()
		require.Equal(t, "call-par-a", waitTurnGateExecuted(t, fx.executed))
		require.Eventually(t, func() bool {
			snap, _ := actor.Snapshot()
			return snap.HostPhase == "IDLE" && snap.HostExecuted
		}, turnGateTestTimeout, 10*time.Millisecond)

		resp, err := actor.OnTurnResult(ctx, TurnResultRequest{})
		require.NoError(t, err)
		require.True(t, resp.Completed)
	})

	t.Run("handoff_preempt_requires_idle_non_host", func(t *testing.T) {
		fx := newTurnGateTestEffects(false)
		actor := newTurnGateTestActor(t, fx)
		_, err := actor.OnObserveModelStep(ctx, ObserveModelStepRequest{})
		require.NoError(t, err)
		_, err = actor.OnObservePre(ctx, ObservePreRequest{ToolCall: "call-par-b", Decision: "ALLOW"})
		require.NoError(t, err)
		_, err = actor.OnAdmitHostTool(ctx, AdmitHostToolRequest{ToolCall: "call-par-a", RequiresDrain: false})
		require.NoError(t, err)
		require.Equal(t, "call-par-a", waitTurnGateExecuted(t, fx.executed))

		require.Eventually(t, func() bool {
			snap, _ := actor.Snapshot()
			return snap.HostPhase == "IDLE" && snap.HostExecuted
		}, turnGateTestTimeout, 10*time.Millisecond)
		ctrl, _ := actor.Snapshot()
		require.False(t, ctrl.HandoffPreempted)

		positiveFx := newTurnGateTestEffects(false)
		positive := newTurnGateTestActor(t, positiveFx)
		_, err = positive.OnObserveModelStep(ctx, ObserveModelStepRequest{})
		require.NoError(t, err)
		_, err = positive.OnAdmitHostTool(ctx, AdmitHostToolRequest{ToolCall: "call-par-a", RequiresDrain: false})
		require.NoError(t, err)
		require.Equal(t, "call-par-a", waitTurnGateExecuted(t, positiveFx.executed))
		require.Eventually(t, func() bool {
			snap, _ := positive.Snapshot()
			return snap.HostPhase == "IDLE" && snap.HandoffPreempted
		}, turnGateTestTimeout, 10*time.Millisecond)
	})

	t.Run("response_json_compatibility", func(t *testing.T) {
		cases := []struct {
			name string
			in   any
			want string
		}{
			{name: "pre_allow", in: ObservePreResponse{Decision: "ALLOW"}, want: `{"decision":"ALLOW"}`},
			{name: "stream_start", in: ObserveStreamStartResponse{Accepted: true}, want: `{"accepted":true}`},
			{name: "stream_complete", in: ObserveStreamCompleteResponse{Completed: false}, want: `{"completed":false}`},
			{name: "post", in: ObservePostResponse{Recorded: true}, want: `{"recorded":true}`},
			{name: "model_step", in: ObserveModelStepResponse{ModelStepSeq: 2}, want: `{"model_step_seq":2}`},
			{name: "turn_result", in: TurnResultResponse{Completed: true}, want: `{"completed":true}`},
			{name: "admit", in: AdmitHostToolResponse{Queued: true}, want: `{"queued":true}`},
			{name: "flush_ready", in: FlushHostBarrierResponse{Ready: true}, want: `{"ready":true}`},
			{name: "flush_rejected", in: FlushHostBarrierResponse{Ready: false, Reason: "other tool calls are still in flight"}, want: `{"ready":false,"reason":"other tool calls are still in flight"}`},
			{name: "run_host", in: RunHostToolResponse{Executed: true}, want: `{"executed":true}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw, err := json.Marshal(tc.in)
				require.NoError(t, err)
				require.JSONEq(t, tc.want, string(raw))
			})
		}
		var req AdmitHostToolRequest
		require.NoError(t, json.Unmarshal([]byte(`{"tool_call":"call-par-a","requires_drain":true}`), &req))
		require.Equal(t, AdmitHostToolRequest{ToolCall: "call-par-a", RequiresDrain: true}, req)
	})
}
