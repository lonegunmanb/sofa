package workerstate

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/turnrt"
	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
)

type pauseSettleFail151Logic struct {
	WorkerStateDomainLogic
	mode string
}

var _ TransactionalWorkerStateDomainLogic = (*pauseSettleFail151Logic)(nil)

func (*pauseSettleFail151Logic) IsTransactionalDomainLogic() {}

func (l *pauseSettleFail151Logic) SettleActive(ctrl WorkerStateCtrl, dom WorkerStateDomain, req *domain.SettleActiveReq) (WorkerStateDomain, SettleOutcome, *domain.SettleActiveResp, error) {
	next, outcome, resp, err := l.WorkerStateDomainLogic.SettleActive(ctrl, dom, req)
	if err != nil {
		return next, outcome, resp, err
	}
	switch l.mode {
	case "error":
		return next, outcome, resp, errors.New("injected settle failure")
	case "panic":
		panic("injected settle panic")
	}
	return next, outcome, resp, nil
}

type copyContract151Logic struct {
	WorkerStateDomainLogic
	mode string
}

func (l *copyContract151Logic) BeginReserve(ctrl WorkerStateCtrl, dom WorkerStateDomain, req *domain.BeginReserveReq) (WorkerStateDomain, ReserveOutcome, *domain.BeginReserveResp, error) {
	dom.Active["lease:direct"] = domain.ActiveEntry{
		Key:        "lease:direct",
		ProcessID:  "p1",
		LeaseID:    "direct",
		TaskID:     "t-direct",
		Generation: 1,
		Attempt:    99,
		Phase:      domain.PhaseReserving,
	}
	next, outcome, resp, err := l.WorkerStateDomainLogic.BeginReserve(ctrl, dom, req)
	if err != nil {
		return next, outcome, resp, err
	}
	switch l.mode {
	case "error":
		return next, outcome, resp, errors.New("injected copy-contract failure")
	case "panic":
		panic("injected copy-contract panic")
	}
	return next, outcome, resp, nil
}

func seedPausedAttempt151(t *testing.T, actor *TaskWorkerActor, leaseID, taskID string, attempt uint64) string {
	t.Helper()
	ctx := context.Background()
	resp, err := actor.OnBeginReserve(ctx, reserveRequest("p1", leaseID, taskID, 1, attempt))
	require.NoError(t, err)
	require.Equal(t, domain.ReserveAccepted, resp.Outcome)
	commit, err := actor.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "p1", Key: resp.Key})
	require.NoError(t, err)
	require.Equal(t, domain.CommitAccepted, commit.Outcome)
	paused, err := actor.OnRequestPause(ctx, controlRequest("p1", leaseID, taskID, 1, attempt))
	require.NoError(t, err)
	require.Equal(t, domain.ControlMatched, paused.Outcome)
	checkpoint, err := actor.OnRecordPauseCheckpoint(ctx, &domain.RecordPauseCheckpointReq{
		ProcessID:  "p1",
		Key:        resp.Key,
		PauseEpoch: paused.PauseEpoch,
		Accepted:   true,
	})
	require.NoError(t, err)
	require.Equal(t, domain.CheckpointRecorded, checkpoint.Outcome)
	return resp.Key
}

