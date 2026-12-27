package runner

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
)

type estopTestReminderScheduler struct{}

func (estopTestReminderScheduler) RegisterReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}

func (estopTestReminderScheduler) UnregisterReminder(context.Context, string, string, string) error {
	return nil
}

type estopTestReleaser struct{}

func (estopTestReleaser) ReleaseClaim(context.Context, tasktypes.ReleaseClaimReq) (tasktypes.ReleaseClaimResp, error) {
	return tasktypes.ReleaseClaimResp{Closed: true}, nil
}

type estopDelayedCompleteControlPlane struct {
	NodeControlPlane
	record checkpoint.CheckpointRecord
}

func (p *estopDelayedCompleteControlPlane) CompleteCheckpoint(context.Context, uint64, uint64, string, *blob.ObjectMeta) error {
	return nil
}

func (p *estopDelayedCompleteControlPlane) ListCheckpoints(context.Context) ([]checkpoint.CheckpointRecord, error) {
	return []checkpoint.CheckpointRecord{p.record}, nil
}

func (p *estopDelayedCompleteControlPlane) LoadQCLedgerSnapshot(context.Context) ([]byte, error) {
	return nil, nil
}

type estopTaskActorCheckpointStore struct {
	actor      *gentask.TaskActor
	taskID     string
	generation uint64
	attempt    uint64
	leaseID    string
	lastSeq    uint64
}

func (s *estopTaskActorCheckpointStore) Save(ctx context.Context, cp nibworker.Checkpoint) (uint64, error) {
	nextSeq := s.lastSeq + 1
	resp, err := s.actor.Checkpoint(ctx, &tasktypes.CheckpointReq{
		TaskID:        s.taskID,
		Generation:    s.generation,
		Attempt:       s.attempt,
		LeaseID:       s.leaseID,
		CheckpointSeq: nextSeq,
		OutcomeDigest: cp.OutcomeDigest,
		BlobKey:       cp.BlobKey,
		SavedAt:       cp.SavedAt,
	})
	if err != nil {
		return 0, err
	}
	if resp == nil || !resp.Accepted {
		reason := "task actor rejected checkpoint"
		if resp != nil && resp.Reason != "" {
			reason = resp.Reason
		}
		return 0, fmt.Errorf("task checkpoint rejected: %s", reason)
	}
	s.lastSeq = nextSeq
	return nextSeq, nil
}

// TestAttemptScopedControlPlane_LateCompleteCheckpointAfterEstopRejected
// reproduces a checkpoint already in flight when the global E-Stop commits on
// the authoritative TaskActor. The production CompleteCheckpoint path must not
// report success and must leave the durable task checkpoint sequence unchanged.
func TestAttemptScopedControlPlane_LateCompleteCheckpointAfterEstopRejected(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	sm := actorrt.NewMemStateManager()
	actor := gentask.NewTaskActor(gentask.Options{
		ReminderScheduler: estopTestReminderScheduler{},
		Clock:             func() time.Time { return now },
		Releaser:          estopTestReleaser{},
	})
	actor.SetID("task-actor-estop-late-ckpt")
	actor.SetStateManager(sm)

	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "node.a"}
	generation := uint64(1)
	spec := model.TaskSpec{
		TaskID:     model.TaskID(owner, generation),
		Owner:      owner,
		Executor:   "sofa.worker.v1",
		Generation: generation,
		Payload:    []byte(`{"step":"one"}`),
	}
	_, err := actor.SubmitTask(ctx, &tasktypes.SubmitTaskReq{
		Spec:           spec,
		IssuedAt:       now.Add(-time.Minute),
		SubmitDeadline: now.Add(10 * time.Minute),
	})
	require.NoError(t, err)
	_, err = actor.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 1,
		LeaseID: "lease-1", LeaseKey: "task|g1|a1|c1", ProcessID: "w1", AppID: "worker",
	})
	require.NoError(t, err)
	startResp, err := actor.StartExecution(ctx, &tasktypes.StartExecutionReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted)

	firstCkpt, err := actor.Checkpoint(ctx, &tasktypes.CheckpointReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		CheckpointSeq: 1, SavedAt: now,
	})
	require.NoError(t, err)
	require.True(t, firstCkpt.Accepted)

	stalePause, err := actor.PauseTask(ctx, &tasktypes.PauseTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 0,
		EstopGeneration: 5, Reason: "operator estop",
	})
	require.NoError(t, err)
	require.False(t, stalePause.Accepted)

	store := &estopTaskActorCheckpointStore{
		actor: actor, taskID: spec.TaskID, generation: 1, attempt: 1, leaseID: "lease-1", lastSeq: 1,
	}
	cp := NewAttemptScopedControlPlane(
		&estopDelayedCompleteControlPlane{record: checkpoint.CheckpointRecord{
			Seq: 2, Epoch: 1, Branch: "sofa/ckpt/run-1/node.a/e1/0002",
			FinalSHA: "1111111111111111111111111111111111111111", Status: checkpoint.StatusComplete,
		}},
		"run-1", "node.a", spec.TaskID, 1, 1, nil, store, nil,
	)

	err = cp.CompleteCheckpoint(ctx, 1, 2, "1111111111111111111111111111111111111111", nil)
	require.Error(t, err, "a late checkpoint arriving after the E-Stop fence must be rejected")
	assert.Contains(t, err.Error(), "emergency stop")
	assert.Equal(t, uint64(1), store.lastSeq, "the rejected mirror must not advance the task checkpoint sequence")

	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	assert.Equal(t, uint64(5), env.Domain.Task.EstopGeneration)
	assert.Equal(t, uint64(1), env.Domain.Task.CheckpointSeq)
	assert.Nil(t, env.Domain.Terminal)
	assert.Equal(t, model.TaskStatusRunning, env.Domain.Task.Status)

	pauseResp, err := actor.PauseTask(ctx, &tasktypes.PauseTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 1,
		EstopGeneration: 5, Reason: "operator estop",
	})
	require.NoError(t, err)
	require.True(t, pauseResp.Accepted)
	require.Eventually(t, func() bool {
		env, lErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
		return lErr == nil && env.Domain.Task != nil && env.Domain.Task.Status == model.TaskStatusPaused
	}, 2*time.Second, 10*time.Millisecond)

	resumeResp, err := actor.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 2, ResumedAt: now,
	})
	require.NoError(t, err)
	require.True(t, resumeResp.Accepted)
	assert.Equal(t, model.TaskStatusQueued, resumeResp.Status)

	env, err = actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	assert.Equal(t, uint64(0), env.Domain.Task.EstopGeneration)
}
