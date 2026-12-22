package domain

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func newInitializedWorker(t *testing.T, processID string, maxConcurrency, ledgerLimit int) State {
	t.Helper()
	var st State
	outcome, resp := Init(&st, InitReq{
		ProcessID:      processID,
		MaxConcurrency: maxConcurrency,
		LedgerLimit:    ledgerLimit,
	})
	require.Equal(t, InitApplied, outcome)
	require.Equal(t, processID, resp.ProcessID)
	require.EqualValues(t, 1, resp.ProcessEpoch)
	return st
}

func reserveAndCommit(t *testing.T, st *State, processID, leaseID, taskID string, gen, attempt uint64) string {
	t.Helper()
	reserveOutcome, reserveResp := BeginReserve(st, BeginReserveReq{
		ProcessID:         processID,
		LeaseID:           leaseID,
		TaskID:            taskID,
		Generation:        gen,
		Attempt:           attempt,
		ExecutorSupported: true,
	})
	require.Equal(t, ReserveAccepted, reserveOutcome)
	require.NotEmpty(t, reserveResp.Key)
	commitOutcome, commitResp := CommitLaunch(st, CommitLaunchReq{ProcessID: processID, Key: reserveResp.Key})
	require.Equal(t, CommitAccepted, commitOutcome)
	require.Equal(t, reserveResp.Key, commitResp.Key)
	return reserveResp.Key
}

func controlReq(processID, leaseID, taskID string, gen, attempt uint64) ControlReq {
	return ControlReq{
		ProcessID:  processID,
		LeaseID:    leaseID,
		TaskID:     taskID,
		Generation: gen,
		Attempt:    attempt,
	}
}

func TestDomain_ReserveCommitSettleHappyPath(t *testing.T) {
	st := newInitializedWorker(t, "p1", 2, 0)
	require.Equal(t, DefaultLedgerLimit, st.Completed.Limit)
	require.Equal(t, DefaultLedgerLimit, st.PauseHandoffs.Limit)
	key := reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	require.Equal(t, "lease:l1", key)
	require.Equal(t, PhaseRunning, st.Active[key].Phase)

	outcome, pingResp := CheckPing(&st, CheckPingReq{ProcessID: "p1"})
	require.Equal(t, ControlMatched, outcome)
	require.Equal(t, 1, pingResp.ActiveCount)

	settleOutcome, settleResp := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key})
	require.Equal(t, SettleCompleted, settleOutcome)
	require.True(t, settleResp.Removed)
	require.Nil(t, settleResp.Handoff)
	require.Empty(t, st.Active)

	_, pingResp = CheckPing(&st, CheckPingReq{ProcessID: "p1"})
	require.Zero(t, pingResp.ActiveCount)

	settleOutcome, settleResp = SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key})
	require.Equal(t, SettleNotFound, settleOutcome)
	require.False(t, settleResp.Removed)

	dupOutcome, dupResp := BeginReserve(&st, BeginReserveReq{
		ProcessID:         "p1",
		LeaseID:           "l1",
		TaskID:            "t1",
		Generation:        1,
		Attempt:           1,
		ExecutorSupported: true,
	})
	require.Equal(t, ReserveDuplicate, dupOutcome)
	require.True(t, dupResp.Duplicate)
}

func TestDomain_PauseCheckpointAndRetainedHandoffHappyPath(t *testing.T) {
	st := newInitializedWorker(t, "p1", 2, 8)
	key := reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	entry := st.Active[key]
	req := controlReq("p1", "l1", "t1", 1, 1)

	outcome, pauseResp := RequestPause(&st, req)
	require.Equal(t, ControlMatched, outcome)
	require.Equal(t, key, pauseResp.MatchedKey)
	require.Equal(t, PhaseRunning, pauseResp.Phase)
	require.EqualValues(t, 1, pauseResp.PauseEpoch)

	outcome, pauseResp = RequestPause(&st, req)
	require.Equal(t, ControlMatched, outcome)
	require.EqualValues(t, 1, pauseResp.PauseEpoch)

	cpOutcome, cpResp := RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
		ProcessID:  "p1",
		Key:        key,
		PauseEpoch: 1,
		Accepted:   true,
	})
	require.Equal(t, CheckpointRecorded, cpOutcome)
	require.True(t, cpResp.Recorded)

	lateOutcome, lateResp := RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
		ProcessID:  "p1",
		Key:        key,
		PauseEpoch: 1,
		Accepted:   false,
		ErrReason:  "late failure",
	})
	require.Equal(t, CheckpointIgnored, lateOutcome)
	require.False(t, lateResp.Recorded)

	settleOutcome, settleResp := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key})
	require.Equal(t, SettleCompleted, settleOutcome)
	require.True(t, settleResp.Removed)
	require.NotNil(t, settleResp.Handoff)
	require.True(t, settleResp.Handoff.Accepted)
	require.Equal(t, HTTPStatusOK, settleResp.Handoff.HTTPStatus)
	require.Empty(t, settleResp.Handoff.Reason)

	retained, ok := st.PauseHandoffs.Lookup(pauseKeyForEntry(entry))
	require.True(t, ok)
	require.True(t, retained.Accepted)
	require.Equal(t, HTTPStatusOK, retained.HTTPStatus)

	retOutcome, retResp := RequestPause(&st, req)
	require.Equal(t, ControlRetained, retOutcome)
	require.NotNil(t, retResp.Retained)
	require.True(t, retResp.Retained.Accepted)
	require.Equal(t, HTTPStatusOK, retResp.Retained.HTTPStatus)
	require.Equal(t, "p1", retResp.ProcessID)
}

func TestDomain_SelfFenceRotateIsolatesOldAndNewProcess(t *testing.T) {
	st := newInitializedWorker(t, "p1", 3, 8)
	completedKey := reserveAndCommit(t, &st, "p1", "l0", "t0", 1, 1)
	settleOutcome, _ := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: completedKey})
	require.Equal(t, SettleCompleted, settleOutcome)
	reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 2)
	reserveOutcome, reserveResp := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "l2", TaskID: "t2", Generation: 1, Attempt: 3, ExecutorSupported: true,
	})
	require.Equal(t, ReserveAccepted, reserveOutcome)
	require.Equal(t, "lease:l2", reserveResp.Key)
	require.Equal(t, PhaseRunning, st.Active["lease:l1"].Phase)
	require.Equal(t, PhaseReserving, st.Active["lease:l2"].Phase)
	require.Len(t, st.Completed.Records, 1)
	require.True(t, st.Completed.Matches("p1", "l0", AttemptIdentity{TaskID: "t0", Generation: 1, Attempt: 1}))

	outcome, resp := SelfFenceRotate(&st, SelfFenceRotateReq{NewProcessID: "p2"})
	require.Equal(t, RotateApplied, outcome)
	require.Equal(t, "p1", resp.OldProcessID)
	require.Equal(t, "p2", resp.NewProcessID)
	require.EqualValues(t, 2, resp.ProcessEpoch)
	require.Equal(t, []string{"lease:l1", "lease:l2"}, resp.FencedKeys)
	require.Empty(t, st.Active)
	require.Empty(t, st.Completed.Records)
	require.Empty(t, st.PauseHandoffs.snapshotEntries())
	require.Equal(t, "p2", st.ProcessID)

	pingOutcome, _ := CheckPing(&st, CheckPingReq{ProcessID: "p1"})
	require.Equal(t, ControlStaleProcess, pingOutcome)
	pingOutcome, pingResp := CheckPing(&st, CheckPingReq{ProcessID: "p2"})
	require.Equal(t, ControlMatched, pingOutcome)
	require.Zero(t, pingResp.ActiveCount)

	commitOutcome, _ := CommitLaunch(&st, CommitLaunchReq{ProcessID: "p1", Key: "lease:l1"})
	require.Equal(t, CommitFenced, commitOutcome)
	reserveOutcome, _ = BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 2, ExecutorSupported: true,
	})
	require.Equal(t, ReserveStaleProcess, reserveOutcome)

	// The new process immediately regains the configured full capacity and can
	// admit a lease/task identity that completed under the previous process.
	require.Equal(t, 3, st.MaxConcurrency)
	key0 := reserveAndCommit(t, &st, "p2", "l0", "t0", 1, 1)
	require.Equal(t, "lease:l0", key0)
	key1 := reserveAndCommit(t, &st, "p2", "l1", "t1", 1, 2)
	require.Equal(t, "lease:l1", key1)
	key2 := reserveAndCommit(t, &st, "p2", "l2", "t2", 1, 3)
	require.Equal(t, "lease:l2", key2)
	require.Len(t, st.Active, 3)

	dupOutcome, dupResp := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p2", LeaseID: "l0", TaskID: "t0", Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	require.Equal(t, ReserveDuplicate, dupOutcome)
	require.True(t, dupResp.Duplicate)

	nextOutcome, _ := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p2", LeaseID: "l3", TaskID: "t3", Generation: 1, Attempt: 4, ExecutorSupported: true,
	})
	require.Equal(t, ReserveCapacityFull, nextOutcome)
	require.Len(t, st.Active, 3)
}

