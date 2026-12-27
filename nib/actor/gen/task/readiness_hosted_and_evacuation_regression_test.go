package task_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

type hostedRelayCall struct {
	actorType string
	actorID   string
	method    string
}

type hostedRelayInvoker struct {
	mu    sync.Mutex
	actor *gentask.TaskActor
	calls []hostedRelayCall
}

func (i *hostedRelayInvoker) InvokeActor(
	ctx context.Context,
	actorType, actorID, method string,
	payload []byte,
) ([]byte, error) {
	i.mu.Lock()
	i.calls = append(i.calls, hostedRelayCall{actorType: actorType, actorID: actorID, method: method})
	i.mu.Unlock()
	if actorType == taskdomain.EventJournalTargetActorType {
		return nil, fmt.Errorf("unexpected Dapr invocation of %s", actorType)
	}
	if method == "AckOutbox" {
		var ack protocol.AckOutboxReq
		if err := json.Unmarshal(payload, &ack); err != nil {
			return nil, err
		}
		if _, err := i.actor.AckOutbox(ctx, &ack); err != nil {
			return nil, err
		}
		return []byte(`{"cleared":true}`), nil
	}
	return []byte(`{"accepted":true}`), nil
}

func (i *hostedRelayInvoker) countMethod(method string) int {
	i.mu.Lock()
	defer i.mu.Unlock()
	count := 0
	for _, call := range i.calls {
		if call.method == method {
			count++
		}
	}
	return count
}

func (i *hostedRelayInvoker) countActorType(actorType string) int {
	i.mu.Lock()
	defer i.mu.Unlock()
	count := 0
	for _, call := range i.calls {
		if call.actorType == actorType {
			count++
		}
	}
	return count
}

func TestTaskActor_HostedReadinessJournalAndTerminalAdvance(t *testing.T) {
	ctx := t.Context()
	sm := actorrt.NewMemStateManager()
	a := gentask.NewTaskActor(gentask.Options{
		Clock:                 func() time.Time { return testNow },
		ReminderScheduler:     recordingScheduler{sink: &logSink{}},
		Releaser:              &closedClaimsReleaser{},
		SuppressNonDaprOutbox: true,
	})
	a.SetID(testActorID)
	a.SetStateManager(sm)

	req := submitReq(1)
	req.Spec.Owner.Kind = "RunActor"
	req.Spec.TaskID = model.TaskID(req.Spec.Owner, 1)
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

	readiness := &tasktypes.ReportReadinessReq{
		TaskID: req.Spec.TaskID, Generation: 1, Attempt: bound.Attempt, LeaseID: dead.LeaseID,
		Ready: true, Message: "serving", Annotations: map[string]string{"stage": "serving"}, ReportedAt: testNow,
	}
	first, err := a.ReportReadiness(ctx, readiness)
	require.NoError(t, err)
	require.True(t, first.Accepted && first.Changed)
	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.True(t, env.Control.Ready && env.Domain.Task.Ready)
	require.Len(t, env.Outbox, 1, "accepted hosted readiness flip must persist one journal row")
	journal := env.Outbox[0]
	require.Equal(t, taskdomain.EventJournalTargetActorType, journal.TargetActorType)
	require.Equal(t, req.Spec.TaskID, journal.TargetActorID)
	require.Equal(t, taskdomain.ReadinessChangedEventMethod, journal.TargetMethod)

	second, err := a.ReportReadiness(ctx, readiness)
	require.NoError(t, err)
	require.True(t, second.Accepted)
	require.False(t, second.Changed)
	env, err = actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.Len(t, env.Outbox, 1, "idempotent readiness report must not duplicate the journal row")

	completed, err := a.CompleteTask(ctx, &tasktypes.CompleteTaskReq{
		TaskID: req.Spec.TaskID, Generation: 1, Attempt: bound.Attempt, LeaseID: dead.LeaseID,
		Status: model.TaskStatusSucceeded, OutcomeDigest: "result", FinishedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, completed.Accepted)
	env, err = actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.Len(t, env.Outbox, 2)
	require.Equal(t, "RunActor", env.Outbox[1].TargetActorType)
	require.Equal(t, "OnTaskTerminal", env.Outbox[1].TargetMethod)
	terminal := env.Outbox[1]

	invoker := &hostedRelayInvoker{actor: a}
	bus, err := relay.NewRelayBus(invoker)
	require.NoError(t, err)
	retry, err := bus.DispatchOutbox(ctx, journal)
	require.NoError(t, err)
	require.False(t, retry)
	require.Zero(t, invoker.countActorType(taskdomain.EventJournalTargetActorType),
		"the journal route must settle without invoking its target")
	require.Equal(t, 1, invoker.countMethod("AckOutbox"))
	env, err = actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.Len(t, env.Outbox, 1)
	require.Equal(t, terminal.MessageID, env.Outbox[0].MessageID)

	retry, err = bus.DispatchOutbox(ctx, env.Outbox[0])
	require.NoError(t, err)
	require.False(t, retry)
	require.Equal(t, 1, invoker.countMethod("OnTaskTerminal"))
	env, err = actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.Empty(t, env.Outbox)
}

func TestTaskActor_EvacuationResumeRecordsEvacuatedReason(t *testing.T) {
	ctx := t.Context()
	sm := actorrt.NewMemStateManager()
	releaser := &closedClaimsReleaser{}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: &logSink{}}, releaser)
	id, attempt, dead := startTaskActor289a(t, a, nil)
	require.Equal(t, uint64(1), attempt)

	paused, err := a.PauseTask(ctx, &tasktypes.PauseTaskReq{
		TaskID: id, Generation: 1, Source: tasktypes.PauseSourceEvacuation, ExpectedProcessID: dead.ProcessID,
	})
	require.NoError(t, err)
	require.True(t, paused.Accepted)
	require.True(t, releaser.closedKeys()[dead.LeaseKey], "evacuation pause must confirm lease closure")
	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.Empty(t, env.Domain.PendingReleases)
	pausedTask, err := a.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: id, Generation: 1})
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusPaused, pausedTask.Status)
	require.Equal(t, attempt, pausedTask.Attempt)
	require.Empty(t, pausedTask.LastAttemptReason)

	rejected, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: id, Generation: 1, Source: tasktypes.PauseSourceEvacuation, EvacuationProcessID: "different-worker",
	})
	require.NoError(t, err)
	require.False(t, rejected.Accepted)
	stillPaused, err := a.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: id, Generation: 1})
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusPaused, stillPaused.Status)
	require.Equal(t, attempt, stillPaused.Attempt)
	require.Empty(t, stillPaused.LastAttemptReason)

	resumed, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: id, Generation: 1, Source: tasktypes.PauseSourceEvacuation, EvacuationProcessID: dead.ProcessID,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted)
	queued, err := a.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: id, Generation: 1})
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusQueued, queued.Status)
	require.Equal(t, attempt+1, queued.Attempt)
	require.Equal(t, model.AttemptReasonEvacuated, queued.LastAttemptReason)
}