func TestWorkerStateActor_PauseLedgerEvictionRollbackPreservesCommittedHandoffs(t *testing.T) {
	logic := &pauseSettleFail151Logic{WorkerStateDomainLogic: &WorkerStateLogic{}}
	actor, err := NewTaskWorkerActor(turnrt.Config[WorkerStateCtrl, WorkerStateDomain]{
		MachineType: "TaskWorkerActor", MachineID: "p1",
	}, logic)
	require.NoError(t, err)
	t.Cleanup(actor.Close)
	ctx := context.Background()
	_, err = actor.OnInit(ctx, &domain.InitReq{ProcessID: "p1", MaxConcurrency: 4, LedgerLimit: 2})
	require.NoError(t, err)

	for i := 1; i <= 2; i++ {
		key := seedPausedAttempt151(t, actor, fmt.Sprintf("l%d", i), fmt.Sprintf("t%d", i), uint64(i))
		settle, err := actor.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "p1", Key: key})
		require.NoError(t, err)
		require.Equal(t, domain.SettleCompleted, settle.Outcome)
		require.NotNil(t, settle.Handoff)
		require.True(t, settle.Handoff.Accepted)
	}
	key3 := seedPausedAttempt151(t, actor, "l3", "t3", 3)

	assertRetained := func(t *testing.T) {
		t.Helper()
		for i := 1; i <= 2; i++ {
			leaseID := fmt.Sprintf("l%d", i)
			taskID := fmt.Sprintf("t%d", i)
			resp, err := actor.OnRequestPause(ctx, controlRequest("p1", leaseID, taskID, 1, uint64(i)))
			require.NoError(t, err)
			require.Equal(t, domain.ControlRetained, resp.Outcome, "attempt %d", i)
			require.NotNil(t, resp.Retained)
			require.True(t, resp.Retained.Accepted)
			require.Equal(t, domain.HTTPStatusOK, resp.Retained.HTTPStatus)
		}
	}
	assertRetained(t)
	beforeCtrl, beforeDom := actor.Snapshot()
	require.Len(t, beforeDom.PauseHandoffs.Entries, 2)

	for _, mode := range []string{"error", "panic"} {
		t.Run(mode, func(t *testing.T) {
			logic.mode = mode
			req := &domain.SettleActiveReq{ProcessID: "p1", Key: key3}
			if mode == "error" {
				_, err := actor.OnSettleActive(ctx, req)
				require.EqualError(t, err, "injected settle failure")
			} else {
				require.PanicsWithValue(t, "injected settle panic", func() {
					_, _ = actor.OnSettleActive(ctx, req)
				})
			}
			logic.mode = ""
			afterCtrl, afterDom := actor.Snapshot()
			require.Equal(t, beforeCtrl, afterCtrl)
			require.Equal(t, beforeDom, afterDom)
			assertRetained(t)
			ping, err := actor.OnCheckPing(ctx, &domain.CheckPingReq{ProcessID: "p1"})
			require.NoError(t, err)
			require.Equal(t, 1, ping.ActiveCount)
			afterCtrl, afterDom = actor.Snapshot()
			require.Equal(t, beforeCtrl, afterCtrl)
			require.Equal(t, beforeDom, afterDom)
		})
	}
}

func TestWorkerStateActor_NonTransactionalLogicReceivesIsolatedDomainCopy(t *testing.T) {
	logic := &copyContract151Logic{WorkerStateDomainLogic: &WorkerStateLogic{}}
	actor, err := NewTaskWorkerActor(turnrt.Config[WorkerStateCtrl, WorkerStateDomain]{
		MachineType: "TaskWorkerActor", MachineID: "p1",
	}, logic)
	require.NoError(t, err)
	t.Cleanup(actor.Close)
	ctx := context.Background()
	_, err = actor.OnInit(ctx, &domain.InitReq{ProcessID: "p1", MaxConcurrency: 4, LedgerLimit: 2})
	require.NoError(t, err)
	beforeCtrl, beforeDom := actor.Snapshot()

	for _, mode := range []string{"error", "panic"} {
		t.Run(mode, func(t *testing.T) {
			logic.mode = mode
			req := reserveRequest("p1", "l1", "t1", 1, 1)
			if mode == "error" {
				_, err := actor.OnBeginReserve(ctx, req)
				require.EqualError(t, err, "injected copy-contract failure")
			} else {
				require.PanicsWithValue(t, "injected copy-contract panic", func() {
					_, _ = actor.OnBeginReserve(ctx, req)
				})
			}
			logic.mode = ""
			afterCtrl, afterDom := actor.Snapshot()
			require.Equal(t, beforeCtrl, afterCtrl)
			require.Equal(t, beforeDom, afterDom)
			require.Empty(t, afterDom.Active)
			ping, err := actor.OnCheckPing(ctx, &domain.CheckPingReq{ProcessID: "p1"})
			require.NoError(t, err)
			require.Equal(t, 0, ping.ActiveCount)
		})
	}
}

type failing151Logic struct {
	WorkerStateDomainLogic
	mode string
}

func (l *failing151Logic) BeginReserve(ctrl WorkerStateCtrl, dom WorkerStateDomain, req *domain.BeginReserveReq) (WorkerStateDomain, ReserveOutcome, *domain.BeginReserveResp, error) {
	next, outcome, resp, err := l.WorkerStateDomainLogic.BeginReserve(ctrl, dom, req)
	if err != nil {
		return next, outcome, resp, err
	}
	if l.mode == "error" {
		return next, outcome, resp, errors.New("injected begin reserve failure")
	}
	if l.mode == "panic" {
		panic("injected begin reserve panic")
	}
	return next, outcome, resp, nil
}