func TestDomain_CommitLaunchClearsStalePauseHandoffForSameKey(t *testing.T) {
	st := newInitializedWorker(t, "p1", 2, 8)
	key := reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	req := controlReq("p1", "l1", "t1", 1, 1)
	outcome, _ := RequestPause(&st, req)
	require.Equal(t, ControlMatched, outcome)
	settleOutcome, settleResp := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key})
	require.Equal(t, SettleSuppressed, settleOutcome)
	require.NotNil(t, settleResp.Handoff)
	require.Equal(t, HTTPStatusBadGateway, settleResp.Handoff.HTTPStatus)
	require.Len(t, st.PauseHandoffs.snapshotEntries(), 1)

	outcome, retResp := RequestPause(&st, req)
	require.Equal(t, ControlRetained, outcome)
	require.NotNil(t, retResp.Retained)
	require.Equal(t, HTTPStatusBadGateway, retResp.Retained.HTTPStatus)

	reserveOutcome, reserveResp := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	require.Equal(t, ReserveAccepted, reserveOutcome)
	commitOutcome, commitResp := CommitLaunch(&st, CommitLaunchReq{ProcessID: "p1", Key: reserveResp.Key})
	require.Equal(t, CommitAccepted, commitOutcome)
	require.False(t, commitResp.AlreadyPaused)
	require.Zero(t, commitResp.PauseEpoch)
	require.Empty(t, st.PauseHandoffs.snapshotEntries())
	_, ok := st.PauseHandoffs.Lookup(pauseKeyForControl(req, "p1"))
	require.False(t, ok)
}

func TestDomain_BeginReserveErrors_StaleCapacityUnsupportedInvalid(t *testing.T) {
	cases := []struct {
		name        string
		prepopulate bool
		req         BeginReserveReq
		want        ReserveOutcome
	}{
		{
			name: "invalid empty task id",
			req: BeginReserveReq{
				ProcessID: "p1", LeaseID: "l1", TaskID: "  ", Generation: 1, Attempt: 1, ExecutorSupported: true,
			},
			want: ReserveInvalidInput,
		},
		{
			name: "stale wrong process id",
			req: BeginReserveReq{
				ProcessID: "p0", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
			},
			want: ReserveStaleProcess,
		},
		{
			name: "stale empty process id",
			req: BeginReserveReq{
				ProcessID: "", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
			},
			want: ReserveStaleProcess,
		},
		{
			name: "unsupported executor",
			req: BeginReserveReq{
				ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: false,
			},
			want: ReserveUnsupportedExecutor,
		},
		{
			name:        "capacity full",
			prepopulate: true,
			req: BeginReserveReq{
				ProcessID: "p1", LeaseID: "l2", TaskID: "t2", Generation: 1, Attempt: 2, ExecutorSupported: true,
			},
			want: ReserveCapacityFull,
		},
		{
			name:        "duplicate active lease id",
			prepopulate: true,
			req: BeginReserveReq{
				ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 2, ExecutorSupported: true,
			},
			want: ReserveDuplicate,
		},
		{
			name:        "duplicate active attempt identity",
			prepopulate: true,
			req: BeginReserveReq{
				ProcessID: "p1", LeaseID: "l2", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
			},
			want: ReserveDuplicate,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newInitializedWorker(t, "p1", 1, 4)
			if tc.prepopulate {
				outcome, resp := BeginReserve(&st, BeginReserveReq{
					ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
				})
				require.Equal(t, ReserveAccepted, outcome)
				require.Equal(t, "lease:l1", resp.Key)
				require.Equal(t, PhaseReserving, st.Active["lease:l1"].Phase)
			}
			before := st.Clone()
			outcome, resp := BeginReserve(&st, tc.req)
			require.Equal(t, tc.want, outcome)
			require.Equal(t, tc.want == ReserveDuplicate, resp.Duplicate)
			require.Equal(t, before.Active, st.Active)
			require.Equal(t, before.Completed.Records, st.Completed.Records)
			require.Equal(t, before.PauseHandoffs.snapshotEntries(), st.PauseHandoffs.snapshotEntries())
		})
	}
}

func TestDomain_RollbackReserveFreesSlotWithoutPoisoningCompleted(t *testing.T) {
	st := newInitializedWorker(t, "p1", 1, 4)
	outcome, resp := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	require.Equal(t, ReserveAccepted, outcome)
	require.Len(t, st.Active, 1)

	rbOutcome, rbResp := RollbackReserve(&st, RollbackReserveReq{ProcessID: "p1", Key: resp.Key})
	require.Equal(t, RollbackReleased, rbOutcome)
	require.True(t, rbResp.Released)
	require.Empty(t, st.Active)
	require.Empty(t, st.Completed.Records)

	rbOutcome, rbResp = RollbackReserve(&st, RollbackReserveReq{ProcessID: "p1", Key: resp.Key})
	require.Equal(t, RollbackIgnored, rbOutcome)
	require.False(t, rbResp.Released)
	rbOutcome, _ = RollbackReserve(&st, RollbackReserveReq{ProcessID: "p0", Key: resp.Key})
	require.Equal(t, RollbackIgnored, rbOutcome)

	key := reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	rbOutcome, _ = RollbackReserve(&st, RollbackReserveReq{ProcessID: "p1", Key: key})
	require.Equal(t, RollbackIgnored, rbOutcome)
	require.Equal(t, PhaseRunning, st.Active[key].Phase)
}

func TestDomain_PauseWithoutAcceptedCheckpointSuppressesCompletionAndRetainsFailure(t *testing.T) {
	t.Run("no checkpoint yields 502 default reason", func(t *testing.T) {
		st := newInitializedWorker(t, "p1", 2, 8)
		key := reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
		req := controlReq("p1", "l1", "t1", 1, 1)
		outcome, _ := RequestPause(&st, req)
		require.Equal(t, ControlMatched, outcome)

		settleOutcome, settleResp := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key})
		require.Equal(t, SettleSuppressed, settleOutcome)
		require.True(t, settleResp.Removed)
		require.NotNil(t, settleResp.Handoff)
		require.False(t, settleResp.Handoff.Accepted)
		require.Equal(t, HTTPStatusBadGateway, settleResp.Handoff.HTTPStatus)
		require.Equal(t, "pause checkpoint was not accepted by the task actor", settleResp.Handoff.Reason)
		require.False(t, st.Completed.Matches("p1", "l1", AttemptIdentity{TaskID: "t1", Generation: 1, Attempt: 1}))

		retOutcome, retResp := RequestPause(&st, req)
		require.Equal(t, ControlRetained, retOutcome)
		require.NotNil(t, retResp.Retained)
		require.Equal(t, HTTPStatusBadGateway, retResp.Retained.HTTPStatus)
		require.Equal(t, "pause checkpoint was not accepted by the task actor", retResp.Retained.Reason)
	})

	t.Run("timed out checkpoint yields 504", func(t *testing.T) {
		st := newInitializedWorker(t, "p1", 2, 8)
		key := reserveAndCommit(t, &st, "p1", "l1", "t2", 1, 2)
		outcome, _ := RequestPause(&st, controlReq("p1", "l1", "t2", 1, 2))
		require.Equal(t, ControlMatched, outcome)
		cpOutcome, cpResp := RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
			ProcessID: "p1", Key: key, PauseEpoch: 1, Accepted: false, TimedOut: true,
		})
		require.Equal(t, CheckpointRecorded, cpOutcome)
		require.True(t, cpResp.Recorded)

		settleOutcome, settleResp := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key})
		require.Equal(t, SettleSuppressed, settleOutcome)
		require.NotNil(t, settleResp.Handoff)
		require.Equal(t, HTTPStatusTimeout, settleResp.Handoff.HTTPStatus)
		require.False(t, settleResp.Handoff.Accepted)
		require.False(t, st.Completed.Matches("p1", "l1", AttemptIdentity{TaskID: "t2", Generation: 1, Attempt: 2}))
	})
}

func TestDomain_RepeatedInitIsOneShotAfterCommit(t *testing.T) {
	st := newInitializedWorker(t, "p1", 2, 8)
	key := reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	before := st.Clone()

	outcome, resp := Init(&st, InitReq{ProcessID: "p2", MaxConcurrency: 5, LedgerLimit: 1})
	require.Equal(t, InitRejected, outcome)
	require.Equal(t, InitRejected, resp.Outcome)
	require.Equal(t, "p1", resp.ProcessID)
	require.Equal(t, 2, resp.MaxConcurrency)
	require.EqualValues(t, 1, resp.ProcessEpoch)
	require.Equal(t, before, st)

	reserveOutcome, reserveResp := BeginReserve(&st, BeginReserveReq{
		ProcessID:         "p1",
		LeaseID:           "l1",
		TaskID:            "t1",
		Generation:        1,
		Attempt:           1,
		ExecutorSupported: true,
	})
	require.Equal(t, ReserveDuplicate, reserveOutcome)
	require.Equal(t, key, reserveResp.Key)
}

