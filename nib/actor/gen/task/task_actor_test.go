package task_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
)

const testActorID = "task-actor-1"

var testNow = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

type logSink struct {
	mu      sync.Mutex
	entries []string
	regs    map[string]bool
	unregs  []string
	fail    error
}

func (l *logSink) add(entry string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, entry)
}

func (l *logSink) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.entries...)
}

type recordingScheduler struct{ sink *logSink }

func (s recordingScheduler) RegisterReminder(_ context.Context, _, _, name string, _, _ time.Duration) error {
	if s.sink.fail != nil {
		s.sink.add("register-failed:" + name)
		return s.sink.fail
	}
	s.sink.mu.Lock()
	if s.sink.regs == nil {
		s.sink.regs = map[string]bool{}
	}
	s.sink.regs[name] = true
	s.sink.mu.Unlock()
	s.sink.add("register:" + name)
	return nil
}

func (s recordingScheduler) UnregisterReminder(_ context.Context, _, _, name string) error {
	s.sink.mu.Lock()
	delete(s.sink.regs, name)
	s.sink.unregs = append(s.sink.unregs, name)
	s.sink.mu.Unlock()
	s.sink.add("unregister:" + name)
	return nil
}

type recordingStateManager struct {
	*actorrt.MemStateManager
	sink *logSink
}

func (m recordingStateManager) Save(ctx context.Context) error {
	m.sink.add("save")
	return m.MemStateManager.Save(ctx)
}

func newTaskActor(t *testing.T, sm *actorrt.MemStateManager, sched actorrt.ReminderScheduler) *gentask.TaskActor {
	t.Helper()
	return newTaskActorWithReleaser(t, sm, sched, nil)
}

func newTaskActorWithReleaser(
	t *testing.T,
	sm *actorrt.MemStateManager,
	sched actorrt.ReminderScheduler,
	releaser tasktypes.ClaimReleaser,
) *gentask.TaskActor {
	t.Helper()
	a := gentask.NewTaskActor(gentask.Options{
		ReminderScheduler: sched,
		Clock:             func() time.Time { return testNow },
		Releaser:          releaser,
	})
	a.SetID(testActorID)
	a.SetStateManager(sm)
	return a
}

// closedClaimsReleaser fakes the ProcessRegistryActor ReleaseSlot boundary. It
// records each attempt and only confirms ClosedClaims once its injected
// failures are exhausted.
type closedClaimsReleaser struct {
	mu          sync.Mutex
	attempts    []tasktypes.ReleaseClaimReq
	unavailable int
	unconfirmed int
	closed      map[string]bool
}

func (r *closedClaimsReleaser) ReleaseClaim(_ context.Context, req tasktypes.ReleaseClaimReq) (tasktypes.ReleaseClaimResp, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.attempts = append(r.attempts, req)
	switch {
	case r.unavailable > 0:
		r.unavailable--
		return tasktypes.ReleaseClaimResp{}, errors.New("registry unavailable")
	case r.unconfirmed > 0:
		r.unconfirmed--
		return tasktypes.ReleaseClaimResp{Closed: false}, nil
	}
	if r.closed == nil {
		r.closed = map[string]bool{}
	}
	r.closed[req.LeaseKey] = true
	return tasktypes.ReleaseClaimResp{Closed: true}, nil
}

func (r *closedClaimsReleaser) snapshot() []tasktypes.ReleaseClaimReq {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]tasktypes.ReleaseClaimReq(nil), r.attempts...)
}

func (r *closedClaimsReleaser) closedKeys() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]bool, len(r.closed))
	for key, closed := range r.closed {
		out[key] = closed
	}
	return out
}

func submitSpec(generation uint64) model.TaskSpec {
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "node.a"}
	return model.TaskSpec{
		TaskID:     model.TaskID(owner, generation),
		Owner:      owner,
		Executor:   "sofa.worker.v1",
		Generation: generation,
		Payload:    []byte(`{"step":"one"}`),
	}
}

func submitReq(generation uint64) *tasktypes.SubmitTaskReq {
	return &tasktypes.SubmitTaskReq{
		Spec:           submitSpec(generation),
		IssuedAt:       testNow.Add(-time.Minute),
		SubmitDeadline: testNow.Add(10 * time.Minute),
	}
}

func seedActive(t *testing.T, sm *actorrt.MemStateManager, generation uint64) {
	t.Helper()
	ctx := context.Background()
	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.NotNil(t, env.Domain.Task)
	env.Domain.Task.Attempt = 2
	env.Domain.Task.LeaseID = "lease-1"
	env.Domain.Task.LeaseKey = "run-1/node.a/g1/a2"
	env.Domain.Task.Status = model.TaskStatusRunning
	env.Control.Status = string(model.TaskStatusRunning)
	env.Control.Attempt = 2
	env.Control.LeaseHeld = true
	env.Control.ClaimPending = false
	require.NoError(t, actorrt.SaveAtomic[gentask.TaskCtrl, gentask.TaskDomain](
		ctx, sm, gentask.ActorType, testActorID, env))
}

func completeReq(generation uint64) *tasktypes.CompleteTaskReq {
	return &tasktypes.CompleteTaskReq{
		TaskID: submitSpec(generation).TaskID, Generation: generation, Attempt: 2, LeaseID: "lease-1",
		Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-1", FinishedAt: testNow,
	}
}

func TestRegisterReminderFailureAbortsTerminalSave(t *testing.T) {
	ctx := context.Background()
	sink := &logSink{fail: errors.New("scheduler down")}
	sm := actorrt.NewMemStateManager()
	a := newTaskActor(t, sm, recordingScheduler{sink: sink})
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)
	sink.mu.Lock()
	sink.entries = nil
	sink.mu.Unlock()

	wrapped := recordingStateManager{MemStateManager: sm, sink: sink}
	a.SetStateManager(wrapped)
	_, err = a.CompleteTask(ctx, completeReq(1))
	require.Error(t, err)
	assert.ErrorIs(t, err, sink.fail)
	assert.NotContains(t, sink.snapshot(), "save", "a failed write-ahead registration must not commit the terminal state")

	env, loadErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, loadErr)
	require.NotNil(t, env.Domain.Task)
	assert.Equal(t, model.TaskStatusRunning, env.Domain.Task.Status)
	assert.Nil(t, env.Domain.Terminal)
}

func TestNilSchedulerFailsClosedForDurableObligation(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	a := newTaskActor(t, sm, nil)
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)

	_, err = a.CompleteTask(ctx, completeReq(1))
	require.ErrorIs(t, err, tasktypes.ErrNoReminderScheduler)
	env, loadErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, loadErr)
	assert.NotEqual(t, model.TaskStatusSucceeded, env.Domain.Task.Status)
}

func TestWriteAheadReminderRegistersBeforeSaveAndPersistsReceipt(t *testing.T) {
	ctx := context.Background()
	sink := &logSink{}
	sm := actorrt.NewMemStateManager()
	wrapped := recordingStateManager{MemStateManager: sm, sink: sink}
	a := newTaskActor(t, sm, recordingScheduler{sink: sink})
	a.SetStateManager(wrapped)
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)
	sink.mu.Lock()
	sink.entries = nil
	sink.mu.Unlock()

	resp, err := a.CompleteTask(ctx, completeReq(1))
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	entries := sink.snapshot()
	require.Contains(t, entries, "save")
	require.Contains(t, entries, "register:"+tasktypes.RetryReminderName)
	assert.Less(t, indexOf(entries, "register:"+tasktypes.RetryReminderName), indexOf(entries, "save"),
		"the durable reminder must be armed before the new state is written")

	env, loadErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, loadErr)
	require.NotNil(t, env.Domain.Terminal)
	assert.Equal(t, model.TaskStatusSucceeded, env.Domain.Terminal.Status)
	require.NotEmpty(t, env.Outbox)
	assert.Empty(t, env.Domain.PendingEvents)
}

func indexOf(entries []string, needle string) int {
	for i, entry := range entries {
		if entry == needle {
			return i
		}
	}
	return -1
}

func TestPendingReleaseKeepsReminderAfterOutboxDrains(t *testing.T) {
	ctx := context.Background()
	sink := &logSink{}
	sm := actorrt.NewMemStateManager()
	a := newTaskActor(t, sm, recordingScheduler{sink: sink})
	a.SetStateManager(sm)
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)

	_, err = a.CompleteTask(ctx, completeReq(1))
	require.NoError(t, err)
	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.NotEmpty(t, env.Outbox)
	for _, row := range env.Outbox {
		_, ackErr := a.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: row.MessageID, Verdict: protocol.AckAccepted})
		require.NoError(t, ackErr)
	}
	// The release obligation is still pending, so the reminder stays armed.
	assert.True(t, sink.regs[tasktypes.RetryReminderName])

	result, relErr := a.ConfirmRelease(ctx, &tasktypes.ConfirmReleaseReq{
		TaskID: submitSpec(1).TaskID, Generation: 1, LeaseID: "lease-1", Closed: true, ConfirmedAt: testNow,
	})
	require.NoError(t, relErr)
	require.True(t, result.Released)
	// The generated flush sees an empty outbox and no pending release, so it
	// unregisters inside the same turn lock.
	assert.Contains(t, sink.unregs, tasktypes.RetryReminderName)
}

func TestRestartReadsTerminalAndAckReleasesPin(t *testing.T) {
	ctx := context.Background()
	sink := &logSink{}
	sm := actorrt.NewMemStateManager()
	a := newTaskActor(t, sm, recordingScheduler{sink: sink})
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)
	_, err = a.CompleteTask(ctx, completeReq(1))
	require.NoError(t, err)

	restarted := newTaskActor(t, sm.SimulateDeactivate(), recordingScheduler{sink: sink})
	got, err := restarted.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: submitSpec(1).TaskID, Generation: 1})
	require.NoError(t, err)
	require.True(t, got.Found)
	require.NotNil(t, got.Terminal)
	assert.Equal(t, model.TaskStatusSucceeded, got.Terminal.Status)

	ack, err := restarted.AckTaskTerminal(ctx, &tasktypes.AckTaskTerminalReq{TaskID: submitSpec(1).TaskID, Generation: 1, AckedAt: testNow.Add(time.Minute)})
	require.NoError(t, err)
	require.True(t, ack.Accepted)
	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](context.Background(), sm)
	require.NoError(t, err)
	assert.Empty(t, env.Domain.Task.ArtifactPin.Holder)
}

func TestImmediateReleaseDispatchClearsOnlyAfterClosedClaims(t *testing.T) {
	ctx := context.Background()
	sink := &logSink{}
	sm := actorrt.NewMemStateManager()
	releaser := &closedClaimsReleaser{}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: sink}, releaser)
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)

	_, err = a.CompleteTask(ctx, completeReq(1))
	require.NoError(t, err)

	assert.Equal(t, []tasktypes.ReleaseClaimReq{{
		LeaseID: "lease-1", LeaseKey: "run-1/node.a/g1/a2",
	}}, releaser.snapshot(), "the terminal turn must immediately attempt the registry release")
	assert.True(t, releaser.closedKeys()["run-1/node.a/g1/a2"])

	env, loadErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, loadErr)
	assert.Empty(t, env.Domain.PendingReleases, "a ClosedClaims confirmation must clear the obligation")
	require.NotNil(t, env.Domain.Terminal, "clearing the release never removes the terminal receipt")

	for _, row := range env.Outbox {
		_, ackErr := a.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: row.MessageID, Verdict: protocol.AckAccepted})
		require.NoError(t, ackErr)
	}
	assert.Contains(t, sink.unregs, tasktypes.RetryReminderName,
		"the reminder unregisters inside the lock that observed both queues empty")
}

