package runner

import (
    "bytes"
    "context"
    "encoding/json"
    "fmt"
    "net/http"
    "net/http/httptest"
    "testing"
    "time"

    gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
    "github.com/lonegunmanb/sofa/nib/actor/registry"
    "github.com/lonegunmanb/sofa/nib/actor/task"
    "github.com/lonegunmanb/sofa/nib/actorrt"
    "github.com/lonegunmanb/sofa/nib/blob"
    "github.com/lonegunmanb/sofa/nib/checkpoint"
    "github.com/lonegunmanb/sofa/nib/model"
    "github.com/lonegunmanb/sofa/nib/session"
    "github.com/lonegunmanb/sofa/nib/worker"
    "github.com/lonegunmanb/sofa/nib/worker/executor"
    "github.com/stretchr/testify/require"
)

const (
    issue171Run = "run-171"
    issue171Node = "worker.w1"
    issue171SHA = "1111111111111111111111111111111111111111"
)

func TestIssue171CheckpointSequence_Adversarial(t *testing.T) {
    for _, tc := range []struct {
        name string
        resume, stale bool
        generation uint64
        localSeqs, actorSeqs []uint64
    }{
        {name: "fresh_attempt", generation: 1, localSeqs: []uint64{1, 2}, actorSeqs: []uint64{1, 2}},
        {name: "pause_restart_resume", resume: true, generation: 1, localSeqs: []uint64{8, 9}, actorSeqs: []uint64{7, 8, 9, 10}},
        {name: "pause_restart_resume_with_stale_assignment", resume: true, stale: true, generation: 1, localSeqs: []uint64{8, 9}, actorSeqs: []uint64{7, 8, 9, 10}},
        {name: "cross_generation_resume", resume: true, generation: 2, localSeqs: []uint64{8, 9}, actorSeqs: []uint64{1, 2}},
    } {
        t.Run(tc.name, func(t *testing.T) {
            t.Parallel()
            f := newIssue171Fixture(t)
            var actor, prior *gentask.TaskActor
            var req worker.StartTaskReq
            var restored uint64
            if tc.resume {
                var snapshot *task.GetTaskResp
                prior, snapshot = f.pauseAndRestart(t)
                restored = 7
                if tc.generation == 1 {
                    actor, req = prior, f.resume(t, prior)
                    require.Equal(t, uint64(8), req.CheckpointSeq)
                    if tc.stale {
                        // Replay the old checkpoint tuple with the current attempt and lease.
                        req.CheckpointSeq = snapshot.CheckpointSeq
                        req.CheckpointBlobKey = snapshot.CheckpointBlobKey
                        req.CheckpointDigest = snapshot.CheckpointDigest
                    }
                } else {
                    actor, req = f.submit(t, 2, NodeExecutionRequest{
                        ResumeCheckpointSeq: restored, ResumeCheckpointDigest: snapshot.CheckpointDigest,
                        ResumeCheckpointBlobKey: snapshot.CheckpointBlobKey,
                    })
                }
            } else {
                actor, req = f.submit(t, 1, NodeExecutionRequest{})
            }
            if !tc.resume || tc.generation > 1 {
                require.Zero(t, req.CheckpointSeq)
            }
            result := f.run(t, actor, req, nil)
            require.Equal(t, restored, result.restoredSeq)
            require.NoError(t, result.err)
            require.Equal(t, tc.localSeqs, result.localSeqs)
            f.assertHistory(t, actor, req, tc.actorSeqs, tc.localSeqs)
            if tc.generation > 1 {
                require.Equal(t, uint64(8), f.get(t, prior).CheckpointSeq)
            }
        })
    }
}

func TestIssue171CheckpointSequence_RejectsBrokenCaller(t *testing.T) {
    t.Parallel()
    f := newIssue171Fixture(t)
    actor, req := f.submit(t, 1, NodeExecutionRequest{})
    result := f.run(t, actor, req, func(ctx context.Context, assigned executor.AssignedTask) error {
        // A writer using the active fence bypasses the runtime and consumes its next sequence.
        resp, err := actor.Checkpoint(ctx, &task.CheckpointReq{
            TaskID: assigned.TaskID, Generation: assigned.Generation, Attempt: assigned.Attempt, LeaseID: assigned.LeaseID,
            CheckpointSeq: 1, SavedAt: f.now,
        })
        if err != nil || resp == nil || !resp.Accepted {
            return fmt.Errorf("seed competing checkpoint: response %v, error %v", resp, err)
        }
        return nil
    })
    require.ErrorIs(t, result.err, worker.ErrCheckpointRejected)
    require.ErrorContains(t, result.err, "mirror checkpoint 1")
    require.ErrorContains(t, result.err, "checkpoint sequence is not monotonic")
    state := f.get(t, actor)
    require.Equal(t, uint64(1), state.CheckpointSeq)
    require.Len(t, state.CheckpointHistory, 1)
    require.Empty(t, state.CheckpointBlobKey, "the rejected mirror must not replace the accepted reference")
}
