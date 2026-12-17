package session

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type preemptTurnOutcome struct {
	summary runtime.TurnSummary
	reason  TurnPreemptReason
	err     error
}

func TestRunTurnWithPreemption_DrainsInFlightHostToolAndSkipsRetry(t *testing.T) {
	gates := NewGateController(GateControllerConfig{})
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	slowDone := make(chan struct{})
	slowReleased := false
	defer func() {
		if !slowReleased {
			close(releaseSlow)
		}
	}()

	wrapped := gates.WrapHostTool("slow_workspace_tool", HostToolBusiness, "", func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		close(slowStarted)
		<-releaseSlow
		close(slowDone)
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "done"}, nil
	})
	aborted := make(chan struct{})
	sess := &cancelFakeSession{
		turn1: func(context.Context) (runtime.TurnSummary, error) {
			go func() {
				_, _ = wrapped(context.Background(), runtime.ToolInvocation{ToolCallID: "call-1", ToolName: "slow_workspace_tool"})
			}()
			<-slowStarted
			<-aborted
			return runtime.TurnSummary{TurnID: "turn-1", FinalContent: "checkpoint persisted"}, &runtime.HarnessError{
				Category:       runtime.ErrorCategoryTransient,
				HTTPStatusCode: 499,
				Message:        "turn cancelled",
			}
		},
		abortFn: func(context.Context) error {
			close(aborted)
			return nil
		},
	}
	exec, err := NewRetryExecutor(provider.RetryPolicy{ModelCallRetries: 3, LifecycleRetries: 3})
	require.NoError(t, err)

	preemptCh := make(chan TurnPreemptReason, 1)
	out := make(chan preemptTurnOutcome, 1)
	go func() {
		summary, reason, runErr := exec.RunTurnWithPreemption(context.Background(), sess, "continue", WatchdogTurnOptions{
			Gates:            gates,
			AbortGracePeriod: 500 * time.Millisecond,
			PreemptCh:        preemptCh,
		})
		out <- preemptTurnOutcome{summary: summary, reason: reason, err: runErr}
	}()

	waitForPreemptSignal(t, slowStarted, preemptCh, aborted)
	select {
	case res := <-out:
		t.Fatalf("RunTurnWithPreemption returned before the in-flight host tool drained: %+v", res)
	case <-time.After(40 * time.Millisecond):
	}

	slowReleased = true
	close(releaseSlow)
	select {
	case res := <-out:
		require.NoError(t, res.err, "controlled preemption must swallow the abort-induced 499 error")
		assert.Equal(t, TurnPreemptContextHandoff, res.reason)
		assert.Equal(t, "turn-1", res.summary.TurnID)
		assert.Equal(t, "checkpoint persisted", res.summary.FinalContent)
	case <-time.After(3 * time.Second):
		t.Fatal("RunTurnWithPreemption did not return after the in-flight host tool completed")
	}

	select {
	case <-slowDone:
	default:
		t.Fatal("in-flight host tool must complete before RunTurnWithPreemption returns")
	}
	assert.Equal(t, 1, sess.TurnCount(), "controlled preemption must never retry the old session")
	assert.Equal(t, 1, sess.AbortCount())
	assert.Zero(t, sess.ResumeCount())
	assert.Zero(t, gates.ActiveHostToolCalls())
}

func TestRunTurnWithPreemption_StallWatchdogDoesNotDoubleAbort(t *testing.T) {
	preemptCh := make(chan TurnPreemptReason, 1)
	hardCanceled := make(chan struct{})
	sess := &cancelFakeSession{
		turn1: func(ctx context.Context) (runtime.TurnSummary, error) {
			preemptCh <- TurnPreemptContextHandoff
			<-ctx.Done()
			close(hardCanceled)
			return runtime.TurnSummary{TurnID: "turn-1"}, ctx.Err()
		},
	}
	exec, err := NewRetryExecutor(provider.RetryPolicy{ModelCallRetries: 3, LifecycleRetries: 3})
	require.NoError(t, err)

	summary, reason, runErr := exec.RunTurnWithPreemption(context.Background(), sess, "continue", WatchdogTurnOptions{
		StallTimeout:     50 * time.Millisecond,
		CheckInterval:    5 * time.Millisecond,
		AbortGracePeriod: 200 * time.Millisecond,
		PreemptCh:        preemptCh,
	})

	require.NoError(t, runErr)
	assert.Equal(t, TurnPreemptContextHandoff, reason)
	assert.Equal(t, "turn-1", summary.TurnID)
	assert.Equal(t, 1, sess.AbortCount(), "one turn must receive at most one Abort across preemption and stall watchdogs")
	assert.Equal(t, 1, sess.TurnCount(), "controlled preemption must not retry")
	assert.Zero(t, sess.ResumeCount())
	select {
	case <-hardCanceled:
	default:
		t.Fatal("turn must be hard-cancelled after the abort grace period")
	}
}

func TestStallWatchdog_PreemptionSuppressesOverlappingStall(t *testing.T) {
	var stalled atomic.Bool
	var preemptReason atomic.Int32
	var turnFinished atomic.Bool
	var abortMu sync.Mutex
	finishedCh := make(chan struct{})
	aborted := make(chan struct{}, 4)
	sess := &cancelFakeSession{
		abortFn: func(context.Context) error {
			aborted <- struct{}{}
			return nil
		},
	}
	watch := stallWatchdog{
		ctx:            context.Background(),
		sess:           sess,
		lastActivity:   new(atomic.Int64),
		stalled:        &stalled,
		preemptReason:  &preemptReason,
		turnFinished:   &turnFinished,
		abortMu:        &abortMu,
		cancelTurn:     func() {},
		stopWatch:      make(chan struct{}),
		turnFinishedCh: finishedCh,
		abortGrace:     200 * time.Millisecond,
	}

	preemptDone := make(chan struct{})
	go func() {
		watch.triggerPreempt(TurnPreemptContextHandoff)
		close(preemptDone)
	}()
	select {
	case <-aborted:
	case <-time.After(time.Second):
		t.Fatal("preemption never aborted the session")
	}

	watch.triggerStall()
	assert.False(t, stalled.Load(), "stall path must not claim a turn already claimed by preemption")
	assert.Equal(t, 1, sess.AbortCount(), "overlapping stall must not issue a second Abort")
	assert.Equal(t, int32(TurnPreemptContextHandoff), preemptReason.Load())

	abortMu.Lock()
	turnFinished.Store(true)
	close(finishedCh)
	abortMu.Unlock()
	select {
	case <-preemptDone:
	case <-time.After(time.Second):
		t.Fatal("preemption wait did not return after turn completion")
	}
}

func waitForPreemptSignal(
	t *testing.T,
	slowStarted <-chan struct{},
	preemptCh chan<- TurnPreemptReason,
	aborted <-chan struct{},
) {
	t.Helper()
	select {
	case <-slowStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight host tool never started")
	}
	preemptCh <- TurnPreemptContextHandoff
	select {
	case <-aborted:
	case <-time.After(3 * time.Second):
		t.Fatal("controlled preemption never triggered Abort")
	}
}