func TestUnconfirmedReleaseKeepsObligationAndReminder(t *testing.T) {
	ctx := context.Background()
	sink := &logSink{}
	sm := actorrt.NewMemStateManager()
	releaser := &closedClaimsReleaser{unconfirmed: 1}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: sink}, releaser)
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)

	_, err = a.CompleteTask(ctx, completeReq(1))
	require.NoError(t, err)
	assert.Len(t, releaser.snapshot(), 1)
	env, loadErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, loadErr)
	require.Len(t, env.Domain.PendingReleases, 1, "an unconfirmed reply must retain the durable obligation")
	assert.True(t, sink.regs[tasktypes.RetryReminderName])

	handled, err := a.DispatchReminder(ctx, tasktypes.RetryReminderName, []byte("{}"))
	require.NoError(t, err)
	assert.True(t, handled)
	assert.Len(t, releaser.snapshot(), 2, "the retry reminder must re-attempt the release")
	env, loadErr = actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, loadErr)
	assert.Empty(t, env.Domain.PendingReleases)
}

func TestReminderRetriesTransientRegistryError(t *testing.T) {
	ctx := context.Background()
	sink := &logSink{}
	sm := actorrt.NewMemStateManager()
	releaser := &closedClaimsReleaser{unavailable: 2}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: sink}, releaser)
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)

	_, err = a.CompleteTask(ctx, completeReq(1))
	require.NoError(t, err)
	require.Len(t, releaser.snapshot(), 1)

	for attempt := 2; attempt <= 3; attempt++ {
		handled, dispatchErr := a.DispatchReminder(ctx, tasktypes.RetryReminderName, []byte("{}"))
		require.NoError(t, dispatchErr)
		require.True(t, handled)
		require.Len(t, releaser.snapshot(), attempt)
	}

	env, loadErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, loadErr)
	assert.Empty(t, env.Domain.PendingReleases, "the obligation clears once a retry reaches ClosedClaims")
}

func TestRestartActivationRedrivesDurableRelease(t *testing.T) {
	ctx := context.Background()
	sink := &logSink{}
	sm := actorrt.NewMemStateManager()
	down := &closedClaimsReleaser{unavailable: 1000}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: sink}, down)
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)
	_, err = a.CompleteTask(ctx, completeReq(1))
	require.NoError(t, err)

	env, loadErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, loadErr)
	require.Len(t, env.Domain.PendingReleases, 1, "a failed dispatch leaves the durable obligation")

	recovered := &closedClaimsReleaser{}
	_ = newTaskActorWithReleaser(t, sm.SimulateDeactivate(), recordingScheduler{sink: sink}, recovered)
	assert.Len(t, recovered.snapshot(), 1, "activation must immediately re-drive a durable release")

	env, loadErr = actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, loadErr)
	assert.Empty(t, env.Domain.PendingReleases)
}

func TestReminderCallBridgesDaprDelivery(t *testing.T) {
	ctx := context.Background()
	sink := &logSink{}
	sm := actorrt.NewMemStateManager()
	releaser := &closedClaimsReleaser{unavailable: 1}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: sink}, releaser)
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)
	_, err = a.CompleteTask(ctx, completeReq(1))
	require.NoError(t, err)
	require.Len(t, releaser.snapshot(), 1)

	a.ReminderCall(tasktypes.RetryReminderName, nil, "", "")

	assert.Len(t, releaser.snapshot(), 2, "an empty Dapr reminder payload must still drive RetryQueues")
	env, loadErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, loadErr)
	assert.Empty(t, env.Domain.PendingReleases)
}

type recordingInvoker struct {
	mu        sync.Mutex
	actorType string
	actorID   string
	method    string
	payload   []byte
	err       error
}

func (r *recordingInvoker) InvokeActor(_ context.Context, actorType, actorID, method string, payload []byte) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.actorType, r.actorID, r.method = actorType, actorID, method
	r.payload = append([]byte(nil), payload...)
	return []byte(`{"released":true}`), r.err
}

func TestInvokerClaimReleaserCallsRegistryReleaseSlot(t *testing.T) {
	invoker := &recordingInvoker{}
	releaser := gentask.InvokerClaimReleaser{Invoker: invoker}

	resp, err := releaser.ReleaseClaim(context.Background(), tasktypes.ReleaseClaimReq{
		LeaseID: "lease-1", LeaseKey: "run-1/node.a/g1/a2",
	})
	require.NoError(t, err)
	assert.True(t, resp.Closed, "a successful ReleaseSlot turn is a ClosedClaims confirmation")
	assert.Equal(t, "ProcessRegistryActor", invoker.actorType)
	assert.Equal(t, "global", invoker.actorID)
	assert.Equal(t, "ReleaseSlot", invoker.method)

	var sent tasktypes.ReleaseClaimReq
	require.NoError(t, json.Unmarshal(invoker.payload, &sent))
	assert.Equal(t, tasktypes.ReleaseClaimReq{LeaseID: "lease-1", LeaseKey: "run-1/node.a/g1/a2"}, sent)
}

func TestInvokerClaimReleaserFailsClosedOnTransportError(t *testing.T) {
	transportErr := errors.New("registry unreachable")
	releaser := gentask.InvokerClaimReleaser{Invoker: &recordingInvoker{err: transportErr}}

	_, err := releaser.ReleaseClaim(context.Background(), tasktypes.ReleaseClaimReq{LeaseID: "lease-1"})
	assert.ErrorIs(t, err, transportErr)
}

func TestInvokerClaimReleaserRequiresInvoker(t *testing.T) {
	_, err := gentask.InvokerClaimReleaser{}.ReleaseClaim(context.Background(), tasktypes.ReleaseClaimReq{LeaseID: "lease-1"})
	assert.ErrorIs(t, err, gentask.ErrNoReleaseInvoker)
}

func TestWaitHumanParksTaskAndReleasesHeldLease(t *testing.T) {
	ctx := context.Background()
	sink := &logSink{}
	sm := actorrt.NewMemStateManager()
	releaser := &closedClaimsReleaser{}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: sink}, releaser)
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)
	taskID := submitSpec(1).TaskID

	resp, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "dec-7"})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	assert.Equal(t, model.TaskStatusWaitingHuman, resp.Status)

	env, loadErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, loadErr)
	assert.Equal(t, model.TaskStatusWaitingHuman, env.Domain.Task.Status)
	assert.Equal(t, "dec-7", env.Domain.Task.PendingDecisionID)
	assert.Empty(t, env.Domain.Task.LeaseID)
	assert.Empty(t, env.Domain.PendingReleases, "releaser confirms ClosedClaims outside the turn lock")
	assert.True(t, releaser.closedKeys()["run-1/node.a/g1/a2"])

	snap, err := a.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: taskID, Generation: 1})
	require.NoError(t, err)
	require.True(t, snap.Found)
	assert.Equal(t, model.TaskStatusWaitingHuman, snap.Status)
	assert.Equal(t, "dec-7", snap.PendingDecisionID)

	rejected, err := a.SubmitDecision(ctx, &tasktypes.SubmitDecisionReq{
		TaskID: taskID, Generation: 1, DecisionID: "dec-other", Answer: []byte(`true`),
	})
	require.NoError(t, err)
	assert.False(t, rejected.Accepted)

	accepted, err := a.SubmitDecision(ctx, &tasktypes.SubmitDecisionReq{
		TaskID: taskID, Generation: 1, DecisionID: "dec-7", Answer: []byte(`true`),
	})
	require.NoError(t, err)
	assert.True(t, accepted.Accepted)

	snap, err = a.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: taskID, Generation: 1})
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusDecisionAnswered, snap.Status, "answering must never auto-enqueue")

	resumed, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 1, DecisionID: "dec-7",
	})
	require.NoError(t, err)
	assert.True(t, resumed.Accepted)
	assert.Equal(t, model.TaskStatusQueued, resumed.Status)
}

func TestWaitHumanKeepsDurableReminderWithoutReleaser(t *testing.T) {
	ctx := context.Background()
	sink := &logSink{}
	sm := actorrt.NewMemStateManager()
	a := newTaskActor(t, sm, recordingScheduler{sink: sink})
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)
	taskID := submitSpec(1).TaskID

	resp, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "dec-9"})
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	env, loadErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, loadErr)
	require.Len(t, env.Domain.PendingReleases, 1)
	assert.True(t, sink.regs[tasktypes.RetryReminderName], "write-ahead reminder must cover the durable release")
}

type recordingPinner struct {
	mu       sync.Mutex
	pinCalls []tasktypes.ArtifactPin
	unpins   []string
	failPins int
}

func (p *recordingPinner) PinArtifacts(_ context.Context, pin tasktypes.ArtifactPin) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pinCalls = append(p.pinCalls, pin)
	if p.failPins > 0 {
		p.failPins--
		return errors.New("pin store unavailable")
	}
	return nil
}

func (p *recordingPinner) UnpinArtifacts(_ context.Context, holder string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.unpins = append(p.unpins, holder)
	return nil
}

func (p *recordingPinner) snapshot() ([]tasktypes.ArtifactPin, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]tasktypes.ArtifactPin(nil), p.pinCalls...), append([]string(nil), p.unpins...)
}

func newTaskActorWithPinHooks(
	t *testing.T,
	sm *actorrt.MemStateManager,
	sched actorrt.ReminderScheduler,
	releaser tasktypes.ClaimReleaser,
	pinner tasktypes.ArtifactPinner,
	notifier gentask.TerminalNotifier,
) *gentask.TaskActor {
	t.Helper()
	a := gentask.NewTaskActor(gentask.Options{
		ReminderScheduler: sched,
		Clock:             func() time.Time { return testNow },
		Releaser:          releaser,
		Pinner:            pinner,
		TerminalNotifier:  notifier,
	})
	a.SetID(testActorID)
	a.SetStateManager(sm)
	return a
}

func TestTerminalPinMirrorAndReleaseAfterAck(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	pinner := &recordingPinner{}
	var notified []tasktypes.TerminalReceipt
	var owners []model.OwnerRef
	a := newTaskActorWithPinHooks(t, sm, recordingScheduler{sink: &logSink{}}, &closedClaimsReleaser{}, pinner,
		func(receipt tasktypes.TerminalReceipt, owner model.OwnerRef) {
			notified = append(notified, receipt)
			owners = append(owners, owner)
		})
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)
	taskID := submitSpec(1).TaskID
	req := completeReq(1)
	req.ArtifactRefs = []model.ArtifactRef{{Name: "out", BlobKey: "runs/r1/artifacts/out.zip"}}
	_, err = a.CompleteTask(ctx, req)
	require.NoError(t, err)

	pins, unpins := pinner.snapshot()
	require.Len(t, pins, 1)
	assert.Equal(t, tasktypes.TerminalPinHolder(taskID), pins[0].Holder)
	require.Len(t, pins[0].Refs, 1)
	assert.Equal(t, "runs/r1/artifacts/out.zip", pins[0].Refs[0].BlobKey)
	assert.Empty(t, unpins)
	require.Len(t, notified, 1)
	assert.Equal(t, model.TaskStatusSucceeded, notified[0].Status)
	assert.Equal(t, submitSpec(1).Owner, owners[0])

	// Another committed turn must not duplicate pinning or terminal notification.
	_, err = a.CompleteTask(ctx, req)
	require.NoError(t, err)
	pins, unpins = pinner.snapshot()
	assert.Len(t, pins, 1)
	assert.Empty(t, unpins)
	assert.Len(t, notified, 1)

	_, err = a.AckTaskTerminal(ctx, &tasktypes.AckTaskTerminalReq{TaskID: taskID, Generation: 1, AckedAt: testNow})
	require.NoError(t, err)
	pins, unpins = pinner.snapshot()
	assert.Len(t, pins, 1)
	assert.Equal(t, []string{tasktypes.TerminalPinHolder(taskID)}, unpins)
	assert.Len(t, notified, 1, "ack must not re-notify terminal")

	_, err = a.CompleteTask(ctx, req)
	require.NoError(t, err)
	_, unpins = pinner.snapshot()
	assert.Len(t, unpins, 1, "ack release is applied once")
}

