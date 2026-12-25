// Package workerstate wires the generated TaskWorkerActor memory machine to
// the slice-256 pure domain helpers in nib/worker/gen/workerstate/domain.
package workerstate

import (
	"context"
	"fmt"
	"strings"

	"github.com/lonegunmanb/sofa/nib/turnrt"
	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
)

// WorkerStateDomain must stay a real type alias (with =) so actorrt.CloneDomain
// hits domain.State.Clone() instead of falling back to a lossy JSON round-trip
// that would drop unexported index maps.
type WorkerStateDomain = domain.State

// WorkerStateLogic adapts the pure domain functions to the generated
// WorkerStateDomainLogic cut-point boundary. It holds zero mutable state.
type WorkerStateLogic struct{}

var _ WorkerStateDomainLogic = (*WorkerStateLogic)(nil)
var _ TransactionalWorkerStateDomainLogic = (*WorkerStateLogic)(nil)

// IsActorDomainLogic marks WorkerStateLogic as an actor domain logic provider.
func (*WorkerStateLogic) IsActorDomainLogic() {}

// IsTransactionalDomainLogic opts WorkerStateLogic into the live journaled
// domain contract because it mutates the domain only through transaction-aware
// domain helpers.
func (*WorkerStateLogic) IsTransactionalDomainLogic() {}

// Init canonicalizes the requested process ID on the shared request before
// applying the one-shot transition so the domain state and the generated
// control projection record the same identity.
func (*WorkerStateLogic) Init(_ WorkerStateCtrl, dom WorkerStateDomain, req *domain.InitReq) (WorkerStateDomain, InitOutcome, *domain.InitResp, error) {
	req.ProcessID = strings.TrimSpace(req.ProcessID)
	outcome, resp := domain.Init(&dom, *req)
	return dom, InitOutcome(outcome), &resp, nil
}

// BeginReserve clears any smuggled stale request key, applies the reserve
// transition and refills the matched active key onto the request so the
// generated control projection targets the same slot.
func (*WorkerStateLogic) BeginReserve(_ WorkerStateCtrl, dom WorkerStateDomain, req *domain.BeginReserveReq) (WorkerStateDomain, ReserveOutcome, *domain.BeginReserveResp, error) {
	req.Key = ""
	outcome, resp := domain.BeginReserve(&dom, *req)
	req.Key = resp.Key
	return dom, ReserveOutcome(outcome), &resp, nil
}

// BeginShutdown applies the draining transition and projects its outcome.
func (*WorkerStateLogic) BeginShutdown(_ WorkerStateCtrl, dom WorkerStateDomain, req *domain.BeginShutdownReq) (WorkerStateDomain, ShutdownOutcome, *domain.BeginShutdownResp, error) {
	outcome, resp := domain.BeginShutdown(&dom, *req)
	return dom, ShutdownOutcome(outcome), &resp, nil
}

// CommitLaunch applies the commit transition and projects its outcome.
func (*WorkerStateLogic) CommitLaunch(_ WorkerStateCtrl, dom WorkerStateDomain, req *domain.CommitLaunchReq) (WorkerStateDomain, CommitOutcome, *domain.CommitLaunchResp, error) {
	outcome, resp := domain.CommitLaunch(&dom, *req)
	return dom, CommitOutcome(outcome), &resp, nil
}

// RollbackReserve applies the rollback transition and projects its outcome.
func (*WorkerStateLogic) RollbackReserve(_ WorkerStateCtrl, dom WorkerStateDomain, req *domain.RollbackReserveReq) (WorkerStateDomain, RollbackOutcome, *domain.RollbackReserveResp, error) {
	outcome, resp := domain.RollbackReserve(&dom, *req)
	return dom, RollbackOutcome(outcome), &resp, nil
}

// RequestAbort clears any smuggled stale request key, applies the abort
// transition and refills the matched active key for the control projection.
func (*WorkerStateLogic) RequestAbort(_ WorkerStateCtrl, dom WorkerStateDomain, req *domain.ControlReq) (WorkerStateDomain, ControlOutcome, *domain.ControlResp, error) {
	req.Key = ""
	outcome, resp := domain.RequestAbort(&dom, *req)
	req.Key = resp.MatchedKey
	return dom, ControlOutcome(outcome), &resp, nil
}

