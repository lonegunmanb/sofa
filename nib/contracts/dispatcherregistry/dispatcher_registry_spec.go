// Package actors holds the model-driven actor specifications consumed by
// `sofa-spec-gen`. This file is TLA-only: DispatcherRegistry models the
// interaction between the Dispatcher and ProcessRegistryActor that was hardened
// by Issue #139 (wakeup on confirmed lease removal, preclaim cleanup-key
// retention, stale-dispatcher lease-generation fencing, and restart rehydrate).
//
// The bounded model uses two tasks and one worker slot (MaxSlots = 1), with a
// single restart allowed so incarnation 1 and incarnation 2 overlap during
// stale-dispatcher late release.
package dispatcherregistry

import (
	"time"

	"github.com/lonegunmanb/sofa/nib/actorspec"
)

//sofa:actor name=DispatcherRegistry type=DispatcherRegistryActor package=dispatcherregistry domain_type=DispatcherRegistryDomain constructor=manual
//tla:model_set Tasks = {t1, t2}
//tla:model_set Workers = {w1}
//tla:bound MaxIncarnation = 2
//tla:bound MaxRestarts = 1
//tla:bound MaxRegistrySlotGen = 2
//tla:bound MaxStaleLeaseGen = 2
//tla:bound MaxTaskLease = 2
//tla:bound MaxSlots = 1
//tla:bound MaxProbeNonce = 1

// DispatcherRegistryCtrl is the finite control projection of the dispatcher x
// process-registry wakeup model.
type DispatcherRegistryCtrl struct {
	Incarnation       uint64            `tla:"kind=Scalar, desc=Current dispatcher incarnation (1 or 2)"`
	Restarts          uint64            `tla:"kind=Scalar, desc=Number of dispatcher restarts"`
	TaskStatus        map[string]string `tla:"kind=Map, elem=Tasks, values={ABSENT,QUEUED,LAUNCHING,RUNNING,DONE}, desc=Durable task status"`
	TaskLease         map[string]uint64 `tla:"kind=Map, elem=Tasks, desc=Bound registry lease generation for the task (0 = none)"`
	RegistrySlotOwner string            `tla:"kind=Scalar, values={none,t1,t2}, desc=Task owning the single registry slot"`
	RegistrySlotGen   uint64            `tla:"kind=Scalar, desc=Monotonic registry slot lease generation incremented only on grant"`
	StaleLeaseGen     uint64            `tla:"kind=Scalar, desc=Bound lease generation captured by the previous dispatcher incarnation"`
	DispatcherTracked map[string]bool   `tla:"kind=Map, elem=Tasks, desc=In-memory dispatcher tracking; cleared on restart"`
	WakePending       bool              `tla:"kind=Scalar, desc=Coalesced wake signal pending delivery"`
	PreclaimLease     map[string]string `tla:"kind=Map, elem=Tasks, values={none,l1}, desc=Preclaimed lease cleanup key retained until release"`
	SlotPhase         string            `tla:"kind=Scalar, values={IDLE,PRECLAIMED,BIND_BLOCKED,BOUND,RELEASE_PENDING}, desc=Explicit live slot obligation phase"`
	CanceledTask      string            `tla:"kind=Scalar, values={none,t1,t2}, desc=Task explicitly canceled while launching; external escape from wake liveness"`
	RehydratePending  bool              `tla:"kind=Scalar, desc=Restart cleared tracking and requires registry rehydrate"`
	ProbeNonce        map[string]uint64 `tla:"kind=Map, elem=Tasks, desc=Unused probe-channel decoy"`
}

// DrStartRequest bootstraps the first dispatcher incarnation.
type DrStartRequest struct{}

// DrStartResponse is an empty ack.
type DrStartResponse struct{}

// DrSubmitRequest records a durable queued task and wakes the dispatcher.
type DrSubmitRequest struct {
	Task   string
	Worker string
}

// DrSubmitResponse is an empty ack.
type DrSubmitResponse struct{}

// DrReconcileT1Request asks the dispatcher wake loop to deliver queued task t1.
type DrReconcileT1Request struct{}

// DrReconcileT1Response is an empty ack.
type DrReconcileT1Response struct{}

// DrReconcileT2Request asks the dispatcher wake loop to deliver queued task t2.
type DrReconcileT2Request struct{}