func TestDomain_InitAndRotateNormalizeSurroundingWhitespace(t *testing.T) {
	var st State
	initOutcome, initResp := Init(&st, InitReq{ProcessID: " p1 ", MaxConcurrency: 2})
	require.Equal(t, InitApplied, initOutcome)
	require.Equal(t, "p1", initResp.ProcessID)
	require.Equal(t, "p1", st.ProcessID)

	key := reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	require.Equal(t, 1, st.ExecCount[key])

	rotOutcome, rotResp := SelfFenceRotate(&st, SelfFenceRotateReq{NewProcessID: " p2 "})
	require.Equal(t, RotateApplied, rotOutcome)
	require.Equal(t, "p1", rotResp.OldProcessID)
	require.Equal(t, "p2", rotResp.NewProcessID)
	require.Equal(t, "p2", st.ProcessID)
	require.Empty(t, st.Active)
	require.Empty(t, st.ExecCount)

	before := st.Clone()
	rotOutcome, rotResp = SelfFenceRotate(&st, SelfFenceRotateReq{NewProcessID: " p2 "})
	require.Equal(t, RotateRejected, rotOutcome)
	require.Equal(t, "p2", rotResp.NewProcessID)
	require.Equal(t, before, st)
}

func TestDomain_InitAndRotateRejectEmptyOrSameProcessID(t *testing.T) {
	var st State
	outcome, resp := Init(&st, InitReq{ProcessID: "  ", MaxConcurrency: 2})
	require.Equal(t, InitRejected, outcome)
	require.Equal(t, InitRejected, resp.Outcome)
	require.Empty(t, st.ProcessID)
	require.Zero(t, st.ProcessEpoch)

	outcome, _ = Init(&st, InitReq{ProcessID: "p1", MaxConcurrency: 0})
	require.Equal(t, InitRejected, outcome)
	require.Empty(t, st.ProcessID)

	st = newInitializedWorker(t, "p1", 2, 8)
	reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	before := st.Clone()

	for _, badID := range []string{"", "   ", "p1", " p1 "} {
		rotOutcome, _ := SelfFenceRotate(&st, SelfFenceRotateReq{NewProcessID: badID})
		require.Equal(t, RotateRejected, rotOutcome)
		require.Equal(t, before.ProcessID, st.ProcessID)
		require.Equal(t, before.ProcessEpoch, st.ProcessEpoch)
		require.Len(t, st.Active, 1)
	}

	rotOutcome, rotResp := SelfFenceRotate(&st, SelfFenceRotateReq{NewProcessID: "p2"})
	require.Equal(t, RotateApplied, rotOutcome)
	require.Equal(t, "p2", rotResp.NewProcessID)
	require.EqualValues(t, 2, rotResp.ProcessEpoch)
}

func TestDomain_ConcurrentDuplicateDuringReservingPhase(t *testing.T) {
	st := newInitializedWorker(t, "p1", 2, 8)
	outcome, resp := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	require.Equal(t, ReserveAccepted, outcome)
	require.Equal(t, PhaseReserving, st.Active[resp.Key].Phase)

	outcome, dupResp := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t9", Generation: 9, Attempt: 9, ExecutorSupported: true,
	})
	require.Equal(t, ReserveDuplicate, outcome)
	require.True(t, dupResp.Duplicate)
	require.Equal(t, "lease:l1", dupResp.Key)

	outcome, dupResp = BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	require.Equal(t, ReserveDuplicate, outcome)
	require.True(t, dupResp.Duplicate)
	require.Equal(t, "attempt:t1|g1|a1", dupResp.Key)
	require.Len(t, st.Active, 1)

	commitOutcome, _ := CommitLaunch(&st, CommitLaunchReq{ProcessID: "p1", Key: resp.Key})
	require.Equal(t, CommitAccepted, commitOutcome)
}

func TestDomain_SelfFenceDuringReservingBlocksCommitAndRollback(t *testing.T) {
	st := newInitializedWorker(t, "p1", 2, 8)
	outcome, reserveResp := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	require.Equal(t, ReserveAccepted, outcome)
	key := reserveResp.Key

	rotOutcome, rotResp := SelfFenceRotate(&st, SelfFenceRotateReq{NewProcessID: "p2"})
	require.Equal(t, RotateApplied, rotOutcome)
	require.Equal(t, []string{key}, rotResp.FencedKeys)

	outcome, resp := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p2", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	require.Equal(t, ReserveAccepted, outcome)
	require.Equal(t, key, resp.Key)

	commitOutcome, _ := CommitLaunch(&st, CommitLaunchReq{ProcessID: "p1", Key: key})
	require.Equal(t, CommitFenced, commitOutcome)
	require.Equal(t, PhaseReserving, st.Active[key].Phase)
	require.Equal(t, "p2", st.Active[key].ProcessID)

	rbOutcome, _ := RollbackReserve(&st, RollbackReserveReq{ProcessID: "p1", Key: key})
	require.Equal(t, RollbackIgnored, rbOutcome)
	require.Len(t, st.Active, 1)

	commitOutcome, _ = CommitLaunch(&st, CommitLaunchReq{ProcessID: "p2", Key: key})
	require.Equal(t, CommitAccepted, commitOutcome)
}

func TestDomain_AbortDuringReservingRecordsCompletedAndRetains409ForPaused(t *testing.T) {
	t.Run("abort without pause records completed only", func(t *testing.T) {
		st := newInitializedWorker(t, "p1", 2, 8)
		outcome, reserveResp := BeginReserve(&st, BeginReserveReq{
			ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
		})
		require.Equal(t, ReserveAccepted, outcome)
		key := reserveResp.Key

		ctrlOutcome, ctrlResp := RequestAbort(&st, controlReq("p1", "l1", "t1", 1, 1))
		require.Equal(t, ControlMatched, ctrlOutcome)
		require.Equal(t, key, ctrlResp.MatchedKey)
		require.Equal(t, PhaseReserving, ctrlResp.Phase)

		commitOutcome, _ := CommitLaunch(&st, CommitLaunchReq{ProcessID: "p1", Key: key})
		require.Equal(t, CommitAborted, commitOutcome)
		require.Empty(t, st.Active)
		require.True(t, st.Completed.Matches("p1", "l1", AttemptIdentity{TaskID: "t1", Generation: 1, Attempt: 1}))
		require.Empty(t, st.PauseHandoffs.snapshotEntries())
	})

	t.Run("paused abort retains 409 handoff", func(t *testing.T) {
		st := newInitializedWorker(t, "p1", 2, 8)
		outcome, reserveResp := BeginReserve(&st, BeginReserveReq{
			ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
		})
		require.Equal(t, ReserveAccepted, outcome)
		key := reserveResp.Key
		req := controlReq("p1", "l1", "t1", 1, 1)

		pauseOutcome, pauseResp := RequestPause(&st, req)
		require.Equal(t, ControlMatched, pauseOutcome)
		require.Equal(t, PhaseReserving, pauseResp.Phase)
		require.EqualValues(t, 1, pauseResp.PauseEpoch)

		abortOutcome, _ := RequestAbort(&st, req)
		require.Equal(t, ControlMatched, abortOutcome)

		commitOutcome, _ := CommitLaunch(&st, CommitLaunchReq{ProcessID: "p1", Key: key})
		require.Equal(t, CommitAborted, commitOutcome)
		require.True(t, st.Completed.Matches("p1", "l1", AttemptIdentity{TaskID: "t1", Generation: 1, Attempt: 1}))

		res, ok := st.PauseHandoffs.Lookup(PauseHandoffKey{
			ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1,
		})
		require.True(t, ok)
		require.False(t, res.Accepted)
		require.Equal(t, HTTPStatusConflict, res.HTTPStatus)
		require.Equal(t, "pause checkpoint handoff was interrupted by abort", res.Reason)

		retOutcome, retResp := RequestPause(&st, req)
		require.Equal(t, ControlRetained, retOutcome)
		require.NotNil(t, retResp.Retained)
		require.Equal(t, HTTPStatusConflict, retResp.Retained.HTTPStatus)
		require.Equal(t, "pause checkpoint handoff was interrupted by abort", retResp.Retained.Reason)
	})
}

func TestDomain_PauseDuringReservingPrioritizedOverStaleHandoffAndSurvivesCommit(t *testing.T) {
	st := newInitializedWorker(t, "p1", 2, 8)
	key := reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	req := controlReq("p1", "l1", "t1", 1, 1)
	outcome, _ := RequestPause(&st, req)
	require.Equal(t, ControlMatched, outcome)
	settleOutcome, _ := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key})
	require.Equal(t, SettleSuppressed, settleOutcome)
	require.Len(t, st.PauseHandoffs.snapshotEntries(), 1)

	reserveOutcome, reserveResp := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	require.Equal(t, ReserveAccepted, reserveOutcome)
	require.Equal(t, PhaseReserving, st.Active[reserveResp.Key].Phase)

	pauseOutcome, pauseResp := RequestPause(&st, req)
	require.Equal(t, ControlMatched, pauseOutcome)
	require.Equal(t, key, pauseResp.MatchedKey)
	require.Equal(t, PhaseReserving, pauseResp.Phase)
	require.EqualValues(t, 1, pauseResp.PauseEpoch)

	commitOutcome, commitResp := CommitLaunch(&st, CommitLaunchReq{ProcessID: "p1", Key: key})
	require.Equal(t, CommitAccepted, commitOutcome)
	require.True(t, commitResp.AlreadyPaused)
	require.EqualValues(t, 1, commitResp.PauseEpoch)
	require.Empty(t, st.PauseHandoffs.snapshotEntries())

	cpOutcome, _ := RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: key, PauseEpoch: 1, Accepted: true,
	})
	require.Equal(t, CheckpointRecorded, cpOutcome)
	settleOutcome, settleResp := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key})
	require.Equal(t, SettleCompleted, settleOutcome)
	require.NotNil(t, settleResp.Handoff)
	require.True(t, settleResp.Handoff.Accepted)
}

