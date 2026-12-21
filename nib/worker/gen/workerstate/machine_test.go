package workerstate

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/turnrt"
	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
)

func newTestMachine(t *testing.T, processID string, maxConcurrency int) *TaskWorkerActor {
	t.Helper()
	m, err := NewMachine(processID, maxConcurrency, 0)
	require.NoError(t, err)
	t.Cleanup(m.Close)
	return m
}

func reserveRequest(processID, leaseID, taskID string, generation, attempt uint64) *domain.BeginReserveReq {
	return &domain.BeginReserveReq{
		ProcessID:         processID,
		LeaseID:           leaseID,
		TaskID:            taskID,
		Generation:        generation,
		Attempt:           attempt,
		ExecutorSupported: true,
	}
}

func mustReserve(t *testing.T, m *TaskWorkerActor, req *domain.BeginReserveReq) string {
	t.Helper()
	resp, err := m.OnBeginReserve(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, domain.ReserveAccepted, resp.Outcome)
	require.NotEmpty(t, resp.Key)
	return resp.Key
}

func mustCommit(t *testing.T, m *TaskWorkerActor, processID, key string) *domain.CommitLaunchResp {
	t.Helper()
	resp, err := m.OnCommitLaunch(context.Background(), &domain.CommitLaunchReq{ProcessID: processID, Key: key})
	require.NoError(t, err)
	require.Equal(t, domain.CommitAccepted, resp.Outcome)
	return resp
}

func controlRequest(processID, leaseID, taskID string, generation, attempt uint64) *domain.ControlReq {
	return &domain.ControlReq{
		ProcessID:  processID,
		LeaseID:    leaseID,
		TaskID:     taskID,
		Generation: generation,
		Attempt:    attempt,
	}
}

func assertCtrlDomainSync(t *testing.T, ctrl WorkerStateCtrl, dom WorkerStateDomain, key string) {
	t.Helper()
	require.Equal(t, len(dom.Active), ctrl.ActiveCount)
	entry, ok := dom.Active[key]
	if !ok {
		require.Zero(t, ctrl.SlotPhase[key])
		require.False(t, ctrl.SlotAborted[key])
		require.False(t, ctrl.SlotPaused[key])
		return
	}
	require.Equal(t, entry.ProcessID, ctrl.SlotOwner[key])
	require.Equal(t, entry.Aborted, ctrl.SlotAborted[key])
	require.Equal(t, entry.Paused, ctrl.SlotPaused[key])
	switch entry.Phase {
	case domain.PhaseReserving:
		require.Equal(t, 1, ctrl.SlotPhase[key])
	case domain.PhaseRunning:
		require.Equal(t, 2, ctrl.SlotPhase[key])
	default:
		t.Fatalf("unexpected domain phase %q", entry.Phase)
	}
}

func TestMachine_DynamicConcurrencyAboveOneWorksInProduction(t *testing.T) {
	m := newTestMachine(t, "uuid-p1", 4)
	ctx := context.Background()
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := reserveRequest("uuid-p1", fmt.Sprintf("l%d", i), fmt.Sprintf("t%d", i), 1, uint64(i+1))
			resp, err := m.OnBeginReserve(ctx, req)
			if err != nil {
				errCh <- err
				return
			}
			if resp.Outcome != domain.ReserveAccepted {
				errCh <- fmt.Errorf("reserve %d outcome = %s", i, resp.Outcome)
				return
			}
			commit, err := m.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "uuid-p1", Key: resp.Key})
			if err != nil {
				errCh <- err
				return
			}
			if commit.Outcome != domain.CommitAccepted {
				errCh <- fmt.Errorf("commit %d outcome = %s", i, commit.Outcome)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
	fifth, err := m.OnBeginReserve(ctx, reserveRequest("uuid-p1", "l4", "t4", 1, 5))
	require.NoError(t, err)
	require.Equal(t, domain.ReserveCapacityFull, fifth.Outcome)
	ctrl, dom := m.Snapshot()
	require.Equal(t, 4, ctrl.ActiveCount)
	require.Equal(t, 4, ctrl.MaxConcurrency)
	require.Len(t, dom.Active, 4)
}

func TestMachine_TwoPhaseReserveCommitSettleAndCompletedDedup(t *testing.T) {
	m := newTestMachine(t, "uuid-p1", 2)
	ctx := context.Background()
	key := mustReserve(t, m, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
	require.Equal(t, "lease:l1", key)
	mustCommit(t, m, "uuid-p1", key)
	settle, err := m.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "uuid-p1", Key: key})
	require.NoError(t, err)
	require.Equal(t, domain.SettleCompleted, settle.Outcome)
	require.True(t, settle.Removed)
	replay, err := m.OnBeginReserve(ctx, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
	require.NoError(t, err)
	require.Equal(t, domain.ReserveDuplicate, replay.Outcome)
	require.True(t, replay.Duplicate)
	ctrl, dom := m.Snapshot()
	require.Zero(t, ctrl.ActiveCount)
	require.True(t, ctrl.Completed[key])
	require.Empty(t, dom.Active)
}