func TestWorkerStateActor_AtomicDomainRollbackOnErrorAndPanic(t *testing.T) {
	logic := &failing151Logic{WorkerStateDomainLogic: &WorkerStateLogic{}}
	actor, err := NewTaskWorkerActor(turnrt.Config[WorkerStateCtrl, WorkerStateDomain]{
		MachineType: "TaskWorkerActor", MachineID: "p1",
	}, logic)
	if err != nil {
		t.Fatalf("construct actor: %v", err)
	}
	t.Cleanup(actor.Close)
	ctx := context.Background()
	if _, err := actor.OnInit(ctx, &domain.InitReq{ProcessID: "p1", MaxConcurrency: 4, LedgerLimit: 2}); err != nil {
		t.Fatalf("init: %v", err)
	}

	beforeCtrl, beforeDom := actor.Snapshot()
	for _, mode := range []string{"error", "panic"} {
		logic.mode = mode
		req := &domain.BeginReserveReq{
			ProcessID: "p1", LeaseID: "l-" + mode, TaskID: "t-" + mode,
			Generation: 1, Attempt: 1, ExecutorSupported: true,
		}
		if mode == "error" {
			if _, err := actor.OnBeginReserve(ctx, req); err == nil || err.Error() != "injected begin reserve failure" {
				t.Fatalf("mode=%s err=%v", mode, err)
			}
		} else {
			func() {
				defer func() {
					if recovered := recover(); recovered != "injected begin reserve panic" {
						t.Fatalf("mode=%s panic=%v", mode, recovered)
					}
				}()
				_, _ = actor.OnBeginReserve(ctx, req)
			}()
		}
		afterCtrl, afterDom := actor.Snapshot()
		if !reflect.DeepEqual(beforeCtrl, afterCtrl) || !reflect.DeepEqual(beforeDom, afterDom) {
			t.Fatalf("mode=%s state not rolled back: ctrl=%#v dom=%#v", mode, afterCtrl, afterDom)
		}
	}

	logic.mode = ""
	reserved, err := actor.OnBeginReserve(ctx, &domain.BeginReserveReq{
		ProcessID: "p1", LeaseID: "ok", TaskID: "t-ok",
		Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	if err != nil || reserved.Outcome != domain.ReserveAccepted {
		t.Fatalf("post-rollback reserve: outcome=%v err=%v", reserved, err)
	}
	ping, err := actor.OnCheckPing(ctx, &domain.CheckPingReq{ProcessID: "p1"})
	if err != nil || ping.ActiveCount != 1 {
		t.Fatalf("post-rollback ping: resp=%#v err=%v", ping, err)
	}
}

func applyActorRollbackMutations(turn *turnrt.Turn[WorkerStateCtrl, WorkerStateDomain]) error {
	nextCtrl := turn.WorkControl()
	turnrt.TxMapSet(turn, &nextCtrl.SlotPhase, "ghost", 1)
	turnrt.TxMapSet(turn, &nextCtrl.SlotOwner, "ghost", "p1")
	turnrt.TxMapSet(turn, &nextCtrl.CompletedOwner, "ghost", "p1")
	turnrt.TxSeqAppend(turn, &nextCtrl.CompletedOrder, "ghost")
	turn.SetWorkControl(nextCtrl)
	dom := turn.WorkDomain()
	outcome, _ := domain.BeginReserve(&dom, domain.BeginReserveReq{
		ProcessID: "p1", LeaseID: "ghost", TaskID: "ghost",
		Generation: 1, Attempt: 99, ExecutorSupported: true,
	})
	if outcome != domain.ReserveAccepted {
		return errors.New("unexpected ghost reserve outcome: " + string(outcome))
	}
	turn.SetWorkDomain(dom)
	return nil
}

func TestWorkerStateActor_AtomicCtrlAndDomainRollbackOnErrorAndPanic(t *testing.T) {
	actor, err := NewTaskWorkerActor(turnrt.Config[WorkerStateCtrl, WorkerStateDomain]{
		MachineType: "TaskWorkerActor", MachineID: "p1",
	}, &WorkerStateLogic{})
	if err != nil {
		t.Fatalf("construct actor: %v", err)
	}
	t.Cleanup(actor.Close)
	ctx := context.Background()
	if _, err := actor.OnInit(ctx, &domain.InitReq{ProcessID: "p1", MaxConcurrency: 4, LedgerLimit: 2}); err != nil {
		t.Fatalf("init: %v", err)
	}

	for _, mode := range []string{"error", "panic"} {
		mode := mode
		name := "Rollback_" + mode
		if err := actor.rt.RegisterAction(name, func(_ context.Context, turn *turnrt.Turn[WorkerStateCtrl, WorkerStateDomain], _ ...any) error {
			if err := applyActorRollbackMutations(turn); err != nil {
				return err
			}
			if mode == "panic" {
				panic("injected tx panic")
			}
			return errors.New("injected tx error")
		}); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
		beforeCtrl, beforeDom := actor.Snapshot()
		if mode == "error" {
			if err := actor.rt.Run(ctx, name); err == nil || err.Error() != "injected tx error" {
				t.Fatalf("mode=%s err=%v", mode, err)
			}
		} else {
			func() {
				defer func() {
					if recovered := recover(); recovered != "injected tx panic" {
						t.Fatalf("mode=%s panic=%v", mode, recovered)
					}
				}()
				_ = actor.rt.Run(ctx, name)
			}()
		}
		afterCtrl, afterDom := actor.Snapshot()
		if !reflect.DeepEqual(beforeCtrl, afterCtrl) || !reflect.DeepEqual(beforeDom, afterDom) {
			t.Fatalf("mode=%s tx state not rolled back: ctrl=%#v dom=%#v", mode, afterCtrl, afterDom)
		}
	}
}

func TestWorkerStateActor_ReadOnlyAndWriteTurnsSkipCloning(t *testing.T) {
	ctrlClones, domClones := 0, 0
	actor, err := NewTaskWorkerActor(turnrt.Config[WorkerStateCtrl, WorkerStateDomain]{
		MachineType: "TaskWorkerActor", MachineID: "p1",
		CloneCtrl: func(in WorkerStateCtrl) WorkerStateCtrl {
			ctrlClones++
			return cloneWorkerStateCtrl(in)
		},
		CloneDomain: func(in WorkerStateDomain) WorkerStateDomain {
			domClones++
			return cloneTaskWorkerActorDomain(in)
		},
	}, &WorkerStateLogic{})
	if err != nil {
		t.Fatalf("construct actor: %v", err)
	}
	t.Cleanup(actor.Close)
	ctx := context.Background()
	if _, err := actor.OnInit(ctx, &domain.InitReq{ProcessID: "p1", MaxConcurrency: 2, LedgerLimit: 4}); err != nil {
		t.Fatalf("init: %v", err)
	}
	ctrlClones, domClones = 0, 0

	if _, err := actor.OnCheckPing(ctx, &domain.CheckPingReq{ProcessID: "p1"}); err != nil {
		t.Fatalf("ping: %v", err)
	}
	if _, err := actor.OnCheckDecisionTarget(ctx, &domain.DecisionTargetReq{ProcessID: "p1", TaskID: "t1"}); err != nil {
		t.Fatalf("decision target: %v", err)
	}
	if ctrlClones != 0 || domClones != 0 {
		t.Fatalf("read-only turns cloned ctrl=%d dom=%d", ctrlClones, domClones)
	}

	reserved, err := actor.OnBeginReserve(ctx, &domain.BeginReserveReq{
		ProcessID: "p1", LeaseID: "l1", TaskID: "t1",
		Generation: 1, Attempt: 1, ExecutorSupported: true,
	})
	if err != nil || reserved.Outcome != domain.ReserveAccepted {
		t.Fatalf("reserve: resp=%#v err=%v", reserved, err)
	}
	committed, err := actor.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "p1", Key: reserved.Key})
	if err != nil || committed.Outcome != domain.CommitAccepted {
		t.Fatalf("commit: resp=%#v err=%v", committed, err)
	}
	settled, err := actor.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "p1", Key: reserved.Key})
	if err != nil || settled.Outcome != domain.SettleCompleted {
		t.Fatalf("settle: resp=%#v err=%v", settled, err)
	}
	if ctrlClones != 0 || domClones != 0 {
		t.Fatalf("write turns cloned ctrl=%d dom=%d", ctrlClones, domClones)
	}
}