// DrReconcileT2Response is an empty ack.
type DrReconcileT2Response struct{}

// DrReconcileBusyRequest models a dispatcher pass consuming a wake while the
// only slot is still owned by a previous task awaiting confirmed release.
type DrReconcileBusyRequest struct{}

// DrReconcileBusyResponse is an empty ack.
type DrReconcileBusyResponse struct{}

// DrRejectPreclaimRequest models a transient placement/policy rejection while
// the task still owns a preclaimed registry lease.
type DrRejectPreclaimRequest struct {
	Task   string
	Worker string
}

// DrRejectPreclaimResponse is an empty ack.
type DrRejectPreclaimResponse struct{}

// DrBindT1Request binds the preclaimed lease for task t1.
type DrBindT1Request struct{}

// DrBindT1Response is an empty ack.
type DrBindT1Response struct{}

// DrBindT2Request binds the preclaimed lease for task t2.
type DrBindT2Request struct{}

// DrBindT2Response is an empty ack.
type DrBindT2Response struct{}

// DrStartT1Request starts task t1 whose lease is already bound while the task
// is still LAUNCHING (separate StartTask RPC after BindLease).
type DrStartT1Request struct{}

// DrStartT1Response is an empty ack.
type DrStartT1Response struct{}

// DrStartT2Request starts task t2 whose lease is already bound while the task
// is still LAUNCHING (separate StartTask RPC after BindLease).
type DrStartT2Request struct{}

// DrStartT2Response is an empty ack.
type DrStartT2Response struct{}

// DrCancelBlockedLaunchRequest models an external cancellation abandoning a
// preclaimed or blocked launch while its cleanup release is still pending.
type DrCancelBlockedLaunchRequest struct {
	Task   string
	Worker string
}

// DrCancelBlockedLaunchResponse is an empty ack.
type DrCancelBlockedLaunchResponse struct{}

// DrCompleteRequest models confirmed task completion before the post-commit
// registry lease removal is confirmed.
type DrCompleteRequest struct {
	Task   string
	Worker string
}

// DrCompleteResponse is an empty ack.
type DrCompleteResponse struct{}

// DrConfirmReleaseT1Request confirms removal of task t1's registry slot lease.
type DrConfirmReleaseT1Request struct{}

// DrConfirmReleaseT1Response is an empty ack.
type DrConfirmReleaseT1Response struct{}

// DrConfirmReleaseT2Request confirms removal of task t2's registry slot lease.
type DrConfirmReleaseT2Request struct{}

// DrConfirmReleaseT2Response is an empty ack.
type DrConfirmReleaseT2Response struct{}

// DrRestartRequest restarts the dispatcher, clearing in-memory tracking.
type DrRestartRequest struct{}

// DrRestartResponse is an empty ack.
type DrRestartResponse struct{}

// DrRehydrateRequest asks the restarted dispatcher to rebuild tracking from the
// durable task/registry state with a read-only scan.
type DrRehydrateRequest struct{}

// DrRehydrateResponse is an empty ack.
type DrRehydrateResponse struct{}

// DrStaleReleaseRequest models the previous incarnation's late release attempt.
type DrStaleReleaseRequest struct {
	Task   string
	Worker string
}

// DrStaleReleaseResponse is an empty ack.
type DrStaleReleaseResponse struct{}

// DispatcherRegistryDomain is the pure decision interface of this TLA-only
// model; it has no external decision methods because every transition is
// specified directly in the control projection.
type DispatcherRegistryDomain interface {
	actorspec.Domain
}

// OnDrStart enters the first dispatcher incarnation.
//
//sofa:rpc method=Start req=DrStartRequest resp=*DrStartResponse
func OnDrStart(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrStartRequest) *DrStartResponse {
	s.Require(ctrl.Incarnation == 0 && ctrl.Restarts == 0)
	ctrl.Incarnation = 1
	return &DrStartResponse{}
}

