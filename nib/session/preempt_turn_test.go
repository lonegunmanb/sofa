package session

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
	turngatedomain "github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type preemptTurnOutcome struct {
	summary runtime.TurnSummary
	reason  TurnPreemptReason
	err     error
}

func TestRunTurnWithPreemption_DrainsInFlightHostToolAndSkipsRetry(t *testing.T) {
	gates := newTestGateController(GateControllerConfig{})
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

type wiredPhase struct {
	opened  *openedPhaseSession
	gates   *GateController
	session *handoffTestSession
}

func newWiringSession(id string) *handoffTestSession {
	return newHandoffTestSession(id, func(
		context.Context,
		*handoffTestSession,
		runtime.SessionConfig,
		string,
		func(runtime.Event),
	) (runtime.TurnSummary, error) {
		return runtime.TurnSummary{TurnID: id, FinalContent: "done"}, nil
	})
}

func wiredPhaseCaps() runtime.Capabilities {
	return runtime.Capabilities{
		ProtocolVersion:         2,
		DenyFeedbackMode:        runtime.DenyFeedbackInline,
		SupportsPostToolContext: true,
		BuiltinTools: []runtime.BuiltinToolSpec{
			{Name: "Bash", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
			{Name: "Read", Category: runtime.ToolCategoryRead, PathArgKeys: []string{"file_path"}},
		},
	}
}

func newWiringOpener(sess *handoffTestSession) *handoffTestOpener {
	return &handoffTestOpener{caps: wiredPhaseCaps(), sessions: []*handoffTestSession{sess}}
}

func openWiredWorkPhase(t *testing.T, ctx context.Context, namespace string) wiredPhase {
	t.Helper()
	sess := newWiringSession("work-wired")
	cfg := genericWorkPhaseConfig(GenericPhaseConfig{
		Opener:              newWiringOpener(sess),
		BaseSession:         runtime.SessionConfig{HostToolNamespace: namespace},
		SessionRole:         "worker",
		SessionCloseTimeout: time.Second,
	})
	holder := &sessionHolder{}
	setup, err := prepareGenericPhase(cfg, holder)
	require.NoError(t, err)
	opened, err := openGenericPhaseSession(ctx, cfg, setup, holder)
	require.NoError(t, err)
	t.Cleanup(func() { opened.closeCurrent(opened.session) })
	return wiredPhase{opened: opened, gates: setup.gates, session: sess}
}

func openWiredQCPhase(t *testing.T, ctx context.Context, namespace string) wiredPhase {
	t.Helper()
	sess := newWiringSession("qc-wired")
	cfg := GenericPhaseConfig{
		Opener:                 newWiringOpener(sess),
		BaseSession:            runtime.SessionConfig{PermissionMode: readOnlyPermissionMode, HostToolNamespace: namespace},
		SessionRole:            "qc",
		ReadOnly:               true,
		ReadOnlyCheckpointRole: true,
		ReadOnlyExecMode:       turngatedomain.ReadOnlyExecAllow,
		HandoffPolicy: HandoffPolicy{
			StructuredHandoffOnly: true,
			MaxRotations:          2,
		},
		Policy:              SessionPolicy{ReviewOnly: true, SuppressDiarySummary: true},
		SessionCloseTimeout: time.Second,
	}
	holder := &sessionHolder{}
	setup, err := prepareGenericPhase(cfg, holder)
	require.NoError(t, err)
	opened, err := openGenericPhaseSession(ctx, cfg, setup, holder)
	require.NoError(t, err)
	t.Cleanup(func() { opened.closeCurrent(opened.session) })
	return wiredPhase{opened: opened, gates: setup.gates, session: sess}
}

func openWiredReadOnlyPhase(t *testing.T, ctx context.Context, namespace string) wiredPhase {
	t.Helper()
	sess := newWiringSession("arb-wired")
	cfg := GenericPhaseConfig{
		Opener:              newWiringOpener(sess),
		BaseSession:         runtime.SessionConfig{PermissionMode: readOnlyPermissionMode, HostToolNamespace: namespace},
		SessionRole:         "expert1",
		ReadOnly:            true,
		ReadOnlyExecMode:    turngatedomain.ReadOnlyExecAllow,
		Policy:              testReadOnlyPolicy("expert1"),
		SessionCloseTimeout: time.Second,
	}
	holder := &sessionHolder{}
	setup, err := prepareGenericPhase(cfg, holder)
	require.NoError(t, err)
	opened, err := openGenericPhaseSession(ctx, cfg, setup, holder)
	require.NoError(t, err)
	t.Cleanup(func() { opened.closeCurrent(opened.session) })
	return wiredPhase{opened: opened, gates: setup.gates, session: sess}
}

func openWiredNegotiation(t *testing.T, ctx context.Context, qc bool, namespace string) wiredPhase {
	t.Helper()
	sess := newWiringSession("negotiation-wired")
	opener := newWiringOpener(sess)
	holder := &sessionHolder{}
	var cfg GenericPhaseConfig
	if qc {
		cfg = GenericPhaseConfig{
			Opener:              opener,
			BaseSession:         runtime.SessionConfig{PermissionMode: readOnlyPermissionMode, HostToolNamespace: namespace},
			Round:               1,
			SessionRole:         "qc-negotiation",
			ReadOnly:            true,
			ReadOnlyExecMode:    turngatedomain.ReadOnlyExecAllow,
			SessionCloseTimeout: time.Second,
		}
	} else {
		cfg = GenericPhaseConfig{
			Opener:              opener,
			BaseSession:         runtime.SessionConfig{HostToolNamespace: namespace},
			Round:               1,
			SessionRole:         "worker-negotiation",
			Policy:              testLockedPhasePolicy("locked phase active", "test_review_tool"),
			SessionCloseTimeout: time.Second,
		}
	}
	setup, err := prepareGenericPhase(cfg, holder)
	require.NoError(t, err)
	opened, err := openGenericPhaseSession(ctx, cfg, setup, holder)
	require.NoError(t, err)
	t.Cleanup(func() { opened.closeCurrent(opened.session) })
	return wiredPhase{opened: opened, gates: setup.gates, session: sess}
}

func hasWiredBashBuiltin(specs []turngatedomain.BuiltinToolSpec) bool {
	for _, spec := range specs {
		if spec.Name == "Bash" && spec.Category == turngatedomain.CategoryExec && spec.ExpectsStreamStart {
			return true
		}
	}
	return false
}

func assertPhaseTurnGateWiring(
	t *testing.T,
	ctx context.Context,
	phase wiredPhase,
	wantNamespace string,
	wantReadOnlyExec bool,
) {
	t.Helper()
	gates := phase.gates
	require.NotNil(t, gates)
	require.NotNil(t, gates.turnGate)
	require.NotNil(t, phase.opened.emit)
	assert.True(t, hasWiredBashBuiltin(gates.turnGate.manifest.Builtins),
		"opened session BuiltinTools must bind into the TurnGate manifest")
	assert.Equal(t, wantNamespace, gates.turnGate.hostToolNamespace)
	require.NotNil(t, gates.turnGate.flushHook)
	before := phase.session.flushes()
	require.NoError(t, gates.turnGate.flushHook(ctx))
	assert.Equal(t, before+1, phase.session.flushes(), "bindSession flush hook must invoke session Flush")
	if wantReadOnlyExec {
		assert.Equal(t, turngatedomain.ReadOnlyExecAllow, gates.turnGate.readOnlyExecMode)
	}
	seq := gates.turnGate.modelStepSeq
	phase.opened.emit(runtime.Event{Kind: runtime.EventModelStepStarted})
	assert.Equal(t, seq+1, gates.turnGate.modelStepSeq,
		"real-time emitter must forward main-session model step events into ObserveSessionEvent")
	phase.opened.emit(runtime.Event{Kind: runtime.EventModelStepStarted, SubagentName: "subagent"})
	phase.opened.emit(runtime.Event{Kind: runtime.EventAssistantUsage, Usage: &runtime.TokenUsage{InputTokens: 100}})
	phase.opened.emit(runtime.Event{Kind: runtime.EventAssistantMessage})
	assert.Equal(t, seq+1, gates.turnGate.modelStepSeq,
		"subagent and assistant usage/message events must not advance modelStepSeq")
}

func workSlotStreamState(gates *GateController, id string) (bool, bool) {
	gates.turnGate.mu.Lock()
	defer gates.turnGate.mu.Unlock()
	for _, slot := range gates.turnGate.slots {
		if slot.hasBoundID(id) {
			return slot.streamStarted, slot.completed
		}
	}
	return false, false
}

func assertWorkStreamEventForwarding(t *testing.T, ctx context.Context, phase wiredPhase) {
	t.Helper()
	pre, err := phase.gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "stream-call",
		ToolName:       "Bash",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "go test ./...",
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, "Bash must be allowed in work phase: %s", pre.DenyReason)
	phase.opened.emit(runtime.Event{Kind: runtime.EventToolExecutionStart, ToolCallID: "stream-call", ToolName: "Bash"})
	started, _ := workSlotStreamState(phase.gates, "stream-call")
	assert.True(t, started, "tool execution start must mark the slot StreamStarted")
	phase.opened.emit(runtime.Event{Kind: runtime.EventToolExecutionComplete, ToolCallID: "stream-call", ToolName: "Bash"})
	_, completed := workSlotStreamState(phase.gates, "stream-call")
	assert.True(t, completed, "tool execution complete must mark the slot Completed")
}

func TestRunner_FivePhaseTurnGateWiring(t *testing.T) {
	ctx := context.Background()
	const namespace = "phase_custom_host"

	t.Run("work", func(t *testing.T) {
		phase := openWiredWorkPhase(t, ctx, namespace)
		assertPhaseTurnGateWiring(t, ctx, phase, namespace, false)
		assertWorkStreamEventForwarding(t, ctx, phase)
	})
	t.Run("work_default_namespace", func(t *testing.T) {
		phase := openWiredWorkPhase(t, ctx, "")
		assertPhaseTurnGateWiring(t, ctx, phase, runtime.DefaultHostToolNamespace, false)
	})
	t.Run("qc", func(t *testing.T) {
		phase := openWiredQCPhase(t, ctx, namespace)
		assertPhaseTurnGateWiring(t, ctx, phase, namespace, true)
	})
	t.Run("readonly", func(t *testing.T) {
		phase := openWiredReadOnlyPhase(t, ctx, namespace)
		assertPhaseTurnGateWiring(t, ctx, phase, namespace, true)
	})
	t.Run("work_negotiation", func(t *testing.T) {
		phase := openWiredNegotiation(t, ctx, false, namespace)
		assertPhaseTurnGateWiring(t, ctx, phase, namespace, false)
	})
	t.Run("qc_negotiation", func(t *testing.T) {
		phase := openWiredNegotiation(t, ctx, true, namespace)
		assertPhaseTurnGateWiring(t, ctx, phase, namespace, false)
	})
}
