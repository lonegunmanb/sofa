// Package workerstate holds the formal TaskWorker state-machine specification
// consumed by `sofa-spec-gen`. This file is never imported by production code:
// it is the single source of truth that generates both
// nib/worker/gen/workerstate/{domain_iface.gen.go, task_worker_machine.gen.go}
// and the TLA+ model under verification/tla/generated/TaskWorker.
package workerstate

import (
	"github.com/lonegunmanb/sofa/nib/actorspec"
	domtypes "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
)

//sofa:actor name=TaskWorker type=TaskWorkerActor package=workerstate domain_type=WorkerStateDomain runtime=memory
//tla:model_set ProcessIDs = {p1, p2}
//tla:model_set NewProcessIDs = {p2}
//tla:model_set Keys = {a1, a2}
//tla:bound MaxMaxConcurrency = 1
//tla:bound MaxActiveCount = 2
//tla:bound MaxSlotPhase = 2
//tla:bound MaxExecCount = 2
//tla:bound MaxLedgerLimit = 2
//tla:bound MaxCompletedOrder = 2

type WorkerStateCtrl struct {
	Initialized        bool              `tla:"kind=Scalar, desc=Whether worker identity and capacity are initialized" json:"initialized"`
	Draining           bool              `tla:"kind=Scalar, desc=Whether worker is draining for graceful shutdown" json:"draining"`
	CurrentProcess     string            `tla:"kind=Scalar, values={none,p1,p2}, desc=Active process fencing identity" json:"current_process"`
	MaxConcurrency     int               `tla:"kind=Scalar, desc=Configured concurrency slot ceiling" json:"max_concurrency"`
	ActiveCount        int               `tla:"kind=Scalar, desc=Current RESERVING plus RUNNING slot count" json:"active_count"`
	SlotPhase          map[string]int    `tla:"kind=Map, elem=Keys, desc=Per-key active slot phase 0 EMPTY 1 RESERVING 2 RUNNING" json:"slot_phase"`
	SlotOwner          map[string]string `tla:"kind=Map, elem=Keys, values={none,p1,p2}, desc=Owning process of active slot" json:"slot_owner"`
	SlotAborted        map[string]bool   `tla:"kind=Map, elem=Keys, desc=Whether active slot was aborted" json:"slot_aborted"`
	SlotPaused         map[string]bool   `tla:"kind=Map, elem=Keys, desc=Whether active slot has pause requested" json:"slot_paused"`
	DrainEntryActive   map[string]bool   `tla:"kind=Map, elem=Keys, desc=Whether slot was already active when drain began" json:"drain_entry_active"`
	DrainExplicitAbort map[string]bool   `tla:"kind=Map, elem=Keys, desc=Whether slot was explicitly aborted by a control request" json:"drain_explicit_abort"`
	Completed          map[string]bool   `tla:"kind=Map, elem=Keys, desc=Current process completed dedup ledger" json:"completed"`
	CompletedOwner     map[string]string `tla:"kind=Map, elem=Keys, values={none,p1,p2}, desc=Owning process of completed ledger entry" json:"completed_owner"`
	ExecCount          map[string]int    `tla:"kind=Map, elem=Keys, desc=Execution count per key in current process epoch" json:"exec_count"`
	LedgerLimit        int               `tla:"kind=Scalar, desc=Configured completion ledger retention limit" json:"ledger_limit"`
	CompletedOrder     []string          `tla:"kind=Seq, elem=Keys, desc=Retained completed keys in oldest-first eviction order" json:"completed_order"`
}

type InitOutcome string

const (
	InitApplied  InitOutcome = "applied"
	InitRejected InitOutcome = "rejected"
)

type ReserveOutcome string