func TestTerminalPinFailureAbortsCommitAndRetries(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	pinner := &recordingPinner{failPins: 1}
	notified := 0
	a := newTaskActorWithPinHooks(t, sm, recordingScheduler{sink: &logSink{}}, &closedClaimsReleaser{}, pinner,
		func(tasktypes.TerminalReceipt, model.OwnerRef) { notified++ })
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)
	req := completeReq(1)
	req.ArtifactRefs = []model.ArtifactRef{{Name: "out", BlobKey: "runs/r1/artifacts/out.zip"}}
	_, err = a.CompleteTask(ctx, req)
	require.Error(t, err, "a failed terminal pin must abort the terminal commit")
	pins, _ := pinner.snapshot()
	require.Len(t, pins, 1, "first pin attempt failed")
	assert.Equal(t, 0, notified, "an uncommitted terminal must not notify")
	env, loadErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, loadErr)
	assert.Nil(t, env.Domain.Terminal, "terminal receipt must not commit before its pin is visible")

	_, err = a.CompleteTask(ctx, req)
	require.NoError(t, err)
	pins, _ = pinner.snapshot()
	assert.Len(t, pins, 2, "the retry must re-attempt pinning and commit")
	assert.Equal(t, 1, notified)
}

type artifactTaskPinner struct {
	store artifact.PinStore
}

func (p artifactTaskPinner) PinArtifacts(ctx context.Context, pin tasktypes.ArtifactPin) error {
	keys := make([]string, 0, len(pin.Refs))
	for _, ref := range pin.Refs {
		if ref.BlobKey != "" {
			keys = append(keys, ref.BlobKey)
		}
	}
	return p.store.Pin(ctx, artifact.Pin{
		Holder: pin.Holder, Scope: artifact.PinScopeSystem, TaskID: pin.TaskID,
		Generation: pin.Generation, BlobKeys: keys, CreatedAt: pin.PinnedAt,
	})
}

func (p artifactTaskPinner) UnpinArtifacts(ctx context.Context, holder string) error {
	return p.store.Unpin(ctx, holder)
}

type blockingReleaser struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *blockingReleaser) ReleaseClaim(ctx context.Context, _ tasktypes.ReleaseClaimReq) (tasktypes.ReleaseClaimResp, error) {
	r.once.Do(func() { close(r.started) })
	select {
	case <-r.release:
		return tasktypes.ReleaseClaimResp{Closed: true}, nil
	case <-ctx.Done():
		return tasktypes.ReleaseClaimResp{}, ctx.Err()
	}
}

type failingSaveStateManager struct {
	*actorrt.MemStateManager
	err error
}

func (m failingSaveStateManager) Save(ctx context.Context) error {
	if m.err != nil {
		return m.err
	}
	return m.MemStateManager.Save(ctx)
}

func TestTerminalPinVisibleBeforeCommitDuringBlockedRelease(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	blobStore, err := blob.NewLocalStore(filepath.Join(root, "blobs"))
	require.NoError(t, err)
	const blobKey = "runs/r1/artifacts/out.zip"
	_, err = blobStore.Put(ctx, blobKey, bytes.NewReader([]byte("artifact")), "")
	require.NoError(t, err)
	pins := artifact.NewMemoryPinStore()
	collector, err := blob.NewGC(blobStore, pins)
	require.NoError(t, err)

	sm := actorrt.NewMemStateManager()
	releaser := &blockingReleaser{started: make(chan struct{}), release: make(chan struct{})}
	a := gentask.NewTaskActor(gentask.Options{
		ReminderScheduler: recordingScheduler{sink: &logSink{}},
		Clock:             func() time.Time { return testNow },
		Releaser:          releaser,
		Pinner:            artifactTaskPinner{store: pins},
	})
	a.SetID(testActorID)
	a.SetStateManager(sm)
	_, err = a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)
	req := completeReq(1)
	req.ArtifactRefs = []model.ArtifactRef{{Name: "out", BlobKey: blobKey}}

	done := make(chan error, 1)
	go func() {
		_, completeErr := a.CompleteTask(ctx, req)
		done <- completeErr
	}()
	select {
	case <-releaser.started:
	case <-time.After(2 * time.Second):
		t.Fatal("CompleteTask never reached ReleaseClaim")
	}

	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.NotNil(t, env.Domain.Terminal)
	assert.Equal(t, model.TaskStatusSucceeded, env.Domain.Terminal.Status)
	assert.Equal(t, tasktypes.TerminalPinHolder(submitSpec(1).TaskID), env.Domain.Task.ArtifactPin.Holder)
	assert.True(t, pins.IsProtected(blobKey), "GC must see terminal protection as soon as the receipt commits")

	result, err := collector.Sweep(ctx, []string{blobKey})
	require.NoError(t, err)
	assert.Equal(t, blob.GCResult{Scanned: 1, Protected: 1}, result)
	_, err = blobStore.Stat(ctx, blobKey)
	require.NoError(t, err)

	close(releaser.release)
	require.NoError(t, <-done)
	assert.True(t, pins.IsProtected(blobKey))
	_, err = blobStore.Stat(ctx, blobKey)
	require.NoError(t, err)
}

func TestTerminalPinRollsBackWhenTerminalSaveFails(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	pins := artifact.NewMemoryPinStore()
	const blobKey = "runs/r1/artifacts/fail.zip"
	a := newTaskActorWithPinHooks(t, sm, recordingScheduler{sink: &logSink{}}, &closedClaimsReleaser{},
		artifactTaskPinner{store: pins}, nil)
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)

	saveErr := errors.New("state store down")
	a.SetStateManager(failingSaveStateManager{MemStateManager: sm, err: saveErr})
	req := completeReq(1)
	req.ArtifactRefs = []model.ArtifactRef{{Name: "out", BlobKey: blobKey}}
	_, err = a.CompleteTask(ctx, req)
	require.Error(t, err)
	assert.ErrorIs(t, err, saveErr)
	assert.False(t, pins.IsProtected(blobKey), "a failed terminal save must roll back the new external pin")
	env, loadErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, loadErr)
	assert.Nil(t, env.Domain.Terminal)

	a.SetStateManager(sm)
	_, err = a.CompleteTask(ctx, req)
	require.NoError(t, err)
	assert.True(t, pins.IsProtected(blobKey))
}

func TestTerminalPinRestartRepairsExternalMirror(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	firstPinner := &recordingPinner{}
	first := newTaskActorWithPinHooks(t, sm, recordingScheduler{sink: &logSink{}}, &closedClaimsReleaser{}, firstPinner, nil)
	_, err := first.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)
	req := completeReq(1)
	req.ArtifactRefs = []model.ArtifactRef{{Name: "out", BlobKey: "runs/r1/artifacts/out.zip"}}
	_, err = first.CompleteTask(ctx, req)
	require.NoError(t, err)

	restartPinner := &recordingPinner{}
	notified := 0
	_ = newTaskActorWithPinHooks(t, sm, recordingScheduler{sink: &logSink{}}, &closedClaimsReleaser{}, restartPinner,
		func(tasktypes.TerminalReceipt, model.OwnerRef) { notified++ })
	pins, _ := restartPinner.snapshot()
	require.Len(t, pins, 1, "activation must repair an unmirrored terminal pin")
	assert.Equal(t, 1, notified)

	restarted := newTaskActorWithPinHooks(t, sm, recordingScheduler{sink: &logSink{}}, &closedClaimsReleaser{}, restartPinner, nil)
	_, err = restarted.AckTaskTerminal(ctx, &tasktypes.AckTaskTerminalReq{TaskID: submitSpec(1).TaskID, Generation: 1, AckedAt: testNow})
	require.NoError(t, err)
	_, unpins := restartPinner.snapshot()
	assert.Contains(t, unpins, tasktypes.TerminalPinHolder(submitSpec(1).TaskID))
}

func TestSuppressNonDaprOutboxSkipsDottedOwnerKindAndPreservesDaprActorTarget(t *testing.T) {
	ctx := context.Background()

	t.Run("dotted OwnerRef.Kind skips outbox and unregisters retry reminder", func(t *testing.T) {
		sink := &logSink{}
		sm := actorrt.NewMemStateManager()
		a := gentask.NewTaskActor(gentask.Options{
			ReminderScheduler:     recordingScheduler{sink: sink},
			Clock:                 func() time.Time { return testNow },
			Releaser:              &closedClaimsReleaser{},
			SuppressNonDaprOutbox: true,
		})
		a.SetID(testActorID)
		a.SetStateManager(sm)

		_, err := a.SubmitTask(ctx, submitReq(1))
		require.NoError(t, err)
		seedActive(t, sm, 1)

		resp, err := a.CompleteTask(ctx, completeReq(1))
		require.NoError(t, err)
		require.True(t, resp.Accepted)

		env, loadErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
		require.NoError(t, loadErr)
		assert.Empty(t, env.Outbox, "sofa.node logical owner must not enqueue a Dapr outbox row")
		assert.Empty(t, env.Domain.PendingEvents, "suppressed pending events must be drained")
		assert.Contains(t, sink.unregs, tasktypes.RetryReminderName,
			"retry reminder must unregister once releases close and outbox is empty")
	})

	t.Run("non-dotted Dapr actor owner still materializes outbox", func(t *testing.T) {
		sink := &logSink{}
		sm := actorrt.NewMemStateManager()
		a := gentask.NewTaskActor(gentask.Options{
			ReminderScheduler:     recordingScheduler{sink: sink},
			Clock:                 func() time.Time { return testNow },
			Releaser:              &closedClaimsReleaser{},
			SuppressNonDaprOutbox: true,
		})
		a.SetID(testActorID)
		a.SetStateManager(sm)

		spec := submitSpec(1)
		spec.Owner.Kind = "RunActor"
		spec.TaskID = model.TaskID(spec.Owner, 1)
		_, err := a.SubmitTask(ctx, &tasktypes.SubmitTaskReq{
			Spec:           spec,
			IssuedAt:       testNow.Add(-time.Minute),
			SubmitDeadline: testNow.Add(10 * time.Minute),
		})
		require.NoError(t, err)
		seedActive(t, sm, 1)

		req := completeReq(1)
		req.TaskID = spec.TaskID
		resp, err := a.CompleteTask(ctx, req)
		require.NoError(t, err)
		require.True(t, resp.Accepted)

		env, loadErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
		require.NoError(t, loadErr)
		require.Len(t, env.Outbox, 1)
		assert.Equal(t, "RunActor", env.Outbox[0].TargetActorType)
	})
}

