package run

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type auditRefreshNibClient struct {
	NibTaskClient
	getTask func(ctx context.Context, taskID string, generation uint64) (*task.GetTaskResp, error)
}

func (c *auditRefreshNibClient) GetTask(ctx context.Context, taskID string, generation uint64) (*task.GetTaskResp, error) {
	return c.getTask(ctx, taskID, generation)
}

func (c *auditRefreshNibClient) SubmitTask(context.Context, model.TaskSpec, nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	return nil, errors.New("unexpected SubmitTask")
}

func (c *auditRefreshNibClient) PauseTask(context.Context, task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return nil, errors.New("unexpected PauseTask")
}

func (c *auditRefreshNibClient) ResumeTask(context.Context, task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return nil, errors.New("unexpected ResumeTask")
}

func (c *auditRefreshNibClient) CancelTask(context.Context, task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return nil, errors.New("unexpected CancelTask")
}

type auditRefreshBlobStore struct {
	blob.Store
	objects map[string][]byte
}

func (s *auditRefreshBlobStore) Get(_ context.Context, key string, _ string) (io.ReadCloser, blob.ObjectMeta, error) {
	raw, ok := s.objects[key]
	if !ok {
		return nil, blob.ObjectMeta{}, blob.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(raw)), blob.ObjectMeta{Key: key}, nil
}

func TestIssue167WritablePathsRefresh_ResolveHandlesMissingTaskAndTransientErrors(t *testing.T) {
	t.Parallel()
	const (
		runID  = "run-audit-refresh-resolve"
		taskID = "task-w1"
	)

	t.Run("TASK_NOT_FOUND yields no checkpoint and no error", func(t *testing.T) {
		t.Parallel()
		client := &auditRefreshNibClient{getTask: func(context.Context, string, uint64) (*task.GetTaskResp, error) {
			return nil, &nibclient.APIError{StatusCode: 404, Code: "TASK_NOT_FOUND", Message: "missing"}
		}}
		a := newProbeRunActor(t, runID, newProbeStateManager(), RunOptions{NibBridge: NewNibTaskBridge(client, nil)})
		targets := []writablePathsRefreshTarget{{canon: "worker.w1", taskID: taskID, generation: 2}}
		resolved, err := a.resolveWritablePathsRefreshCheckpoints(context.Background(), targets)
		require.NoError(t, err)
		require.Len(t, resolved, 1)
		assert.False(t, resolved[0].hasCheckpoint)
	})

	t.Run("missing bridge client yields no checkpoint and no error", func(t *testing.T) {
		t.Parallel()
		a := newProbeRunActor(t, runID, newProbeStateManager(), RunOptions{NibBridge: NewNibTaskBridge(nil, nil)})
		targets := []writablePathsRefreshTarget{{canon: "worker.w1", taskID: taskID, generation: 2}}
		resolved, err := a.resolveWritablePathsRefreshCheckpoints(context.Background(), targets)
		require.NoError(t, err)
		require.Len(t, resolved, 1)
		assert.False(t, resolved[0].hasCheckpoint)
	})

	t.Run("transient lookup error propagates", func(t *testing.T) {
		t.Parallel()
		transient := errors.New("nib transport unavailable")
		client := &auditRefreshNibClient{getTask: func(context.Context, string, uint64) (*task.GetTaskResp, error) {
			return nil, transient
		}}
		a := newProbeRunActor(t, runID, newProbeStateManager(), RunOptions{NibBridge: NewNibTaskBridge(client, nil)})
		targets := []writablePathsRefreshTarget{{canon: "worker.w1", taskID: taskID, generation: 2}}
		_, err := a.resolveWritablePathsRefreshCheckpoints(context.Background(), targets)
		require.ErrorIs(t, err, transient)
	})

	t.Run("found false yields no checkpoint", func(t *testing.T) {
		t.Parallel()
		client := &auditRefreshNibClient{getTask: func(context.Context, string, uint64) (*task.GetTaskResp, error) {
			return &task.GetTaskResp{Found: false}, nil
		}}
		a := newProbeRunActor(t, runID, newProbeStateManager(), RunOptions{NibBridge: NewNibTaskBridge(client, nil)})
		targets := []writablePathsRefreshTarget{{canon: "worker.w1", taskID: taskID, generation: 2}}
		resolved, err := a.resolveWritablePathsRefreshCheckpoints(context.Background(), targets)
		require.NoError(t, err)
		require.Len(t, resolved, 1)
		assert.False(t, resolved[0].hasCheckpoint)
	})

	t.Run("valid checkpoint snapshot resolves ref", func(t *testing.T) {
		t.Parallel()
		record := checkpoint.CheckpointRecord{Seq: 7, Status: checkpoint.StatusComplete}
		raw, err := json.Marshal(record)
		require.NoError(t, err)
		store := &auditRefreshBlobStore{objects: map[string][]byte{"cp/7.json": raw}}
		client := &auditRefreshNibClient{getTask: func(context.Context, string, uint64) (*task.GetTaskResp, error) {
			return &task.GetTaskResp{
				Found:             true,
				CheckpointSeq:     7,
				CheckpointDigest:  "digest-7",
				CheckpointBlobKey: "cp/7.json",
			}, nil
		}}
		a := newProbeRunActor(t, runID, newProbeStateManager(), RunOptions{
			BlobStore: store,
			NibBridge: NewNibTaskBridge(client, nil),
		})
		targets := []writablePathsRefreshTarget{{canon: "worker.w1", taskID: taskID, generation: 2}}
		resolved, err := a.resolveWritablePathsRefreshCheckpoints(context.Background(), targets)
		require.NoError(t, err)
		require.Len(t, resolved, 1)
		require.True(t, resolved[0].hasCheckpoint)
		assert.Equal(t, uint64(7), resolved[0].checkpoint.Seq)
		assert.Equal(t, "digest-7", resolved[0].checkpoint.Digest)
		assert.Equal(t, "cp/7.json", resolved[0].checkpoint.BlobKey)
	})

	t.Run("nil bridge leaves targets untouched", func(t *testing.T) {
		t.Parallel()
		a := newProbeRunActor(t, runID, newProbeStateManager(), RunOptions{})
		targets := []writablePathsRefreshTarget{{canon: "worker.w1", taskID: taskID, generation: 2}}
		resolved, err := a.resolveWritablePathsRefreshCheckpoints(context.Background(), targets)
		require.NoError(t, err)
		require.Equal(t, targets, resolved)
	})
}