func TestMachine_RepeatedInitAfterCommitIsOneShot(t *testing.T) {
	ctx := context.Background()
	m := newTestMachine(t, "uuid-p1", 2)
	key := mustReserve(t, m, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
	mustCommit(t, m, "uuid-p1", key)
	beforeCtrl, beforeDom := m.Snapshot()

	repeated := []struct {
		name string
		req  *domain.InitReq
	}{
		{name: "same identity", req: &domain.InitReq{ProcessID: "uuid-p1", MaxConcurrency: 2}},
		{name: "different identity", req: &domain.InitReq{ProcessID: "uuid-p2", MaxConcurrency: 5, LedgerLimit: 1}},
	}
	for _, tc := range repeated {
		resp, err := m.OnInit(ctx, tc.req)
		require.NoError(t, err, tc.name)
		require.Equal(t, domain.InitRejected, resp.Outcome, tc.name)
		require.Equal(t, "uuid-p1", resp.ProcessID, tc.name)
		require.Equal(t, 2, resp.MaxConcurrency, tc.name)
		require.EqualValues(t, 1, resp.ProcessEpoch, tc.name)

		afterCtrl, afterDom := m.Snapshot()
		require.Equal(t, beforeCtrl, afterCtrl, tc.name)
		require.Equal(t, beforeDom, afterDom, tc.name)
		require.True(t, afterCtrl.Initialized, tc.name)
		require.Equal(t, 1, afterCtrl.ActiveCount, tc.name)
		require.Len(t, afterDom.Active, 1, tc.name)
		require.Equal(t, domain.PhaseRunning, afterDom.Active[key].Phase, tc.name)
		require.Equal(t, 1, afterDom.ExecCount[key], tc.name)
	}

	replay, err := m.OnBeginReserve(ctx, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
	require.NoError(t, err)
	require.Equal(t, domain.ReserveDuplicate, replay.Outcome)
	require.True(t, replay.Duplicate)
	require.Equal(t, key, replay.Key)
}

func TestMachine_ProcessIDNormalizationKeepsCtrlAndDomainInSync(t *testing.T) {
	ctx := context.Background()

	t.Run("NewMachine canonicalizes configured identity", func(t *testing.T) {
		m := newTestMachine(t, " p1 ", 2)
		ctrl, dom := m.Snapshot()
		require.Equal(t, "p1", ctrl.CurrentProcess)
		require.Equal(t, "p1", dom.ProcessID)
		require.True(t, ctrl.Initialized)
		require.Zero(t, ctrl.ActiveCount)
		require.Empty(t, dom.Active)
		require.Empty(t, ctrl.ExecCount)
		require.Empty(t, dom.ExecCount)

		ping, err := m.OnCheckPing(ctx, &domain.CheckPingReq{})
		require.NoError(t, err)
		require.Equal(t, "p1", ping.ProcessID)
		require.Zero(t, ping.ActiveCount)

		key := mustReserve(t, m, reserveRequest(ping.ProcessID, "l1", "t1", 1, 1))
		mustCommit(t, m, ping.ProcessID, key)
		ctrl, dom = m.Snapshot()
		require.Equal(t, 1, ctrl.ActiveCount)
		require.Len(t, dom.Active, 1)
		require.Equal(t, 1, ctrl.ExecCount[key])
		require.Equal(t, dom.ExecCount[key], ctrl.ExecCount[key])
		require.Equal(t, "p1", ctrl.SlotOwner[key])
		assertCtrlDomainSync(t, ctrl, dom, key)

		beforeCtrl, beforeDom := m.Snapshot()
		stale, err := m.OnBeginReserve(ctx, reserveRequest(" p1 ", "l2", "t2", 1, 2))
		require.NoError(t, err)
		require.Equal(t, domain.ReserveStaleProcess, stale.Outcome)
		afterCtrl, afterDom := m.Snapshot()
		require.Equal(t, beforeCtrl, afterCtrl)
		require.Equal(t, beforeDom, afterDom)

		rotated, err := m.OnSelfFenceRotate(ctx, &domain.SelfFenceRotateReq{NewProcessID: " p2 "})
		require.NoError(t, err)
		require.Equal(t, domain.RotateApplied, rotated.Outcome)
		require.Equal(t, "p1", rotated.OldProcessID)
		require.Equal(t, "p2", rotated.NewProcessID)
		ctrl, dom = m.Snapshot()
		require.Equal(t, "p2", ctrl.CurrentProcess)
		require.Equal(t, "p2", dom.ProcessID)
		require.Zero(t, ctrl.ActiveCount)
		require.Empty(t, ctrl.SlotPhase)
		require.Empty(t, ctrl.SlotOwner)
		require.Empty(t, ctrl.ExecCount)
		require.Empty(t, dom.Active)
		require.Empty(t, dom.ExecCount)
		require.Empty(t, dom.Completed.Records)
		assertCtrlDomainSync(t, ctrl, dom, key)

		rotatedKey := mustReserve(t, m, reserveRequest("p2", "l3", "t3", 2, 1))
		mustCommit(t, m, "p2", rotatedKey)
		ctrl, dom = m.Snapshot()
		require.Equal(t, 1, ctrl.ActiveCount)
		require.Len(t, dom.Active, 1)
		require.Equal(t, 1, ctrl.ExecCount[rotatedKey])
		require.Equal(t, dom.ExecCount[rotatedKey], ctrl.ExecCount[rotatedKey])
		assertCtrlDomainSync(t, ctrl, dom, rotatedKey)
	})

	t.Run("OnInit canonicalizes request before projection", func(t *testing.T) {
		actor, err := NewTaskWorkerActor(turnrt.Config[WorkerStateCtrl, WorkerStateDomain]{
			MachineType: "TaskWorkerActor",
			MachineID:   " p1 ",
		}, &WorkerStateLogic{})
		require.NoError(t, err)
		t.Cleanup(actor.Close)

		resp, err := actor.OnInit(ctx, &domain.InitReq{ProcessID: " p1 ", MaxConcurrency: 2})
		require.NoError(t, err)
		require.Equal(t, domain.InitApplied, resp.Outcome)
		require.Equal(t, "p1", resp.ProcessID)
		ctrl, dom := actor.Snapshot()
		require.Equal(t, "p1", ctrl.CurrentProcess)
		require.Equal(t, "p1", dom.ProcessID)
		require.True(t, ctrl.Initialized)
		require.Zero(t, ctrl.ActiveCount)
		require.Empty(t, ctrl.ExecCount)
		require.Empty(t, dom.ExecCount)

		key := mustReserve(t, actor, reserveRequest("p1", "l1", "t1", 1, 1))
		mustCommit(t, actor, "p1", key)
		ctrl, dom = actor.Snapshot()
		require.Equal(t, 1, ctrl.ActiveCount)
		require.Len(t, dom.Active, 1)
		require.Equal(t, 1, ctrl.ExecCount[key])
		require.Equal(t, dom.ExecCount[key], ctrl.ExecCount[key])
		assertCtrlDomainSync(t, ctrl, dom, key)
	})
}

func TestMachine_SelfFenceRotateClearsCtrlAndDomainAtomically(t *testing.T) {
	m := newTestMachine(t, "uuid-p1", 2)
	ctx := context.Background()
	completedKey := mustReserve(t, m, reserveRequest("uuid-p1", "l0", "t0", 1, 1))
	mustCommit(t, m, "uuid-p1", completedKey)
	_, err := m.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "uuid-p1", Key: completedKey})
	require.NoError(t, err)
	for i := 1; i <= 2; i++ {
		key := mustReserve(t, m, reserveRequest("uuid-p1", fmt.Sprintf("l%d", i), fmt.Sprintf("t%d", i), 1, uint64(i+1)))
		mustCommit(t, m, "uuid-p1", key)
	}
	before, _ := m.Snapshot()
	require.Equal(t, 2, before.ActiveCount)
	require.True(t, before.Completed[completedKey])
	rotated, err := m.OnSelfFenceRotate(ctx, &domain.SelfFenceRotateReq{NewProcessID: "uuid-p2"})
	require.NoError(t, err)
	require.Equal(t, domain.RotateApplied, rotated.Outcome)
	ctrl, dom := m.Snapshot()
	require.Equal(t, "uuid-p2", ctrl.CurrentProcess)
	require.Zero(t, ctrl.ActiveCount)
	require.Empty(t, ctrl.SlotPhase)
	require.Empty(t, ctrl.SlotOwner)
	require.Empty(t, ctrl.SlotAborted)
	require.Empty(t, ctrl.SlotPaused)
	require.Empty(t, ctrl.Completed)
	require.Empty(t, ctrl.CompletedOwner)
	require.Empty(t, ctrl.ExecCount)
	require.Equal(t, "uuid-p2", dom.ProcessID)
	require.Empty(t, dom.Active)
	require.Empty(t, dom.Completed.Records)
	require.Empty(t, dom.PauseHandoffs.Entries)
}