const (
	ReserveAccepted            ReserveOutcome = "accepted"
	ReserveDuplicate           ReserveOutcome = "duplicate"
	ReserveStaleProcess        ReserveOutcome = "stale_process"
	ReserveCapacityFull        ReserveOutcome = "capacity_full"
	ReserveUnsupportedExecutor ReserveOutcome = "unsupported_executor"
	ReserveInvalidInput        ReserveOutcome = "invalid_input"
	ReserveDraining            ReserveOutcome = "draining"
)

type CommitOutcome string

const (
	CommitAccepted CommitOutcome = "accepted"
	CommitFenced   CommitOutcome = "fenced"
	CommitAborted  CommitOutcome = "aborted"
	CommitMissing  CommitOutcome = "missing"
)

type RollbackOutcome string

const (
	RollbackReleased RollbackOutcome = "released"
	RollbackIgnored  RollbackOutcome = "ignored"
)

type ControlOutcome string

const (
	ControlMatched      ControlOutcome = "matched"
	ControlNotFound     ControlOutcome = "not_found"
	ControlStaleProcess ControlOutcome = "stale_process"
	ControlRetained     ControlOutcome = "retained"
	ControlAmbiguous    ControlOutcome = "ambiguous"
)

type SettleOutcome string

const (
	SettleCompleted  SettleOutcome = "completed"
	SettleSuppressed SettleOutcome = "suppressed"
	SettleFenced     SettleOutcome = "fenced"
	SettleNotFound   SettleOutcome = "not_found"
)

type RotateOutcome string

const (
	RotateApplied  RotateOutcome = "applied"
	RotateRejected RotateOutcome = "rejected"
)

type ShutdownOutcome string

const (
	ShutdownApplied  ShutdownOutcome = "applied"
	ShutdownRejected ShutdownOutcome = "rejected"
)

type WorkerStateDomain interface {
	actorspec.Domain
	Init(*domtypes.InitReq) InitOutcome
	BeginShutdown(*domtypes.BeginShutdownReq) ShutdownOutcome
	BeginReserve(*domtypes.BeginReserveReq) ReserveOutcome
	CommitLaunch(*domtypes.CommitLaunchReq) CommitOutcome
	RollbackReserve(*domtypes.RollbackReserveReq) RollbackOutcome
	RequestAbort(*domtypes.ControlReq) ControlOutcome
	RequestPause(*domtypes.ControlReq) ControlOutcome
	SettleActive(*domtypes.SettleActiveReq) SettleOutcome
	SelfFenceRotate(*domtypes.SelfFenceRotateReq) RotateOutcome
	CheckPing(*domtypes.CheckPingReq) *domtypes.CheckPingResp
	RecordPauseCheckpoint(*domtypes.RecordPauseCheckpointReq) *domtypes.RecordPauseCheckpointResp
	CheckDecisionTarget(*domtypes.DecisionTargetReq) *domtypes.DecisionTargetResp
}

//sofa:rpc method=OnInit req=*domtypes.InitReq resp=*domtypes.InitResp
func OnInit(s *actorspec.Ctx, ctrl *WorkerStateCtrl, dom WorkerStateDomain, req *domtypes.InitReq) *domtypes.InitResp {
	outcome := actorspec.Eval[InitOutcome](dom.Init(req))
	switch outcome {
	case InitApplied:
		if !ctrl.Initialized && req.ProcessID != "" && req.MaxConcurrency > 0 {
			ctrl.Initialized = true
			ctrl.CurrentProcess = req.ProcessID
			ctrl.MaxConcurrency = req.MaxConcurrency
			ctrl.ActiveCount = 0
			if req.LedgerLimit > 0 {
				ctrl.LedgerLimit = req.LedgerLimit
			} else {
				ctrl.LedgerLimit = 4096
			}
			ctrl.CompletedOrder = nil
		}
	case InitRejected:
	}
	return actorspec.DomainResp[*domtypes.InitResp]()
}