func TestIssue167WritablePathsRefresh_ApplyBumpsGenerationClearsTransientAndPreservesGrants(t *testing.T) {
	t.Parallel()
	const canon = "worker.w1"
	rec := &nodeStateRecord{
		Address:                    canon,
		CanonicalAddress:           canon,
		Status:                     StatusPaused,
		TaskID:                     "task-w1",
		Generation:                 2,
		NibPaused:                  true,
		CurrentEpoch:               4,
		WritablePathsRefreshNeeded: true,
		GrantedWritablePaths:       []string{"docs/"},
		GrantedWritablePathsEpoch:  4,
		ResumeGuidance:             "stale guidance",
		ResumeGuidanceID:           "guidance-1",
		ResumeResetQCRounds:        true,
		ResumeQCRoundBudget:        3,
		ResumeGeneration:           2,
		ResumeCheckpointSeq:        1,
		ResumeNextTimelineSeq:      9,
	}
	st := persistedRunState{RunID: "run-audit-apply", Status: RunStatusPaused, Nodes: map[string]*nodeStateRecord{canon: rec}}
	target := writablePathsRefreshTarget{
		canon:         canon,
		taskID:        "task-w1",
		generation:    2,
		checkpoint:    resumeCheckpointRef{Seq: 5, Digest: "digest-5", BlobKey: "cp/5.json", ConsumedQCRound: 2},
		hasCheckpoint: true,
	}

	applyWritablePathsRefreshTargetsLocked(&st, []writablePathsRefreshTarget{target})

	assert.Equal(t, uint64(3), rec.Generation)
	assert.Empty(t, rec.TaskID)
	assert.False(t, rec.WritablePathsRefreshNeeded)
	assert.False(t, rec.NibPaused)
	assert.Equal(t, []string{"docs/"}, rec.GrantedWritablePaths)
	assert.Equal(t, uint64(4), rec.GrantedWritablePathsEpoch)
	assert.Empty(t, rec.ResumeGuidance)
	assert.Empty(t, rec.ResumeGuidanceID)
	assert.False(t, rec.ResumeResetQCRounds)
	assert.Zero(t, rec.ResumeQCRoundBudget)
	assert.Zero(t, rec.ResumeNextTimelineSeq)
	assert.Equal(t, uint64(3), rec.ResumeGeneration)
	assert.Equal(t, uint64(5), rec.ResumeCheckpointSeq)
	assert.Equal(t, "digest-5", rec.ResumeCheckpointDigest)
	assert.Equal(t, "cp/5.json", rec.ResumeCheckpointBlobKey)
	assert.Equal(t, 2, rec.ResumeConsumedQCRound)
	assert.Equal(t, uint64(5), rec.InheritedCheckpointSeq)
	assert.Equal(t, "digest-5", rec.InheritedCheckpointDigest)
	assert.Equal(t, "cp/5.json", rec.InheritedCheckpointBlobKey)

	// Replaying the same target must be a no-op: the bumped generation no longer matches.
	applyWritablePathsRefreshTargetsLocked(&st, []writablePathsRefreshTarget{target})
	assert.Equal(t, uint64(3), rec.Generation)
	assert.Equal(t, uint64(5), rec.ResumeCheckpointSeq)
}