func TestMachine_PauseCheckpointAndRetainedHandoffViaMachine(t *testing.T) {
	m := newTestMachine(t, "uuid-p1", 2)
	ctx := context.Background()
	key := mustReserve(t, m, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
	mustCommit(t, m, "uuid-p1", key)
	paused, err := m.OnRequestPause(ctx, controlRequest("uuid-p1", "l1", "t1", 1, 1))
	require.NoError(t, err)
	require.Equal(t, domain.ControlMatched, paused.Outcome)
	require.Equal(t, key, paused.MatchedKey)
	require.EqualValues(t, 1, paused.PauseEpoch)
	checkpoint, err := m.OnRecordPauseCheckpoint(ctx, &domain.RecordPauseCheckpointReq{
		ProcessID:  "uuid-p1",
		Key:        key,
		PauseEpoch: 1,
		Accepted:   true,
	})
	require.NoError(t, err)
	require.Equal(t, domain.CheckpointRecorded, checkpoint.Outcome)
	require.True(t, checkpoint.Recorded)
	settle, err := m.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "uuid-p1", Key: key})
	require.NoError(t, err)
	require.Equal(t, domain.SettleCompleted, settle.Outcome)
	require.NotNil(t, settle.Handoff)
	require.True(t, settle.Handoff.Accepted)
	require.EqualValues(t, 200, settle.Handoff.HTTPStatus)
	replay, err := m.OnRequestPause(ctx, controlRequest("uuid-p1", "l1", "t1", 1, 1))
	require.NoError(t, err)
	require.Equal(t, domain.ControlRetained, replay.Outcome)
	require.NotNil(t, replay.Retained)
	require.True(t, replay.Retained.Accepted)
	require.EqualValues(t, 200, replay.Retained.HTTPStatus)
	m.Close()
	m.Close()
	select {
	case <-m.rt.Done():
	default:
		t.Fatal("machine wake worker is still running after Close")
	}
}

func TestMachine_NewMachineRejectsInvalidInitArgs(t *testing.T) {
	baseline := runtime.NumGoroutine()
	cases := []struct {
		name           string
		processID      string
		maxConcurrency int
	}{
		{name: "empty process id", processID: "", maxConcurrency: 2},
		{name: "blank process id", processID: "   ", maxConcurrency: 2},
		{name: "zero concurrency", processID: "uuid-p1", maxConcurrency: 0},
		{name: "negative concurrency", processID: "uuid-p1", maxConcurrency: -1},
	}
	for _, tc := range cases {
		m, err := NewMachine(tc.processID, tc.maxConcurrency, 0)
		require.Error(t, err, tc.name)
		require.Nil(t, m, tc.name)
	}
	require.LessOrEqual(t, runtime.NumGoroutine(), baseline, "invalid init leaked wake worker goroutines")
}