func TestDomain_LateP1SettleCannotDeleteP2SameActiveKey(t *testing.T) {
	st := newInitializedWorker(t, "p1", 2, 8)
	reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	rotOutcome, _ := SelfFenceRotate(&st, SelfFenceRotateReq{NewProcessID: "p2"})
	require.Equal(t, RotateApplied, rotOutcome)
	key := reserveAndCommit(t, &st, "p2", "l1", "t1", 1, 1)

	settleOutcome, settleResp := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key})
	require.Equal(t, SettleFenced, settleOutcome)
	require.False(t, settleResp.Removed)
	require.Len(t, st.Active, 1)
	require.Equal(t, PhaseRunning, st.Active[key].Phase)
	require.Equal(t, "p2", st.Active[key].ProcessID)
	require.Empty(t, st.Completed.Records)

	settleOutcome, settleResp = SettleActive(&st, SettleActiveReq{ProcessID: "p2", Key: key})
	require.Equal(t, SettleCompleted, settleOutcome)
	require.True(t, settleResp.Removed)
	require.Empty(t, st.Active)
	require.True(t, st.Completed.Matches("p2", "l1", AttemptIdentity{TaskID: "t1", Generation: 1, Attempt: 1}))
}

func TestDomain_CompletedLedgerRetainedKeysOrderAndWrap(t *testing.T) {
	var zero CompletedLedger
	require.Nil(t, zero.RetainedKeys())

	ledger := newCompletedLedger(2)
	for i := 1; i <= 2; i++ {
		recordCompleted(&ledger, "p1", fmt.Sprintf("l%d", i), AttemptIdentity{
			TaskID: "t1", Generation: 1, Attempt: uint64(i),
		})
	}
	require.Equal(t, []string{"lease:l1", "lease:l2"}, ledger.RetainedKeys())
	recordCompleted(&ledger, "p1", "l1", AttemptIdentity{TaskID: "t1", Generation: 1, Attempt: 1})
	require.Equal(t, []string{"lease:l1", "lease:l2"}, ledger.RetainedKeys())
	recordCompleted(&ledger, "p1", "l3", AttemptIdentity{TaskID: "t1", Generation: 1, Attempt: 3})
	require.Equal(t, []string{"lease:l2", "lease:l3"}, ledger.RetainedKeys())
	recordCompleted(&ledger, "p1", "l4", AttemptIdentity{TaskID: "t1", Generation: 1, Attempt: 4})
	require.Equal(t, []string{"lease:l3", "lease:l4"}, ledger.RetainedKeys())

	attemptOnly := newCompletedLedger(3)
	attempt := AttemptIdentity{TaskID: "t9", Generation: 2, Attempt: 3}
	recordCompleted(&attemptOnly, "p1", "", attempt)
	require.Equal(t, []string{"attempt:t9|g2|a3"}, attemptOnly.RetainedKeys())
	require.True(t, attemptOnly.Matches("p1", "", attempt))
}

func TestDomain_CompletedLedgerRingBufferEvictionAndPauseLedgerStrictFIFOAfterRemove(t *testing.T) {
	t.Run("completed ring buffer evicts oldest slot", func(t *testing.T) {
		st := newInitializedWorker(t, "p1", 10, 2)
		for i := 1; i <= 5; i++ {
			lease := fmt.Sprintf("l%d", i)
			outcome, resp := BeginReserve(&st, BeginReserveReq{
				ProcessID: "p1", LeaseID: lease, TaskID: "t1", Generation: 1, Attempt: uint64(i), ExecutorSupported: true,
			})
			require.Equal(t, ReserveAccepted, outcome)
			commitOutcome, _ := CommitLaunch(&st, CommitLaunchReq{ProcessID: "p1", Key: resp.Key})
			require.Equal(t, CommitAccepted, commitOutcome)
			settleOutcome, _ := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: resp.Key})
			require.Equal(t, SettleCompleted, settleOutcome)
		}
		require.Len(t, st.Completed.Records, 2)
		require.Equal(t, 2, st.Completed.Limit)
		require.Equal(t, 1, st.Completed.Next)
		for i := 1; i <= 3; i++ {
			requireCompletedEvicted(t, &st, fmt.Sprintf("l%d", i), AttemptIdentity{
				TaskID: "t1", Generation: 1, Attempt: uint64(i),
			})
		}
		for i := 4; i <= 5; i++ {
			requireCompletedIndexed(t, &st, fmt.Sprintf("l%d", i), AttemptIdentity{
				TaskID: "t1", Generation: 1, Attempt: uint64(i),
			})
		}

		key6 := reserveAndCommit(t, &st, "p1", "l6", "t1", 1, 6)
		settleOutcome, _ := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key6})
		require.Equal(t, SettleCompleted, settleOutcome)
		require.Len(t, st.Completed.Records, 2)
		require.Equal(t, 0, st.Completed.Next)
		requireCompletedIndexed(t, &st, "l6", AttemptIdentity{TaskID: "t1", Generation: 1, Attempt: 6})
		requireCompletedIndexed(t, &st, "l5", AttemptIdentity{TaskID: "t1", Generation: 1, Attempt: 5})
		requireCompletedEvicted(t, &st, "l4", AttemptIdentity{TaskID: "t1", Generation: 1, Attempt: 4})

		dupOutcome, _ := BeginReserve(&st, BeginReserveReq{
			ProcessID: "p1", LeaseID: "l5", TaskID: "t1", Generation: 1, Attempt: 5, ExecutorSupported: true,
		})
		require.Equal(t, ReserveDuplicate, dupOutcome)
		evictedReplay, evictedReplayResp := BeginReserve(&st, BeginReserveReq{
			ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
		})
		require.Equal(t, ReserveDuplicate, evictedReplay)
		require.True(t, evictedReplayResp.Duplicate)
		require.Equal(t, "lease:l1", evictedReplayResp.Key)
	})

	t.Run("pause ledger keeps strict FIFO after remove", func(t *testing.T) {
		var l PauseHandoffLedger
		l.Limit = 3
		keys := make([]PauseHandoffKey, 7)
		for i := 1; i <= 6; i++ {
			keys[i] = PauseHandoffKey{
				ProcessID: "p1", LeaseID: fmt.Sprintf("l%d", i), TaskID: "t1", Generation: 1, Attempt: uint64(i),
			}
		}
		for i := 1; i <= 4; i++ {
			recordPauseHandoff(&l, keys[i], PauseHandoffResult{Accepted: false, HTTPStatus: 502, Reason: fmt.Sprintf("r%d", i)})
		}
		require.Equal(t, []PauseHandoffKey{keys[2], keys[3], keys[4]}, entryKeys(l.snapshotEntries()))
		_, ok := l.Lookup(keys[1])
		require.False(t, ok)

		removePauseHandoff(&l, keys[3])
		require.Equal(t, []PauseHandoffKey{keys[2], keys[4]}, entryKeys(l.snapshotEntries()))
		_, ok = l.Lookup(keys[3])
		require.False(t, ok)
		res, ok := l.Lookup(keys[2])
		require.True(t, ok)
		require.Equal(t, "r2", res.Reason)
		res, ok = l.Lookup(keys[4])
		require.True(t, ok)
		require.Equal(t, "r4", res.Reason)

		recordPauseHandoff(&l, keys[5], PauseHandoffResult{Accepted: false, HTTPStatus: 502, Reason: "r5"})
		recordPauseHandoff(&l, keys[6], PauseHandoffResult{Accepted: false, HTTPStatus: 502, Reason: "r6"})
		require.Equal(t, []PauseHandoffKey{keys[4], keys[5], keys[6]}, entryKeys(l.snapshotEntries()))
		_, ok = l.Lookup(keys[2])
		require.False(t, ok)

		recordPauseHandoff(&l, keys[5], PauseHandoffResult{Accepted: true, HTTPStatus: 200})
		require.Equal(t, []PauseHandoffKey{keys[4], keys[5], keys[6]}, entryKeys(l.snapshotEntries()))
		res, ok = l.Lookup(keys[5])
		require.True(t, ok)
		require.True(t, res.Accepted)
	})
}

func requireCompletedIndexed(t *testing.T, st *State, lease string, attempt AttemptIdentity) {
	t.Helper()
	require.True(t, st.Completed.Matches(st.ProcessID, lease, AttemptIdentity{TaskID: "other", Generation: 99, Attempt: 99}))
	require.True(t, st.Completed.Matches(st.ProcessID, "", attempt))
	leaseSlot, ok := st.Completed.byLease[lease]
	require.True(t, ok)
	require.Equal(t, lease, st.Completed.Records[leaseSlot].LeaseID)
	attemptSlot, ok := st.Completed.byAttempt[attempt]
	require.True(t, ok)
	require.Equal(t, attempt, st.Completed.Records[attemptSlot].Attempt)
	require.Equal(t, leaseSlot, attemptSlot)
}