//sofa:rpc method=OnBeginReserve req=*domtypes.BeginReserveReq resp=*domtypes.BeginReserveResp
func OnBeginReserve(s *actorspec.Ctx, ctrl *WorkerStateCtrl, dom WorkerStateDomain, req *domtypes.BeginReserveReq) *domtypes.BeginReserveResp {
	outcome := actorspec.Eval[ReserveOutcome](dom.BeginReserve(req))
	switch outcome {
	case ReserveAccepted:
		if ctrl.Initialized && !ctrl.Draining && req.ProcessID == ctrl.CurrentProcess && req.Key != "" &&
			actorspec.MapGet(ctrl.SlotPhase, req.Key) == 0 &&
			!actorspec.MapGet(ctrl.Completed, req.Key) &&
			actorspec.MapGet(ctrl.ExecCount, req.Key) == 0 &&
			ctrl.ActiveCount < ctrl.MaxConcurrency {
			actorspec.MapSet(&ctrl.SlotPhase, req.Key, 1)
			actorspec.MapSet(&ctrl.SlotOwner, req.Key, req.ProcessID)
			actorspec.MapSet(&ctrl.SlotAborted, req.Key, false)
			actorspec.MapSet(&ctrl.SlotPaused, req.Key, false)
			actorspec.MapSet(&ctrl.DrainEntryActive, req.Key, false)
			ctrl.ActiveCount = ctrl.ActiveCount + 1 //nolint:gocritic // actorspec TLA+ backend only lowers binary addition, not ++/--
		}
	case ReserveDuplicate, ReserveStaleProcess, ReserveCapacityFull, ReserveUnsupportedExecutor, ReserveInvalidInput, ReserveDraining:
	}
	return actorspec.DomainResp[*domtypes.BeginReserveResp]()
}

//sofa:rpc method=OnBeginShutdown req=*domtypes.BeginShutdownReq resp=*domtypes.BeginShutdownResp
func OnBeginShutdown(s *actorspec.Ctx, ctrl *WorkerStateCtrl, dom WorkerStateDomain, req *domtypes.BeginShutdownReq) *domtypes.BeginShutdownResp {
	outcome := actorspec.Eval[ShutdownOutcome](dom.BeginShutdown(req))
	switch outcome {
	case ShutdownApplied:
		if ctrl.Initialized && !ctrl.Draining {
			ctrl.Draining = true
			for k := range ctrl.DrainEntryActive {
				if actorspec.MapGet(ctrl.SlotPhase, k) != 0 {
					actorspec.MapSet(&ctrl.DrainEntryActive, k, true)
				}
			}
		}
	case ShutdownRejected:
	}
	return actorspec.DomainResp[*domtypes.BeginShutdownResp]()
}