func TestIssue167WritablePathsRefresh_ApplySkipsStaleTargetsAndUnflaggedSiblings(t *testing.T) {
	t.Parallel()
	const (
		flagged   = "worker.flagged"
		sibling   = "worker.sibling"
		unflagged = "worker.unflagged"
	)
	flaggedRec := &nodeStateRecord{
		Status: StatusPaused, TaskID: "task-flagged", Generation: 2, WritablePathsRefreshNeeded: true,
	}
	siblingRec := &nodeStateRecord{
		Status: StatusPaused, TaskID: "task-sibling", Generation: 2, WritablePathsRefreshNeeded: true,
	}
	unflaggedRec := &nodeStateRecord{
		Status: StatusPaused, TaskID: "task-unflagged", Generation: 1, WritablePathsRefreshNeeded: false,
	}
	st := persistedRunState{
		RunID:  "run-audit-stale",
		Status: RunStatusPaused,
		Nodes: map[string]*nodeStateRecord{
			flagged:   flaggedRec,
			sibling:   siblingRec,
			unflagged: unflaggedRec,
		},
	}

	// A target whose generation/task ID no longer matches the current record must be skipped.
	staleTargets := []writablePathsRefreshTarget{
		{canon: flagged, taskID: "task-flagged", generation: 1},
		{canon: sibling, taskID: "task-other", generation: 2},
		{canon: unflagged, taskID: "task-unflagged", generation: 1},
	}
	applyWritablePathsRefreshTargetsLocked(&st, staleTargets)
	assert.Equal(t, uint64(2), flaggedRec.Generation)
	assert.True(t, flaggedRec.WritablePathsRefreshNeeded)
	assert.Equal(t, uint64(2), siblingRec.Generation)
	assert.True(t, siblingRec.WritablePathsRefreshNeeded)
	assert.Equal(t, uint64(1), unflaggedRec.Generation)
	assert.False(t, unflaggedRec.WritablePathsRefreshNeeded)

	// Only the matching flagged node is bumped; the unflagged sibling keeps its generation.
	validTargets := []writablePathsRefreshTarget{
		{canon: flagged, taskID: "task-flagged", generation: 2},
	}
	applyWritablePathsRefreshTargetsLocked(&st, validTargets)
	assert.Equal(t, uint64(3), flaggedRec.Generation)
	assert.False(t, flaggedRec.WritablePathsRefreshNeeded)
	assert.Equal(t, uint64(2), siblingRec.Generation)
	assert.True(t, siblingRec.WritablePathsRefreshNeeded)
	assert.Equal(t, uint64(1), unflaggedRec.Generation)
	assert.Equal(t, "task-unflagged", unflaggedRec.TaskID)
}