// RequestPause clears any smuggled stale request key, applies the pause
// transition and refills the matched active key for the control projection.
func (*WorkerStateLogic) RequestPause(_ WorkerStateCtrl, dom WorkerStateDomain, req *domain.ControlReq) (WorkerStateDomain, ControlOutcome, *domain.ControlResp, error) {
	req.Key = ""
	outcome, resp := domain.RequestPause(&dom, *req)
	req.Key = resp.MatchedKey
	return dom, ControlOutcome(outcome), &resp, nil
}

// SettleActive applies the settle transition and projects its outcome.
func (*WorkerStateLogic) SettleActive(_ WorkerStateCtrl, dom WorkerStateDomain, req *domain.SettleActiveReq) (WorkerStateDomain, SettleOutcome, *domain.SettleActiveResp, error) {
	outcome, resp := domain.SettleActive(&dom, *req)
	return dom, SettleOutcome(outcome), &resp, nil
}

// SelfFenceRotate canonicalizes the requested new process ID on the shared
// request before applying the transition so the domain state and the generated
// control projection rotate to the same identity.
func (*WorkerStateLogic) SelfFenceRotate(_ WorkerStateCtrl, dom WorkerStateDomain, req *domain.SelfFenceRotateReq) (WorkerStateDomain, RotateOutcome, *domain.SelfFenceRotateResp, error) {
	req.NewProcessID = strings.TrimSpace(req.NewProcessID)
	outcome, resp := domain.SelfFenceRotate(&dom, *req)
	return dom, RotateOutcome(outcome), &resp, nil
}

// QueryCheckPing is a read-only passthrough to the pure domain check.
func (*WorkerStateLogic) QueryCheckPing(_ WorkerStateCtrl, dom WorkerStateDomain, req *domain.CheckPingReq) (*domain.CheckPingResp, error) {
	_, resp := domain.CheckPing(&dom, *req)
	return &resp, nil
}

// RecordPauseCheckpoint is a passthrough to the pure domain checkpoint recorder.
func (*WorkerStateLogic) RecordPauseCheckpoint(_ WorkerStateCtrl, dom WorkerStateDomain, req *domain.RecordPauseCheckpointReq) (WorkerStateDomain, *domain.RecordPauseCheckpointResp, error) {
	_, resp := domain.RecordPauseCheckpoint(&dom, *req)
	return dom, &resp, nil
}

// QueryCheckDecisionTarget is a read-only passthrough to the pure domain
// decision-target check.
func (*WorkerStateLogic) QueryCheckDecisionTarget(_ WorkerStateCtrl, dom WorkerStateDomain, req *domain.DecisionTargetReq) (*domain.DecisionTargetResp, error) {
	_, resp := domain.CheckDecisionTarget(&dom, *req)
	return &resp, nil
}

// LookupPauseHandoff is a narrow read-only live query that returns one retained
// pause handoff outcome and the current process ID without cloning state.
func (a *TaskWorkerActor) LookupPauseHandoff(key domain.PauseHandoffKey) (domain.PauseHandoffResult, string, bool) {
	var (
		result    domain.PauseHandoffResult
		processID string
		found     bool
	)
	err := a.rt.ReadOnlyView(func(turn *turnrt.Turn[WorkerStateCtrl, WorkerStateDomain]) error {
		dom := turn.ReadDomain()
		result, found = dom.PauseHandoffs.Lookup(key)
		processID = dom.ProcessID
		return nil
	})
	if err != nil {
		return domain.PauseHandoffResult{}, "", false
	}
	return result, processID, found
}

// NewMachine builds a TaskWorkerActor and runs OnInit with the configured
// identity, concurrency ceiling and ledger limit. The configured identity is
// canonicalized so MachineID and both state projections share the same process
// identity. A rejected or failing init closes the actor before returning an
// error.
func NewMachine(processID string, maxConcurrency, ledgerLimit int) (*TaskWorkerActor, error) {
	processID = strings.TrimSpace(processID)
	actor, err := NewTaskWorkerActor(turnrt.Config[WorkerStateCtrl, WorkerStateDomain]{
		MachineType: "TaskWorkerActor",
		MachineID:   processID,
	}, &WorkerStateLogic{})
	if err != nil {
		return nil, err
	}
	resp, err := actor.OnInit(context.Background(), &domain.InitReq{
		ProcessID:      processID,
		MaxConcurrency: maxConcurrency,
		LedgerLimit:    ledgerLimit,
	})
	if err != nil {
		actor.Close()
		return nil, err
	}
	if resp == nil || resp.Outcome != domain.InitApplied {
		actor.Close()
		return nil, fmt.Errorf("workerstate: init for process %q rejected", processID)
	}
	return actor, nil
}