func TestMachine_RollbackAndSuppressedSettleAllowCleanRetry(t *testing.T) {
	ctx := context.Background()
	t.Run("rollback allows retry", func(t *testing.T) {
		m := newTestMachine(t, "uuid-p1", 1)
		key := mustReserve(t, m, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
		rollback, err := m.OnRollbackReserve(ctx, &domain.RollbackReserveReq{ProcessID: "uuid-p1", Key: key})
		require.NoError(t, err)
		require.Equal(t, domain.RollbackReleased, rollback.Outcome)
		require.True(t, rollback.Released)
		ctrl, dom := m.Snapshot()
		require.Zero(t, ctrl.ActiveCount)
		require.Empty(t, dom.Active)
		require.False(t, ctrl.Completed[key])
		retry, err := m.OnBeginReserve(ctx, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
		require.NoError(t, err)
		require.Equal(t, domain.ReserveAccepted, retry.Outcome)
		require.Equal(t, key, retry.Key)
	})
	t.Run("suppressed settle deletes exec count and allows retry", func(t *testing.T) {
		m := newTestMachine(t, "uuid-p1", 1)
		key := mustReserve(t, m, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
		mustCommit(t, m, "uuid-p1", key)
		settle, err := m.OnSettleActive(ctx, &domain.SettleActiveReq{
			ProcessID:          "uuid-p1",
			Key:                key,
			SuppressCompletion: true,
		})
		require.NoError(t, err)
		require.Equal(t, domain.SettleSuppressed, settle.Outcome)
		require.True(t, settle.Removed)
		ctrl, _ := m.Snapshot()
		require.Zero(t, ctrl.ActiveCount)
		_, hasExecCount := ctrl.ExecCount[key]
		require.False(t, hasExecCount)
		require.False(t, ctrl.Completed[key])
		retry := mustReserve(t, m, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
		require.Equal(t, key, retry)
		mustCommit(t, m, "uuid-p1", key)
		ctrl, _ = m.Snapshot()
		require.Equal(t, 1, ctrl.ExecCount[key])
	})
	t.Run("same-process fenced settle clears active slot", func(t *testing.T) {
		m := newTestMachine(t, "uuid-p1", 1)
		key := mustReserve(t, m, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
		mustCommit(t, m, "uuid-p1", key)
		settle, err := m.OnSettleActive(ctx, &domain.SettleActiveReq{
			ProcessID:  "uuid-p1",
			Key:        key,
			MarkFenced: true,
		})
		require.NoError(t, err)
		require.Equal(t, domain.SettleFenced, settle.Outcome)
		require.True(t, settle.Removed)
		ctrl, dom := m.Snapshot()
		require.Zero(t, ctrl.ActiveCount)
		require.Empty(t, dom.Active)
		require.Zero(t, ctrl.SlotPhase[key])
		require.False(t, ctrl.Completed[key])
		_, hasExecCount := ctrl.ExecCount[key]
		require.False(t, hasExecCount)
	})
}

func TestMachine_NilRequestAndClosedMachineReturnError(t *testing.T) {
	m, err := NewMachine("uuid-p1", 1, 0)
	require.NoError(t, err)
	ctx := context.Background()
	_, err = m.OnBeginReserve(ctx, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "OnBeginReserve request is nil")
	_, err = m.OnCheckPing(ctx, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "OnCheckPing request is nil")
	m.Close()
	_, err = m.OnBeginReserve(ctx, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
	require.ErrorIs(t, err, turnrt.ErrClosed)
	_, err = m.OnCheckPing(ctx, &domain.CheckPingReq{ProcessID: "uuid-p1"})
	require.ErrorIs(t, err, turnrt.ErrClosed)
	m.Close()
}

func TestMachine_ConcurrentStartAndSelfFenceRace(t *testing.T) {
	const (
		maxConcurrency = 4
		workerCount    = 16
		iterations     = 20
		rotations      = 10
	)
	m := newTestMachine(t, "uuid-p1", maxConcurrency)
	ctx := context.Background()
	errCh := make(chan error, workerCount*2+4)
	done := make(chan struct{})
	var monitorWG sync.WaitGroup
	monitorWG.Add(1)
	go func() {
		defer monitorWG.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			ctrl, dom := m.Snapshot()
			if ctrl.ActiveCount != len(dom.Active) || ctrl.ActiveCount < 0 || ctrl.ActiveCount > maxConcurrency {
				errCh <- fmt.Errorf("invariant broken: active_count=%d len(dom.Active)=%d max=%d",
					ctrl.ActiveCount, len(dom.Active), maxConcurrency)
				return
			}
			runtime.Gosched()
		}
	}()
	type observation struct {
		processID string
		leaseID   string
	}
	obsCh := make(chan observation, workerCount*iterations)
	var wg sync.WaitGroup
	for w := 0; w < workerCount; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				ctrl, _ := m.Snapshot()
				processID := ctrl.CurrentProcess
				idx := (w + i) % 2
				leaseID := fmt.Sprintf("l%d", idx)
				taskID := fmt.Sprintf("t%d", idx)
				resp, err := m.OnBeginReserve(ctx, reserveRequest(processID, leaseID, taskID, 1, 1))
				if err != nil {
					errCh <- err
					return
				}
				if resp.Outcome != domain.ReserveAccepted {
					continue
				}
				if (w+i)%2 == 0 {
					commit, err := m.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: processID, Key: resp.Key})
					if err != nil {
						errCh <- err
						return
					}
					if commit.Outcome == domain.CommitAccepted {
						obsCh <- observation{processID: commit.ProcessID, leaseID: leaseID}
					}
				} else {
					rollback, err := m.OnRollbackReserve(ctx, &domain.RollbackReserveReq{ProcessID: processID, Key: resp.Key})
					if err != nil {
						errCh <- err
						return
					}
					if rollback.Outcome != domain.RollbackReleased && rollback.Outcome != domain.RollbackIgnored {
						errCh <- fmt.Errorf("unexpected rollback outcome %s", rollback.Outcome)
						return
					}
				}
			}
		}(w)
	}
	var rotWG sync.WaitGroup
	rotWG.Add(1)
	go func() {
		defer rotWG.Done()
		for i := 0; i < rotations; i++ {
			resp, err := m.OnSelfFenceRotate(ctx, &domain.SelfFenceRotateReq{
				NewProcessID: fmt.Sprintf("uuid-p%d", i+2),
			})
			if err != nil {
				errCh <- err
				return
			}
			if resp.Outcome != domain.RotateApplied && resp.Outcome != domain.RotateRejected {
				errCh <- fmt.Errorf("unexpected rotate outcome %s", resp.Outcome)
				return
			}
			runtime.Gosched()
		}
	}()
	wg.Wait()
	rotWG.Wait()
	close(done)
	monitorWG.Wait()
	close(errCh)
	close(obsCh)
	for err := range errCh {
		require.NoError(t, err)
	}
	seen := make(map[observation]int)
	for obs := range obsCh {
		seen[obs]++
		if seen[obs] > 1 {
			t.Fatalf("process %s committed lease %s more than once", obs.processID, obs.leaseID)
		}
	}
	ctrl, dom := m.Snapshot()
	require.Equal(t, len(dom.Active), ctrl.ActiveCount)
	require.LessOrEqual(t, ctrl.ActiveCount, maxConcurrency)
}