// OnDrSubmit durably queues a task, marks it tracked in memory, and raises the
// coalesced wake signal. The bounded model keeps queue depth at one so each
// queued task's liveness obligation is unambiguous.
//
//sofa:rpc method=Submit req=DrSubmitRequest resp=*DrSubmitResponse
func OnDrSubmit(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrSubmitRequest) *DrSubmitResponse {
	s.Require(ctrl.Incarnation >= 1)
	s.Require(ctrl.TaskStatus[req.Task] == "ABSENT")
	s.Require(ctrl.TaskStatus["t1"] != "QUEUED" && ctrl.TaskStatus["t2"] != "QUEUED")
	actorspec.MapSet(&ctrl.TaskStatus, req.Task, "QUEUED")
	actorspec.MapSet(&ctrl.DispatcherTracked, req.Task, true)
	ctrl.WakePending = true
	s.ScheduleReminder("dispatch-reconcile", time.Minute)
	return &DrSubmitResponse{}
}

// OnDrReconcileT1 reserves the free slot for queued task t1, consuming the
// wake together with the lease preclaim. It carries weak fairness via the
// durable reconcile reminder.
//
//sofa:rpc method=ReconcileT1 req=DrReconcileT1Request resp=*DrReconcileT1Response reminder=dispatch-reconcile
func OnDrReconcileT1(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrReconcileT1Request) *DrReconcileT1Response {
	s.Require(ctrl.Incarnation >= 1)
	s.Require(ctrl.WakePending)
	s.Require(ctrl.RegistrySlotOwner == "none")
	s.Require(ctrl.SlotPhase == "IDLE")
	s.Require(ctrl.DispatcherTracked["t1"])
	s.Require(ctrl.TaskStatus["t1"] == "QUEUED")
	s.Require(ctrl.RegistrySlotGen < 2)
	ctrl.WakePending = false
	ctrl.RegistrySlotOwner = "t1"
	ctrl.RegistrySlotGen = ctrl.RegistrySlotGen + 1
	ctrl.SlotPhase = "PRECLAIMED"
	actorspec.MapSet(&ctrl.PreclaimLease, "t1", "l1")
	actorspec.MapSet(&ctrl.TaskStatus, "t1", "LAUNCHING")
	s.ScheduleReminder("dispatch-launch", time.Minute)
	return &DrReconcileT1Response{}
}

// OnDrReconcileT2 is the t2 sibling of OnDrReconcileT1.
//
//sofa:rpc method=ReconcileT2 req=DrReconcileT2Request resp=*DrReconcileT2Response reminder=dispatch-reconcile
func OnDrReconcileT2(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrReconcileT2Request) *DrReconcileT2Response {
	s.Require(ctrl.Incarnation >= 1)
	s.Require(ctrl.WakePending)
	s.Require(ctrl.RegistrySlotOwner == "none")
	s.Require(ctrl.SlotPhase == "IDLE")
	s.Require(ctrl.DispatcherTracked["t2"])
	s.Require(ctrl.TaskStatus["t2"] == "QUEUED")
	s.Require(ctrl.RegistrySlotGen < 2)
	ctrl.WakePending = false
	ctrl.RegistrySlotOwner = "t2"
	ctrl.RegistrySlotGen = ctrl.RegistrySlotGen + 1
	ctrl.SlotPhase = "PRECLAIMED"
	actorspec.MapSet(&ctrl.PreclaimLease, "t2", "l1")
	actorspec.MapSet(&ctrl.TaskStatus, "t2", "LAUNCHING")
	s.ScheduleReminder("dispatch-launch", time.Minute)
	return &DrReconcileT2Response{}
}

// OnDrReconcileBusy consumes a wake while a queued task exists but the only
// slot is still owned by a task whose post-commit release has not been
// confirmed (Issue #139 QC-001 early-wake ordering).
//
//sofa:rpc method=ReconcileBusy req=DrReconcileBusyRequest resp=*DrReconcileBusyResponse reminder=dispatch-reconcile
func OnDrReconcileBusy(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrReconcileBusyRequest) *DrReconcileBusyResponse {
	s.Require(ctrl.Incarnation >= 1)
	s.Require(ctrl.WakePending)
	s.Require(ctrl.RegistrySlotOwner != "none")
	s.Require((ctrl.DispatcherTracked["t1"] && ctrl.TaskStatus["t1"] == "QUEUED") ||
		(ctrl.DispatcherTracked["t2"] && ctrl.TaskStatus["t2"] == "QUEUED"))
	ctrl.WakePending = false
	return &DrReconcileBusyResponse{}
}