func requireCompletedEvicted(t *testing.T, st *State, lease string, attempt AttemptIdentity) {
	t.Helper()
	require.False(t, st.Completed.Matches(st.ProcessID, lease, AttemptIdentity{TaskID: "other", Generation: 99, Attempt: 99}))
	require.False(t, st.Completed.Matches(st.ProcessID, "", attempt))
	_, ok := st.Completed.byLease[lease]
	require.False(t, ok)
	_, ok = st.Completed.byAttempt[attempt]
	require.False(t, ok)
}

func entryKeys(entries []PauseHandoffEntry) []PauseHandoffKey {
	out := make([]PauseHandoffKey, len(entries))
	for i, entry := range entries {
		out[i] = entry.Key
	}
	return out
}

func TestDomain_MatchControlActiveConjunctiveAndDeterministic(t *testing.T) {
	st := newInitializedWorker(t, "p1", 4, 8)
	reserveAndCommit(t, &st, "p1", "l2", "t1", 1, 2)
	reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)

	outcome, _ := RequestAbort(&st, controlReq("p1", "l1", "wrong", 1, 1))
	require.Equal(t, ControlNotFound, outcome)
	outcome, _ = RequestAbort(&st, controlReq("p1", "l1", "t1", 999, 1))
	require.Equal(t, ControlNotFound, outcome)
	outcome, _ = RequestAbort(&st, controlReq("p1", "l1", "t1", 1, 2))
	require.Equal(t, ControlNotFound, outcome)

	outcome, resp := RequestAbort(&st, controlReq("p1", "l2", "t1", 1, 2))
	require.Equal(t, ControlMatched, outcome)
	require.Equal(t, "lease:l2", resp.MatchedKey)

	detState := newInitializedWorker(t, "p1", 4, 8)
	reserveAndCommit(t, &detState, "p1", "l2", "t1", 1, 2)
	reserveAndCommit(t, &detState, "p1", "l1", "t1", 1, 1)
	for i := 0; i < 100; i++ {
		outcome, resp := RequestPause(&detState, controlReq("p1", "", "t1", 1, 0))
		require.Equal(t, ControlMatched, outcome)
		require.Equal(t, "lease:l1", resp.MatchedKey)
	}
	outcome, resp = RequestPause(&detState, controlReq("p1", "", "t1", 1, 2))
	require.Equal(t, ControlMatched, outcome)
	require.Equal(t, "lease:l2", resp.MatchedKey)

	var ledger PauseHandoffLedger
	ledger.Limit = 4
	base := PauseHandoffKey{ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1}
	newer := base
	newer.Attempt = 2
	recordPauseHandoff(&ledger, base, PauseHandoffResult{Accepted: false, HTTPStatus: HTTPStatusTimeout, Reason: "old"})
	recordPauseHandoff(&ledger, newer, PauseHandoffResult{Accepted: false, HTTPStatus: HTTPStatusConflict, Reason: "new"})
	for i := 0; i < 100; i++ {
		lookup, ok := ledger.Lookup(PauseHandoffKey{ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1})
		require.True(t, ok)
		require.Equal(t, "new", lookup.Reason)
		require.Equal(t, HTTPStatusConflict, lookup.HTTPStatus)
	}
}

func TestDomain_EmptyLeaseIDConcurrentAttemptsNeverCollideInActiveMap(t *testing.T) {
	st := newInitializedWorker(t, "p1", 4, 8)
	outcome, resp1 := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	require.Equal(t, ReserveAccepted, outcome)
	outcome, resp2 := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "", TaskID: "t1", Generation: 1, Attempt: 2, ExecutorSupported: true,
	})
	require.Equal(t, ReserveAccepted, outcome)
	require.Equal(t, "attempt:t1|g1|a1", resp1.Key)
	require.Equal(t, "attempt:t1|g1|a2", resp2.Key)
	require.Len(t, st.Active, 2)

	for _, key := range []string{resp1.Key, resp2.Key} {
		commitOutcome, _ := CommitLaunch(&st, CommitLaunchReq{ProcessID: "p1", Key: key})
		require.Equal(t, CommitAccepted, commitOutcome)
	}

	dupOutcome, dupResp := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	require.Equal(t, ReserveDuplicate, dupOutcome)
	require.True(t, dupResp.Duplicate)
	require.Equal(t, "attempt:t1|g1|a1", dupResp.Key)

	pauseOutcome, pauseResp := RequestPause(&st, controlReq("p1", "", "t1", 1, 1))
	require.Equal(t, ControlMatched, pauseOutcome)
	require.Equal(t, resp1.Key, pauseResp.MatchedKey)
	cpOutcome, _ := RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: resp1.Key, PauseEpoch: 1, Accepted: true,
	})
	require.Equal(t, CheckpointRecorded, cpOutcome)
	settleOutcome, _ := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: resp1.Key})
	require.Equal(t, SettleCompleted, settleOutcome)
	require.Len(t, st.Active, 1)
	require.Contains(t, st.Active, resp2.Key)
	require.Equal(t, PhaseRunning, st.Active[resp2.Key].Phase)

	settleOutcome, _ = SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: resp2.Key})
	require.Equal(t, SettleCompleted, settleOutcome)
	require.True(t, st.Completed.Matches("p1", "", AttemptIdentity{TaskID: "t1", Generation: 1, Attempt: 1}))
	require.True(t, st.Completed.Matches("p1", "", AttemptIdentity{TaskID: "t1", Generation: 1, Attempt: 2}))
}

func TestDomain_RecordPauseCheckpointRejectsStaleEpochAndAborted(t *testing.T) {
	st := newInitializedWorker(t, "p1", 2, 8)
	key := reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)

	outcome, resp := RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: key, PauseEpoch: 1, Accepted: true,
	})
	require.Equal(t, CheckpointIgnored, outcome)
	require.False(t, resp.Recorded)

	pauseOutcome, _ := RequestPause(&st, controlReq("p1", "l1", "t1", 1, 1))
	require.Equal(t, ControlMatched, pauseOutcome)

	for _, epoch := range []uint64{0, 2} {
		outcome, _ = RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
			ProcessID: "p1", Key: key, PauseEpoch: epoch, Accepted: true,
		})
		require.Equal(t, CheckpointIgnored, outcome)
	}
	outcome, _ = RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
		ProcessID: "p0", Key: key, PauseEpoch: 1, Accepted: true,
	})
	require.Equal(t, CheckpointIgnored, outcome)

	outcome, resp = RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: key, PauseEpoch: 1, Accepted: true,
	})
	require.Equal(t, CheckpointRecorded, outcome)
	require.True(t, resp.Recorded)
	require.True(t, st.Active[key].PauseAccepted)

	outcome, _ = RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: key, PauseEpoch: 1, Accepted: false, ErrReason: "late failure",
	})
	require.Equal(t, CheckpointIgnored, outcome)
	require.True(t, st.Active[key].PauseAccepted)
	require.Empty(t, st.Active[key].PauseErrReason)

	key2 := reserveAndCommit(t, &st, "p1", "l2", "t2", 1, 2)
	pauseOutcome, _ = RequestPause(&st, controlReq("p1", "l2", "t2", 1, 2))
	require.Equal(t, ControlMatched, pauseOutcome)
	abortOutcome, _ := RequestAbort(&st, controlReq("p1", "l2", "t2", 1, 2))
	require.Equal(t, ControlMatched, abortOutcome)
	outcome, _ = RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: key2, PauseEpoch: 1, Accepted: true,
	})
	require.Equal(t, CheckpointIgnored, outcome)
	require.False(t, st.Active[key2].PauseAccepted)
}