func TestMachine_ConcurrentPauseAbortCommitInterleaving(t *testing.T) {
	ctx := context.Background()
	for iter := 0; iter < 40; iter++ {
		m, err := NewMachine("uuid-p1", 2, 0)
		require.NoError(t, err)
		key := mustReserve(t, m, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
		start := make(chan struct{})
		var (
			wg         sync.WaitGroup
			pauseResp  *domain.ControlResp
			abortResp  *domain.ControlResp
			commitResp *domain.CommitLaunchResp
			errs       [3]error
		)
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			pauseResp, errs[0] = m.OnRequestPause(ctx, controlRequest("uuid-p1", "l1", "t1", 1, 1))
		}()
		go func() {
			defer wg.Done()
			<-start
			abortResp, errs[1] = m.OnRequestAbort(ctx, controlRequest("uuid-p1", "l1", "t1", 1, 1))
		}()
		go func() {
			defer wg.Done()
			<-start
			commitResp, errs[2] = m.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "uuid-p1", Key: key})
		}()
		close(start)
		wg.Wait()
		for _, callErr := range errs {
			require.NoError(t, callErr)
		}
		require.NotNil(t, pauseResp)
		require.NotNil(t, abortResp)
		require.NotNil(t, commitResp)
		replay, err := m.OnRequestPause(ctx, controlRequest("uuid-p1", "l1", "t1", 1, 1))
		require.NoError(t, err)
		commitAccepted := commitResp.Outcome == domain.CommitAccepted
		if commitAccepted && replay.Outcome == domain.ControlRetained &&
			replay.Retained != nil && replay.Retained.HTTPStatus == 409 {
			t.Fatalf("iteration %d: split state with CommitAccepted and 409 retained handoff", iter)
		}
		ctrl, dom := m.Snapshot()
		assertCtrlDomainSync(t, ctrl, dom, key)
		if commitAccepted {
			require.Equal(t, 2, ctrl.SlotPhase[key])
			require.Equal(t, 1, ctrl.ExecCount[key])
			require.False(t, ctrl.Completed[key])
			entry, ok := dom.Active[key]
			require.True(t, ok)
			require.Equal(t, domain.PhaseRunning, entry.Phase)
		} else if commitResp.Outcome == domain.CommitAborted {
			require.Zero(t, ctrl.SlotPhase[key])
			require.True(t, ctrl.Completed[key])
			_, ok := dom.Active[key]
			require.False(t, ok)
			_, hasExecCount := ctrl.ExecCount[key]
			require.False(t, hasExecCount)
		}
		m.Close()
	}
}

func TestMachine_LateOldProcessSettleAfterRotationPreservesNewProcessSlot(t *testing.T) {
	m := newTestMachine(t, "uuid-p1", 2)
	ctx := context.Background()
	key := mustReserve(t, m, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
	mustCommit(t, m, "uuid-p1", key)
	rotated, err := m.OnSelfFenceRotate(ctx, &domain.SelfFenceRotateReq{NewProcessID: "uuid-p2"})
	require.NoError(t, err)
	require.Equal(t, domain.RotateApplied, rotated.Outcome)
	keyP2 := mustReserve(t, m, reserveRequest("uuid-p2", "l1", "t1", 1, 1))
	require.Equal(t, key, keyP2)
	mustCommit(t, m, "uuid-p2", keyP2)
	late, err := m.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "uuid-p1", Key: key})
	require.NoError(t, err)
	require.Equal(t, domain.SettleFenced, late.Outcome)
	require.False(t, late.Removed)
	ctrl, dom := m.Snapshot()
	require.Equal(t, "uuid-p2", ctrl.CurrentProcess)
	require.Equal(t, 2, ctrl.SlotPhase[key])
	entry, ok := dom.Active[key]
	require.True(t, ok)
	require.Equal(t, domain.PhaseRunning, entry.Phase)
	require.Equal(t, "uuid-p2", entry.ProcessID)
	assertCtrlDomainSync(t, ctrl, dom, key)
}