//sofa:rpc method=OnCommitLaunch req=*domtypes.CommitLaunchReq resp=*domtypes.CommitLaunchResp
func OnCommitLaunch(s *actorspec.Ctx, ctrl *WorkerStateCtrl, dom WorkerStateDomain, req *domtypes.CommitLaunchReq) *domtypes.CommitLaunchResp {
	outcome := actorspec.Eval[CommitOutcome](dom.CommitLaunch(req))
	switch outcome {
	case CommitAccepted:
		if ctrl.Initialized && req.ProcessID == ctrl.CurrentProcess &&
			actorspec.MapGet(ctrl.SlotPhase, req.Key) == 1 &&
			actorspec.MapGet(ctrl.SlotOwner, req.Key) == req.ProcessID &&
			!actorspec.MapGet(ctrl.SlotAborted, req.Key) &&
			!actorspec.MapGet(ctrl.Completed, req.Key) {
			actorspec.MapSet(&ctrl.SlotPhase, req.Key, 2)
			actorspec.MapSet(&ctrl.ExecCount, req.Key, actorspec.MapGet(ctrl.ExecCount, req.Key)+1)
		}
	case CommitAborted:
		if ctrl.Initialized && req.ProcessID == ctrl.CurrentProcess &&
			actorspec.MapGet(ctrl.SlotPhase, req.Key) == 1 &&
			actorspec.MapGet(ctrl.SlotOwner, req.Key) == req.ProcessID &&
			actorspec.MapGet(ctrl.SlotAborted, req.Key) &&
			ctrl.ActiveCount > 0 {
			actorspec.MapDelete(&ctrl.SlotPhase, req.Key, 0)
			actorspec.MapDelete(&ctrl.SlotOwner, req.Key, "none")
			actorspec.MapDelete(&ctrl.SlotAborted, req.Key, false)
			actorspec.MapDelete(&ctrl.SlotPaused, req.Key, false)
			actorspec.MapDelete(&ctrl.DrainEntryActive, req.Key, false)
			actorspec.MapDelete(&ctrl.DrainExplicitAbort, req.Key, false)
			ctrl.ActiveCount = ctrl.ActiveCount - 1 //nolint:gocritic // actorspec TLA+ backend only lowers binary addition, not ++/--
			if !actorspec.MapGet(ctrl.Completed, req.Key) {
				if len(ctrl.CompletedOrder) >= ctrl.LedgerLimit && len(ctrl.CompletedOrder) > 0 {
					evicted := actorspec.SeqHead(ctrl.CompletedOrder)
					actorspec.MapDelete(&ctrl.Completed, evicted, false)
					actorspec.MapDelete(&ctrl.CompletedOwner, evicted, "none")
					ctrl.CompletedOrder = actorspec.SeqRemove(ctrl.CompletedOrder, evicted)
				}
				ctrl.CompletedOrder = actorspec.SeqAppend(ctrl.CompletedOrder, req.Key)
			}
			actorspec.MapSet(&ctrl.Completed, req.Key, true)
			actorspec.MapSet(&ctrl.CompletedOwner, req.Key, req.ProcessID)
		}
	case CommitFenced, CommitMissing:
	}
	return actorspec.DomainResp[*domtypes.CommitLaunchResp]()
}

//sofa:rpc method=OnRollbackReserve req=*domtypes.RollbackReserveReq resp=*domtypes.RollbackReserveResp
func OnRollbackReserve(s *actorspec.Ctx, ctrl *WorkerStateCtrl, dom WorkerStateDomain, req *domtypes.RollbackReserveReq) *domtypes.RollbackReserveResp {
	outcome := actorspec.Eval[RollbackOutcome](dom.RollbackReserve(req))
	switch outcome {
	case RollbackReleased:
		if ctrl.Initialized && req.ProcessID == ctrl.CurrentProcess &&
			actorspec.MapGet(ctrl.SlotPhase, req.Key) == 1 &&
			actorspec.MapGet(ctrl.SlotOwner, req.Key) == req.ProcessID &&
			ctrl.ActiveCount > 0 {
			actorspec.MapDelete(&ctrl.SlotPhase, req.Key, 0)
			actorspec.MapDelete(&ctrl.SlotOwner, req.Key, "none")
			actorspec.MapDelete(&ctrl.SlotAborted, req.Key, false)
			actorspec.MapDelete(&ctrl.SlotPaused, req.Key, false)
			actorspec.MapDelete(&ctrl.DrainEntryActive, req.Key, false)
			actorspec.MapDelete(&ctrl.DrainExplicitAbort, req.Key, false)
			ctrl.ActiveCount = ctrl.ActiveCount - 1 //nolint:gocritic // actorspec TLA+ backend only lowers binary addition, not ++/--
		}
	case RollbackIgnored:
	}
	return actorspec.DomainResp[*domtypes.RollbackReserveResp]()
}