// OnDrRejectPreclaim records a blocked bind after a policy rejection. The
// preclaim cleanup key is retained and the blocked phase keeps an explicit
// retry/cleanup obligation until the lease is actually released.
//
//sofa:rpc method=RejectPreclaim req=DrRejectPreclaimRequest resp=*DrRejectPreclaimResponse
func OnDrRejectPreclaim(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrRejectPreclaimRequest) *DrRejectPreclaimResponse {
	s.Require(ctrl.Incarnation >= 1)
	s.Require(ctrl.DispatcherTracked[req.Task])
	s.Require(ctrl.RegistrySlotOwner == req.Task)
	s.Require(ctrl.SlotPhase == "PRECLAIMED")
	s.Require(ctrl.TaskStatus[req.Task] == "LAUNCHING")
	s.Require(ctrl.TaskLease[req.Task] == 0)
	s.Require(ctrl.PreclaimLease[req.Task] == "l1")
	ctrl.SlotPhase = "BIND_BLOCKED"
	return &DrRejectPreclaimResponse{}
}

// OnDrBindT1 completes binding of task t1's preclaimed registry lease: it
// persists the live lease generation and the BOUND phase while the task is
// still LAUNCHING, matching production where BindLease commits before the
// separate StartTask RPC (Issue #139 QC-005).
//
//sofa:rpc method=BindT1 req=DrBindT1Request resp=*DrBindT1Response reminder=dispatch-launch
func OnDrBindT1(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrBindT1Request) *DrBindT1Response {
	s.Require(ctrl.Incarnation >= 1)
	s.Require(ctrl.DispatcherTracked["t1"])
	s.Require(ctrl.RegistrySlotOwner == "t1")
	s.Require(ctrl.TaskStatus["t1"] == "LAUNCHING")
	s.Require(ctrl.TaskLease["t1"] == 0)
	s.Require(ctrl.PreclaimLease["t1"] == "l1")
	s.Require(ctrl.SlotPhase == "PRECLAIMED" || ctrl.SlotPhase == "BIND_BLOCKED")
	actorspec.MapSet(&ctrl.TaskLease, "t1", ctrl.RegistrySlotGen)
	ctrl.SlotPhase = "BOUND"
	return &DrBindT1Response{}
}

// OnDrBindT2 is the t2 sibling of OnDrBindT1.
//
//sofa:rpc method=BindT2 req=DrBindT2Request resp=*DrBindT2Response reminder=dispatch-launch
func OnDrBindT2(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrBindT2Request) *DrBindT2Response {
	s.Require(ctrl.Incarnation >= 1)
	s.Require(ctrl.DispatcherTracked["t2"])
	s.Require(ctrl.RegistrySlotOwner == "t2")
	s.Require(ctrl.TaskStatus["t2"] == "LAUNCHING")
	s.Require(ctrl.TaskLease["t2"] == 0)
	s.Require(ctrl.PreclaimLease["t2"] == "l1")
	s.Require(ctrl.SlotPhase == "PRECLAIMED" || ctrl.SlotPhase == "BIND_BLOCKED")
	actorspec.MapSet(&ctrl.TaskLease, "t2", ctrl.RegistrySlotGen)
	ctrl.SlotPhase = "BOUND"
	return &DrBindT2Response{}
}

// OnDrStartT1 starts task t1 whose bound lease already belongs to the live
// slot generation. It is the independent StartTask RPC after BindLease.
//
//sofa:rpc method=StartT1 req=DrStartT1Request resp=*DrStartT1Response reminder=dispatch-launch
func OnDrStartT1(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrStartT1Request) *DrStartT1Response {
	s.Require(ctrl.Incarnation >= 1)
	s.Require(ctrl.DispatcherTracked["t1"])
	s.Require(ctrl.TaskStatus["t1"] == "LAUNCHING")
	s.Require(ctrl.RegistrySlotOwner == "t1")
	s.Require(ctrl.SlotPhase == "BOUND")
	s.Require(ctrl.TaskLease["t1"] != 0)
	s.Require(ctrl.TaskLease["t1"] == ctrl.RegistrySlotGen)
	s.Require(ctrl.PreclaimLease["t1"] == "l1")
	actorspec.MapSet(&ctrl.TaskStatus, "t1", "RUNNING")
	return &DrStartT1Response{}
}