func TestMachine_SnapshotIsolationPreventsExternalMutation(t *testing.T) {
	m := newTestMachine(t, "uuid-p1", 2)
	key := mustReserve(t, m, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
	mustCommit(t, m, "uuid-p1", key)
	ctrl, dom := m.Snapshot()
	ctrl.SlotPhase[key] = 99
	ctrl.SlotOwner[key] = "attacker"
	ctrl.Completed[key] = true
	ctrl.ExecCount[key] = 99
	ctrl.CurrentProcess = "tampered"
	ctrl.ActiveCount = 42
	dom.ProcessID = "tampered"
	entry := dom.Active[key]
	entry.ProcessID = "attacker"
	entry.Phase = domain.PhaseReserving
	dom.Active[key] = entry
	dom.Active["evil"] = domain.ActiveEntry{Key: "evil", ProcessID: "attacker", Phase: domain.PhaseReserving}
	dom.Completed.Records = nil
	dom.PauseHandoffs.Entries = nil
	ctrl2, dom2 := m.Snapshot()
	require.Equal(t, "uuid-p1", ctrl2.CurrentProcess)
	require.Equal(t, 1, ctrl2.ActiveCount)
	require.Equal(t, 2, ctrl2.SlotPhase[key])
	require.Equal(t, "uuid-p1", ctrl2.SlotOwner[key])
	require.False(t, ctrl2.Completed[key])
	require.Equal(t, 1, ctrl2.ExecCount[key])
	require.Len(t, ctrl2.SlotPhase, 1)
	require.Equal(t, "uuid-p1", dom2.ProcessID)
	require.Len(t, dom2.Active, 1)
	require.Equal(t, "uuid-p1", dom2.Active[key].ProcessID)
	require.Equal(t, domain.PhaseRunning, dom2.Active[key].Phase)
	ctrl2.SlotPhase[key] = 77
	delete(ctrl2.ExecCount, key)
	ctrl3, _ := m.Snapshot()
	require.Equal(t, 2, ctrl3.SlotPhase[key])
	require.Equal(t, 1, ctrl3.ExecCount[key])
}

func TestMachine_StaleAndEmptyProcessIDParityAcrossAllEndpoints(t *testing.T) {
	ctx := context.Background()
	m := newTestMachine(t, "uuid-p1", 2)
	rotated, err := m.OnSelfFenceRotate(ctx, &domain.SelfFenceRotateReq{NewProcessID: "uuid-p2"})
	require.NoError(t, err)
	require.Equal(t, domain.RotateApplied, rotated.Outcome)
	keyA := mustReserve(t, m, reserveRequest("uuid-p2", "l1", "t1", 1, 1))
	mustCommit(t, m, "uuid-p2", keyA)
	keyB := mustReserve(t, m, reserveRequest("uuid-p2", "l2", "t2", 1, 2))
	paused, err := m.OnRequestPause(ctx, controlRequest("uuid-p2", "l1", "t1", 1, 1))
	require.NoError(t, err)
	require.Equal(t, domain.ControlMatched, paused.Outcome)
	require.EqualValues(t, 1, paused.PauseEpoch)

	beforeCtrl, beforeDom := m.Snapshot()
	begin, err := m.OnBeginReserve(ctx, reserveRequest("uuid-p1", "l3", "t3", 1, 3))
	require.NoError(t, err)
	require.Equal(t, domain.ReserveStaleProcess, begin.Outcome)
	commit, err := m.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "uuid-p1", Key: keyA})
	require.NoError(t, err)
	require.Equal(t, domain.CommitFenced, commit.Outcome)
	rollback, err := m.OnRollbackReserve(ctx, &domain.RollbackReserveReq{ProcessID: "uuid-p1", Key: keyB})
	require.NoError(t, err)
	require.Equal(t, domain.RollbackIgnored, rollback.Outcome)
	abort, err := m.OnRequestAbort(ctx, controlRequest("uuid-p1", "l1", "t1", 1, 1))
	require.NoError(t, err)
	require.Equal(t, domain.ControlStaleProcess, abort.Outcome)
	pause, err := m.OnRequestPause(ctx, controlRequest("uuid-p1", "l1", "t1", 1, 1))
	require.NoError(t, err)
	require.Equal(t, domain.ControlStaleProcess, pause.Outcome)
	settle, err := m.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "uuid-p1", Key: keyA})
	require.NoError(t, err)
	require.Equal(t, domain.SettleFenced, settle.Outcome)
	ping, err := m.OnCheckPing(ctx, &domain.CheckPingReq{ProcessID: "uuid-p1"})
	require.NoError(t, err)
	require.Equal(t, domain.ControlStaleProcess, ping.Outcome)
	checkpoint, err := m.OnRecordPauseCheckpoint(ctx, &domain.RecordPauseCheckpointReq{
		ProcessID:  "uuid-p1",
		Key:        keyA,
		PauseEpoch: 1,
		Accepted:   true,
	})
	require.NoError(t, err)
	require.Equal(t, domain.CheckpointIgnored, checkpoint.Outcome)
	decision, err := m.OnCheckDecisionTarget(ctx, &domain.DecisionTargetReq{
		ProcessID:  "uuid-p1",
		LeaseID:    "l1",
		TaskID:     "t1",
		Generation: 1,
		Attempt:    1,
	})
	require.NoError(t, err)
	require.Equal(t, domain.ControlStaleProcess, decision.Outcome)
	afterCtrl, afterDom := m.Snapshot()
	require.Equal(t, beforeCtrl, afterCtrl)
	require.Equal(t, beforeDom, afterDom)

	beforeCtrl, beforeDom = m.Snapshot()
	emptyBegin, err := m.OnBeginReserve(ctx, reserveRequest("", "l3", "t3", 1, 3))
	require.NoError(t, err)
	require.Equal(t, domain.ReserveStaleProcess, emptyBegin.Outcome)
	emptyCommit, err := m.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "", Key: keyA})
	require.NoError(t, err)
	require.Equal(t, domain.CommitFenced, emptyCommit.Outcome)
	emptyRollback, err := m.OnRollbackReserve(ctx, &domain.RollbackReserveReq{ProcessID: "", Key: keyB})
	require.NoError(t, err)
	require.Equal(t, domain.RollbackIgnored, emptyRollback.Outcome)
	emptyCheckpoint, err := m.OnRecordPauseCheckpoint(ctx, &domain.RecordPauseCheckpointReq{
		ProcessID:  "",
		Key:        keyA,
		PauseEpoch: 1,
		Accepted:   true,
	})
	require.NoError(t, err)
	require.Equal(t, domain.CheckpointIgnored, emptyCheckpoint.Outcome)
	emptySettle, err := m.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "", Key: keyA})
	require.NoError(t, err)
	require.Equal(t, domain.SettleFenced, emptySettle.Outcome)
	afterCtrl, afterDom = m.Snapshot()
	require.Equal(t, beforeCtrl, afterCtrl)
	require.Equal(t, beforeDom, afterDom)

	m2 := newTestMachine(t, "uuid-p2", 2)
	activeA := mustReserve(t, m2, reserveRequest("uuid-p2", "la", "ta", 1, 1))
	mustCommit(t, m2, "uuid-p2", activeA)
	activeB := mustReserve(t, m2, reserveRequest("uuid-p2", "lb", "tb", 1, 2))
	mustCommit(t, m2, "uuid-p2", activeB)
	emptyPing, err := m2.OnCheckPing(ctx, &domain.CheckPingReq{ProcessID: ""})
	require.NoError(t, err)
	require.Equal(t, domain.ControlMatched, emptyPing.Outcome)
	require.Equal(t, 2, emptyPing.ActiveCount)
	emptyAbort, err := m2.OnRequestAbort(ctx, controlRequest("", "la", "ta", 1, 1))
	require.NoError(t, err)
	require.Equal(t, domain.ControlMatched, emptyAbort.Outcome)
	require.Equal(t, activeA, emptyAbort.MatchedKey)
	emptyPause, err := m2.OnRequestPause(ctx, controlRequest("", "lb", "tb", 1, 2))
	require.NoError(t, err)
	require.Equal(t, domain.ControlMatched, emptyPause.Outcome)
	require.Equal(t, activeB, emptyPause.MatchedKey)
	require.EqualValues(t, 1, emptyPause.PauseEpoch)
	emptyDecision, err := m2.OnCheckDecisionTarget(ctx, &domain.DecisionTargetReq{
		ProcessID:  "",
		LeaseID:    "la",
		TaskID:     "ta",
		Generation: 1,
		Attempt:    1,
	})
	require.NoError(t, err)
	require.Equal(t, domain.ControlMatched, emptyDecision.Outcome)
	require.Equal(t, activeA, emptyDecision.MatchedKey)
	ctrl, dom := m2.Snapshot()
	require.True(t, ctrl.SlotAborted[activeA])
	require.True(t, ctrl.SlotPaused[activeB])
	require.True(t, dom.Active[activeA].Aborted)
	require.True(t, dom.Active[activeB].Paused)
	assertCtrlDomainSync(t, ctrl, dom, activeA)
	assertCtrlDomainSync(t, ctrl, dom, activeB)
}