func TestTaskActor_HumanResumeBeforeClosedReleaseRetryClearsPausing(t *testing.T) {
	ctx := context.Background()
	sink := &logSink{}
	sm := actorrt.NewMemStateManager()
	releaser := &closedClaimsReleaser{unavailable: 1}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: sink}, releaser)
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)
	taskID := submitSpec(1).TaskID

	waitResp, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "dec-retry"})
	require.NoError(t, err)
	require.True(t, waitResp.Accepted)
	require.Len(t, releaser.snapshot(), 1, "registry outage leaves the release obligation pending")

	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.Len(t, env.Domain.PendingReleases, 1)
	require.Equal(t, string(model.TaskStatusPausing), env.Control.Status)

	decisionResp, err := a.SubmitDecision(ctx, &tasktypes.SubmitDecisionReq{
		TaskID: taskID, Generation: 1, DecisionID: "dec-retry", Answer: []byte(`true`),
	})
	require.NoError(t, err)
	require.True(t, decisionResp.Accepted)

	resumed, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 1, DecisionID: "dec-retry",
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted)
	require.Equal(t, model.TaskStatusQueued, resumed.Status)

	env, err = actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.Len(t, releaser.snapshot(), 2, "post-commit retry confirms the delayed release")
	require.True(t, releaser.closedKeys()["run-1/node.a/g1/a2"])
	assert.Empty(t, env.Domain.PendingReleases)
	assert.Empty(t, env.Control.PendingReleases)
	assert.Equal(t, model.TaskStatusQueued, env.Domain.Task.Status)
	assert.Equal(t, string(model.TaskStatusQueued), env.Control.Status,
		"confirmed delayed release must durably clear stale PAUSING control")
	assert.False(t, env.Control.RequeueAfterRelease)
	assert.False(t, env.Control.WaitForHumanAfterRelease)

	claimResp, err := a.RecordPendingClaim(ctx, &tasktypes.RecordPendingClaimReq{
		TaskID: taskID, Generation: 1, LeaseKey: "run-1/node.a/g1/a3",
	})
	require.NoError(t, err)
	require.NotNil(t, claimResp)
	assert.True(t, claimResp.Accepted, "normal dispatch must resume once the release marker clears")
}

// Generated in the implementation slice. Keep the test wired to the actual
// actor method without changing generated files during test authoring.
type reportReadinessActor289a interface {
	ReportReadiness(context.Context, *tasktypes.ReportReadinessReq) (*tasktypes.ReportReadinessResp, error)
}

func TestTaskActor_ReportReadinessPersistsAcrossReload(t *testing.T) {
	ctx := t.Context()
	sm := actorrt.NewMemStateManager()
	a := newTaskActor(t, sm, recordingScheduler{sink: &logSink{}})
	taskID, attempt, dead := startTaskActor289a(t, a, nil)
	var req tasktypes.ReportReadinessReq
	wire, err := json.Marshal(tasktypes.ReportReadinessReq{
		TaskID: taskID, Generation: 1, Attempt: attempt, LeaseID: dead.LeaseID,
		Ready: true, Message: "warm", Annotations: map[string]string{"probe": "ok"}, ReportedAt: testNow,
	})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(wire, &req))
	rpc, implemented := any(a).(reportReadinessActor289a)
	var response *tasktypes.ReportReadinessResp
	if implemented {
		response, err = rpc.ReportReadiness(ctx, &req)
	}
	require.True(t, implemented, "the generated actor must expose ReportReadiness")
	require.NoError(t, err)
	require.NotNil(t, response)
	require.True(t, response.Accepted && response.Changed && response.Ready)
	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.NotNil(t, env.Domain.Task)
	require.True(t, env.Domain.Task.Ready)
	require.JSONEq(t, "true", string(taskEnvelopeControl289a(t, sm)["ready"]))

	restarted := newTaskActor(t, sm, recordingScheduler{sink: &logSink{}})
	query := &tasktypes.GetTaskReq{TaskID: taskID, Generation: 1}
	got, err := restarted.GetTask(ctx, query)
	require.NoError(t, err)
	require.True(t, got.Found && got.Ready)
	require.Equal(t, "warm", got.ReadinessMessage)
	require.Equal(t, req.Annotations, got.StatusAnnotations)

	settled, err := restarted.CompleteTask(ctx, &tasktypes.CompleteTaskReq{
		TaskID: taskID, Generation: 1, Attempt: attempt, LeaseID: dead.LeaseID,
		Status: model.TaskStatusSucceeded, OutcomeDigest: "result", FinishedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, settled.Accepted)
	got, err = restarted.GetTask(ctx, query)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, got.Status)
	require.False(t, got.Ready)
	require.Empty(t, got.ReadinessMessage)
	require.Equal(t, req.Annotations, got.StatusAnnotations)
	require.Empty(t, env.Domain.PendingEvents)
	require.Empty(t, env.Domain.PendingJournalEvents)
	require.Empty(t, env.Outbox, "readiness never routes through the Dapr outbox")
}

func TestTaskActor_ReportReadinessSaveFailureRollsBack(t *testing.T) {
	ctx := t.Context()
	sm := actorrt.NewMemStateManager()
	sched := recordingScheduler{sink: &logSink{}}
	a := newTaskActor(t, sm, sched)
	taskID, attempt, dead := startTaskActor289a(t, a, nil)
	old := tasktypes.ReportReadinessReq{
		TaskID: taskID, Generation: 1, Attempt: attempt, LeaseID: dead.LeaseID,
		Message: "warming", Annotations: map[string]string{"probe": "pending", "old-only": "keep"}, ReportedAt: testNow,
	}
	seedTaskReadinessMetadata289a(t, sm, old)
	before := readTaskEnvelope289a(t, sm)
	flip := old
	flip.Ready, flip.Message = true, "serving"
	flip.Annotations = map[string]string{"probe": "ok"}
	saveErr := errors.New("readiness envelope save failed")
	a.SetStateManager(failingSaveStateManager{MemStateManager: sm, err: saveErr})
	rpc, implemented := any(a).(reportReadinessActor289a)
	var err error
	if implemented {
		_, err = rpc.ReportReadiness(ctx, &flip)
	}
	require.True(t, implemented, "the generated actor must expose ReportReadiness")
	require.ErrorIs(t, err, saveErr)
	require.Equal(t, before, readTaskEnvelope289a(t, sm), "failed save must discard staged envelope bytes")
	freshStore := sm.SimulateDeactivate()
	require.Equal(t, before, readTaskEnvelope289a(t, freshStore), "committed outbox, sequences, and metadata must be unchanged")
	assertTaskReadiness289a(t, a, old)
	assertTaskReadiness289a(t, newTaskActor(t, freshStore, sched), old)

	a.SetStateManager(sm)
	resp, err := rpc.ReportReadiness(ctx, &flip)
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Accepted && resp.Changed && resp.Ready)
	var baseline actorrt.PersistedEnvelope[gentask.TaskCtrl, gentask.TaskDomain]
	require.NoError(t, json.Unmarshal(before, &baseline))
	// Reload through an independent store view so a staged-only retry cannot pass.
	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, freshStore)
	require.NoError(t, err)
	require.NotNil(t, env.Domain.Task)
	require.True(t, env.Domain.Task.Ready)
	assertTaskReadiness289a(t, newTaskActor(t, freshStore, sched), flip)
	require.Equal(t, baseline.NextOutboxSeq, env.NextOutboxSeq)
	require.Equal(t, baseline.Domain.NextEventSeq+1, env.Domain.NextEventSeq)
	require.Empty(t, env.Domain.PendingEvents)
	require.Empty(t, env.Domain.PendingJournalEvents)
	require.Empty(t, env.Outbox, "a nil journal notifier must not allocate a Dapr outbox row")
}

func seedTaskReadinessMetadata289a(t *testing.T, sm *actorrt.MemStateManager, report tasktypes.ReportReadinessReq) {
	t.Helper()
	ctx := t.Context()
	// Commit the baseline wire shape without depending on the RPC under test.
	var envelope actorrt.PersistedEnvelope[json.RawMessage, map[string]json.RawMessage]
	require.NoError(t, json.Unmarshal(readTaskEnvelope289a(t, sm), &envelope))
	require.Empty(t, envelope.Outbox, "fixture starts with no readiness events")
	var rec map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(envelope.Domain["task"], &rec))
	rec["ready"] = taskJSON289a(t, report.Ready)
	rec["readiness_message"] = taskJSON289a(t, report.Message)
	rec["status_annotations"] = taskJSON289a(t, report.Annotations)
	envelope.Domain["task"] = taskJSON289a(t, rec)
	require.NoError(t, sm.Set(ctx, actorrt.KeyActorEnvelope, envelope))
	require.NoError(t, sm.Save(ctx))
}

func assertTaskReadiness289a(t *testing.T, a *gentask.TaskActor, want tasktypes.ReportReadinessReq) {
	t.Helper()
	got, err := a.GetTask(t.Context(), &tasktypes.GetTaskReq{TaskID: want.TaskID, Generation: want.Generation})
	require.NoError(t, err)
	require.True(t, got.Found)
	require.Equal(t, model.TaskStatusRunning, got.Status)
	require.Equal(t, want.LeaseID, got.LeaseID)
	require.Equal(t, want.Ready, got.Ready)
	require.Equal(t, want.Message, got.ReadinessMessage)
	require.Equal(t, want.Annotations, got.StatusAnnotations)
}

func TestTaskActor_WorkerDeadFailed(t *testing.T) {
	ctx := t.Context()
	sm := actorrt.NewMemStateManager()
	pinner := &recordingPinner{}
	a := newTaskActorWithPinHooks(t, sm, recordingScheduler{sink: &logSink{}}, nil, pinner, nil)
	taskID, attempt, dead := startTaskActor289a(t, a, new(false))
	response, err := a.OnWorkerDead(ctx, &dead)
	require.NoError(t, err)
	require.NotNil(t, response)
	require.True(t, response.Accepted && response.Failed)
	require.False(t, response.Requeued)
	require.Equal(t, "WORKER_LOST", response.TerminationReason)
	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.NoError(t, gentask.CheckInvariants(env.Control))
	require.Equal(t, "FAILED", env.Control.Status)
	require.Equal(t, "FAILED", env.Control.TerminalStatus)
	require.False(t, env.Control.LeaseHeld)
	require.False(t, env.Control.RequeueAfterRelease)
	require.True(t, env.Control.ArtifactPinned)
	require.Len(t, env.Control.PendingReleases, 1)
	require.Equal(t, []tasktypes.PendingRelease{{LeaseID: dead.LeaseID, LeaseKey: dead.LeaseKey, RequestedAt: testNow}}, env.Domain.PendingReleases)
	pins, unpins := pinner.snapshot()
	require.Len(t, pins, 1)
	require.Equal(t, tasktypes.TerminalPinHolder(taskID), pins[0].Holder)
	require.Empty(t, unpins)
	require.Len(t, env.Outbox, 1)
	require.Equal(t, "OnTaskTerminal", env.Outbox[0].TargetMethod)
	var payload tasktypes.TerminalReceipt
	require.NoError(t, json.Unmarshal(env.Outbox[0].Payload, &payload))
	require.Equal(t, taskID, payload.TaskID)
	require.Equal(t, model.TaskStatusFailed, payload.Status)
	require.Equal(t, "WORKER_LOST", payload.TerminationReason)

	restarted := newTaskActor(t, sm, recordingScheduler{sink: &logSink{}})
	late, err := restarted.CompleteTask(ctx, &tasktypes.CompleteTaskReq{
		TaskID: taskID, Generation: 1, Attempt: attempt, LeaseID: dead.LeaseID,
		Status: model.TaskStatusFailed, FinishedAt: testNow,
	})
	require.NoError(t, err)
	require.False(t, late.Accepted, "matching FAILED status and empty digest do not make the zombie a duplicate")
	got, err := restarted.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: taskID, Generation: 1})
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusFailed, got.Status)
	require.NotNil(t, got.Terminal)
	require.Equal(t, payload, *got.Terminal)
}