// OnDrStartT2 is the t2 sibling of OnDrStartT1.
//
//sofa:rpc method=StartT2 req=DrStartT2Request resp=*DrStartT2Response reminder=dispatch-launch
func OnDrStartT2(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrStartT2Request) *DrStartT2Response {
	s.Require(ctrl.Incarnation >= 1)
	s.Require(ctrl.DispatcherTracked["t2"])
	s.Require(ctrl.TaskStatus["t2"] == "LAUNCHING")
	s.Require(ctrl.RegistrySlotOwner == "t2")
	s.Require(ctrl.SlotPhase == "BOUND")
	s.Require(ctrl.TaskLease["t2"] != 0)
	s.Require(ctrl.TaskLease["t2"] == ctrl.RegistrySlotGen)
	s.Require(ctrl.PreclaimLease["t2"] == "l1")
	actorspec.MapSet(&ctrl.TaskStatus, "t2", "RUNNING")
	return &DrStartT2Response{}
}

// OnDrCancelBlockedLaunch models external cancellation abandoning a launch
// whose preclaim/bind did not complete while its registry release RPC is still
// pending. The cleanup key and owner remain held until ConfirmRelease runs.
//
//sofa:rpc method=CancelBlockedLaunch req=DrCancelBlockedLaunchRequest resp=*DrCancelBlockedLaunchResponse
func OnDrCancelBlockedLaunch(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrCancelBlockedLaunchRequest) *DrCancelBlockedLaunchResponse {
	s.Require(ctrl.Incarnation >= 1)
	s.Require(ctrl.DispatcherTracked[req.Task])
	s.Require(ctrl.RegistrySlotOwner == req.Task)
	s.Require(ctrl.TaskStatus[req.Task] == "LAUNCHING")
	s.Require(ctrl.TaskLease[req.Task] == 0)
	s.Require(ctrl.PreclaimLease[req.Task] == "l1")
	s.Require(ctrl.SlotPhase == "PRECLAIMED" || ctrl.SlotPhase == "BIND_BLOCKED")
	actorspec.MapSet(&ctrl.TaskStatus, req.Task, "DONE")
	ctrl.SlotPhase = "RELEASE_PENDING"
	ctrl.CanceledTask = req.Task
	ctrl.WakePending = true
	s.ScheduleReminder("dispatch-reconcile", time.Minute)
	s.ScheduleReminder("dispatch-release", time.Minute)
	return &DrCancelBlockedLaunchResponse{}
}

// OnDrComplete models confirmed task completion before the post-commit registry
// lease removal is confirmed. The stale owner and lease are retained with an
// explicit RELEASE_PENDING cleanup obligation, and the completion wakes the
// dispatcher while the slot is still occupied (Issue #139 QC-001).
//
//sofa:rpc method=Complete req=DrCompleteRequest resp=*DrCompleteResponse
func OnDrComplete(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrCompleteRequest) *DrCompleteResponse {
	s.Require(ctrl.Incarnation >= 1)
	s.Require(ctrl.TaskStatus[req.Task] == "RUNNING")
	s.Require(ctrl.RegistrySlotOwner == req.Task)
	s.Require(ctrl.SlotPhase == "BOUND")
	s.Require(ctrl.TaskLease[req.Task] != 0)
	s.Require(ctrl.TaskLease[req.Task] == ctrl.RegistrySlotGen)
	actorspec.MapSet(&ctrl.TaskStatus, req.Task, "DONE")
	ctrl.SlotPhase = "RELEASE_PENDING"
	ctrl.WakePending = true
	s.ScheduleReminder("dispatch-reconcile", time.Minute)
	s.ScheduleReminder("dispatch-release", time.Minute)
	return &DrCompleteResponse{}
}

