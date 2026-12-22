package domain

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStateTx_RollbackRestoresDomainMutations(t *testing.T) {
	base := newInitializedWorker(t, "p1", 2, 2)
	settled := reserveAndCommit(t, &base, "p1", "l0", "t0", 1, 1)
	settle, _ := SettleActive(&base, SettleActiveReq{ProcessID: "p1", Key: settled})
	require.Equal(t, SettleCompleted, settle)
	key1 := reserveAndCommit(t, &base, "p1", "l1", "t1", 1, 2)
	key2 := reserveAndCommit(t, &base, "p1", "l2", "t2", 1, 3)
	control, _ := RequestPause(&base, controlReq("p1", "l2", "t2", 1, 3))
	require.Equal(t, ControlMatched, control)
	before := base.Clone()

	next := base
	next.BeginTx()
	settle, _ = SettleActive(&next, SettleActiveReq{ProcessID: "p1", Key: key1})
	require.Equal(t, SettleCompleted, settle)
	newKey := reserveAndCommit(t, &next, "p1", "l3", "t3", 1, 4)
	control, _ = RequestPause(&next, controlReq("p1", "l3", "t3", 1, 4))
	require.Equal(t, ControlMatched, control)
	checkpoint, _ := RecordPauseCheckpoint(&next, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: newKey, PauseEpoch: 1, Accepted: true,
	})
	require.Equal(t, CheckpointRecorded, checkpoint)
	settle, _ = SettleActive(&next, SettleActiveReq{ProcessID: "p1", Key: key2})
	require.NotEqual(t, SettleNotFound, settle)
	require.NotEqual(t, before, next.Clone())

	next.RollbackTx()
	require.Equal(t, before, base)
	require.False(t, next.tx.active)
	require.Empty(t, next.tx.undo)
	require.Same(t, next.tx, next.Completed.tx)
	require.Same(t, next.tx, next.PauseHandoffs.tx)
}

func TestStateTx_CommitClearsJournalAndPersists(t *testing.T) {
	st := newInitializedWorker(t, "p1", 2, 2)
	st.BeginTx()
	key := reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	outcome, _ := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key})
	require.Equal(t, SettleCompleted, outcome)
	st.CommitTx()
	require.False(t, st.tx.active)
	require.Empty(t, st.tx.undo)
	require.Same(t, st.tx, st.Completed.tx)
	require.Same(t, st.tx, st.PauseHandoffs.tx)
	committed := st.Clone()
	st.RollbackTx()
	require.Equal(t, committed, st)
	require.Len(t, st.Completed.Records, 1)
}

func TestPauseHandoffTx_RollbackRestoresUpdateEvictionAndRemoval(t *testing.T) {
	st := newInitializedWorker(t, "p1", 1, 2)
	base := st.Clone()
	keys := []PauseHandoffKey{
		{ProcessID: "p1", LeaseID: "l0", TaskID: "t0", Generation: 1, Attempt: 1},
		{ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 2},
		{ProcessID: "p1", LeaseID: "l2", TaskID: "t2", Generation: 1, Attempt: 3},
	}

	next := st
	next.BeginTx()
	recordPauseHandoff(&next.PauseHandoffs, keys[0], PauseHandoffResult{Accepted: false, HTTPStatus: 502, Reason: "a"})
	recordPauseHandoff(&next.PauseHandoffs, keys[1], PauseHandoffResult{Accepted: false, HTTPStatus: 502, Reason: "b"})
	recordPauseHandoff(&next.PauseHandoffs, keys[0], PauseHandoffResult{Accepted: true, HTTPStatus: 200})
	recordPauseHandoff(&next.PauseHandoffs, keys[2], PauseHandoffResult{Accepted: false, HTTPStatus: 503, Reason: "c"})
	removePauseHandoff(&next.PauseHandoffs, keys[1])
	require.NotEqual(t, base, next.Clone())

	next.RollbackTx()
	require.Equal(t, base, st)
	require.Equal(t, base, st.Clone())
}