func TestTaskActor_LegacyEnvelopeWorkerLossDefaultsToRequeue(t *testing.T) {
	ctx := t.Context()
	sm := actorrt.NewMemStateManager()
	a := newTaskActor(t, sm, recordingScheduler{sink: &logSink{}})
	taskID, attempt, dead := startTaskActor289a(t, a, nil)
	var raw map[string]json.RawMessage
	require.NoError(t, sm.Get(ctx, actorrt.KeyActorEnvelope, &raw))
	control := taskEnvelopeControl289a(t, sm)
	for _, field := range []string{"requeue_on_worker_loss", "attempt_started", "ready"} {
		delete(control, field)
	}
	var dom, rec, spec map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw["domain"], &dom))
	require.NoError(t, json.Unmarshal(dom["task"], &rec))
	require.NoError(t, json.Unmarshal(rec["spec"], &spec))
	require.NotContains(t, spec, "requeue_on_worker_loss")
	delete(rec, "attempt_started")
	delete(rec, "ready")
	dom["task"] = taskJSON289a(t, rec)
	raw["control"], raw["domain"] = taskJSON289a(t, control), taskJSON289a(t, dom)
	require.NoError(t, sm.Set(ctx, actorrt.KeyActorEnvelope, raw))
	require.NoError(t, sm.Save(ctx))
	require.NotContains(t, taskEnvelopeControl289a(t, sm), "requeue_on_worker_loss")

	releaser := &closedClaimsReleaser{unconfirmed: 1}
	restarted := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: &logSink{}}, releaser)
	response, err := restarted.OnWorkerDead(ctx, &dead)
	require.NoError(t, err)
	require.NotNil(t, response)
	require.True(t, response.Accepted && response.Requeued)
	require.False(t, response.Failed)
	release := tasktypes.ReleaseClaimReq{LeaseID: dead.LeaseID, LeaseKey: dead.LeaseKey}
	require.Equal(t, []tasktypes.ReleaseClaimReq{release}, releaser.snapshot())
	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.Equal(t, "PAUSING", env.Control.Status)
	require.Len(t, env.Domain.PendingReleases, 1)
	pausing := taskEnvelopeControl289a(t, sm)
	require.JSONEq(t, "true", string(pausing["attempt_started"]))
	require.JSONEq(t, "true", string(pausing["requeue_on_worker_loss"]))

	handled, err := restarted.DispatchReminder(ctx, tasktypes.RetryReminderName, []byte("{}"))
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, []tasktypes.ReleaseClaimReq{release, release}, releaser.snapshot())
	env, err = actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.Equal(t, "QUEUED", env.Control.Status)
	require.Nil(t, env.Domain.Terminal)
	require.Empty(t, env.Domain.PendingReleases)
	queued := taskEnvelopeControl289a(t, sm)
	require.JSONEq(t, "true", string(queued["requeue_on_worker_loss"]))
	require.Contains(t, []string{"", "false"}, string(queued["attempt_started"]))
	got, err := restarted.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: taskID, Generation: 1})
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusQueued, got.Status)
	require.Equal(t, attempt+1, got.Attempt)
	require.Nil(t, got.Spec.RequeueOnWorkerLoss)
	require.True(t, got.Spec.EffectiveRequeueOnWorkerLoss())
}

func readTaskEnvelope289a(t *testing.T, sm *actorrt.MemStateManager) json.RawMessage {
	t.Helper()
	var raw json.RawMessage
	require.NoError(t, sm.Get(t.Context(), actorrt.KeyActorEnvelope, &raw))
	return raw
}

func startTaskActor289a(t *testing.T, a *gentask.TaskActor, policy *bool) (string, uint64, tasktypes.WorkerDeadReq) {
	t.Helper()
	ctx := t.Context()
	req := submitReq(1)
	req.Spec.RequeueOnWorkerLoss = policy
	submitted, err := a.SubmitTask(ctx, req)
	require.NoError(t, err)
	require.True(t, submitted.Accepted)
	dead := tasktypes.WorkerDeadReq{LeaseID: "lease-289a", LeaseKey: "claim-289a", ProcessID: "worker-289a"}
	bound, err := a.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: req.Spec.TaskID, Generation: 1, LeaseID: dead.LeaseID, LeaseKey: dead.LeaseKey, ProcessID: dead.ProcessID,
	})
	require.NoError(t, err)
	require.True(t, bound.Accepted)
	started, err := a.StartExecution(ctx, &tasktypes.StartExecutionReq{
		TaskID: req.Spec.TaskID, Generation: 1, Attempt: bound.Attempt, LeaseID: dead.LeaseID,
	})
	require.NoError(t, err)
	require.True(t, started.Accepted)
	require.Equal(t, model.TaskStatusRunning, started.Status)
	return req.Spec.TaskID, bound.Attempt, dead
}

func taskEnvelopeControl289a(t *testing.T, sm *actorrt.MemStateManager) map[string]json.RawMessage {
	t.Helper()
	var raw struct {
		Control map[string]json.RawMessage `json:"control"`
	}
	require.NoError(t, sm.Get(t.Context(), actorrt.KeyActorEnvelope, &raw))
	require.NotNil(t, raw.Control)
	return raw.Control
}

func taskJSON289a(t *testing.T, value any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return data
}

// These interfaces resolve against the real generated RPCs after regeneration.
type depsReleaseActor290a interface {
	DependenciesSatisfied(context.Context, *tasktypes.DependenciesSatisfiedReq) (*tasktypes.DependenciesSatisfiedResp, error)
}

type depsFailureActor290a interface {
	DependencyFailed(context.Context, *tasktypes.DependencyFailedReq) (*tasktypes.DependencyFailedResp, error)
}

func submitWaitingDepsActor290a(t *testing.T, a *gentask.TaskActor) *tasktypes.SubmitTaskResp {
	t.Helper()
	req := submitReq(1)
	req.Spec.DependsOn = []model.TaskDependency{{TaskID: "upstream", Condition: model.DepOnReady}}
	got, err := a.SubmitTask(t.Context(), req)
	require.NoError(t, err)
	require.True(t, got.Accepted, "%+v", got)
	return got
}

// Decode only the persisted fields under test so this compiles before actor regeneration.
type waitingDepsControl290a struct {
	Status      model.TaskStatus `json:"status"`
	DepsPending bool             `json:"deps_pending"`
	LeaseHeld   bool             `json:"lease_held"`
}

func readWaitingDepsControl290a(t *testing.T, sm *actorrt.MemStateManager) waitingDepsControl290a {
	t.Helper()
	var saved struct {
		Control *waitingDepsControl290a `json:"control"`
	}
	require.NoError(t, sm.SimulateDeactivate().Get(t.Context(), actorrt.KeyActorEnvelope, &saved))
	require.NotNil(t, saved.Control)
	return *saved.Control
}

func assertWaitingDepsControl290a(t *testing.T, saved waitingDepsControl290a, status model.TaskStatus) {
	t.Helper()
	require.Equal(t, status, saved.Status)
	require.Equal(t, status == model.TaskStatusWaitingDeps, saved.DepsPending)
	require.False(t, saved.LeaseHeld)
}

func TestTaskActorWaitingDepsControlFalseEncodings(t *testing.T) {
	for _, tc := range []struct {
		name, control string
		status        model.TaskStatus
	}{
		{"waiting with omitted lease", `{"status":"WAITING_DEPS","deps_pending":true}`, model.TaskStatusWaitingDeps},
		{"waiting with explicit zero lease", `{"status":"WAITING_DEPS","deps_pending":true,"lease_held":false}`, model.TaskStatusWaitingDeps},
		{"released with omitted false fields", `{"status":"QUEUED"}`, model.TaskStatusQueued},
		{"released with explicit false fields", `{"status":"QUEUED","deps_pending":false,"lease_held":false}`, model.TaskStatusQueued},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := actorrt.NewMemStateManager()
			require.NoError(t, sm.Set(t.Context(), actorrt.KeyActorEnvelope, json.RawMessage(`{"control":`+tc.control+`}`)))
			require.NoError(t, sm.Save(t.Context()))
			assertWaitingDepsControl290a(t, readWaitingDepsControl290a(t, sm), tc.status)
		})
	}
}

func TestTaskActorWaitingDepsRelease(t *testing.T) {
	ctx := t.Context()
	sm := actorrt.NewMemStateManager()
	sched := recordingScheduler{sink: &logSink{}}
	submitted := submitWaitingDepsActor290a(t, newTaskActor(t, sm, sched))
	before := readWaitingDepsControl290a(t, sm)
	a := newTaskActor(t, sm, sched)
	req := &tasktypes.DependenciesSatisfiedReq{TaskID: submitted.TaskID, Generation: submitted.Generation, SatisfiedAt: testNow}
	rpc, implemented := any(a).(depsReleaseActor290a)
	var released *tasktypes.DependenciesSatisfiedResp
	var err error
	if implemented {
		released, err = rpc.DependenciesSatisfied(ctx, req)
	}
	require.Equal(t, model.TaskStatusWaitingDeps, submitted.Status)
	assertWaitingDepsControl290a(t, before, model.TaskStatusWaitingDeps)
	require.True(t, implemented, "regenerate DependenciesSatisfied RPC")
	require.NoError(t, err)
	require.NotNil(t, released)
	require.True(t, released.Accepted)
	require.False(t, released.AlreadyReleased)
	require.Equal(t, model.TaskStatusQueued, released.Status)

	restarted := newTaskActor(t, sm, sched)
	got, err := restarted.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: req.TaskID, Generation: req.Generation})
	require.NoError(t, err)
	require.True(t, got.Found)
	require.Equal(t, model.TaskStatusQueued, got.Status)
	assertWaitingDepsControl290a(t, readWaitingDepsControl290a(t, sm), model.TaskStatusQueued)
	bind, err := restarted.BindLease(ctx, &tasktypes.BindLeaseReq{TaskID: req.TaskID, Generation: req.Generation, LeaseID: "lease-290a", LeaseKey: "claim-290a"})
	require.NoError(t, err)
	require.True(t, bind.Accepted, "%+v", bind)
}

func TestTaskActorWaitingDepsFailurePersistsPinAndEvent(t *testing.T) {
	for _, tc := range []struct {
		policy model.UpstreamFailurePolicy
		want   model.TaskStatus
	}{
		{model.UpstreamFailCancel, model.TaskStatusCanceled}, {model.UpstreamFailFail, model.TaskStatusFailed},
	} {
		t.Run(string(tc.policy), func(t *testing.T) {
			sm := actorrt.NewMemStateManager()
			sched := recordingScheduler{sink: &logSink{}}
			pinner := &recordingPinner{}
			a := newTaskActorWithPinHooks(t, sm, sched, nil, pinner, nil)
			submitted := submitWaitingDepsActor290a(t, a)
			entry := readWaitingDepsControl290a(t, sm)
			req := &tasktypes.DependencyFailedReq{TaskID: submitted.TaskID, Generation: submitted.Generation, Policy: tc.policy, Reason: "upstream stopped"}
			rpc, implemented := any(a).(depsFailureActor290a)
			var result *tasktypes.DependencyFailedResp
			var err error
			if implemented {
				result, err = rpc.DependencyFailed(t.Context(), req)
			}
			require.Equal(t, model.TaskStatusWaitingDeps, submitted.Status)
			assertWaitingDepsControl290a(t, entry, model.TaskStatusWaitingDeps)
			require.True(t, implemented, "regenerate DependencyFailed RPC")
			require.NoError(t, err)
			require.NotNil(t, result)
			require.True(t, result.Accepted)
			require.False(t, result.Duplicate)
			require.Equal(t, tc.want, result.Status)
			payload := assertWaitingDepsActorTerminal290a(t, sm, tc.want, model.TerminationReasonDependencyFailed, tc.want == model.TaskStatusCanceled)
			require.Equal(t, req.TaskID, payload.TaskID)
			require.Equal(t, req.Generation, payload.Generation)
			pins, unpins := pinner.snapshot()
			require.Len(t, pins, 1)
			require.Equal(t, tasktypes.TerminalPinHolder(req.TaskID), pins[0].Holder)
			require.Empty(t, unpins)

			restarted := newTaskActorWithPinHooks(t, sm, sched, nil, pinner, nil)
			got, err := restarted.GetTask(t.Context(), &tasktypes.GetTaskReq{TaskID: req.TaskID, Generation: req.Generation})
			require.NoError(t, err)
			require.True(t, got.Found)
			require.Equal(t, &payload, got.Terminal)
			before := readTaskEnvelope289a(t, sm)
			replay, ok := any(restarted).(depsFailureActor290a)
			require.True(t, ok)
			duplicate, err := replay.DependencyFailed(t.Context(), req)
			require.NoError(t, err)
			require.True(t, duplicate.Accepted && duplicate.Duplicate)
			require.Equal(t, tc.want, duplicate.Status)
			require.JSONEq(t, string(before), string(readTaskEnvelope289a(t, sm)))
		})
	}
}