// OnDrConfirmReleaseT1 confirms removal of task t1's registry slot lease and
// re-arms dispatch so queued work wakes again. It never increments the slot
// generation: generations are consumed only by new grants.
//
//sofa:rpc method=ConfirmReleaseT1 req=DrConfirmReleaseT1Request resp=*DrConfirmReleaseT1Response reminder=dispatch-release
func OnDrConfirmReleaseT1(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrConfirmReleaseT1Request) *DrConfirmReleaseT1Response {
	s.Require(ctrl.Incarnation >= 1)
	s.Require(ctrl.RegistrySlotOwner == "t1")
	s.Require(ctrl.SlotPhase == "RELEASE_PENDING")
	s.Require(ctrl.TaskStatus["t1"] == "DONE")
	s.Require(ctrl.TaskLease["t1"] != 0 || ctrl.PreclaimLease["t1"] != "none")
	ctrl.RegistrySlotOwner = "none"
	ctrl.SlotPhase = "IDLE"
	actorspec.MapSet(&ctrl.TaskLease, "t1", 0)
	actorspec.MapSet(&ctrl.PreclaimLease, "t1", "none")
	actorspec.MapSet(&ctrl.DispatcherTracked, "t1", false)
	ctrl.WakePending = true
	s.ScheduleReminder("dispatch-reconcile", time.Minute)
	return &DrConfirmReleaseT1Response{}
}

// OnDrConfirmReleaseT2 is the t2 sibling of OnDrConfirmReleaseT1.
//
//sofa:rpc method=ConfirmReleaseT2 req=DrConfirmReleaseT2Request resp=*DrConfirmReleaseT2Response reminder=dispatch-release
func OnDrConfirmReleaseT2(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrConfirmReleaseT2Request) *DrConfirmReleaseT2Response {
	s.Require(ctrl.Incarnation >= 1)
	s.Require(ctrl.RegistrySlotOwner == "t2")
	s.Require(ctrl.SlotPhase == "RELEASE_PENDING")
	s.Require(ctrl.TaskStatus["t2"] == "DONE")
	s.Require(ctrl.TaskLease["t2"] != 0 || ctrl.PreclaimLease["t2"] != "none")
	ctrl.RegistrySlotOwner = "none"
	ctrl.SlotPhase = "IDLE"
	actorspec.MapSet(&ctrl.TaskLease, "t2", 0)
	actorspec.MapSet(&ctrl.PreclaimLease, "t2", "none")
	actorspec.MapSet(&ctrl.DispatcherTracked, "t2", false)
	ctrl.WakePending = true
	s.ScheduleReminder("dispatch-reconcile", time.Minute)
	return &DrConfirmReleaseT2Response{}
}

// OnDrRestart clears in-memory dispatcher tracking and captures the previous
// bound lease generation for stale late release attempts.
//
//sofa:rpc method=Restart req=DrRestartRequest resp=*DrRestartResponse
func OnDrRestart(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrRestartRequest) *DrRestartResponse {
	s.Require(ctrl.Incarnation == 1)
	s.Require(ctrl.Restarts == 0)
	ctrl.Restarts = ctrl.Restarts + 1
	ctrl.Incarnation = ctrl.Incarnation + 1
	ctrl.StaleLeaseGen = ctrl.RegistrySlotGen
	actorspec.MapSet(&ctrl.DispatcherTracked, "t1", false)
	actorspec.MapSet(&ctrl.DispatcherTracked, "t2", false)
	ctrl.WakePending = false
	ctrl.RehydratePending = true
	s.ScheduleReminder("dispatch-rehydrate", time.Minute)
	return &DrRestartResponse{}
}

// OnDrRehydrate rebuilds in-memory tracking from durable QUEUED/LAUNCHING/
// RUNNING/leased records with a read-only registry scan: it preserves the
// bound lease identity and slot generation unchanged, clears the pending flag,
// and re-arms dispatch so persisted queued work resumes (Issue #139 QC-003 and
// QC-005).
//
//sofa:rpc method=Rehydrate req=DrRehydrateRequest resp=*DrRehydrateResponse reminder=dispatch-rehydrate
func OnDrRehydrate(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrRehydrateRequest) *DrRehydrateResponse {
	s.Require(ctrl.Incarnation == 2)
	s.Require(ctrl.Restarts == 1)
	s.Require(ctrl.RehydratePending)
	if ctrl.TaskStatus["t1"] == "QUEUED" || ctrl.TaskStatus["t1"] == "LAUNCHING" ||
		ctrl.TaskStatus["t1"] == "RUNNING" || ctrl.TaskLease["t1"] != 0 ||
		ctrl.PreclaimLease["t1"] != "none" {
		actorspec.MapSet(&ctrl.DispatcherTracked, "t1", true)
	} else {
		actorspec.MapSet(&ctrl.DispatcherTracked, "t1", false)
	}
	if ctrl.TaskStatus["t2"] == "QUEUED" || ctrl.TaskStatus["t2"] == "LAUNCHING" ||
		ctrl.TaskStatus["t2"] == "RUNNING" || ctrl.TaskLease["t2"] != 0 ||
		ctrl.PreclaimLease["t2"] != "none" {
		actorspec.MapSet(&ctrl.DispatcherTracked, "t2", true)
	} else {
		actorspec.MapSet(&ctrl.DispatcherTracked, "t2", false)
	}
	ctrl.RehydratePending = false
	ctrl.WakePending = true
	s.ScheduleReminder("dispatch-reconcile", time.Minute)
	return &DrRehydrateResponse{}
}