//sofa:rpc method=OnRequestAbort req=*domtypes.ControlReq resp=*domtypes.ControlResp
func OnRequestAbort(s *actorspec.Ctx, ctrl *WorkerStateCtrl, dom WorkerStateDomain, req *domtypes.ControlReq) *domtypes.ControlResp {
	outcome := actorspec.Eval[ControlOutcome](dom.RequestAbort(req))
	switch outcome {
	case ControlMatched:
		if ctrl.Initialized && (req.ProcessID == "" || req.ProcessID == ctrl.CurrentProcess) &&
			req.Key != "" &&
			actorspec.MapGet(ctrl.SlotPhase, req.Key) != 0 &&
			actorspec.MapGet(ctrl.SlotOwner, req.Key) == ctrl.CurrentProcess {
			actorspec.MapSet(&ctrl.SlotAborted, req.Key, true)
			actorspec.MapSet(&ctrl.DrainExplicitAbort, req.Key, true)
		}
	case ControlNotFound, ControlStaleProcess, ControlRetained, ControlAmbiguous:
	}
	return actorspec.DomainResp[*domtypes.ControlResp]()
}

//sofa:rpc method=OnRequestPause req=*domtypes.ControlReq resp=*domtypes.ControlResp
func OnRequestPause(s *actorspec.Ctx, ctrl *WorkerStateCtrl, dom WorkerStateDomain, req *domtypes.ControlReq) *domtypes.ControlResp {
	outcome := actorspec.Eval[ControlOutcome](dom.RequestPause(req))
	switch outcome {
	case ControlMatched:
		if ctrl.Initialized && (req.ProcessID == "" || req.ProcessID == ctrl.CurrentProcess) &&
			req.Key != "" &&
			actorspec.MapGet(ctrl.SlotPhase, req.Key) != 0 &&
			actorspec.MapGet(ctrl.SlotOwner, req.Key) == ctrl.CurrentProcess {
			actorspec.MapSet(&ctrl.SlotPaused, req.Key, true)
		}
	case ControlNotFound, ControlStaleProcess, ControlRetained, ControlAmbiguous:
	}
	return actorspec.DomainResp[*domtypes.ControlResp]()
}