func TestDomain_StateCloneDeepCopyAndJSONMarshalWithTLACompat(t *testing.T) {
	st := newInitializedWorker(t, "p1", 3, 8)
	firstKey := reserveAndCommit(t, &st, "p1", "l0", "t0", 1, 1)
	settleOutcome, _ := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: firstKey})
	require.Equal(t, SettleCompleted, settleOutcome)

	activeKey := reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 2)
	pauseKey := reserveAndCommit(t, &st, "p1", "l2", "t2", 1, 3)
	pauseOutcome, _ := RequestPause(&st, controlReq("p1", "l2", "t2", 1, 3))
	require.Equal(t, ControlMatched, pauseOutcome)
	cpOutcome, _ := RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: pauseKey, PauseEpoch: 1, Accepted: false, ErrReason: "bad", TimedOut: true,
	})
	require.Equal(t, CheckpointRecorded, cpOutcome)
	settleOutcome, _ = SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: pauseKey})
	require.Equal(t, SettleSuppressed, settleOutcome)
	require.Len(t, st.Active, 1)
	require.Len(t, st.Completed.Records, 1)
	require.Len(t, st.PauseHandoffs.snapshotEntries(), 1)

	snapshot := st.Clone()
	require.Equal(t, st.ProcessID, snapshot.ProcessID)
	require.Equal(t, st.ProcessEpoch, snapshot.ProcessEpoch)
	require.Equal(t, st.MaxConcurrency, snapshot.MaxConcurrency)
	require.Equal(t, st.Active, snapshot.Active)
	require.Equal(t, st.Completed.Records, snapshot.Completed.Records)
	require.Equal(t, st.PauseHandoffs.snapshotEntries(), snapshot.PauseHandoffs.Entries)

	// Rotating the isolated snapshot clears both of its ledgers, including
	// their internal indexes, without disturbing the retained original state.
	rotOutcome, _ := SelfFenceRotate(&snapshot, SelfFenceRotateReq{NewProcessID: "p2"})
	require.Equal(t, RotateApplied, rotOutcome)
	require.Empty(t, snapshot.Active)
	require.Empty(t, snapshot.Completed.Records)
	require.Empty(t, snapshot.Completed.byLease)
	require.Empty(t, snapshot.Completed.byAttempt)
	require.Empty(t, snapshot.PauseHandoffs.Entries)
	require.Empty(t, snapshot.PauseHandoffs.byKey)
	require.Empty(t, snapshot.PauseHandoffs.snapshotEntries())

	leaseOutcome := st.Completed.Matches("p1", "l0", AttemptIdentity{TaskID: "other", Generation: 99, Attempt: 99})
	require.True(t, leaseOutcome)
	attemptOutcome := st.Completed.Matches("p1", "", AttemptIdentity{TaskID: "t0", Generation: 1, Attempt: 1})
	require.True(t, attemptOutcome)
	leaseSlot, ok := st.Completed.byLease["l0"]
	require.True(t, ok)
	require.Equal(t, "l0", st.Completed.Records[leaseSlot].LeaseID)
	attemptSlot, ok := st.Completed.byAttempt[AttemptIdentity{TaskID: "t0", Generation: 1, Attempt: 1}]
	require.True(t, ok)
	require.Equal(t, AttemptIdentity{TaskID: "t0", Generation: 1, Attempt: 1}, st.Completed.Records[attemptSlot].Attempt)

	retainedKey := st.PauseHandoffs.snapshotEntries()[0].Key
	pauseSlot, ok := st.PauseHandoffs.exactSlot(retainedKey)
	require.True(t, ok)
	require.Equal(t, retainedKey, st.PauseHandoffs.nodes[pauseSlot].entry.Key)
	retained, ok := st.PauseHandoffs.Lookup(retainedKey)
	require.True(t, ok)
	require.Equal(t, "bad", retained.Reason)

	clone := st.Clone()
	st.Active[activeKey] = ActiveEntry{Key: activeKey, ProcessID: "p1", TaskID: "mutated"}
	st.Active["lease:extra"] = ActiveEntry{Key: "lease:extra", ProcessID: "p1"}
	st.Completed.Records[0].LeaseID = "mutated"
	st.PauseHandoffs.nodes[pauseSlot].entry.Result.Reason = "mutated"
	delete(st.Active, activeKey)

	require.Len(t, clone.Active, 1)
	require.Equal(t, "t1", clone.Active[activeKey].TaskID)
	require.Equal(t, "l0", clone.Completed.Records[0].LeaseID)
	require.Equal(t, "bad", clone.PauseHandoffs.Entries[0].Result.Reason)
	require.Equal(t, "mutated", st.PauseHandoffs.snapshotEntries()[0].Result.Reason)

	raw, err := json.Marshal(clone)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"process_id":"p1"`)
	require.Contains(t, string(raw), `"completed"`)
	require.Contains(t, string(raw), `"pause_handoffs"`)
	require.NotContains(t, string(raw), "byLease")
	require.NotContains(t, string(raw), "byAttempt")
	require.NotContains(t, string(raw), "byKey")

	var generic map[string]any
	require.NoError(t, json.Unmarshal(raw, &generic))
	rawState, err := json.Marshal(st)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(rawState, &generic))

	var zero State
	zeroClone := zero.Clone()
	require.Nil(t, zeroClone.Active)
	require.Nil(t, zeroClone.Completed.Records)
	require.Nil(t, zeroClone.PauseHandoffs.Entries)
	_, err = json.Marshal(zeroClone)
	require.NoError(t, err)
}

func TestDomain_ZeroValueUninitializedStateFailsClosed(t *testing.T) {
	var st State

	outcome, _ := CheckPing(&st, CheckPingReq{ProcessID: ""})
	require.Equal(t, ControlStaleProcess, outcome)
	reserveOutcome, _ := BeginReserve(&st, BeginReserveReq{
		ProcessID: "", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	require.Equal(t, ReserveStaleProcess, reserveOutcome)
	commitOutcome, _ := CommitLaunch(&st, CommitLaunchReq{ProcessID: "", Key: "lease:l1"})
	require.Equal(t, CommitFenced, commitOutcome)
	rbOutcome, _ := RollbackReserve(&st, RollbackReserveReq{ProcessID: "", Key: "lease:l1"})
	require.Equal(t, RollbackIgnored, rbOutcome)
	outcome, _ = RequestAbort(&st, controlReq("", "l1", "t1", 1, 1))
	require.Equal(t, ControlStaleProcess, outcome)
	outcome, _ = RequestPause(&st, controlReq("", "l1", "t1", 1, 1))
	require.Equal(t, ControlStaleProcess, outcome)
	cpOutcome, _ := RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
		ProcessID: "", Key: "lease:l1", PauseEpoch: 1, Accepted: true,
	})
	require.Equal(t, CheckpointIgnored, cpOutcome)
	outcome, _ = CheckDecisionTarget(&st, DecisionTargetReq{ProcessID: "", TaskID: "t1"})
	require.Equal(t, ControlStaleProcess, outcome)
	outcome, _ = CheckDecisionTarget(&st, DecisionTargetReq{ProcessID: "", TaskID: "  "})
	require.Equal(t, ControlNotFound, outcome)
	settleOutcome, settleResp := SettleActive(&st, SettleActiveReq{ProcessID: "", Key: "lease:l1"})
	require.Equal(t, SettleFenced, settleOutcome)
	require.False(t, settleResp.Removed)
	require.False(t, CompletedLedger{}.Matches("p1", "l1", AttemptIdentity{TaskID: "t1"}))
	_, ok := PauseHandoffLedger{}.Lookup(PauseHandoffKey{ProcessID: "p1", LeaseID: "l1", TaskID: "t1"})
	require.False(t, ok)
	require.Empty(t, st.ProcessID)
	require.Zero(t, st.ProcessEpoch)
}

func TestDomain_StaleOrEmptyProcessIDNeverBypassesStartOrControl(t *testing.T) {
	st := newInitializedWorker(t, "p1", 2, 8)
	key := reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	outcome, _ := RequestPause(&st, controlReq("p1", "l1", "t1", 1, 1))
	require.Equal(t, ControlMatched, outcome)

	for _, badPID := range []string{"", "p-old"} {
		reserveOutcome, _ := BeginReserve(&st, BeginReserveReq{
			ProcessID: badPID, LeaseID: "l2", TaskID: "t2", Generation: 1, Attempt: 2, ExecutorSupported: true,
		})
		require.Equal(t, ReserveStaleProcess, reserveOutcome)
	}
	pingOutcome, _ := CheckPing(&st, CheckPingReq{ProcessID: "p-old"})
	require.Equal(t, ControlStaleProcess, pingOutcome)
	outcome, _ = RequestAbort(&st, controlReq("p-old", "l1", "t1", 1, 1))
	require.Equal(t, ControlStaleProcess, outcome)
	outcome, _ = RequestPause(&st, controlReq("p-old", "l1", "t1", 1, 1))
	require.Equal(t, ControlStaleProcess, outcome)
	outcome, _ = CheckDecisionTarget(&st, DecisionTargetReq{ProcessID: "p-old", TaskID: "t1"})
	require.Equal(t, ControlStaleProcess, outcome)

	for _, badPID := range []string{"", "p0"} {
		commitOutcome, _ := CommitLaunch(&st, CommitLaunchReq{ProcessID: badPID, Key: key})
		require.Equal(t, CommitFenced, commitOutcome)
		rbOutcome, _ := RollbackReserve(&st, RollbackReserveReq{ProcessID: badPID, Key: key})
		require.Equal(t, RollbackIgnored, rbOutcome)
		cpOutcome, _ := RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
			ProcessID: badPID, Key: key, PauseEpoch: 1, Accepted: true,
		})
		require.Equal(t, CheckpointIgnored, cpOutcome)
		settleOutcome, _ := SettleActive(&st, SettleActiveReq{ProcessID: badPID, Key: key})
		require.Equal(t, SettleFenced, settleOutcome)
	}
	outcome, _ = RequestAbort(&st, controlReq("p0", "l1", "t1", 1, 1))
	require.Equal(t, ControlStaleProcess, outcome)
	outcome, _ = RequestPause(&st, controlReq("p0", "l1", "t1", 1, 1))
	require.Equal(t, ControlStaleProcess, outcome)
	outcome, _ = CheckDecisionTarget(&st, DecisionTargetReq{ProcessID: "p0", TaskID: "t1"})
	require.Equal(t, ControlStaleProcess, outcome)

	rotOutcome, _ := SelfFenceRotate(&st, SelfFenceRotateReq{NewProcessID: "p2"})
	require.Equal(t, RotateApplied, rotOutcome)
	outcome, _ = CheckPing(&st, CheckPingReq{ProcessID: "p1"})
	require.Equal(t, ControlStaleProcess, outcome)
	outcome, _ = RequestAbort(&st, controlReq("p1", "l1", "t1", 1, 1))
	require.Equal(t, ControlStaleProcess, outcome)
	outcome, _ = RequestPause(&st, controlReq("p1", "l1", "t1", 1, 1))
	require.Equal(t, ControlStaleProcess, outcome)
	outcome, _ = CheckDecisionTarget(&st, DecisionTargetReq{ProcessID: "p1", TaskID: "t1"})
	require.Equal(t, ControlStaleProcess, outcome)
	reserveOutcome, _ := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	require.Equal(t, ReserveStaleProcess, reserveOutcome)
}

func TestDomain_CheckDecisionTargetBlocksEmptyTaskIDReservingAndAmbiguousRouting(t *testing.T) {
	st := newInitializedWorker(t, "p1", 4, 8)
	outcome, _ := CheckDecisionTarget(&st, DecisionTargetReq{ProcessID: "p1", TaskID: "  "})
	require.Equal(t, ControlNotFound, outcome)

	reserveOutcome, reserveResp := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	require.Equal(t, ReserveAccepted, reserveOutcome)
	outcome, _ = CheckDecisionTarget(&st, DecisionTargetReq{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1,
	})
	require.Equal(t, ControlNotFound, outcome)
	commitOutcome, _ := CommitLaunch(&st, CommitLaunchReq{ProcessID: "p1", Key: reserveResp.Key})
	require.Equal(t, CommitAccepted, commitOutcome)

	outcome, resp := CheckDecisionTarget(&st, DecisionTargetReq{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1,
	})
	require.Equal(t, ControlMatched, outcome)
	require.Equal(t, "lease:l1", resp.MatchedKey)

	reserveAndCommit(t, &st, "p1", "", "t1", 2, 1)
	reserveAndCommit(t, &st, "p1", "", "t1", 2, 2)
	outcome, _ = CheckDecisionTarget(&st, DecisionTargetReq{ProcessID: "p1", TaskID: "t1", Generation: 2})
	require.Equal(t, ControlAmbiguous, outcome)

	outcome, resp = CheckDecisionTarget(&st, DecisionTargetReq{
		ProcessID: "p1", TaskID: "t1", Generation: 2, Attempt: 1,
	})
	require.Equal(t, ControlMatched, outcome)
	require.Equal(t, "attempt:t1|g2|a1", resp.MatchedKey)
	outcome, resp = CheckDecisionTarget(&st, DecisionTargetReq{
		ProcessID: "p1", TaskID: "t1", Generation: 2, Attempt: 2,
	})
	require.Equal(t, ControlMatched, outcome)
	require.Equal(t, "attempt:t1|g2|a2", resp.MatchedKey)
	outcome, _ = CheckDecisionTarget(&st, DecisionTargetReq{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 2, Attempt: 2,
	})
	require.Equal(t, ControlNotFound, outcome)
	outcome, _ = CheckDecisionTarget(&st, DecisionTargetReq{
		ProcessID: "p0", TaskID: "t1", Generation: 2,
	})
	require.Equal(t, ControlStaleProcess, outcome)
}

func TestDomain_CrossProcessSameLeaseIDCannotCrossPolluteCompletedOrPauseHandoffs(t *testing.T) {
	st := newInitializedWorker(t, "p1", 2, 8)
	attempt := AttemptIdentity{TaskID: "t1", Generation: 1, Attempt: 1}
	key1 := reserveAndCommit(t, &st, "p1", "l1", "t1", 1, 1)
	outcome, _ := RequestPause(&st, controlReq("p1", "l1", "t1", 1, 1))
	require.Equal(t, ControlMatched, outcome)
	cpOutcome, _ := RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: key1, PauseEpoch: 1, Accepted: true,
	})
	require.Equal(t, CheckpointRecorded, cpOutcome)
	settleOutcome, _ := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key1})
	require.Equal(t, SettleCompleted, settleOutcome)
	require.True(t, st.Completed.Matches("p1", "l1", attempt))
	require.Len(t, st.PauseHandoffs.snapshotEntries(), 1)

	rotOutcome, _ := SelfFenceRotate(&st, SelfFenceRotateReq{NewProcessID: "p2"})
	require.Equal(t, RotateApplied, rotOutcome)
	require.False(t, st.Completed.Matches("p1", "l1", attempt))
	require.False(t, st.Completed.Matches("p2", "l1", attempt))
	_, ok := st.PauseHandoffs.Lookup(PauseHandoffKey{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1,
	})
	require.False(t, ok)

	key2 := reserveAndCommit(t, &st, "p2", "l1", "t1", 1, 1)
	outcome, _ = RequestPause(&st, controlReq("p2", "l1", "t1", 1, 1))
	require.Equal(t, ControlMatched, outcome)
	cpOutcome, _ = RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
		ProcessID: "p2", Key: key2, PauseEpoch: 1, Accepted: true,
	})
	require.Equal(t, CheckpointRecorded, cpOutcome)

	lateCpOutcome, _ := RecordPauseCheckpoint(&st, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: key2, PauseEpoch: 1, Accepted: false, ErrReason: "polluted",
	})
	require.Equal(t, CheckpointIgnored, lateCpOutcome)
	require.True(t, st.Active[key2].PauseAccepted)
	require.Empty(t, st.Active[key2].PauseErrReason)
	lateSettleOutcome, lateSettleResp := SettleActive(&st, SettleActiveReq{ProcessID: "p1", Key: key2})
	require.Equal(t, SettleFenced, lateSettleOutcome)
	require.False(t, lateSettleResp.Removed)
	require.Contains(t, st.Active, key2)
	require.Equal(t, "p2", st.Active[key2].ProcessID)
	require.True(t, st.Active[key2].PauseAccepted)

	settleOutcome, _ = SettleActive(&st, SettleActiveReq{ProcessID: "p2", Key: key2})
	require.Equal(t, SettleCompleted, settleOutcome)
	require.True(t, st.Completed.Matches("p2", "l1", attempt))
	require.False(t, st.Completed.Matches("p1", "l1", attempt))

	_, ok = st.PauseHandoffs.Lookup(PauseHandoffKey{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1,
	})
	require.False(t, ok)
	_, ok = st.PauseHandoffs.Lookup(PauseHandoffKey{
		ProcessID: "p1", LeaseID: "", TaskID: "t1", Generation: 1, Attempt: 1,
	})
	require.False(t, ok)
	res, ok := st.PauseHandoffs.Lookup(PauseHandoffKey{
		ProcessID: "p2", LeaseID: "", TaskID: "t1", Generation: 1, Attempt: 1,
	})
	require.True(t, ok)
	require.True(t, res.Accepted)

	dupOutcome, _ := BeginReserve(&st, BeginReserveReq{
		ProcessID: "p2", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	require.Equal(t, ReserveDuplicate, dupOutcome)
}

// TestDomain_PauseHandoffLedgerJSONRestoreIntoInitializedState proves JSON
// restoration into a NewState-initialized ledger rebuilds the decoded handoffs
// instead of silently serving the stale empty arena, and that re-encoding and
// subsequent mutation operate on the restored entries.
func TestDomain_PauseHandoffLedgerJSONRestoreIntoInitializedState(t *testing.T) {
	src := newInitializedWorker(t, "p1", 1, 4)
	key := reserveAndCommit(t, &src, "p1", "l1", "t1", 1, 1)
	pauseOutcome, pauseResp := RequestPause(&src, controlReq("p1", "l1", "t1", 1, 1))
	require.Equal(t, ControlMatched, pauseOutcome)
	cpOutcome, _ := RecordPauseCheckpoint(&src, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: key, PauseEpoch: pauseResp.PauseEpoch, Accepted: true,
	})
	require.Equal(t, CheckpointRecorded, cpOutcome)
	settleOutcome, settleResp := SettleActive(&src, SettleActiveReq{ProcessID: "p1", Key: key})
	require.Equal(t, SettleCompleted, settleOutcome)
	require.NotNil(t, settleResp.Handoff)
	require.True(t, settleResp.Handoff.Accepted)
	require.Len(t, src.PauseHandoffs.snapshotEntries(), 1)

	raw, err := json.Marshal(src)
	require.NoError(t, err)

	dst := newInitializedWorker(t, "other", 1, 4)
	require.True(t, dst.PauseHandoffs.hydrated)
	require.NoError(t, json.Unmarshal(raw, &dst))
	require.True(t, dst.PauseHandoffs.hydrated)
	require.Len(t, dst.PauseHandoffs.Entries, 1)

	handoffKey := PauseHandoffKey{ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1}
	restored, ok := dst.PauseHandoffs.Lookup(handoffKey)
	require.True(t, ok)
	require.True(t, restored.Accepted)
	require.Equal(t, HTTPStatusOK, restored.HTTPStatus)

	reencoded, err := json.Marshal(dst)
	require.NoError(t, err)
	var decoded struct {
		PauseHandoffs struct {
			Limit   int                 `json:"limit"`
			Entries []PauseHandoffEntry `json:"entries"`
		} `json:"pause_handoffs"`
	}
	require.NoError(t, json.Unmarshal(reencoded, &decoded))
	require.Equal(t, 4, decoded.PauseHandoffs.Limit)
	require.Len(t, decoded.PauseHandoffs.Entries, 1)
	require.Equal(t, "l1", decoded.PauseHandoffs.Entries[0].Key.LeaseID)

	// Subsequent mutation rehydrates the decoded entries into the arena and
	// preserves them alongside new retained handoffs in oldest-first order.
	retryOutcome, retryResp := RequestPause(&dst, controlReq("p1", "l1", "t1", 1, 1))
	require.Equal(t, ControlRetained, retryOutcome)
	require.NotNil(t, retryResp.Retained)
	require.True(t, retryResp.Retained.Accepted)

	key2 := reserveAndCommit(t, &dst, "p1", "l2", "t2", 1, 1)
	pauseOutcome2, pauseResp2 := RequestPause(&dst, controlReq("p1", "l2", "t2", 1, 1))
	require.Equal(t, ControlMatched, pauseOutcome2)
	cpOutcome2, _ := RecordPauseCheckpoint(&dst, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: key2, PauseEpoch: pauseResp2.PauseEpoch, Accepted: true,
	})
	require.Equal(t, CheckpointRecorded, cpOutcome2)
	settleOutcome2, settleResp2 := SettleActive(&dst, SettleActiveReq{ProcessID: "p1", Key: key2})
	require.Equal(t, SettleCompleted, settleOutcome2)
	require.NotNil(t, settleResp2.Handoff)
	require.True(t, settleResp2.Handoff.Accepted)

	entries := dst.PauseHandoffs.snapshotEntries()
	require.Len(t, entries, 2)
	require.Equal(t, "l1", entries[0].Key.LeaseID)
	require.Equal(t, "l2", entries[1].Key.LeaseID)
}

// TestDomain_PauseHandoffLedgerJSONEmptyRestoreClearsInitializedState proves an
// empty JSON snapshot decoded into a destination that was initialized with
// retained handoffs clears the stale entries (including the explicit "entries"
// sentinel) and leaves subsequent mutation operating on an empty ledger.
func TestDomain_PauseHandoffLedgerJSONEmptyRestoreClearsInitializedState(t *testing.T) {
	src := newInitializedWorker(t, "p1", 1, 4)
	raw, err := json.Marshal(src)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"entries":[]`)

	dst := newInitializedWorker(t, "p1", 1, 4)
	key := reserveAndCommit(t, &dst, "p1", "l1", "t1", 1, 1)
	pauseOutcome, pauseResp := RequestPause(&dst, controlReq("p1", "l1", "t1", 1, 1))
	require.Equal(t, ControlMatched, pauseOutcome)
	cpOutcome, _ := RecordPauseCheckpoint(&dst, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: key, PauseEpoch: pauseResp.PauseEpoch, Accepted: true,
	})
	require.Equal(t, CheckpointRecorded, cpOutcome)
	settleOutcome, settleResp := SettleActive(&dst, SettleActiveReq{ProcessID: "p1", Key: key})
	require.Equal(t, SettleCompleted, settleOutcome)
	require.NotNil(t, settleResp.Handoff)
	require.True(t, settleResp.Handoff.Accepted)
	require.Len(t, dst.PauseHandoffs.snapshotEntries(), 1)

	require.NoError(t, json.Unmarshal(raw, &dst))
	require.NotNil(t, dst.PauseHandoffs.Entries)
	require.Empty(t, dst.PauseHandoffs.Entries)

	oldKey := PauseHandoffKey{ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1}
	_, ok := dst.PauseHandoffs.Lookup(oldKey)
	require.False(t, ok)
	require.Empty(t, dst.PauseHandoffs.snapshotEntries())

	reencoded, err := json.Marshal(dst)
	require.NoError(t, err)
	require.Contains(t, string(reencoded), `"entries":[]`)

	key2 := reserveAndCommit(t, &dst, "p1", "l2", "t2", 1, 1)
	pauseOutcome2, pauseResp2 := RequestPause(&dst, controlReq("p1", "l2", "t2", 1, 1))
	require.Equal(t, ControlMatched, pauseOutcome2)
	cpOutcome2, _ := RecordPauseCheckpoint(&dst, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: key2, PauseEpoch: pauseResp2.PauseEpoch, Accepted: true,
	})
	require.Equal(t, CheckpointRecorded, cpOutcome2)
	settleOutcome2, settleResp2 := SettleActive(&dst, SettleActiveReq{ProcessID: "p1", Key: key2})
	require.Equal(t, SettleCompleted, settleOutcome2)
	require.NotNil(t, settleResp2.Handoff)
	require.True(t, settleResp2.Handoff.Accepted)

	entries := dst.PauseHandoffs.snapshotEntries()
	require.Len(t, entries, 1)
	require.Equal(t, "l2", entries[0].Key.LeaseID)
	_, ok = dst.PauseHandoffs.Lookup(oldKey)
	require.False(t, ok)
}