// OnDrStaleRelease models the previous incarnation's late lease release. It
// may run during or after rehydrate. The registry generation fence requires the
// captured generation and the bound lease generation to match the live slot
// generation, and the task-side live-ownership check prevents an overlapping
// loser from freeing a bound LAUNCHING/RUNNING lease (Issue #139 QC-005).
//
//sofa:rpc method=StaleRelease req=DrStaleReleaseRequest resp=*DrStaleReleaseResponse
func OnDrStaleRelease(s *actorspec.Ctx, ctrl *DispatcherRegistryCtrl, dom DispatcherRegistryDomain, req DrStaleReleaseRequest) *DrStaleReleaseResponse {
	s.Require(ctrl.Restarts >= 1)
	s.Require(ctrl.RegistrySlotOwner != "none")
	s.Require(req.Task == ctrl.RegistrySlotOwner)
	s.Require(ctrl.SlotPhase != "IDLE")
	s.Require(ctrl.StaleLeaseGen == ctrl.RegistrySlotGen)
	s.Require(ctrl.TaskLease[req.Task] != 0)
	s.Require(ctrl.TaskLease[req.Task] == ctrl.StaleLeaseGen)
	s.Require(ctrl.TaskLease[req.Task] == ctrl.RegistrySlotGen)
	s.Require(ctrl.TaskStatus[req.Task] != "RUNNING")
	s.Require(!(ctrl.TaskStatus[req.Task] == "LAUNCHING" && ctrl.SlotPhase == "BOUND")) //nolint:staticcheck // QF1001: TLA+ guard keeps explicit negated conjunction for specgen lowering
	ctrl.RegistrySlotOwner = "none"
	ctrl.SlotPhase = "IDLE"
	actorspec.MapSet(&ctrl.TaskLease, req.Task, 0)
	actorspec.MapSet(&ctrl.PreclaimLease, req.Task, "none")
	actorspec.MapSet(&ctrl.DispatcherTracked, req.Task, false)
	ctrl.WakePending = true
	s.ScheduleReminder("dispatch-reconcile", time.Minute)
	return &DrStaleReleaseResponse{}
}

// Inv_NoOrphanPreclaimSlot asserts every held slot corresponds either to a
// matching bound LAUNCHING/RUNNING lease at the live generation or to an
// explicit live preclaim/bind/cleanup obligation phase; no stale key alone can
// justify a held slot. With no owner the phase and per-task lease/cleanup keys
// must be clean.
func Inv_NoOrphanPreclaimSlot(ctrl *DispatcherRegistryCtrl) bool {
	return actorspec.MapForAll(ctrl.TaskStatus, func(task string, status string) bool {
		return actorspec.Implies(ctrl.RegistrySlotOwner == task,
			ctrl.SlotPhase != "IDLE" &&
				actorspec.Implies(
					ctrl.SlotPhase == "PRECLAIMED" || ctrl.SlotPhase == "BIND_BLOCKED",
					ctrl.PreclaimLease[task] != "none" && ctrl.TaskLease[task] == 0 && status == "LAUNCHING") &&
				actorspec.Implies(ctrl.SlotPhase == "BOUND",
					ctrl.TaskLease[task] != 0 && ctrl.TaskLease[task] == ctrl.RegistrySlotGen &&
						(status == "LAUNCHING" || status == "RUNNING")) &&
				actorspec.Implies(ctrl.SlotPhase == "RELEASE_PENDING",
					(ctrl.TaskLease[task] != 0 || ctrl.PreclaimLease[task] != "none") && status == "DONE")) &&
			actorspec.Implies(ctrl.RegistrySlotOwner == "none",
				ctrl.SlotPhase == "IDLE" && ctrl.TaskLease[task] == 0 && ctrl.PreclaimLease[task] == "none")
	})
}

