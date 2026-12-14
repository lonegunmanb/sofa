package task_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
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
