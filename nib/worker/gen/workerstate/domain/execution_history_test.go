package domain

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDomain_EpochExecutionHistoryFencesPostEvictionReplay(t *testing.T) {
	st := newInitializedWorker(t, "p1", 1, 1)

	key1 := reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	require.Equal(t, 1, st.ExecCount[key1])
	settleOutcome, _ := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key1})
	require.Equal(t, SettleCompleted, settleOutcome)

	key2 := reserveAndCommit(t, &st, "p1", "l2", "t2", 1, 2)
	require.Equal(t, 1, st.ExecCount[key2])
	settleOutcome, _ = SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key2})
	require.Equal(t, SettleCompleted, settleOutcome)
	require.Equal(t, []string{key2}, st.Completed.RetainedKeys())
	require.Equal(t, 1, st.ExecCount[key1])
	require.Equal(t, 1, st.ExecCount[key2])

	outcome, resp := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	require.Equal(t, ReserveDuplicate, outcome)
	require.True(t, resp.Duplicate)
	require.Equal(t, key1, resp.Key)
	require.Empty(t, st.Active)
	require.Equal(t, 1, st.ExecCount[key1])

	abortKey, reserveResp := func() (string, BeginReserveResp) {
		reserveOutcome, reserveResp := BeginReserve(&st, BeginReserveReq{
			ProcessID: "p1", LeaseID: "l3", TaskID: "t3", Generation: 1, Attempt: 3, ExecutorSupported: true,
		})
		require.Equal(t, ReserveAccepted, reserveOutcome)
		abortOutcome, abortResp := RequestAbort(&st, controlReq("p1", "l3", "t3", 1, 3))
		require.Equal(t, ControlMatched, abortOutcome)
		require.Equal(t, reserveResp.Key, abortResp.MatchedKey)
		commitOutcome, _ := CommitLaunch(&st, CommitLaunchReq{ProcessID: "p1", Key: reserveResp.Key})
		require.Equal(t, CommitAborted, commitOutcome)
		return reserveResp.Key, reserveResp
	}()
	require.Equal(t, []string{abortKey}, st.Completed.RetainedKeys())
	require.Equal(t, 1, st.ExecCount[key2])
	require.NotContains(t, st.ExecCount, abortKey)
	require.Equal(t, "lease:l3", reserveResp.Key)

	replayOutcome, replayResp := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "l2", TaskID: "t2", Generation: 1, Attempt: 2, ExecutorSupported: true,
	})
	require.Equal(t, ReserveDuplicate, replayOutcome)
	require.True(t, replayResp.Duplicate)
	require.Equal(t, key2, replayResp.Key)
	require.Empty(t, st.Active)
	require.Equal(t, 1, st.ExecCount[key2])

	rotOutcome, _ := SelfFenceRotate(&st, SelfFenceRotateReq{NewProcessID: "p2"})
	require.Equal(t, RotateApplied, rotOutcome)
	require.Empty(t, st.ExecCount)
	rotatedKey := reserveAndCommit(t, &st, "p2", "l1", "t1", 1, 1)
	require.Equal(t, key1, rotatedKey)
	require.Equal(t, 1, st.ExecCount[rotatedKey])
}

func TestDomain_SuppressedAndFencedSettlesClearExecutionHistory(t *testing.T) {
	st := newInitializedWorker(t, "p1", 1, 4)
	key := reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	require.Equal(t, 1, st.ExecCount[key])

	suppressed, resp := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key, SuppressCompletion: true})
	require.Equal(t, SettleSuppressed, suppressed)
	require.True(t, resp.Removed)
	require.NotContains(t, st.ExecCount, key)

	key = reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	require.Equal(t, 1, st.ExecCount[key])
	fenced, resp := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key, MarkFenced: true})
	require.Equal(t, SettleFenced, fenced)
	require.True(t, resp.Removed)
	require.NotContains(t, st.ExecCount, key)

	key = reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	require.Equal(t, 1, st.ExecCount[key])

	rotOutcome, _ := SelfFenceRotate(&st, SelfFenceRotateReq{NewProcessID: "p2"})
	require.Equal(t, RotateApplied, rotOutcome)
	rotatedKey := reserveAndCommit(t, &st, "p2", "l1", "t1", 1, 1)
	staleOutcome, staleResp := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: rotatedKey})
	require.Equal(t, SettleFenced, staleOutcome)
	require.False(t, staleResp.Removed)
	require.Equal(t, 1, st.ExecCount[rotatedKey])
	require.Equal(t, PhaseRunning, st.Active[rotatedKey].Phase)
}