func assertWaitingDepsActorTerminal290a(t *testing.T, sm *actorrt.MemStateManager, status model.TaskStatus, reason string, fromCancel bool) tasktypes.TerminalReceipt {
	t.Helper()
	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](t.Context(), sm)
	require.NoError(t, err)
	require.NoError(t, gentask.CheckInvariants(env.Control))
	require.Equal(t, string(status), env.Control.Status)
	require.Equal(t, string(status), env.Control.TerminalStatus)
	require.False(t, env.Control.LeaseHeld)
	require.False(t, env.Control.ClaimPending)
	require.True(t, env.Control.ArtifactPinned)
	assertWaitingDepsControl290a(t, readWaitingDepsControl290a(t, sm), status)
	require.Empty(t, env.Domain.PendingReleases)
	require.True(t, env.Domain.Task != nil)
	require.Equal(t, fromCancel, env.Domain.Task.TerminalFromCancel)
	require.Len(t, env.Outbox, 1)
	require.Equal(t, "OnTaskTerminal", env.Outbox[0].TargetMethod)
	var payload tasktypes.TerminalReceipt
	require.NoError(t, json.Unmarshal(env.Outbox[0].Payload, &payload))
	require.Equal(t, status, payload.Status)
	require.Equal(t, reason, payload.TerminationReason)
	require.Equal(t, &payload, env.Domain.Terminal)
	return payload
}

func TestTaskActorWaitingDepsCancel(t *testing.T) {
	sm := actorrt.NewMemStateManager()
	sched := recordingScheduler{sink: &logSink{}}
	releaser := &closedClaimsReleaser{}
	a := newTaskActorWithReleaser(t, sm, sched, releaser)
	submitted := submitWaitingDepsActor290a(t, a)
	entry := readWaitingDepsControl290a(t, sm)
	req := &tasktypes.CancelTaskReq{TaskID: submitted.TaskID, Generation: submitted.Generation, ControlVersion: 1}
	canceled, err := a.CancelTask(t.Context(), req)
	require.Equal(t, model.TaskStatusWaitingDeps, submitted.Status)
	assertWaitingDepsControl290a(t, entry, model.TaskStatusWaitingDeps)
	require.NoError(t, err)
	require.True(t, canceled.Accepted)
	require.Equal(t, model.TaskStatusCanceled, canceled.Status)
	require.Empty(t, canceled.CanceledLeaseID)
	require.Empty(t, releaser.snapshot())
	payload := assertWaitingDepsActorTerminal290a(t, sm, model.TaskStatusCanceled, "", true)
	got, err := newTaskActor(t, sm, sched).GetTask(t.Context(), &tasktypes.GetTaskReq{TaskID: req.TaskID, Generation: req.Generation})
	require.NoError(t, err)
	require.True(t, got.Found)
	require.Equal(t, &payload, got.Terminal)
}

func TestTaskActorDependencyFailureSurvivesLateCancel(t *testing.T) {
	ctx := t.Context()
	sm := actorrt.NewMemStateManager()
	sched := recordingScheduler{sink: &logSink{}}
	a := newTaskActor(t, sm, sched)
	req := submitReq(1)
	req.Spec.DependsOn = []model.TaskDependency{{
		TaskID: "upstream", Condition: model.DepOnSucceeded, OnUpstreamFail: model.UpstreamFailFail,
	}}
	submitted, err := a.SubmitTask(ctx, req)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusWaitingDeps, submitted.Status)
	failed, err := a.DependencyFailed(ctx, &tasktypes.DependencyFailedReq{
		TaskID: submitted.TaskID, Generation: submitted.Generation, Policy: model.UpstreamFailFail,
	})
	require.NoError(t, err)
	require.True(t, failed.Accepted)
	require.Equal(t, model.TaskStatusFailed, failed.Status)
	before, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm.SimulateDeactivate())
	require.NoError(t, err)
	require.Equal(t, string(model.TaskStatusFailed), before.Control.Status)
	require.Equal(t, string(model.TaskStatusFailed), before.Control.TerminalStatus)
	require.NotNil(t, before.Domain.Terminal)
	require.Equal(t, model.TerminationReasonDependencyFailed, before.Domain.Terminal.TerminationReason)
	require.Len(t, before.Outbox, 1)

	// Late cancellation before AckTaskTerminal preserves the committed FAILED
	// projection, DEPENDENCY_FAILED receipt, artifact pin, and terminal event.
	a = newTaskActor(t, sm, sched)
	canceled, err := a.CancelTask(ctx, &tasktypes.CancelTaskReq{
		TaskID: submitted.TaskID, Generation: submitted.Generation, ControlVersion: 1,
	})
	require.NoError(t, err)
	require.True(t, canceled.Accepted)
	require.Equal(t, model.TaskStatusFailed, canceled.Status)
	afterCancel, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm.SimulateDeactivate())
	require.NoError(t, err)
	require.Equal(t, before.Control, afterCancel.Control)
	require.Equal(t, before.Domain.Terminal, afterCancel.Domain.Terminal)
	require.Equal(t, before.Outbox, afterCancel.Outbox)
	require.True(t, afterCancel.Control.ArtifactPinned)
	require.False(t, afterCancel.Control.TerminalAcked)

	// The same late cancellation after AckTaskTerminal keeps the ack and the
	// released pin intact and never appends another terminal event.
	a = newTaskActor(t, sm, sched)
	ack, err := a.AckTaskTerminal(ctx, &tasktypes.AckTaskTerminalReq{
		TaskID: submitted.TaskID, Generation: submitted.Generation, AckedAt: testNow.Add(time.Minute),
	})
	require.NoError(t, err)
	require.True(t, ack.Accepted)
	acked, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm.SimulateDeactivate())
	require.NoError(t, err)
	require.True(t, acked.Control.TerminalAcked)
	require.False(t, acked.Control.ArtifactPinned)
	require.Equal(t, before.Outbox, acked.Outbox)

	a = newTaskActor(t, sm, sched)
	canceledAfterAck, err := a.CancelTask(ctx, &tasktypes.CancelTaskReq{
		TaskID: submitted.TaskID, Generation: submitted.Generation, ControlVersion: 1,
	})
	require.NoError(t, err)
	require.True(t, canceledAfterAck.Accepted)
	require.Equal(t, model.TaskStatusFailed, canceledAfterAck.Status)
	afterAckCancel, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm.SimulateDeactivate())
	require.NoError(t, err)
	require.Equal(t, acked.Control, afterAckCancel.Control)
	require.Equal(t, acked.Domain.Terminal, afterAckCancel.Domain.Terminal)
	require.Equal(t, acked.Outbox, afterAckCancel.Outbox)
	require.True(t, afterAckCancel.Control.TerminalAcked)
	require.False(t, afterAckCancel.Control.ArtifactPinned)

	got, err := newTaskActor(t, sm, sched).GetTask(ctx, &tasktypes.GetTaskReq{
		TaskID: submitted.TaskID, Generation: submitted.Generation,
	})
	require.NoError(t, err)
	require.True(t, got.Found)
	require.Equal(t, model.TaskStatusFailed, got.Status)
	require.NotNil(t, got.Terminal)
	require.Equal(t, model.TaskStatusFailed, got.Terminal.Status)
	require.Equal(t, model.TerminationReasonDependencyFailed, got.Terminal.TerminationReason)
}

func TestTaskActorDuplicateWorkerCompletionPreservesTerminalControl(t *testing.T) {
	for _, status := range []model.TaskStatus{model.TaskStatusFailed, model.TaskStatusCanceled} {
		t.Run(string(status), func(t *testing.T) {
			ctx := t.Context()
			sm := actorrt.NewMemStateManager()
			sched := recordingScheduler{sink: &logSink{}}
			a := newTaskActor(t, sm, sched)
			req := submitReq(1)
			submitted, err := a.SubmitTask(ctx, req)
			require.NoError(t, err)
			require.True(t, submitted.Accepted)
			bound, err := a.BindLease(ctx, &tasktypes.BindLeaseReq{
				TaskID: req.Spec.TaskID, Generation: 1, LeaseID: "lease-dup", LeaseKey: "claim-dup", ProcessID: "worker-dup",
			})
			require.NoError(t, err)
			require.True(t, bound.Accepted)
			started, err := a.StartExecution(ctx, &tasktypes.StartExecutionReq{
				TaskID: req.Spec.TaskID, Generation: 1, Attempt: bound.Attempt, LeaseID: "lease-dup",
			})
			require.NoError(t, err)
			require.True(t, started.Accepted)
			seed, err := a.CompleteTask(ctx, &tasktypes.CompleteTaskReq{
				TaskID: req.Spec.TaskID, Generation: 1, Attempt: bound.Attempt, LeaseID: "lease-dup",
				Status: model.TaskStatusSucceeded, OutcomeDigest: "digest-dup", FinishedAt: testNow,
			})
			require.NoError(t, err)
			require.True(t, seed.Accepted)

			// Re-project the committed worker receipt to FAILED or CANCELED so
			// the duplicate path is exercised without relying on CompleteAccepted.
			env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
			require.NoError(t, err)
			require.NotNil(t, env.Domain.Task)
			require.NotNil(t, env.Domain.Terminal)
			env.Domain.Task.Status = status
			env.Domain.Task.TerminalStatus = status
			env.Domain.Task.TerminalFromCancel = false
			env.Domain.Terminal.Status = status
			env.Domain.Terminal.TerminationReason = ""
			env.Control.Status = string(status)
			env.Control.TerminalStatus = string(status)
			require.NoError(t, actorrt.SaveAtomic[gentask.TaskCtrl, gentask.TaskDomain](
				ctx, sm, gentask.ActorType, testActorID, env))

			before, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm.SimulateDeactivate())
			require.NoError(t, err)
			require.Equal(t, string(status), before.Control.Status)
			require.Equal(t, string(status), before.Control.TerminalStatus)
			require.True(t, before.Control.ArtifactPinned)
			require.Len(t, before.Outbox, 1)

			restarted := newTaskActor(t, sm, sched)
			duplicate, err := restarted.CompleteTask(ctx, &tasktypes.CompleteTaskReq{
				TaskID: req.Spec.TaskID, Generation: 1, Attempt: bound.Attempt, LeaseID: "lease-dup",
				Status: status, OutcomeDigest: "digest-dup", FinishedAt: testNow,
			})
			require.NoError(t, err)
			require.True(t, duplicate.Accepted)
			require.True(t, duplicate.Terminal)
			after, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm.SimulateDeactivate())
			require.NoError(t, err)
			require.Equal(t, before.Control, after.Control, "duplicate completion must preserve terminal status and pin state")
			require.Equal(t, before.Domain.Terminal, after.Domain.Terminal)
			require.Equal(t, before.Outbox, after.Outbox)
		})
	}
}