func TestIssue167WritablePathsRefresh_ApplyWithoutCheckpointClearsFlagAndGeneration(t *testing.T) {
	t.Parallel()
	const canon = "worker.no-cp"
	rec := &nodeStateRecord{
		Status:                     StatusPaused,
		TaskID:                     "task-no-cp",
		Generation:                 1,
		NibPaused:                  true,
		WritablePathsRefreshNeeded: true,
		ResumeGeneration:           1,
		ResumeCheckpointSeq:        4,
		ResumeCheckpointDigest:     "stale-digest",
		ResumeCheckpointBlobKey:    "stale-key",
		InheritedCheckpointSeq:     4,
		InheritedCheckpointDigest:  "stale-digest",
		InheritedCheckpointBlobKey: "stale-key",
	}
	st := persistedRunState{RunID: "run-audit-no-cp", Status: RunStatusPaused, Nodes: map[string]*nodeStateRecord{canon: rec}}
	applyWritablePathsRefreshTargetsLocked(&st, []writablePathsRefreshTarget{{canon: canon, taskID: "task-no-cp", generation: 1}})

	assert.Equal(t, uint64(2), rec.Generation)
	assert.False(t, rec.WritablePathsRefreshNeeded)
	assert.False(t, rec.NibPaused)
	assert.Zero(t, rec.ResumeGeneration)
	assert.Zero(t, rec.ResumeCheckpointSeq)
	assert.Empty(t, rec.ResumeCheckpointDigest)
	assert.Empty(t, rec.ResumeCheckpointBlobKey)
	// Inherited lineage is not cleared by transient reset; it stays at the last known value.
	assert.Equal(t, uint64(4), rec.InheritedCheckpointSeq)
}