//sofa:rpc method=OnSettleActive req=*domtypes.SettleActiveReq resp=*domtypes.SettleActiveResp
func OnSettleActive(s *actorspec.Ctx, ctrl *WorkerStateCtrl, dom WorkerStateDomain, req *domtypes.SettleActiveReq) *domtypes.SettleActiveResp {
	outcome := actorspec.Eval[SettleOutcome](dom.SettleActive(req))
	switch outcome {
	case SettleCompleted:
		if ctrl.Initialized && req.ProcessID == ctrl.CurrentProcess &&
			actorspec.MapGet(ctrl.SlotPhase, req.Key) == 2 &&
			actorspec.MapGet(ctrl.SlotOwner, req.Key) == req.ProcessID &&
			ctrl.ActiveCount > 0 {
			actorspec.MapDelete(&ctrl.SlotPhase, req.Key, 0)
			actorspec.MapDelete(&ctrl.SlotOwner, req.Key, "none")
			actorspec.MapDelete(&ctrl.SlotAborted, req.Key, false)
			actorspec.MapDelete(&ctrl.SlotPaused, req.Key, false)
			actorspec.MapDelete(&ctrl.DrainEntryActive, req.Key, false)
			actorspec.MapDelete(&ctrl.DrainExplicitAbort, req.Key, false)
			ctrl.ActiveCount = ctrl.ActiveCount - 1 //nolint:gocritic // actorspec TLA+ backend only lowers binary addition, not ++/--
			if !actorspec.MapGet(ctrl.Completed, req.Key) {
				if len(ctrl.CompletedOrder) >= ctrl.LedgerLimit && len(ctrl.CompletedOrder) > 0 {
					evicted := actorspec.SeqHead(ctrl.CompletedOrder)
					actorspec.MapDelete(&ctrl.Completed, evicted, false)
					actorspec.MapDelete(&ctrl.CompletedOwner, evicted, "none")
					ctrl.CompletedOrder = actorspec.SeqRemove(ctrl.CompletedOrder, evicted)
				}
				ctrl.CompletedOrder = actorspec.SeqAppend(ctrl.CompletedOrder, req.Key)
			}
			actorspec.MapSet(&ctrl.Completed, req.Key, true)
			actorspec.MapSet(&ctrl.CompletedOwner, req.Key, req.ProcessID)
		}
	case SettleSuppressed:
		if ctrl.Initialized && req.ProcessID == ctrl.CurrentProcess &&
			actorspec.MapGet(ctrl.SlotPhase, req.Key) == 2 &&
			actorspec.MapGet(ctrl.SlotOwner, req.Key) == req.ProcessID &&
			ctrl.ActiveCount > 0 {
			actorspec.MapDelete(&ctrl.SlotPhase, req.Key, 0)
			actorspec.MapDelete(&ctrl.SlotOwner, req.Key, "none")
			actorspec.MapDelete(&ctrl.SlotAborted, req.Key, false)
			actorspec.MapDelete(&ctrl.SlotPaused, req.Key, false)
			actorspec.MapDelete(&ctrl.DrainEntryActive, req.Key, false)
			actorspec.MapDelete(&ctrl.DrainExplicitAbort, req.Key, false)
			actorspec.MapDelete(&ctrl.ExecCount, req.Key, 0)
			ctrl.ActiveCount = ctrl.ActiveCount - 1 //nolint:gocritic // actorspec TLA+ backend only lowers binary addition, not ++/--
		}
	case SettleFenced:
		if ctrl.Initialized && req.ProcessID == ctrl.CurrentProcess &&
			actorspec.MapGet(ctrl.SlotPhase, req.Key) == 2 &&
			actorspec.MapGet(ctrl.SlotOwner, req.Key) == req.ProcessID &&
			ctrl.ActiveCount > 0 {
			actorspec.MapDelete(&ctrl.SlotPhase, req.Key, 0)
			actorspec.MapDelete(&ctrl.SlotOwner, req.Key, "none")
			actorspec.MapDelete(&ctrl.SlotAborted, req.Key, false)
			actorspec.MapDelete(&ctrl.SlotPaused, req.Key, false)
			actorspec.MapDelete(&ctrl.DrainEntryActive, req.Key, false)
			actorspec.MapDelete(&ctrl.DrainExplicitAbort, req.Key, false)
			actorspec.MapDelete(&ctrl.ExecCount, req.Key, 0)
			ctrl.ActiveCount = ctrl.ActiveCount - 1 //nolint:gocritic // actorspec TLA+ backend only lowers binary addition, not ++/--
		}
	case SettleNotFound:
	}
	return actorspec.DomainResp[*domtypes.SettleActiveResp]()
}

//sofa:rpc method=OnSelfFenceRotate req=*domtypes.SelfFenceRotateReq resp=*domtypes.SelfFenceRotateResp
func OnSelfFenceRotate(s *actorspec.Ctx, ctrl *WorkerStateCtrl, dom WorkerStateDomain, req *domtypes.SelfFenceRotateReq) *domtypes.SelfFenceRotateResp {
	outcome := actorspec.Eval[RotateOutcome](dom.SelfFenceRotate(req))
	switch outcome {
	case RotateApplied:
		if ctrl.Initialized && req.NewProcessID != "" && req.NewProcessID != ctrl.CurrentProcess {
			actorspec.MapReset(&ctrl.SlotPhase)
			actorspec.MapReset(&ctrl.SlotOwner)
			actorspec.MapReset(&ctrl.SlotAborted)
			actorspec.MapReset(&ctrl.SlotPaused)
			actorspec.MapReset(&ctrl.DrainEntryActive)
			actorspec.MapReset(&ctrl.DrainExplicitAbort)
			actorspec.MapReset(&ctrl.Completed)
			actorspec.MapReset(&ctrl.CompletedOwner)
			actorspec.MapReset(&ctrl.ExecCount)
			ctrl.CompletedOrder = nil
			ctrl.ActiveCount = 0
			ctrl.CurrentProcess = req.NewProcessID
		}
	case RotateRejected:
	}
	return actorspec.DomainResp[*domtypes.SelfFenceRotateResp]()
}