func TestMachine_SequentialRequestReuseCannotSmuggleStaleKey(t *testing.T) {
	m := newTestMachine(t, "uuid-p1", 2)
	ctx := context.Background()
	reserveReq := reserveRequest("uuid-p1", "l1", "t1", 1, 1)
	first, err := m.OnBeginReserve(ctx, reserveReq)
	require.NoError(t, err)
	require.Equal(t, domain.ReserveAccepted, first.Outcome)
	require.Equal(t, "lease:l1", first.Key)
	require.Equal(t, "lease:l1", reserveReq.Key)
	reserveReq.LeaseID = "l2"
	reserveReq.TaskID = "t2"
	second, err := m.OnBeginReserve(ctx, reserveReq)
	require.NoError(t, err)
	require.Equal(t, domain.ReserveAccepted, second.Outcome)
	require.Equal(t, "lease:l2", second.Key)
	require.Equal(t, "lease:l2", reserveReq.Key)
	ctrl, dom := m.Snapshot()
	require.Equal(t, 2, ctrl.ActiveCount)
	require.Equal(t, 1, ctrl.SlotPhase["lease:l1"])
	require.Equal(t, 1, ctrl.SlotPhase["lease:l2"])
	assertCtrlDomainSync(t, ctrl, dom, "lease:l1")
	assertCtrlDomainSync(t, ctrl, dom, "lease:l2")

	controlReq := controlRequest("uuid-p1", "l1", "t1", 1, 1)
	aborted, err := m.OnRequestAbort(ctx, controlReq)
	require.NoError(t, err)
	require.Equal(t, domain.ControlMatched, aborted.Outcome)
	require.Equal(t, "lease:l1", aborted.MatchedKey)
	require.Equal(t, "lease:l1", controlReq.Key)
	controlReq.LeaseID = "l2"
	controlReq.TaskID = "t2"
	secondPause, err := m.OnRequestPause(ctx, controlReq)
	require.NoError(t, err)
	require.Equal(t, domain.ControlMatched, secondPause.Outcome)
	require.Equal(t, "lease:l2", secondPause.MatchedKey)
	require.Equal(t, "lease:l2", controlReq.Key)
	ctrl, dom = m.Snapshot()
	require.True(t, ctrl.SlotAborted["lease:l1"])
	require.False(t, ctrl.SlotPaused["lease:l1"])
	require.True(t, ctrl.SlotPaused["lease:l2"])
	require.False(t, ctrl.SlotAborted["lease:l2"])
	assertCtrlDomainSync(t, ctrl, dom, "lease:l1")
	assertCtrlDomainSync(t, ctrl, dom, "lease:l2")

	beforeCtrl, beforeDom := m.Snapshot()
	controlReq.LeaseID = "missing-lease"
	controlReq.TaskID = "missing-task"
	missing, err := m.OnRequestAbort(ctx, controlReq)
	require.NoError(t, err)
	require.Equal(t, domain.ControlNotFound, missing.Outcome)
	require.Empty(t, missing.MatchedKey)
	require.Empty(t, controlReq.Key)
	afterCtrl, afterDom := m.Snapshot()
	require.Equal(t, beforeCtrl, afterCtrl)
	require.Equal(t, beforeDom, afterDom)
}