// Inv_NoDoubleReleaseLiveLease asserts a running task retains its slot owner
// and matching live bound lease generation, and a bound LAUNCHING task keeps
// its slot ownership and bound lease until StartTask runs; a stale dispatcher
// must never free either live lease.
func Inv_NoDoubleReleaseLiveLease(ctrl *DispatcherRegistryCtrl) bool {
	return actorspec.MapForAll(ctrl.TaskStatus, func(task string, status string) bool {
		return actorspec.Implies(status == "RUNNING",
			ctrl.RegistrySlotOwner == task && ctrl.SlotPhase == "BOUND" &&
				ctrl.TaskLease[task] != 0 && ctrl.TaskLease[task] == ctrl.RegistrySlotGen) &&
			actorspec.Implies(status == "LAUNCHING",
				ctrl.RegistrySlotOwner == task &&
					(ctrl.SlotPhase == "PRECLAIMED" || ctrl.SlotPhase == "BIND_BLOCKED" ||
						ctrl.SlotPhase == "BOUND") &&
					actorspec.Implies(ctrl.SlotPhase == "BOUND",
						ctrl.TaskLease[task] != 0 && ctrl.TaskLease[task] == ctrl.RegistrySlotGen))
	})
}

// Inv_AtMostOneActivePerSlot asserts a single-slot worker never runs or
// launches two tasks concurrently.
func Inv_AtMostOneActivePerSlot(ctrl *DispatcherRegistryCtrl) bool {
	return !((ctrl.TaskStatus["t1"] == "LAUNCHING" || ctrl.TaskStatus["t1"] == "RUNNING") && //nolint:staticcheck // QF1001: TLA+ invariant keeps explicit negated conjunction for specgen lowering
		(ctrl.TaskStatus["t2"] == "LAUNCHING" || ctrl.TaskStatus["t2"] == "RUNNING"))
}

// Live_NoLostWakeup asserts that for each task, tracked queued work with a free
// slot eventually reaches RUNNING (or is explicitly externally canceled). A
// premature wake consumption that leaves the queue stuck, a suppressed launch
// after lease reservation, or a confirmed release that fails to re-arm dispatch
// violates this property.
func Live_NoLostWakeup(ctrl *DispatcherRegistryCtrl) bool {
	return actorspec.MapForAll(ctrl.TaskStatus, func(task string, status string) bool {
		return actorspec.LeadsTo(
			ctrl.RegistrySlotOwner == "none" && ctrl.DispatcherTracked[task] && status == "QUEUED",
			ctrl.TaskStatus[task] == "RUNNING" || ctrl.TaskStatus[task] == "DONE" || ctrl.CanceledTask == task,
		)
	})
}

// Live_RestartRehydrateConverges asserts two separate per-task obligations
// after a restart:
//
//  1. Tracking recovery: a pending rehydrate eventually clears itself and
//     rebuilds in-memory tracking exactly from durable QUEUED/LAUNCHING/
//     RUNNING or leased/preclaimed records (absent and terminal tasks stay
//     untracked).
//  2. Dispatch recovery: a durably QUEUED task after restart, independent of
//     in-memory tracking, eventually reaches RUNNING (or completion/cancel)
//     once the slot is free; a slot reservation (LAUNCHING) never discharges
//     that obligation.
func Live_RestartRehydrateConverges(ctrl *DispatcherRegistryCtrl) bool {
	return actorspec.MapForAll(ctrl.TaskStatus, func(task string, status string) bool {
		// The explicit Go parentheses keep the two non-associative ~> operators
		// in separate precedence scopes in the generated TLA+.
		return (actorspec.LeadsTo(
			ctrl.Restarts >= 1 && ctrl.RehydratePending,
			!ctrl.RehydratePending &&
				ctrl.DispatcherTracked[task] == (status == "QUEUED" || status == "LAUNCHING" ||
					status == "RUNNING" || ctrl.TaskLease[task] != 0 || ctrl.PreclaimLease[task] != "none"),
		)) && (actorspec.LeadsTo(
			ctrl.Restarts >= 1 && status == "QUEUED" && ctrl.RegistrySlotOwner == "none",
			status == "RUNNING" || status == "DONE" || ctrl.CanceledTask == task,
		))
	})
}