//sofa:rpc method=OnCheckPing req=*domtypes.CheckPingReq resp=*domtypes.CheckPingResp readonly=true
func OnCheckPing(s *actorspec.Ctx, ctrl *WorkerStateCtrl, dom WorkerStateDomain, req *domtypes.CheckPingReq) *domtypes.CheckPingResp {
	dom.CheckPing(req)
	return actorspec.DomainResp[*domtypes.CheckPingResp]()
}

//sofa:rpc method=OnRecordPauseCheckpoint req=*domtypes.RecordPauseCheckpointReq resp=*domtypes.RecordPauseCheckpointResp
func OnRecordPauseCheckpoint(s *actorspec.Ctx, ctrl *WorkerStateCtrl, dom WorkerStateDomain, req *domtypes.RecordPauseCheckpointReq) *domtypes.RecordPauseCheckpointResp {
	dom.RecordPauseCheckpoint(req)
	return actorspec.DomainResp[*domtypes.RecordPauseCheckpointResp]()
}

//sofa:rpc method=OnCheckDecisionTarget req=*domtypes.DecisionTargetReq resp=*domtypes.DecisionTargetResp readonly=true
func OnCheckDecisionTarget(s *actorspec.Ctx, ctrl *WorkerStateCtrl, dom WorkerStateDomain, req *domtypes.DecisionTargetReq) *domtypes.DecisionTargetResp {
	dom.CheckDecisionTarget(req)
	return actorspec.DomainResp[*domtypes.DecisionTargetResp]()
}

// 1. Stale or uninitialized process can never hold an active slot.
func Inv_StaleProcessNeverAdmitted(ctrl *WorkerStateCtrl) bool {
	return actorspec.Implies(ctrl.SlotPhase["a1"] != 0, ctrl.Initialized && ctrl.SlotOwner["a1"] == ctrl.CurrentProcess) &&
		actorspec.Implies(ctrl.SlotPhase["a2"] != 0, ctrl.Initialized && ctrl.SlotOwner["a2"] == ctrl.CurrentProcess)
}

// 2. Every attempt executes at most once per process epoch across active & completed retries.
func Inv_AtMostOncePerProcessAttempt(ctrl *WorkerStateCtrl) bool {
	return ctrl.ExecCount["a1"] <= 1 && ctrl.ExecCount["a2"] <= 1
}

// 3. Active slot count never exceeds dynamic MaxConcurrency and matches live slots.
func Inv_CapacityNeverExceeded(ctrl *WorkerStateCtrl) bool {
	return ctrl.ActiveCount <= ctrl.MaxConcurrency &&
		actorspec.Implies(ctrl.SlotPhase["a1"] != 0 && ctrl.SlotPhase["a2"] != 0, ctrl.ActiveCount == 2) &&
		actorspec.Implies(ctrl.SlotPhase["a1"] != 0 && ctrl.SlotPhase["a2"] == 0, ctrl.ActiveCount == 1) &&
		actorspec.Implies(ctrl.SlotPhase["a1"] == 0 && ctrl.SlotPhase["a2"] != 0, ctrl.ActiveCount == 1) &&
		actorspec.Implies(ctrl.SlotPhase["a1"] == 0 && ctrl.SlotPhase["a2"] == 0, ctrl.ActiveCount == 0)
}

// 4. Uninitialized worker holds zero state; RESERVING slot cannot already be completed.
func Inv_FencedOrRolledBackNeverCompletes(ctrl *WorkerStateCtrl) bool {
	return actorspec.Implies(!ctrl.Initialized,
		ctrl.ActiveCount == 0 && !ctrl.Completed["a1"] && !ctrl.Completed["a2"] &&
			ctrl.CompletedOwner["a1"] == "none" && ctrl.CompletedOwner["a2"] == "none" &&
			ctrl.ExecCount["a1"] == 0 && ctrl.ExecCount["a2"] == 0) &&
		actorspec.Implies(ctrl.SlotPhase["a1"] == 1, !ctrl.Completed["a1"]) &&
		actorspec.Implies(ctrl.SlotPhase["a2"] == 1, !ctrl.Completed["a2"])
}