// TestDomain_PauseHandoffLedgerLegacyEmptyRestoreClearsInitializedState proves a
// legacy snapshot whose pause ledger omits the "entries" key (the pre-explicit
// `{"limit":4}` encoding) clears any previous accepted handoff when decoded into
// a reused initialized State, re-encodes with an explicit empty array, and does
// not resurrect the stale acceptance during subsequent mutation.
func TestDomain_PauseHandoffLedgerLegacyEmptyRestoreClearsInitializedState(t *testing.T) {
	src := newInitializedWorker(t, "p1", 1, 4)
	raw, err := json.Marshal(src)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"entries":[]`)

	var payload map[string]any
	require.NoError(t, json.Unmarshal(raw, &payload))
	ledgerPayload, ok := payload["pause_handoffs"].(map[string]any)
	require.True(t, ok)
	delete(ledgerPayload, "entries")
	legacy, err := json.Marshal(payload)
	require.NoError(t, err)
	require.NotContains(t, string(legacy), `"entries"`)

	dst := newInitializedWorker(t, "p1", 1, 4)
	key := reserveAndCommit(t, &dst, "p1", "l1", "t1", 1, 1)
	pauseOutcome, pauseResp := RequestPause(&dst, controlReq("p1", "l1", "t1", 1, 1))
	require.Equal(t, ControlMatched, pauseOutcome)
	cpOutcome, _ := RecordPauseCheckpoint(&dst, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: key, PauseEpoch: pauseResp.PauseEpoch, Accepted: true,
	})
	require.Equal(t, CheckpointRecorded, cpOutcome)
	settleOutcome, settleResp := SettleActive(&dst, SettleActiveReq{ProcessID: "p1", Key: key})
	require.Equal(t, SettleCompleted, settleOutcome)
	require.NotNil(t, settleResp.Handoff)
	require.True(t, settleResp.Handoff.Accepted)
	require.Len(t, dst.PauseHandoffs.snapshotEntries(), 1)

	require.NoError(t, json.Unmarshal(legacy, &dst))
	require.NotNil(t, dst.PauseHandoffs.Entries)
	require.Empty(t, dst.PauseHandoffs.Entries)

	oldKey := PauseHandoffKey{ProcessID: "p1", LeaseID: "l1", TaskID: "t1", Generation: 1, Attempt: 1}
	_, ok = dst.PauseHandoffs.Lookup(oldKey)
	require.False(t, ok)
	require.Empty(t, dst.PauseHandoffs.snapshotEntries())

	reencoded, err := json.Marshal(dst)
	require.NoError(t, err)
	require.Contains(t, string(reencoded), `"entries":[]`)
	require.Contains(t, string(reencoded), `"pause_handoffs":{"limit":4,"entries":[]}`)

	key2 := reserveAndCommit(t, &dst, "p1", "l2", "t2", 1, 1)
	pauseOutcome2, pauseResp2 := RequestPause(&dst, controlReq("p1", "l2", "t2", 1, 1))
	require.Equal(t, ControlMatched, pauseOutcome2)
	cpOutcome2, _ := RecordPauseCheckpoint(&dst, RecordPauseCheckpointReq{
		ProcessID: "p1", Key: key2, PauseEpoch: pauseResp2.PauseEpoch, Accepted: true,
	})
	require.Equal(t, CheckpointRecorded, cpOutcome2)
	settleOutcome2, settleResp2 := SettleActive(&dst, SettleActiveReq{ProcessID: "p1", Key: key2})
	require.Equal(t, SettleCompleted, settleOutcome2)
	require.NotNil(t, settleResp2.Handoff)
	require.True(t, settleResp2.Handoff.Accepted)

	entries := dst.PauseHandoffs.snapshotEntries()
	require.Len(t, entries, 1)
	require.Equal(t, "l2", entries[0].Key.LeaseID)
	_, ok = dst.PauseHandoffs.Lookup(oldKey)
	require.False(t, ok)
}