// Probe 1: a notifier reenters the actor while the journal drain is active.
// Probe 2: the journal queue is filled to its exact quota before a status turn.
// Probe 3: the notifier checks committed bytes, and legacy fixtures reload and acknowledge.
// Probe 4: sink failure preserves the head and quota failure preserves the whole envelope.
// Probe 5: tests use public actor turns, the serialized envelope, and the real reminder path.
func TestTaskJournal293cAdversarial(t *testing.T) {
	// Probe 1: release retry and a decision wait committed during drain.
	// Probe 2: exact journal quota and distinct lifecycle event IDs.
	// Probe 3: serialized envelope and independent notifier/reminder observations.
	// Probe 4: failed delivery, stable retry identity, and whole-envelope rollback.
	// Probe 5: legacy reload and acknowledgement through the real actor save paths.
	t.Run("lifecycle", testTaskJournalLifecycle293c)
	t.Run("closed release reminder", testTaskJournalClosedRelease293c)
	t.Run("retry preserves identity", testTaskJournalRetry293c)
	t.Run("drain sees newly committed work", testTaskJournalReentrant293c)
	t.Run("quota rollback", testTaskJournalQuota293c)
	t.Run("legacy reload and ack", testTaskJournalLegacy293c)
	t.Run("nil notifier", testTaskJournalDisabled293c)
	t.Run("decision event id collision", testTaskJournalDecisionIDCollision293c)
}

type journalEnvelope293c = actorrt.PersistedEnvelope[gentask.TaskCtrl, gentask.TaskDomain]

func taskJournalEnvelope293c(t *testing.T, sm *actorrt.MemStateManager) journalEnvelope293c {
	t.Helper()
	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](t.Context(), sm.SimulateDeactivate())
	require.NoError(t, err)
	return env
}

func newTaskJournalActor293c(sm *actorrt.MemStateManager, sink *logSink, releaser tasktypes.ClaimReleaser, notify gentask.JournalNotifier) *gentask.TaskActor {
	a := gentask.NewTaskActor(gentask.Options{
		ReminderScheduler: recordingScheduler{sink: sink}, Releaser: releaser,
		Clock: func() time.Time { return testNow }, JournalNotifier: notify,
	})
	a.SetID(testActorID)
	a.SetStateManager(sm)
	return a
}

func testTaskJournalLifecycle293c(t *testing.T) {
	sm := actorrt.NewMemStateManager()
	var observed []tasktypes.PendingEvent
	a := newTaskJournalActor293c(sm, &logSink{}, &closedClaimsReleaser{}, func(_ context.Context, ev tasktypes.PendingEvent) error {
		env := taskJournalEnvelope293c(t, sm)
		require.NotNil(t, env.Domain.Task)
		require.Equal(t, ev.TargetActorID, env.Domain.Task.TaskID)
		require.Contains(t, env.Domain.PendingJournalEvents, ev, "notifier ran before the atomic commit")
		observed = append(observed, ev)
		return nil
	})
	taskID, attempt, lease := startTaskActor289a(t, a, nil)
	ready, err := a.ReportReadiness(t.Context(), &tasktypes.ReportReadinessReq{
		TaskID: taskID, Generation: 1, Attempt: attempt, LeaseID: lease.LeaseID,
		Ready: true, Message: "warm", ReportedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, ready.Accepted && ready.Changed)
	wait := &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "decision-293c"}
	waiting, err := a.WaitHuman(t.Context(), wait)
	require.NoError(t, err)
	require.True(t, waiting.Accepted)
	require.Equal(t, model.TaskStatusWaitingHuman, waiting.Status)
	replay, err := a.WaitHuman(t.Context(), wait)
	require.NoError(t, err)
	require.True(t, replay.Duplicate)
	cancelled, err := a.CancelTask(t.Context(), &tasktypes.CancelTaskReq{TaskID: taskID, Generation: 1, ControlVersion: 1})
	require.NoError(t, err)
	require.True(t, cancelled.Accepted)
	env := taskJournalEnvelope293c(t, sm)
	require.NotNil(t, env.Domain.Terminal)

	require.Empty(t, env.Domain.PendingJournalEvents)
	for _, row := range env.Outbox {
		require.NotEqual(t, "nib.event_journal", row.TargetActorType)
	}
	assertTaskJournalLifecycle293c(t, observed, taskID, wait.DecisionID, env.Domain.Terminal.Status)
}

func assertTaskJournalLifecycle293c(t *testing.T, rows []tasktypes.PendingEvent, taskID, decisionID string, terminal model.TaskStatus) {
	t.Helper()
	var statuses []model.TaskStatus
	var ready, decisions, terminals int
	ids := map[string]bool{}
	for _, ev := range rows {
		require.Equal(t, "nib.event_journal", ev.TargetActorType)
		require.Equal(t, taskID, ev.TargetActorID)
		require.NotEmpty(t, ev.EventID)
		require.False(t, ids[ev.EventID], "repeated delivery: %s", ev.EventID)
		ids[ev.EventID] = true
		require.Equal(t, testNow, ev.CreatedAt)
		var payload struct {
			TaskID     string                     `json:"task_id"`
			Generation uint64                     `json:"generation"`
			PrevStatus model.TaskStatus           `json:"prev_status"`
			Status     model.TaskStatus           `json:"status"`
			Ready      bool                       `json:"ready"`
			DecisionID string                     `json:"decision_id"`
			Terminal   *tasktypes.TerminalReceipt `json:"terminal"`
		}
		require.NoError(t, json.Unmarshal(ev.Payload, &payload))
		require.Equal(t, taskID, payload.TaskID)
		require.Equal(t, uint64(1), payload.Generation)
		switch ev.TargetMethod {
		case "task.status_changed":
			var prev model.TaskStatus
			if len(statuses) != 0 {
				prev = statuses[len(statuses)-1]
			}
			require.Equal(t, prev, payload.PrevStatus)
			require.NotEqual(t, prev, payload.Status)
			statuses = append(statuses, payload.Status)
		case "task.readiness_changed":
			require.True(t, payload.Ready)
			ready++
		case "task.decision_requested":
			require.Equal(t, decisionID, payload.DecisionID)
			require.Equal(t, taskID+"/decision_requested/1/"+decisionID, ev.EventID)
			decisions++
		case "task.terminal":
			require.NotNil(t, payload.Terminal)
			require.Equal(t, terminal, payload.Terminal.Status)
			require.Equal(t, taskID+"/terminal/1/"+string(terminal), ev.EventID)
			terminals++
		default:
			t.Fatalf("unexpected journal event %s", ev.TargetMethod)
		}
	}
	require.Equal(t, []model.TaskStatus{model.TaskStatusQueued, model.TaskStatusLaunching, model.TaskStatusRunning, model.TaskStatusWaitingHuman, terminal}, statuses)
	require.Equal(t, 1, ready)
	require.Equal(t, 1, decisions)
	require.Equal(t, 1, terminals)
}

func testTaskJournalClosedRelease293c(t *testing.T) {
	sm, sink := actorrt.NewMemStateManager(), &logSink{}
	releaser := &closedClaimsReleaser{unavailable: 1}
	var stop bool
	a := newTaskJournalActor293c(sm, sink, releaser, func(_ context.Context, _ tasktypes.PendingEvent) error {
		if stop {
			return errors.New("journal unavailable")
		}
		return nil
	})
	taskID, attempt, lease := startTaskActor289a(t, a, nil)
	waiting, err := a.WaitForHuman(t.Context(), &tasktypes.WaitForHumanReq{
		TaskID: taskID, Generation: 1, Attempt: attempt, LeaseID: lease.LeaseID, ParkedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, waiting.Accepted)
	paused := taskJournalEnvelope293c(t, sm)
	require.Equal(t, model.TaskStatusPausing, paused.Domain.Task.Status)
	require.Len(t, paused.Domain.PendingReleases, 1)
	require.Empty(t, paused.Domain.PendingJournalEvents, "release retry must start with a locally empty journal queue")
	require.Empty(t, paused.Outbox)
	entriesBefore := len(sink.snapshot())
	stop = true
	_, err = a.RetryQueues(t.Context(), &tasktypes.RetryQueuesReq{})
	require.NoError(t, err)
	saved := taskJournalEnvelope293c(t, sm)
	require.Equal(t, model.TaskStatusWaitingHuman, saved.Domain.Task.Status)
	require.Empty(t, saved.Domain.PendingReleases)
	require.Empty(t, saved.Outbox)
	require.Len(t, releaser.snapshot(), 2)

	require.NotEmpty(t, saved.Domain.PendingJournalEvents)
	require.NotContains(t, sink.snapshot()[entriesBefore:], "unregister:"+tasktypes.RetryReminderName)
	require.True(t, sink.regs[tasktypes.RetryReminderName])
}

func testTaskJournalDecisionIDCollision293c(t *testing.T) {
	ctx := t.Context()
	srv, err := nibserver.New(nibserver.Config{DevMode: true, Clock: func() time.Time { return testNow }})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })
	base := srv.TaskJournalNotifier()
	require.NotNil(t, base)
	var failOnce sync.Once
	notify := func(ctx context.Context, ev tasktypes.PendingEvent) error {
		if err := base(ctx, ev); err != nil {
			return err
		}
		if ev.TargetMethod == "task.decision_requested" && bytes.Contains(ev.Payload, []byte(`"decision_id":"a1"`)) {
			loseAck := false
			failOnce.Do(func() { loseAck = true })
			if loseAck {
				return errors.New("simulated ack loss after journal append")
			}
		}
		return nil
	}
	a := newTaskJournalActor293c(actorrt.NewMemStateManager(), &logSink{}, &closedClaimsReleaser{}, notify)
	taskID, attempt, lease := startTaskActor289a(t, a, nil)
	require.Equal(t, uint64(1), attempt)
	parked, err := a.WaitForHuman(ctx, &tasktypes.WaitForHumanReq{
		TaskID: taskID, Generation: 1, Attempt: attempt, LeaseID: lease.LeaseID, ParkedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, parked.Accepted)
	linked, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "a1"})
	require.NoError(t, err)
	require.True(t, linked.Accepted)
	query := nibserver.EventJournalQuery{Filter: nibclient.EventFilter{
		TaskID: taskID, Types: []string{"task.decision_requested"},
	}}
	beforeRetry, err := srv.EventJournal().ListAfter(ctx, query)
	require.NoError(t, err)
	require.Len(t, beforeRetry.Events, 2, "unnamed park and named decision must both be journaled")
	require.NotEqual(t, beforeRetry.Events[0].EventID, beforeRetry.Events[1].EventID)
	require.NotEqual(t, taskID+"/decision_requested/1/a1", beforeRetry.Events[1].EventID,
		"caller decision a1 must not reuse the unnamed attempt marker key")
	require.NotEqual(t, beforeRetry.Events[0].Cursor, beforeRetry.Events[1].Cursor)
	var firstPayload, secondPayload struct {
		DecisionID string `json:"decision_id"`
	}
	require.NoError(t, json.Unmarshal(beforeRetry.Events[0].Payload, &firstPayload))
	require.NoError(t, json.Unmarshal(beforeRetry.Events[1].Payload, &secondPayload))
	require.Empty(t, firstPayload.DecisionID)
	require.Equal(t, "a1", secondPayload.DecisionID)

	_, err = a.RetryQueues(ctx, &tasktypes.RetryQueuesReq{})
	require.NoError(t, err)
	afterRetry, err := srv.EventJournal().ListAfter(ctx, query)
	require.NoError(t, err)
	require.Equal(t, beforeRetry.Events, afterRetry.Events, "redelivering the same EventID must not allocate another cursor")
}