// TestIssue167WritablePathsRefresh_MissingTaskUsesInheritedCheckpoint locks in QC-004: when nib
// reports the task as missing (authoritative 404 or Found=false), the refresh must still validate
// and reuse the inherited checkpoint persisted on RunActor state; a missing/corrupt blob must not
// dispatch any inherited reference.
func TestIssue167WritablePathsRefresh_MissingTaskUsesInheritedCheckpoint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	newStore := func(t *testing.T) (*blob.LocalStore, string, string) {
		t.Helper()
		store, err := blob.NewLocalStore(t.TempDir())
		require.NoError(t, err)
		record := checkpoint.CheckpointRecord{Seq: 7, Status: checkpoint.StatusComplete}
		raw, err := json.Marshal(record)
		require.NoError(t, err)
		meta, err := store.Put(ctx, "checkpoints/cp-7.json", bytes.NewReader(raw), "")
		require.NoError(t, err)
		return store, meta.SHA256, meta.Key
	}

	for _, tc := range []struct {
		name    string
		getTask func(context.Context, string, uint64) (*task.GetTaskResp, error)
	}{
		{
			name: "TASK_NOT_FOUND validates inherited checkpoint",
			getTask: func(context.Context, string, uint64) (*task.GetTaskResp, error) {
				return nil, &nibclient.APIError{StatusCode: 404, Code: "TASK_NOT_FOUND", Message: "missing"}
			},
		},
		{
			name: "Found false validates inherited checkpoint",
			getTask: func(context.Context, string, uint64) (*task.GetTaskResp, error) {
				return &task.GetTaskResp{Found: false}, nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, digest, key := newStore(t)
			client := &auditRefreshNibClient{getTask: tc.getTask}
			a := newProbeRunActor(t, "run-audit-inherited-"+tc.name, newProbeStateManager(), RunOptions{
				BlobStore: store,
				NibBridge: NewNibTaskBridge(client, nil),
			})
			targets := []writablePathsRefreshTarget{{
				canon:           "worker.w1",
				taskID:          "task-w1",
				generation:      2,
				inheritedSeq:    7,
				inheritedDigest: digest,
				inheritedKey:    key,
			}}
			resolved, err := a.resolveWritablePathsRefreshCheckpoints(ctx, targets)
			require.NoError(t, err)
			require.Len(t, resolved, 1)
			require.True(t, resolved[0].hasCheckpoint)
			assert.Equal(t, uint64(7), resolved[0].checkpoint.Seq)
			assert.Equal(t, digest, resolved[0].checkpoint.Digest)
			assert.Equal(t, key, resolved[0].checkpoint.BlobKey)
		})
	}

	t.Run("missing blob drops inherited reference", func(t *testing.T) {
		t.Parallel()
		store, err := blob.NewLocalStore(t.TempDir())
		require.NoError(t, err)
		client := &auditRefreshNibClient{getTask: func(context.Context, string, uint64) (*task.GetTaskResp, error) {
			return nil, &nibclient.APIError{StatusCode: 404, Code: "TASK_NOT_FOUND", Message: "missing"}
		}}
		a := newProbeRunActor(t, "run-audit-inherited-missing", newProbeStateManager(), RunOptions{
			BlobStore: store,
			NibBridge: NewNibTaskBridge(client, nil),
		})
		targets := []writablePathsRefreshTarget{{
			canon:           "worker.w1",
			taskID:          "task-w1",
			generation:      2,
			inheritedSeq:    7,
			inheritedDigest: "digest-missing",
			inheritedKey:    "checkpoints/missing.json",
		}}
		resolved, err := a.resolveWritablePathsRefreshCheckpoints(ctx, targets)
		require.NoError(t, err)
		require.Len(t, resolved, 1)
		assert.False(t, resolved[0].hasCheckpoint)
		assert.Zero(t, resolved[0].checkpoint.Seq)
		assert.Empty(t, resolved[0].checkpoint.BlobKey)

		st := persistedRunState{Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				Status: StatusPaused, TaskID: "task-w1", Generation: 2,
				NibPaused: true, WritablePathsRefreshNeeded: true,
			},
		}}
		applyWritablePathsRefreshTargetsLocked(&st, resolved)
		rec := st.Nodes["worker.w1"]
		assert.Zero(t, rec.ResumeCheckpointSeq)
		assert.Empty(t, rec.ResumeCheckpointBlobKey)
		assert.Zero(t, rec.InheritedCheckpointSeq)
		assert.Empty(t, rec.InheritedCheckpointBlobKey)
	})

	t.Run("corrupt blob drops inherited reference", func(t *testing.T) {
		t.Parallel()
		store, err := blob.NewLocalStore(t.TempDir())
		require.NoError(t, err)
		meta, err := store.Put(ctx, "checkpoints/corrupt-7.json", bytes.NewReader([]byte("{not-json")), "")
		require.NoError(t, err)
		client := &auditRefreshNibClient{getTask: func(context.Context, string, uint64) (*task.GetTaskResp, error) {
			return &task.GetTaskResp{Found: false}, nil
		}}
		a := newProbeRunActor(t, "run-audit-inherited-corrupt", newProbeStateManager(), RunOptions{
			BlobStore: store,
			NibBridge: NewNibTaskBridge(client, nil),
		})
		targets := []writablePathsRefreshTarget{{
			canon:           "worker.w1",
			taskID:          "task-w1",
			generation:      2,
			inheritedSeq:    7,
			inheritedDigest: meta.SHA256,
			inheritedKey:    meta.Key,
		}}
		resolved, err := a.resolveWritablePathsRefreshCheckpoints(ctx, targets)
		require.NoError(t, err)
		require.Len(t, resolved, 1)
		assert.False(t, resolved[0].hasCheckpoint)
		assert.Zero(t, resolved[0].checkpoint.Seq)
		assert.Empty(t, resolved[0].checkpoint.BlobKey)
	})
}