func TestMachine_CompletedRetentionWindowMatchesDomainLedger(t *testing.T) {
	m, err := NewMachine("uuid-p1", 1, 1)
	require.NoError(t, err)
	t.Cleanup(m.Close)
	ctx := context.Background()

	assertSync := func(wantOrder []string) {
		t.Helper()
		ctrl, dom := m.Snapshot()
		require.Equal(t, wantOrder, dom.Completed.RetainedKeys())
		require.Equal(t, dom.Completed.RetainedKeys(), ctrl.CompletedOrder)
		keys := make([]string, 0, len(ctrl.Completed))
		for key, completed := range ctrl.Completed {
			if completed {
				keys = append(keys, key)
			}
		}
		require.ElementsMatch(t, dom.Completed.RetainedKeys(), keys)
		for _, key := range dom.Completed.RetainedKeys() {
			require.True(t, ctrl.Completed[key])
			require.Equal(t, "uuid-p1", ctrl.CompletedOwner[key])
		}
		require.Equal(t, dom.ExecCount, ctrl.ExecCount)
	}
	complete := func(lease, task string, attempt uint64) string {
		t.Helper()
		key := mustReserve(t, m, reserveRequest("uuid-p1", lease, task, 1, attempt))
		mustCommit(t, m, "uuid-p1", key)
		settle, settleErr := m.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "uuid-p1", Key: key})
		require.NoError(t, settleErr)
		require.Equal(t, domain.SettleCompleted, settle.Outcome)
		return key
	}

	key1 := complete("l1", "t1", 1)
	assertSync([]string{"lease:l1"})
	key2 := complete("l2", "t2", 2)
	assertSync([]string{"lease:l2"})
	ctrl, dom := m.Snapshot()
	require.NotContains(t, ctrl.Completed, key1)
	require.NotContains(t, ctrl.CompletedOwner, key1)
	require.Equal(t, 1, ctrl.ExecCount[key1])
	require.Equal(t, 1, dom.ExecCount[key1])
	require.True(t, ctrl.Completed[key2])

	replay, err := m.OnBeginReserve(ctx, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
	require.NoError(t, err)
	require.Equal(t, domain.ReserveDuplicate, replay.Outcome)
	require.True(t, replay.Duplicate)
	require.Equal(t, key1, replay.Key)
	ctrl, dom = m.Snapshot()
	require.Equal(t, 1, ctrl.ExecCount[key1])
	require.Equal(t, 1, dom.ExecCount[key1])
	require.Zero(t, ctrl.ActiveCount)
	require.Empty(t, dom.Active)
	assertSync([]string{"lease:l2"})

	abortKey := mustReserve(t, m, reserveRequest("uuid-p1", "l3", "t3", 1, 1))
	abort, err := m.OnRequestAbort(ctx, controlRequest("uuid-p1", "l3", "t3", 1, 1))
	require.NoError(t, err)
	require.Equal(t, domain.ControlMatched, abort.Outcome)
	commitAborted, err := m.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "uuid-p1", Key: abortKey})
	require.NoError(t, err)
	require.Equal(t, domain.CommitAborted, commitAborted.Outcome)
	assertSync([]string{"lease:l3"})
	ctrl, dom = m.Snapshot()
	require.NotContains(t, ctrl.Completed, key2)
	require.NotContains(t, ctrl.CompletedOwner, key2)
	require.Equal(t, 1, ctrl.ExecCount[key2])
	require.Equal(t, 1, dom.ExecCount[key2])

	replayEvicted, err := m.OnBeginReserve(ctx, reserveRequest("uuid-p1", "l2", "t2", 1, 2))
	require.NoError(t, err)
	require.Equal(t, domain.ReserveDuplicate, replayEvicted.Outcome)
	require.True(t, replayEvicted.Duplicate)
	require.Equal(t, key2, replayEvicted.Key)
	ctrl, dom = m.Snapshot()
	require.Equal(t, 1, ctrl.ExecCount[key2])
	require.Equal(t, 1, dom.ExecCount[key2])
	require.Zero(t, ctrl.ActiveCount)
	require.Empty(t, dom.Active)
	assertSync([]string{"lease:l3"})
}

func TestMachine_DefaultLedgerLimitNormalizesAligned(t *testing.T) {
	m := newTestMachine(t, "uuid-p1", 1)
	ctrl, dom := m.Snapshot()
	require.Equal(t, domain.DefaultLedgerLimit, ctrl.LedgerLimit)
	require.Equal(t, domain.DefaultLedgerLimit, dom.Completed.Limit)
}

func TestMachine_WithTLATraceSerializationCompatibility(t *testing.T) {
	m := newTestMachine(t, "uuid-p1", 2)
	ctx := context.Background()
	assertSerializable := func() {
		t.Helper()
		ctrl, dom := m.Snapshot()
		ctrlJSON, err := json.Marshal(ctrl)
		require.NoError(t, err)
		require.NotEmpty(t, ctrlJSON)
		domJSON, err := json.Marshal(dom)
		require.NoError(t, err)
		require.NotEmpty(t, domJSON)
	}
	assertSerializable()
	key := mustReserve(t, m, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
	assertSerializable()
	mustCommit(t, m, "uuid-p1", key)
	assertSerializable()
	paused, err := m.OnRequestPause(ctx, controlRequest("uuid-p1", "l1", "t1", 1, 1))
	require.NoError(t, err)
	require.Equal(t, domain.ControlMatched, paused.Outcome)
	assertSerializable()
	checkpoint, err := m.OnRecordPauseCheckpoint(ctx, &domain.RecordPauseCheckpointReq{
		ProcessID:  "uuid-p1",
		Key:        key,
		PauseEpoch: 1,
		Accepted:   true,
	})
	require.NoError(t, err)
	require.Equal(t, domain.CheckpointRecorded, checkpoint.Outcome)
	assertSerializable()
	duplicate, err := m.OnBeginReserve(ctx, reserveRequest("uuid-p1", "l1", "t1", 1, 1))
	require.NoError(t, err)
	require.Equal(t, domain.ReserveDuplicate, duplicate.Outcome)
	assertSerializable()
	key2 := mustReserve(t, m, reserveRequest("uuid-p1", "l2", "t2", 1, 2))
	mustCommit(t, m, "uuid-p1", key2)
	assertSerializable()
	completed, err := m.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "uuid-p1", Key: key2})
	require.NoError(t, err)
	require.Equal(t, domain.SettleCompleted, completed.Outcome)
	assertSerializable()
	retainedSettle, err := m.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "uuid-p1", Key: key})
	require.NoError(t, err)
	require.Equal(t, domain.SettleCompleted, retainedSettle.Outcome)
	assertSerializable()
	rotated, err := m.OnSelfFenceRotate(ctx, &domain.SelfFenceRotateReq{NewProcessID: "uuid-p2"})
	require.NoError(t, err)
	require.Equal(t, domain.RotateApplied, rotated.Outcome)
	assertSerializable()
}