// 5. A key cannot simultaneously occupy an active slot and reside in the current process completed ledger.
func Inv_ActiveDisjointFromCompleted(ctrl *WorkerStateCtrl) bool {
	return actorspec.Implies(ctrl.SlotPhase["a1"] != 0, !ctrl.Completed["a1"]) &&
		actorspec.Implies(ctrl.SlotPhase["a2"] != 0, !ctrl.Completed["a2"])
}

// 6. EMPTY slots have cleared owner/flags, and Completed entries belong strictly to CurrentProcess.
func Inv_RotatedProcessIsolated(ctrl *WorkerStateCtrl) bool {
	return actorspec.Implies(ctrl.SlotPhase["a1"] == 0,
		ctrl.SlotOwner["a1"] == "none" && !ctrl.SlotAborted["a1"] && !ctrl.SlotPaused["a1"]) &&
		actorspec.Implies(ctrl.SlotPhase["a2"] == 0,
			ctrl.SlotOwner["a2"] == "none" && !ctrl.SlotAborted["a2"] && !ctrl.SlotPaused["a2"]) &&
		actorspec.Implies(ctrl.Completed["a1"], ctrl.Initialized && ctrl.CompletedOwner["a1"] == ctrl.CurrentProcess) &&
		actorspec.Implies(!ctrl.Completed["a1"], ctrl.CompletedOwner["a1"] == "none") &&
		actorspec.Implies(ctrl.Completed["a2"], ctrl.Initialized && ctrl.CompletedOwner["a2"] == ctrl.CurrentProcess) &&
		actorspec.Implies(!ctrl.Completed["a2"], ctrl.CompletedOwner["a2"] == "none")
}

// 7. The completion projection retains exactly the bounded ledger order window.
func Inv_CompletedRetentionBounded(ctrl *WorkerStateCtrl) bool {
	return len(ctrl.CompletedOrder) <= ctrl.LedgerLimit &&
		actorspec.Implies(ctrl.Completed["a1"], actorspec.SeqHas(ctrl.CompletedOrder, "a1")) &&
		actorspec.Implies(ctrl.Completed["a2"], actorspec.SeqHas(ctrl.CompletedOrder, "a2")) &&
		actorspec.Implies(actorspec.SeqHas(ctrl.CompletedOrder, "a1"), ctrl.Completed["a1"]) &&
		actorspec.Implies(actorspec.SeqHas(ctrl.CompletedOrder, "a2"), ctrl.Completed["a2"])
}

// 8. A draining worker never admits a new RESERVING slot; reservations present
// when drain began may finish by committing or rolling back.
func Inv_NoNewReserveWhileDraining(ctrl *WorkerStateCtrl) bool {
	return actorspec.Implies(ctrl.Draining, actorspec.MapForAll(ctrl.SlotPhase, func(k string, phase int) bool {
		return phase != 1 || actorspec.MapGet(ctrl.DrainEntryActive, k)
	}))
}

// 9. Draining never aborts a RUNNING slot on its own; it must finish for pause.
// A running slot may be aborted only when an explicit abort request targeted it.
func Inv_DrainingPreservesRunningForPause(ctrl *WorkerStateCtrl) bool {
	return actorspec.Implies(ctrl.Draining, actorspec.MapForAll(ctrl.SlotPhase, func(k string, phase int) bool {
		return phase != 2 || !actorspec.MapGet(ctrl.SlotAborted, k) ||
			actorspec.MapGet(ctrl.DrainExplicitAbort, k)
	}))
}