func testTaskJournalRetry293c(t *testing.T) {
	sm, sink := actorrt.NewMemStateManager(), &logSink{}
	var attempts []tasktypes.PendingEvent
	a := newTaskJournalActor293c(sm, sink, nil, func(_ context.Context, ev tasktypes.PendingEvent) error {
		attempts = append(attempts, ev)
		if len(attempts) == 1 {
			return errors.New("journal unavailable")
		}
		return nil
	})
	submitted, err := a.SubmitTask(t.Context(), submitReq(1))
	require.NoError(t, err)
	require.True(t, submitted.Accepted)
	pending := taskJournalEnvelope293c(t, sm)
	require.Equal(t, model.TaskStatusQueued, pending.Domain.Task.Status)

	require.Len(t, attempts, 1)
	require.Equal(t, attempts, pending.Domain.PendingJournalEvents)
	require.NotEmpty(t, attempts[0].EventID)
	require.True(t, sink.regs[tasktypes.RetryReminderName])
	_, err = a.RetryQueues(t.Context(), &tasktypes.RetryQueuesReq{})
	require.NoError(t, err)
	require.Len(t, attempts, 2)
	require.Equal(t, attempts[0], attempts[1])
	require.Empty(t, taskJournalEnvelope293c(t, sm).Domain.PendingJournalEvents)
	require.False(t, sink.regs[tasktypes.RetryReminderName])
}

func testTaskJournalReentrant293c(t *testing.T) {
	sm := actorrt.NewMemStateManager()
	req := submitReq(1)
	var methods []string
	var a *gentask.TaskActor
	a = newTaskJournalActor293c(sm, &logSink{}, nil, func(ctx context.Context, ev tasktypes.PendingEvent) error {
		methods = append(methods, ev.TargetMethod)
		if len(methods) == 1 {
			waiting, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: req.Spec.TaskID, Generation: 1, DecisionID: "during-drain"})
			require.NoError(t, err)
			require.True(t, waiting.Accepted)
			require.Len(t, methods, 1, "the nested commit must not start a competing drain")
		}
		return nil
	})
	resp, err := a.SubmitTask(t.Context(), req)
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	require.Equal(t, []string{"task.status_changed", "task.status_changed", "task.decision_requested"}, methods)
	env := taskJournalEnvelope293c(t, sm)
	require.Equal(t, model.TaskStatusWaitingHuman, env.Domain.Task.Status)
	require.Empty(t, env.Domain.PendingJournalEvents, "no reminder turn should be needed")
}

func testTaskJournalQuota293c(t *testing.T) {
	sm := actorrt.NewMemStateManager()
	attempts := 0
	a := newTaskJournalActor293c(sm, &logSink{}, nil, func(_ context.Context, _ tasktypes.PendingEvent) error {
		attempts++
		return errors.New("journal unavailable")
	})
	req := submitReq(1)
	resp, err := a.SubmitTask(t.Context(), req)
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	env := taskJournalEnvelope293c(t, sm)
	env.Domain.LastJournalStatus = model.TaskStatusQueued
	env.Domain.PendingJournalEvents = make([]tasktypes.PendingEvent, tasktypes.MaxPendingOutboxEvents)
	for i := range env.Domain.PendingJournalEvents {
		env.Domain.PendingJournalEvents[i] = tasktypes.PendingEvent{
			EventID: fmt.Sprintf("prior-%d", i), TargetActorID: req.Spec.TaskID,
			TargetActorType: "nib.event_journal", TargetMethod: "task.status_changed", CreatedAt: testNow,
			Payload: json.RawMessage(`{"status":"QUEUED"}`),
		}
	}
	require.NoError(t, actorrt.SaveAtomic(t.Context(), sm, gentask.ActorType, testActorID, env))
	before := readTaskEnvelope289a(t, sm.SimulateDeactivate())
	callsBefore := attempts
	_, err = a.WaitHuman(t.Context(), &tasktypes.WaitHumanReq{TaskID: req.Spec.TaskID, Generation: 1, DecisionID: "over-quota"})

	require.ErrorIs(t, err, tasktypes.ErrOutboxBackpressure)
	require.Equal(t, before, readTaskEnvelope289a(t, sm.SimulateDeactivate()))
	require.Equal(t, before, readTaskEnvelope289a(t, sm), "no staged mutation may escape rollback")
	require.Equal(t, callsBefore, attempts, "a rejected turn must not start delivery")
}

func testTaskJournalLegacy293c(t *testing.T) {
	for _, path := range []string{"OnLoad", "AckOutbox"} {
		for _, terminal := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/terminal=%t", path, terminal), func(t *testing.T) {
				testTaskJournalLegacyPath293c(t, path, terminal)
			})
		}
	}
}

func testTaskJournalLegacyPath293c(t *testing.T, path string, terminal bool) {
	sm := actorrt.NewMemStateManager()
	old := newTaskActor(t, sm, recordingScheduler{sink: &logSink{}})
	req := submitReq(1)
	resp, err := old.SubmitTask(t.Context(), req)
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	if terminal {
		cancelled, err := old.CancelTask(t.Context(), &tasktypes.CancelTaskReq{TaskID: req.Spec.TaskID, Generation: 1, ControlVersion: 1})
		require.NoError(t, err)
		require.True(t, cancelled.Accepted)
	} else {
		waiting, err := old.WaitHuman(t.Context(), &tasktypes.WaitHumanReq{TaskID: req.Spec.TaskID, Generation: 1, DecisionID: "legacy-decision"})
		require.NoError(t, err)
		require.True(t, waiting.Accepted)
	}
	env := taskJournalEnvelope293c(t, sm)
	require.Equal(t, terminal, env.Domain.Terminal != nil)
	if len(env.Outbox) == 0 {
		env.NextOutboxSeq++
		env.Outbox = []protocol.OutboxEnvelope{{MessageID: "legacy-relay", TargetActorType: "OwnerActor"}}
		require.NoError(t, actorrt.SaveAtomic(t.Context(), sm, gentask.ActorType, testActorID, env))
	}
	cold := sm.SimulateDeactivate()
	calls := 0
	a := newTaskJournalActor293c(cold, &logSink{}, nil, func(_ context.Context, _ tasktypes.PendingEvent) error {
		calls++
		return nil
	})
	raw := string(readTaskEnvelope289a(t, cold))
	for _, field := range []string{"last_journal_status", "last_journal_decision_id", "last_journal_terminal_key", "pending_journal_events"} {
		require.NotContains(t, raw, field, "fixture must still be a pre-upgrade envelope")
	}
	if path == "AckOutbox" {
		ack, err := a.AckOutbox(t.Context(), &protocol.AckOutboxReq{MessageID: env.Outbox[0].MessageID, Verdict: protocol.AckAccepted})
		require.NoError(t, err)
		require.True(t, ack.Cleared, "the runtime acknowledgement must actually save")
	} else {
		_, err := a.RetryQueues(t.Context(), &tasktypes.RetryQueuesReq{})
		require.NoError(t, err)
	}
	saved := taskJournalEnvelope293c(t, cold)

	require.Zero(t, calls)
	require.Empty(t, saved.Domain.PendingJournalEvents)
	require.Equal(t, env.Domain.NextEventSeq, saved.Domain.NextEventSeq)
	require.Equal(t, env.Domain.Task.Status, saved.Domain.LastJournalStatus)
	require.Equal(t, env.Domain.Task.PendingDecisionID, saved.Domain.LastJournalDecisionID)
	if terminal {
		require.Equal(t, req.Spec.TaskID+"|1|"+string(env.Domain.Terminal.Status), saved.Domain.LastJournalTerminalKey)
	}
}

func TestTaskActorReadinessTransport293c(t *testing.T) {
	ctx := t.Context()
	var readiness []tasktypes.ReadinessChangedPayload
	var journal []tasktypes.PendingEvent
	sm := actorrt.NewMemStateManager()
	sink := &logSink{}
	a := gentask.NewTaskActor(gentask.Options{
		ReminderScheduler: recordingScheduler{sink: sink}, Clock: func() time.Time { return testNow },
		ReadinessNotifier: func(payload tasktypes.ReadinessChangedPayload) { readiness = append(readiness, payload) },
		JournalNotifier: func(_ context.Context, event tasktypes.PendingEvent) error {
			journal = append(journal, event)
			return nil
		},
	})
	a.SetID(testActorID)
	a.SetStateManager(sm)
	taskID, attempt, lease := startTaskActor289a(t, a, nil)
	// Setup status transitions also journal; scope this capture to readiness.
	journal = nil
	req := tasktypes.ReportReadinessReq{TaskID: taskID, Generation: 1, Attempt: attempt, LeaseID: lease.LeaseID, Ready: true, Message: "serving", ReportedAt: testNow}
	resp, err := a.ReportReadiness(ctx, &req)
	require.NoError(t, err)
	require.True(t, resp.Accepted && resp.Changed)
	duplicate, err := a.ReportReadiness(ctx, &req)
	require.NoError(t, err)
	require.True(t, duplicate.Accepted && !duplicate.Changed)

	require.Len(t, readiness, 1)
	require.Equal(t, taskID, readiness[0].TaskID)
	require.True(t, readiness[0].Ready)
	require.Len(t, journal, 1)
	require.Equal(t, "task.readiness_changed", journal[0].TargetMethod)
	env := taskJournalEnvelope293c(t, sm)
	require.Empty(t, env.Outbox)
	require.Equal(t, uint64(0), env.NextOutboxSeq)

}

func TestTaskActorReadinessWithoutJournal293c(t *testing.T) {
	ctx := t.Context()
	nilStore := actorrt.NewMemStateManager()
	var nilReadiness []tasktypes.ReadinessChangedPayload
	nilActor := gentask.NewTaskActor(gentask.Options{ReminderScheduler: recordingScheduler{sink: &logSink{}}, Clock: func() time.Time { return testNow }, ReadinessNotifier: func(p tasktypes.ReadinessChangedPayload) { nilReadiness = append(nilReadiness, p) }})
	nilActor.SetID(testActorID)
	nilActor.SetStateManager(nilStore)
	nilTaskID, nilAttempt, nilLease := startTaskActor289a(t, nilActor, nil)
	_, err := nilActor.ReportReadiness(ctx, &tasktypes.ReportReadinessReq{TaskID: nilTaskID, Generation: 1, Attempt: nilAttempt, LeaseID: nilLease.LeaseID, Ready: true, ReportedAt: testNow})
	require.NoError(t, err)
	require.Len(t, nilReadiness, 1)
	nilEnv := taskJournalEnvelope293c(t, nilStore)
	require.Empty(t, nilEnv.Domain.PendingJournalEvents)
	require.Empty(t, nilEnv.Outbox)
	require.Zero(t, nilEnv.NextOutboxSeq)
}

func testTaskJournalDisabled293c(t *testing.T) {
	sm := actorrt.NewMemStateManager()
	a := newTaskJournalActor293c(sm, &logSink{}, nil, nil)
	taskID, attempt, lease := startTaskActor289a(t, a, nil)
	resp, err := a.ReportReadiness(t.Context(), &tasktypes.ReportReadinessReq{
		TaskID: taskID, Generation: 1, Attempt: attempt, LeaseID: lease.LeaseID, Ready: true, ReportedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted && resp.Changed)
	env := taskJournalEnvelope293c(t, sm)
	require.Empty(t, env.Domain.LastJournalStatus)
	require.Empty(t, env.Domain.LastJournalDecisionID)
	require.Empty(t, env.Domain.LastJournalTerminalKey)
	require.Empty(t, env.Domain.PendingJournalEvents)

	for _, ev := range env.Outbox {
		require.NotEqual(t, "nib.event_journal", ev.TargetActorType)
	}
}
