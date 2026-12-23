// Package actors also holds TLA-only protocol models with no production Go
// package. This file models the Issue #155 OperatorActor x RunActor global
// pause / E-Stop / index-sync protocol:
//
//   - the OperatorActor persists globalMode, a monotonic globalEpoch, one
//     durable pendingIntent per run and a revisioned run index projection; a
//     global control change is never lost across an actor crash/restart because
//     the volatile in-flight command slot is always re-driven from the persisted
//     intent by a fair reconcile action;
//   - registration (OperatorAdmitRun) and the first RunActor dispatch
//     (RunStartDispatchR1/R2) are distinct transitions so an intervening global
//     lock can park an admitted run before it ever starts, and an admission
//     witness proves no pending index registration is created under the lock;
//   - cooperative global PAUSE enters PAUSING, a GlobalResume during settlement
//     queues an epoch-stamped resume, and a newer GlobalEStop supersedes that
//     queued resume;
//   - every global transition stamps a new epoch into the command token; the
//     overwritten command is retained in a bounded prior slot so TLC can replay
//     a stale command after a newer command applied and prove the replay fence
//     changes neither run status, applied epoch nor newer pending intent;
//   - the RunActor persists runStatus, pauseSource, appliedEpoch, a durable
//     manual-pause ownership witness (sticky ManualOrigin) and a bounded
//     queuedResumeEpoch; settling a pause writes a durable status/source/revision
//     report token atomically with the status change, retaining the prior
//     PAUSING report so the OperatorActor index can never regress from a
//     settled PAUSED report and can never remain stuck at PAUSING;
//   - terminal runs are immutable: global targeting and delivery both reject
//     SUCCEEDED/FAILED runs and a terminal outcome witness proves the exact
//     outcome is preserved.
//
// Report tokens carry an ordered revision level so the receiver's strict
// revision guard is exercised by TLC: RUNNING1 (1), PAUSING2_* (2),
// PAUSED3_*/SUCCEEDED3/FAILED3 (3), RUNNING4 (4), PAUSING5_GLOBAL/PAUSED5_ESTOP
// (5), PAUSED6_* (6), RUNNING7 (7), PAUSED8_ESTOP (8).
//
// Weak fairness is attached only to the internal reminder-driven delivery,
// replay, outbox-drain, settle and reconcile actions; external RPCs and crashes
// stay unfair so liveness cannot become vacuously true. The model covers #149
// QC-001/002/003 and #154.
package actors

import (
	"time"

	"github.com/lonegunmanb/sofa/nib/actorspec"
)

//sofa:actor name=OperatorRunGlobal type=OperatorRunGlobalActor package=operatorrunglobal domain_type=OperatorRunGlobalDomain constructor=manual
//tla:model_set Runs = {r1, r2}
//tla:bound MaxEpoch = 2
//tla:bound MaxGlobalEpoch = 3
//tla:bound MaxAppliedEpoch = 3
//tla:bound MaxQueuedResumeEpoch = 3
//tla:bound MaxOpIndexRev = 8
//tla:bound MaxCrashCount = 1

// OperatorRunGlobalCtrl is the finite OperatorActor x RunActor control
// projection. Command and report payloads are encoded as small tokens carrying
// status, provenance and ordered revision so TLC can check late delivery,
// stale replay and index revision monotonicity within the state budget.
type OperatorRunGlobalCtrl struct {
	GlobalMode         string            `tla:"kind=Scalar, values={NONE,PAUSED,ESTOP}, desc=Global control mode"`
	GlobalEpoch        uint64            `tla:"kind=Scalar, desc=Monotonic global control epoch"`
	PendingIntent      map[string]string `tla:"kind=Map, elem=Runs, values={NONE,PAUSE,ESTOP,RESUME}, desc=Durable per-run persisted control intent"`
	OpIndex            map[string]string `tla:"kind=Map, elem=Runs, values={NONE,QUEUED,RUNNING,PAUSING,PAUSED,SUCCEEDED,FAILED}, desc=OperatorActor run index projection"`
	OpIndexRev         map[string]uint64 `tla:"kind=Map, elem=Runs, desc=Revision of the OperatorActor run index projection"`
	IndexSettled       map[string]bool   `tla:"kind=Map, elem=Runs, desc=Monotonic receiver witness that the index accepted a settled PAUSED report"`
	RunStatus          map[string]string `tla:"kind=Map, elem=Runs, values={QUEUED,RUNNING,PAUSING,PAUSED,SUCCEEDED,FAILED}, desc=RunActor persisted run status"`
	PauseSource        map[string]string `tla:"kind=Map, elem=Runs, values={NONE,MANUAL,GLOBAL,ESTOP}, desc=Owner of the active pause"`
	AppliedEpoch       map[string]uint64 `tla:"kind=Map, elem=Runs, desc=Global epoch last applied by RunActor"`
	QueuedResumeEpoch  map[string]uint64 `tla:"kind=Map, elem=Runs, desc=Bounded queued resume witness (epoch+1)"`
	ManualPaused       map[string]bool   `tla:"kind=Map, elem=Runs, desc=Durable current manual-pause ownership witness"`
	ManualOrigin       map[string]bool   `tla:"kind=Map, elem=Runs, desc=Sticky run-local manual ownership history witness"`
	TerminalOutcome    map[string]string `tla:"kind=Map, elem=Runs, values={NONE,SUCCEEDED,FAILED}, desc=Chosen terminal outcome witness"`
	OpToRunCmd         map[string]string `tla:"kind=Map, elem=Runs, values={NONE,PAUSE1,ESTOP1,ESTOP2,ESTOP3,RESUME2}, desc=Async OperatorActor to RunActor epoch-stamped command token"`
	PriorCmd           map[string]string `tla:"kind=Map, elem=Runs, values={NONE,PAUSE1,ESTOP1,ESTOP2,ESTOP3,RESUME2}, desc=Bounded retained prior command token for stale replay"`
	OutboxReport       map[string]string `tla:"kind=Map, elem=Runs, values={NONE,RUNNING1,PAUSING2_MANUAL,PAUSING2_GLOBAL,PAUSED3_MANUAL,PAUSED3_GLOBAL,PAUSED3_ESTOP,SUCCEEDED3,FAILED3,RUNNING4,PAUSING5_GLOBAL,PAUSED5_ESTOP,PAUSED6_GLOBAL,PAUSED6_ESTOP,RUNNING7,PAUSED8_ESTOP}, desc=Durable status/source/revision report token"`
	PriorOutbox        map[string]string `tla:"kind=Map, elem=Runs, values={NONE,PAUSING2_MANUAL,PAUSING2_GLOBAL,PAUSING5_GLOBAL}, desc=Bounded retained prior PAUSING report token"`
	CrashCount         uint64            `tla:"kind=Scalar, desc=Bounded OperatorActor restart count"`
	AdmissionViolation string            `tla:"kind=Scalar, values={NONE,LOCKED}, desc=Bounded admission-under-lock witness"`
}

// RunControlRequest selects one run for a run-scoped action.
type RunControlRequest struct {
	Run string
}

// RunControlAck acknowledges one run-scoped action.
type RunControlAck struct{}

// GlobalControlRequest is the empty request of an operator-wide action.
type GlobalControlRequest struct{}

// ReminderRequest is the payload carried by durable internal reminder actions.
// Reminder records only carry name and epoch, so reminder-driven actions use
// literal run ids rather than req.Run.
type ReminderRequest struct {
	Epoch uint64
}

// GlobalControlAck acknowledges one operator-wide action.
type GlobalControlAck struct{}

// OperatorRunGlobalDomain is the marker domain of the TLA-only model.
type OperatorRunGlobalDomain interface {
	actorspec.Domain
}

// OnOperatorAdmitRun is the atomic OperatorActor registration transition. It
// records the run in the operator index as QUEUED while no global lock is
// active; the first RunActor dispatch is a separate fenced transition. The
// dead admission-violation branch is only reachable when a negative-control
// mutant removes this lock guard (#149 QC-005).
//
//sofa:rpc method=OperatorAdmitRun req=RunControlRequest resp=*RunControlAck
func OnOperatorAdmitRun(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req RunControlRequest) *RunControlAck {
	s.ScheduleReminder("operator-reconcile", time.Minute)
	s.Require(ctrl.GlobalMode == "NONE")
	s.Require(actorspec.MapGet(ctrl.OpIndex, req.Run) == "NONE")
	s.Require(actorspec.MapGet(ctrl.RunStatus, req.Run) == "QUEUED")
	if ctrl.GlobalMode != "NONE" {
		ctrl.AdmissionViolation = "LOCKED"
	}
	actorspec.MapSet(&ctrl.OpIndex, req.Run, "QUEUED")
	return &RunControlAck{}
}

// OnRunStartDispatchR1 is the separate first-dispatch transition for r1. It is
// fenced on the effective global lock, so a run registered before a global
// pause stays parked instead of starting under the lock (#149 QC-003 / QC-005).
//
//sofa:rpc method=RunStartDispatchR1 req=ReminderRequest resp=*RunControlAck reminder=operator-reconcile
func OnRunStartDispatchR1(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req ReminderRequest) *RunControlAck {
	s.Require(ctrl.GlobalMode == "NONE")
	s.Require(actorspec.MapGet(ctrl.OpIndex, "r1") == "QUEUED")
	s.Require(actorspec.MapGet(ctrl.RunStatus, "r1") == "QUEUED")

	actorspec.MapSet(&ctrl.RunStatus, "r1", "RUNNING")
	actorspec.MapSet(&ctrl.PauseSource, "r1", "NONE")
	actorspec.MapSet(&ctrl.AppliedEpoch, "r1", ctrl.GlobalEpoch)
	actorspec.MapSet(&ctrl.PendingIntent, "r1", "NONE")
	actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", 0)
	actorspec.MapSet(&ctrl.ManualPaused, "r1", false)
	actorspec.MapSet(&ctrl.ManualOrigin, "r1", false)
	actorspec.MapSet(&ctrl.TerminalOutcome, "r1", "NONE")
	actorspec.MapSet(&ctrl.OpToRunCmd, "r1", "NONE")
	actorspec.MapSet(&ctrl.PriorCmd, "r1", "NONE")
	actorspec.MapSet(&ctrl.OutboxReport, "r1", "RUNNING1")
	actorspec.MapSet(&ctrl.PriorOutbox, "r1", "NONE")
	actorspec.MapSet(&ctrl.OpIndexRev, "r1", 0)
	actorspec.MapSet(&ctrl.IndexSettled, "r1", false)
	s.ScheduleReminder("operator-reconcile", time.Minute)
	return &RunControlAck{}
}

// OnRunStartDispatchR2 is the separate first-dispatch transition for r2.
//
//sofa:rpc method=RunStartDispatchR2 req=ReminderRequest resp=*RunControlAck reminder=operator-reconcile
func OnRunStartDispatchR2(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req ReminderRequest) *RunControlAck {
	s.Require(ctrl.GlobalMode == "NONE")
	s.Require(actorspec.MapGet(ctrl.OpIndex, "r2") == "QUEUED")
	s.Require(actorspec.MapGet(ctrl.RunStatus, "r2") == "QUEUED")

	actorspec.MapSet(&ctrl.RunStatus, "r2", "RUNNING")
	actorspec.MapSet(&ctrl.PauseSource, "r2", "NONE")
	actorspec.MapSet(&ctrl.AppliedEpoch, "r2", ctrl.GlobalEpoch)
	actorspec.MapSet(&ctrl.PendingIntent, "r2", "NONE")
	actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r2", 0)
	actorspec.MapSet(&ctrl.ManualPaused, "r2", false)
	actorspec.MapSet(&ctrl.ManualOrigin, "r2", false)
	actorspec.MapSet(&ctrl.TerminalOutcome, "r2", "NONE")
	actorspec.MapSet(&ctrl.OpToRunCmd, "r2", "NONE")
	actorspec.MapSet(&ctrl.PriorCmd, "r2", "NONE")
	actorspec.MapSet(&ctrl.OutboxReport, "r2", "RUNNING1")
	actorspec.MapSet(&ctrl.PriorOutbox, "r2", "NONE")
	actorspec.MapSet(&ctrl.OpIndexRev, "r2", 0)
	actorspec.MapSet(&ctrl.IndexSettled, "r2", false)
	s.ScheduleReminder("operator-reconcile", time.Minute)
	return &RunControlAck{}
}

// OnManualPauseRun pauses one running run and enters the cooperative PAUSING
// window with durable manual ownership. Global targeting and delivery both
// exclude this ownership witness and the sticky ManualOrigin survives any
// relabeling attempt (#149 QC-001).
//
//sofa:rpc method=ManualPauseRun req=RunControlRequest resp=*RunControlAck
func OnManualPauseRun(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req RunControlRequest) *RunControlAck {
	s.ScheduleReminder("operator-reconcile", time.Minute)
	s.Require(req.Run == "r1")
	s.Require(ctrl.GlobalMode == "NONE")
	s.Require(actorspec.MapGet(ctrl.RunStatus, req.Run) == "RUNNING")
	s.Require(actorspec.MapGet(ctrl.OutboxReport, req.Run) == "RUNNING1")

	actorspec.MapSet(&ctrl.RunStatus, req.Run, "PAUSING")
	actorspec.MapSet(&ctrl.PauseSource, req.Run, "MANUAL")
	actorspec.MapSet(&ctrl.ManualPaused, req.Run, true)
	actorspec.MapSet(&ctrl.ManualOrigin, req.Run, true)
	actorspec.MapSet(&ctrl.PendingIntent, req.Run, "NONE")
	actorspec.MapSet(&ctrl.QueuedResumeEpoch, req.Run, 0)
	actorspec.MapSet(&ctrl.OutboxReport, req.Run, "PAUSING2_MANUAL")
	actorspec.MapSet(&ctrl.PriorOutbox, req.Run, "NONE")
	s.ScheduleReminder("operator-reconcile", time.Minute)
	return &RunControlAck{}
}

// OnManualResumeRun resumes a settled manual pause. It is fenced on the global
// mode so a manual resume can never bypass an active global pause.
//
//sofa:rpc method=ManualResumeRun req=RunControlRequest resp=*RunControlAck
func OnManualResumeRun(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req RunControlRequest) *RunControlAck {
	s.ScheduleReminder("operator-reconcile", time.Minute)
	s.Require(req.Run == "r1")
	s.Require(ctrl.GlobalMode == "NONE")
	s.Require(actorspec.MapGet(ctrl.ManualPaused, req.Run))
	s.Require(actorspec.MapGet(ctrl.ManualOrigin, req.Run))
	s.Require(actorspec.MapGet(ctrl.RunStatus, req.Run) == "PAUSED")
	actorspec.MapSet(&ctrl.RunStatus, req.Run, "RUNNING")
	actorspec.MapSet(&ctrl.PauseSource, req.Run, "NONE")
	actorspec.MapSet(&ctrl.ManualPaused, req.Run, false)
	actorspec.MapSet(&ctrl.ManualOrigin, req.Run, false)
	actorspec.MapSet(&ctrl.QueuedResumeEpoch, req.Run, 0)
	actorspec.MapSet(&ctrl.OutboxReport, req.Run, "RUNNING4")
	actorspec.MapSet(&ctrl.PriorOutbox, req.Run, "NONE")
	s.ScheduleReminder("operator-reconcile", time.Minute)
	return &RunControlAck{}
}

// OnRunSettlePausedR1 settles a PAUSING run r1 to PAUSED, atomically writes the
// durable status/source/revision report token (#154), retains the prior
// PAUSING report for delayed-delivery testing, and honours a still-current
// queued resume. A queued resume is consumed only while the global mode is NONE
// and its epoch witness equals globalEpoch+1; a newer GlobalEStop leaves the
// stale queue behind and fences settlement (#149 QC-002 / QC-003 / QC-007).
//
//sofa:rpc method=RunSettlePausedR1 req=ReminderRequest resp=*RunControlAck reminder=operator-reconcile
func OnRunSettlePausedR1(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req ReminderRequest) *RunControlAck {
	s.ScheduleReminder("operator-reconcile", time.Minute)
	s.Require(actorspec.MapGet(ctrl.RunStatus, "r1") == "PAUSING")

	queued := actorspec.MapGet(ctrl.QueuedResumeEpoch, "r1")
	if queued != 0 && ctrl.GlobalMode == "NONE" && queued == ctrl.GlobalEpoch+1 {
		actorspec.MapSet(&ctrl.RunStatus, "r1", "RUNNING")
		actorspec.MapSet(&ctrl.PauseSource, "r1", "NONE")
		actorspec.MapSet(&ctrl.ManualPaused, "r1", false)
		actorspec.MapSet(&ctrl.ManualOrigin, "r1", false)
		actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", 0)
		actorspec.MapSet(&ctrl.AppliedEpoch, "r1", ctrl.GlobalEpoch)
		if actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSING5_GLOBAL" {
			actorspec.MapSet(&ctrl.OutboxReport, "r1", "RUNNING7")
		} else {
			actorspec.MapSet(&ctrl.OutboxReport, "r1", "RUNNING4")
		}
		actorspec.MapSet(&ctrl.PriorOutbox, "r1", "NONE")
	} else {
		actorspec.MapSet(&ctrl.RunStatus, "r1", "PAUSED")
		actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", 0)
		actorspec.MapSet(&ctrl.PriorOutbox, "r1", actorspec.MapGet(ctrl.OutboxReport, "r1"))
		if actorspec.MapGet(ctrl.ManualPaused, "r1") {
			actorspec.MapSet(&ctrl.PauseSource, "r1", "MANUAL")
			actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED3_MANUAL")
		} else if actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSING5_GLOBAL" {
			if actorspec.MapGet(ctrl.PauseSource, "r1") == "ESTOP" {
				actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED6_ESTOP")
			} else {
				actorspec.MapSet(&ctrl.PauseSource, "r1", "GLOBAL")
				actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED6_GLOBAL")
			}
		} else if actorspec.MapGet(ctrl.PauseSource, "r1") == "ESTOP" {
			actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED3_ESTOP")
		} else {
			actorspec.MapSet(&ctrl.PauseSource, "r1", "GLOBAL")
			actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED3_GLOBAL")
		}
	}
	s.ScheduleReminder("operator-reconcile", time.Minute)
	return &RunControlAck{}
}

// OnRunSettlePausedR2 settles a PAUSING run r2 to PAUSED with the same atomic
// report token and queued-resume fence. Prior report retention is bounded to
// r1 as the single retained-slot witness.
//
//sofa:rpc method=RunSettlePausedR2 req=ReminderRequest resp=*RunControlAck reminder=operator-reconcile
func OnRunSettlePausedR2(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req ReminderRequest) *RunControlAck {
	s.ScheduleReminder("operator-reconcile", time.Minute)
	s.Require(actorspec.MapGet(ctrl.RunStatus, "r2") == "PAUSING")

	queued := actorspec.MapGet(ctrl.QueuedResumeEpoch, "r2")
	if queued != 0 && ctrl.GlobalMode == "NONE" && queued == ctrl.GlobalEpoch+1 {
		actorspec.MapSet(&ctrl.RunStatus, "r2", "RUNNING")
		actorspec.MapSet(&ctrl.PauseSource, "r2", "NONE")
		actorspec.MapSet(&ctrl.ManualPaused, "r2", false)
		actorspec.MapSet(&ctrl.ManualOrigin, "r2", false)
		actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r2", 0)
		actorspec.MapSet(&ctrl.AppliedEpoch, "r2", ctrl.GlobalEpoch)
		actorspec.MapSet(&ctrl.OutboxReport, "r2", "RUNNING4")
	} else {
		actorspec.MapSet(&ctrl.RunStatus, "r2", "PAUSED")
		actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r2", 0)
		actorspec.MapSet(&ctrl.PriorOutbox, "r2", "NONE")
		if actorspec.MapGet(ctrl.ManualPaused, "r2") {
			actorspec.MapSet(&ctrl.PauseSource, "r2", "MANUAL")
			actorspec.MapSet(&ctrl.OutboxReport, "r2", "PAUSED3_MANUAL")
		} else if actorspec.MapGet(ctrl.PauseSource, "r2") == "ESTOP" {
			actorspec.MapSet(&ctrl.OutboxReport, "r2", "PAUSED3_ESTOP")
		} else {
			actorspec.MapSet(&ctrl.PauseSource, "r2", "GLOBAL")
			actorspec.MapSet(&ctrl.OutboxReport, "r2", "PAUSED3_GLOBAL")
		}
	}
	s.ScheduleReminder("operator-reconcile", time.Minute)
	return &RunControlAck{}
}

// OnRunFinishTerminal settles an initially running run to SUCCEEDED or FAILED,
// publishes the durable report token, records the chosen terminal outcome
// witness and discards any pending control intent. Terminal runs are never
// targeted or revived by later global actions or delayed messages (#149
// QC-006).
//
//sofa:rpc method=RunFinishTerminal req=RunControlRequest resp=*RunControlAck
func OnRunFinishTerminal(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req RunControlRequest) *RunControlAck {
	s.ScheduleReminder("operator-reconcile", time.Minute)
	s.Require(req.Run == "r1")
	s.Require(actorspec.MapGet(ctrl.RunStatus, req.Run) == "RUNNING")
	s.Require(actorspec.MapGet(ctrl.OutboxReport, req.Run) == "RUNNING1")

	if ctrl.GlobalEpoch == 0 {
		actorspec.MapSet(&ctrl.RunStatus, req.Run, "SUCCEEDED")
		actorspec.MapSet(&ctrl.TerminalOutcome, req.Run, "SUCCEEDED")
		actorspec.MapSet(&ctrl.OutboxReport, req.Run, "SUCCEEDED3")
	} else {
		actorspec.MapSet(&ctrl.RunStatus, req.Run, "FAILED")
		actorspec.MapSet(&ctrl.TerminalOutcome, req.Run, "FAILED")
		actorspec.MapSet(&ctrl.OutboxReport, req.Run, "FAILED3")
	}
	actorspec.MapSet(&ctrl.PauseSource, req.Run, "NONE")
	actorspec.MapSet(&ctrl.ManualPaused, req.Run, false)
	actorspec.MapSet(&ctrl.ManualOrigin, req.Run, false)
	actorspec.MapSet(&ctrl.PendingIntent, req.Run, "NONE")
	actorspec.MapSet(&ctrl.QueuedResumeEpoch, req.Run, 0)
	actorspec.MapSet(&ctrl.AppliedEpoch, req.Run, ctrl.GlobalEpoch)
	actorspec.MapSet(&ctrl.PriorOutbox, req.Run, "NONE")
	return &RunControlAck{}
}

// OnGlobalPause raises the monotonic global epoch, persists PAUSE for every
// applicable run, leaves QUEUED/manual/terminal runs untouched, stamps PAUSE1
// into the in-flight command slot and retains the overwritten command token so
// a stale replay can be fenced (#149 QC-001 / QC-002 / QC-003 / QC-005 /
// QC-006).
//
//sofa:rpc method=GlobalPause req=GlobalControlRequest resp=*GlobalControlAck
func OnGlobalPause(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req GlobalControlRequest) *GlobalControlAck {
	s.Require(ctrl.GlobalMode == "NONE")
	s.Require(ctrl.GlobalEpoch < 2)
	ctrl.GlobalEpoch = ctrl.GlobalEpoch + 1
	ctrl.GlobalMode = "PAUSED"
	if actorspec.MapGet(ctrl.RunStatus, "r1") == "SUCCEEDED" ||
		actorspec.MapGet(ctrl.RunStatus, "r1") == "FAILED" ||
		actorspec.MapGet(ctrl.RunStatus, "r1") == "QUEUED" ||
		actorspec.MapGet(ctrl.ManualPaused, "r1") ||
		actorspec.MapGet(ctrl.ManualOrigin, "r1") ||
		actorspec.MapGet(ctrl.PauseSource, "r1") == "MANUAL" {
		actorspec.MapSet(&ctrl.PendingIntent, "r1", "NONE")
	} else {
		actorspec.MapSet(&ctrl.PendingIntent, "r1", "PAUSE")
		actorspec.MapSet(&ctrl.PriorCmd, "r1", actorspec.MapGet(ctrl.OpToRunCmd, "r1"))
		actorspec.MapSet(&ctrl.OpToRunCmd, "r1", "PAUSE1")
	}
	if actorspec.MapGet(ctrl.RunStatus, "r2") == "SUCCEEDED" ||
		actorspec.MapGet(ctrl.RunStatus, "r2") == "FAILED" ||
		actorspec.MapGet(ctrl.RunStatus, "r2") == "QUEUED" ||
		actorspec.MapGet(ctrl.ManualPaused, "r2") ||
		actorspec.MapGet(ctrl.ManualOrigin, "r2") ||
		actorspec.MapGet(ctrl.PauseSource, "r2") == "MANUAL" {
		actorspec.MapSet(&ctrl.PendingIntent, "r2", "NONE")
	} else {
		actorspec.MapSet(&ctrl.PendingIntent, "r2", "PAUSE")
		actorspec.MapSet(&ctrl.OpToRunCmd, "r2", "PAUSE1")
	}
	s.ScheduleReminder("operator-reconcile", time.Minute)
	return &GlobalControlAck{}
}

// OnGlobalEStop raises the monotonic global epoch, persists ESTOP for every
// applicable run, leaves QUEUED/manual/terminal runs untouched, stamps the
// epoch-tagged ESTOP token into the in-flight command slot and retains the
// overwritten command token (#149 QC-001 / QC-002 / QC-003 / QC-006).
//
//sofa:rpc method=GlobalEStop req=GlobalControlRequest resp=*GlobalControlAck
func OnGlobalEStop(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req GlobalControlRequest) *GlobalControlAck {
	s.Require(ctrl.GlobalMode != "ESTOP")
	s.Require(ctrl.GlobalEpoch < 3)
	ctrl.GlobalEpoch = ctrl.GlobalEpoch + 1
	ctrl.GlobalMode = "ESTOP"
	if actorspec.MapGet(ctrl.RunStatus, "r1") == "SUCCEEDED" ||
		actorspec.MapGet(ctrl.RunStatus, "r1") == "FAILED" ||
		actorspec.MapGet(ctrl.RunStatus, "r1") == "QUEUED" ||
		actorspec.MapGet(ctrl.ManualPaused, "r1") ||
		actorspec.MapGet(ctrl.ManualOrigin, "r1") ||
		actorspec.MapGet(ctrl.PauseSource, "r1") == "MANUAL" {
		actorspec.MapSet(&ctrl.PendingIntent, "r1", "NONE")
	} else {
		actorspec.MapSet(&ctrl.PendingIntent, "r1", "ESTOP")
		actorspec.MapSet(&ctrl.PriorCmd, "r1", actorspec.MapGet(ctrl.OpToRunCmd, "r1"))
		if ctrl.GlobalEpoch == 1 {
			actorspec.MapSet(&ctrl.OpToRunCmd, "r1", "ESTOP1")
		} else if ctrl.GlobalEpoch == 2 {
			actorspec.MapSet(&ctrl.OpToRunCmd, "r1", "ESTOP2")
		} else {
			actorspec.MapSet(&ctrl.OpToRunCmd, "r1", "ESTOP3")
		}
	}
	if actorspec.MapGet(ctrl.RunStatus, "r2") == "SUCCEEDED" ||
		actorspec.MapGet(ctrl.RunStatus, "r2") == "FAILED" ||
		actorspec.MapGet(ctrl.RunStatus, "r2") == "QUEUED" ||
		actorspec.MapGet(ctrl.ManualPaused, "r2") ||
		actorspec.MapGet(ctrl.ManualOrigin, "r2") ||
		actorspec.MapGet(ctrl.PauseSource, "r2") == "MANUAL" {
		actorspec.MapSet(&ctrl.PendingIntent, "r2", "NONE")
	} else {
		actorspec.MapSet(&ctrl.PendingIntent, "r2", "ESTOP")
		if ctrl.GlobalEpoch == 1 {
			actorspec.MapSet(&ctrl.OpToRunCmd, "r2", "ESTOP1")
		} else if ctrl.GlobalEpoch == 2 {
			actorspec.MapSet(&ctrl.OpToRunCmd, "r2", "ESTOP2")
		} else {
			actorspec.MapSet(&ctrl.OpToRunCmd, "r2", "ESTOP3")
		}
	}
	s.ScheduleReminder("operator-reconcile", time.Minute)
	return &GlobalControlAck{}
}

// OnGlobalResume raises the monotonic global epoch, clears globalMode, persists
// RESUME only for non-manual PAUSED/PAUSING runs, stamps RESUME2 into the
// in-flight command slot and retains the overwritten command token. Manual
// ownership, terminal runs and QUEUED runs are never targeted (#149 QC-001 /
// QC-002 / QC-003 / QC-006).
//
//sofa:rpc method=GlobalResume req=GlobalControlRequest resp=*GlobalControlAck
func OnGlobalResume(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req GlobalControlRequest) *GlobalControlAck {
	s.Require(ctrl.GlobalMode != "NONE")
	s.Require(ctrl.GlobalEpoch < 2)
	ctrl.GlobalEpoch = ctrl.GlobalEpoch + 1
	ctrl.GlobalMode = "NONE"
	if actorspec.MapGet(ctrl.RunStatus, "r1") == "SUCCEEDED" ||
		actorspec.MapGet(ctrl.RunStatus, "r1") == "FAILED" ||
		actorspec.MapGet(ctrl.RunStatus, "r1") == "QUEUED" ||
		actorspec.MapGet(ctrl.ManualPaused, "r1") ||
		actorspec.MapGet(ctrl.ManualOrigin, "r1") ||
		actorspec.MapGet(ctrl.PauseSource, "r1") == "MANUAL" {
		actorspec.MapSet(&ctrl.PendingIntent, "r1", "NONE")
	} else if actorspec.MapGet(ctrl.RunStatus, "r1") == "PAUSED" ||
		actorspec.MapGet(ctrl.RunStatus, "r1") == "PAUSING" {
		actorspec.MapSet(&ctrl.PendingIntent, "r1", "RESUME")
		actorspec.MapSet(&ctrl.PriorCmd, "r1", actorspec.MapGet(ctrl.OpToRunCmd, "r1"))
		actorspec.MapSet(&ctrl.OpToRunCmd, "r1", "RESUME2")
	} else {
		actorspec.MapSet(&ctrl.PendingIntent, "r1", "NONE")
	}
	if actorspec.MapGet(ctrl.RunStatus, "r2") == "SUCCEEDED" ||
		actorspec.MapGet(ctrl.RunStatus, "r2") == "FAILED" ||
		actorspec.MapGet(ctrl.RunStatus, "r2") == "QUEUED" ||
		actorspec.MapGet(ctrl.ManualPaused, "r2") ||
		actorspec.MapGet(ctrl.ManualOrigin, "r2") ||
		actorspec.MapGet(ctrl.PauseSource, "r2") == "MANUAL" {
		actorspec.MapSet(&ctrl.PendingIntent, "r2", "NONE")
	} else if actorspec.MapGet(ctrl.RunStatus, "r2") == "PAUSED" ||
		actorspec.MapGet(ctrl.RunStatus, "r2") == "PAUSING" {
		actorspec.MapSet(&ctrl.PendingIntent, "r2", "RESUME")
		actorspec.MapSet(&ctrl.OpToRunCmd, "r2", "RESUME2")
	} else {
		actorspec.MapSet(&ctrl.PendingIntent, "r2", "NONE")
	}
	s.ScheduleReminder("operator-reconcile", time.Minute)
	return &GlobalControlAck{}
}

// OnDeliverOpToRunCmdR1 delivers the epoch-stamped in-flight command token to
// run r1. The command applies only when its epoch equals the current global
// epoch, is newer than the applied epoch and matches the durable pending intent.
// A valid command leaves the token in place so a duplicate delivery exercises
// the stale/duplicate acknowledgment path; an invalid or duplicate delivery
// clears only the volatile command slot (#149 QC-002 / QC-003 / QC-006).
//
//sofa:rpc method=DeliverOpToRunCmdR1 req=ReminderRequest resp=*RunControlAck reminder=operator-reconcile
func OnDeliverOpToRunCmdR1(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req ReminderRequest) *RunControlAck {
	s.ScheduleReminder("operator-reconcile", time.Minute)
	cmd := actorspec.MapGet(ctrl.OpToRunCmd, "r1")
	s.Require(cmd != "NONE")
	applied := actorspec.MapGet(ctrl.AppliedEpoch, "r1")
	pending := actorspec.MapGet(ctrl.PendingIntent, "r1")
	if (cmd == "PAUSE1" && ctrl.GlobalEpoch == 1 && 1 > applied && pending == "PAUSE") ||
		(cmd == "ESTOP1" && ctrl.GlobalEpoch == 1 && 1 > applied && pending == "ESTOP") ||
		(cmd == "ESTOP2" && ctrl.GlobalEpoch == 2 && 2 > applied && pending == "ESTOP") ||
		(cmd == "ESTOP3" && ctrl.GlobalEpoch == 3 && 3 > applied && pending == "ESTOP") ||
		(cmd == "RESUME2" && ctrl.GlobalEpoch == 2 && 2 > applied && pending == "RESUME") {
		ctrl.CrashCount = 0
		actorspec.MapSet(&ctrl.AppliedEpoch, "r1", ctrl.GlobalEpoch)
		actorspec.MapSet(&ctrl.PendingIntent, "r1", "NONE")
		if cmd == "RESUME2" {
			if !actorspec.MapGet(ctrl.ManualPaused, "r1") && actorspec.MapGet(ctrl.PauseSource, "r1") != "MANUAL" {
				if actorspec.MapGet(ctrl.RunStatus, "r1") == "PAUSED" {
					actorspec.MapSet(&ctrl.RunStatus, "r1", "RUNNING")
					actorspec.MapSet(&ctrl.PauseSource, "r1", "NONE")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", 0)
					if actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSED3_GLOBAL" ||
						actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSED3_ESTOP" ||
						actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSED3_MANUAL" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "RUNNING4")
					} else {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "RUNNING7")
					}
				} else if actorspec.MapGet(ctrl.RunStatus, "r1") == "PAUSING" {
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", ctrl.GlobalEpoch+1)
				}
			}
		} else if cmd == "ESTOP1" || cmd == "ESTOP2" || cmd == "ESTOP3" {
			if !actorspec.MapGet(ctrl.ManualPaused, "r1") && actorspec.MapGet(ctrl.PauseSource, "r1") != "MANUAL" {
				if actorspec.MapGet(ctrl.RunStatus, "r1") == "RUNNING" {
					actorspec.MapSet(&ctrl.RunStatus, "r1", "PAUSED")
					actorspec.MapSet(&ctrl.PauseSource, "r1", "ESTOP")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", 0)
					actorspec.MapSet(&ctrl.PriorOutbox, "r1", "NONE")
					if actorspec.MapGet(ctrl.OutboxReport, "r1") == "RUNNING4" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED5_ESTOP")
					} else if actorspec.MapGet(ctrl.OutboxReport, "r1") == "RUNNING7" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED8_ESTOP")
					} else {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED3_ESTOP")
					}
				} else if actorspec.MapGet(ctrl.RunStatus, "r1") == "PAUSING" {
					actorspec.MapSet(&ctrl.RunStatus, "r1", "PAUSED")
					actorspec.MapSet(&ctrl.PauseSource, "r1", "ESTOP")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", 0)
					actorspec.MapSet(&ctrl.PriorOutbox, "r1", actorspec.MapGet(ctrl.OutboxReport, "r1"))
					if actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSING5_GLOBAL" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED6_ESTOP")
					} else {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED3_ESTOP")
					}
				} else if actorspec.MapGet(ctrl.RunStatus, "r1") == "PAUSED" {
					actorspec.MapSet(&ctrl.PauseSource, "r1", "ESTOP")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", 0)
					actorspec.MapSet(&ctrl.PriorOutbox, "r1", "NONE")
					if actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSED3_MANUAL" ||
						actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSED3_GLOBAL" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED3_ESTOP")
					} else if actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSED5_ESTOP" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED5_ESTOP")
					} else if actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSED8_ESTOP" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED8_ESTOP")
					} else {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED6_ESTOP")
					}
				}
			}
		} else {
			if !actorspec.MapGet(ctrl.ManualPaused, "r1") && actorspec.MapGet(ctrl.PauseSource, "r1") != "MANUAL" {
				if actorspec.MapGet(ctrl.RunStatus, "r1") == "RUNNING" {
					actorspec.MapSet(&ctrl.RunStatus, "r1", "PAUSING")
					actorspec.MapSet(&ctrl.PauseSource, "r1", "GLOBAL")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", 0)
					actorspec.MapSet(&ctrl.PriorOutbox, "r1", "NONE")
					if actorspec.MapGet(ctrl.OutboxReport, "r1") == "RUNNING4" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSING5_GLOBAL")
					} else {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSING2_GLOBAL")
					}
				} else if actorspec.MapGet(ctrl.RunStatus, "r1") == "PAUSING" {
					actorspec.MapSet(&ctrl.PauseSource, "r1", "GLOBAL")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", 0)
				} else if actorspec.MapGet(ctrl.RunStatus, "r1") == "PAUSED" {
					actorspec.MapSet(&ctrl.PauseSource, "r1", "GLOBAL")
					actorspec.MapSet(&ctrl.PriorOutbox, "r1", "NONE")
					actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED3_GLOBAL")
				}
			}
		}
	} else {
		actorspec.MapSet(&ctrl.OpToRunCmd, "r1", "NONE")
	}
	return &RunControlAck{}
}

// OnDeliverOpToRunCmdR2 delivers the epoch-stamped in-flight command token to
// run r2 with the same epoch fence and duplicate-ack path.
//
//sofa:rpc method=DeliverOpToRunCmdR2 req=ReminderRequest resp=*RunControlAck reminder=operator-reconcile
func OnDeliverOpToRunCmdR2(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req ReminderRequest) *RunControlAck {
	s.ScheduleReminder("operator-reconcile", time.Minute)
	cmd := actorspec.MapGet(ctrl.OpToRunCmd, "r2")
	s.Require(cmd != "NONE")
	applied := actorspec.MapGet(ctrl.AppliedEpoch, "r2")
	pending := actorspec.MapGet(ctrl.PendingIntent, "r2")
	if (cmd == "PAUSE1" && ctrl.GlobalEpoch == 1 && 1 > applied && pending == "PAUSE") ||
		(cmd == "ESTOP1" && ctrl.GlobalEpoch == 1 && 1 > applied && pending == "ESTOP") ||
		(cmd == "ESTOP2" && ctrl.GlobalEpoch == 2 && 2 > applied && pending == "ESTOP") ||
		(cmd == "ESTOP3" && ctrl.GlobalEpoch == 3 && 3 > applied && pending == "ESTOP") ||
		(cmd == "RESUME2" && ctrl.GlobalEpoch == 2 && 2 > applied && pending == "RESUME") {
		ctrl.CrashCount = 0
		actorspec.MapSet(&ctrl.AppliedEpoch, "r2", ctrl.GlobalEpoch)
		actorspec.MapSet(&ctrl.PendingIntent, "r2", "NONE")
		if cmd == "RESUME2" {
			if !actorspec.MapGet(ctrl.ManualPaused, "r2") && actorspec.MapGet(ctrl.PauseSource, "r2") != "MANUAL" {
				if actorspec.MapGet(ctrl.RunStatus, "r2") == "PAUSED" {
					actorspec.MapSet(&ctrl.RunStatus, "r2", "RUNNING")
					actorspec.MapSet(&ctrl.PauseSource, "r2", "NONE")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r2", 0)
					actorspec.MapSet(&ctrl.OutboxReport, "r2", "RUNNING4")
				} else if actorspec.MapGet(ctrl.RunStatus, "r2") == "PAUSING" {
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r2", ctrl.GlobalEpoch+1)
				}
			}
		} else if cmd == "ESTOP1" || cmd == "ESTOP2" || cmd == "ESTOP3" {
			if !actorspec.MapGet(ctrl.ManualPaused, "r2") && actorspec.MapGet(ctrl.PauseSource, "r2") != "MANUAL" {
				if actorspec.MapGet(ctrl.RunStatus, "r2") == "RUNNING" {
					actorspec.MapSet(&ctrl.RunStatus, "r2", "PAUSED")
					actorspec.MapSet(&ctrl.PauseSource, "r2", "ESTOP")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r2", 0)
					if actorspec.MapGet(ctrl.OutboxReport, "r2") == "RUNNING4" {
						actorspec.MapSet(&ctrl.OutboxReport, "r2", "PAUSED5_ESTOP")
					} else {
						actorspec.MapSet(&ctrl.OutboxReport, "r2", "PAUSED3_ESTOP")
					}
				} else if actorspec.MapGet(ctrl.RunStatus, "r2") == "PAUSING" {
					actorspec.MapSet(&ctrl.RunStatus, "r2", "PAUSED")
					actorspec.MapSet(&ctrl.PauseSource, "r2", "ESTOP")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r2", 0)
					actorspec.MapSet(&ctrl.OutboxReport, "r2", "PAUSED3_ESTOP")
				} else if actorspec.MapGet(ctrl.RunStatus, "r2") == "PAUSED" {
					actorspec.MapSet(&ctrl.PauseSource, "r2", "ESTOP")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r2", 0)
					if actorspec.MapGet(ctrl.OutboxReport, "r2") == "PAUSED5_ESTOP" {
						actorspec.MapSet(&ctrl.OutboxReport, "r2", "PAUSED5_ESTOP")
					} else {
						actorspec.MapSet(&ctrl.OutboxReport, "r2", "PAUSED3_ESTOP")
					}
				}
			}
		} else {
			if !actorspec.MapGet(ctrl.ManualPaused, "r2") && actorspec.MapGet(ctrl.PauseSource, "r2") != "MANUAL" {
				if actorspec.MapGet(ctrl.RunStatus, "r2") == "RUNNING" {
					actorspec.MapSet(&ctrl.RunStatus, "r2", "PAUSING")
					actorspec.MapSet(&ctrl.PauseSource, "r2", "GLOBAL")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r2", 0)
					actorspec.MapSet(&ctrl.OutboxReport, "r2", "PAUSING2_GLOBAL")
				} else if actorspec.MapGet(ctrl.RunStatus, "r2") == "PAUSING" {
					actorspec.MapSet(&ctrl.PauseSource, "r2", "GLOBAL")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r2", 0)
				} else if actorspec.MapGet(ctrl.RunStatus, "r2") == "PAUSED" {
					actorspec.MapSet(&ctrl.PauseSource, "r2", "GLOBAL")
					actorspec.MapSet(&ctrl.OutboxReport, "r2", "PAUSED3_GLOBAL")
				}
			}
		}
	} else {
		actorspec.MapSet(&ctrl.OpToRunCmd, "r2", "NONE")
	}
	return &RunControlAck{}
}

// OnReplayPriorCmdR1 replays the bounded retained prior command token for r1.
// The same epoch/applied/pending fence as delivery guards the apply branch, so
// a stale replay only clears the prior slot and changes neither run status, the
// applied epoch fence nor the newer pending intent (#149 QC-002).
//
//sofa:rpc method=ReplayPriorCmdR1 req=ReminderRequest resp=*RunControlAck reminder=operator-reconcile
func OnReplayPriorCmdR1(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req ReminderRequest) *RunControlAck {
	s.ScheduleReminder("operator-reconcile", time.Minute)
	prior := actorspec.MapGet(ctrl.PriorCmd, "r1")
	s.Require(prior != "NONE")
	applied := actorspec.MapGet(ctrl.AppliedEpoch, "r1")
	pending := actorspec.MapGet(ctrl.PendingIntent, "r1")
	if (prior == "PAUSE1" && ctrl.GlobalEpoch == 1 && 1 > applied && pending == "PAUSE") ||
		(prior == "ESTOP1" && ctrl.GlobalEpoch == 1 && 1 > applied && pending == "ESTOP") ||
		(prior == "ESTOP2" && ctrl.GlobalEpoch == 2 && 2 > applied && pending == "ESTOP") ||
		(prior == "ESTOP3" && ctrl.GlobalEpoch == 3 && 3 > applied && pending == "ESTOP") ||
		(prior == "RESUME2" && ctrl.GlobalEpoch == 2 && 2 > applied && pending == "RESUME") {
		ctrl.CrashCount = 0
		actorspec.MapSet(&ctrl.AppliedEpoch, "r1", ctrl.GlobalEpoch)
		actorspec.MapSet(&ctrl.PendingIntent, "r1", "NONE")
		if prior == "RESUME2" {
			if !actorspec.MapGet(ctrl.ManualPaused, "r1") && actorspec.MapGet(ctrl.PauseSource, "r1") != "MANUAL" {
				if actorspec.MapGet(ctrl.RunStatus, "r1") == "PAUSED" {
					actorspec.MapSet(&ctrl.RunStatus, "r1", "RUNNING")
					actorspec.MapSet(&ctrl.PauseSource, "r1", "NONE")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", 0)
					if actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSED3_GLOBAL" ||
						actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSED3_ESTOP" ||
						actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSED3_MANUAL" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "RUNNING4")
					} else {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "RUNNING7")
					}
				} else if actorspec.MapGet(ctrl.RunStatus, "r1") == "PAUSING" {
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", ctrl.GlobalEpoch+1)
				}
			}
		} else if prior == "ESTOP1" || prior == "ESTOP2" || prior == "ESTOP3" {
			if !actorspec.MapGet(ctrl.ManualPaused, "r1") && actorspec.MapGet(ctrl.PauseSource, "r1") != "MANUAL" {
				if actorspec.MapGet(ctrl.RunStatus, "r1") == "RUNNING" {
					actorspec.MapSet(&ctrl.RunStatus, "r1", "PAUSED")
					actorspec.MapSet(&ctrl.PauseSource, "r1", "ESTOP")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", 0)
					actorspec.MapSet(&ctrl.PriorOutbox, "r1", "NONE")
					if actorspec.MapGet(ctrl.OutboxReport, "r1") == "RUNNING4" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED5_ESTOP")
					} else if actorspec.MapGet(ctrl.OutboxReport, "r1") == "RUNNING7" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED8_ESTOP")
					} else {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED3_ESTOP")
					}
				} else if actorspec.MapGet(ctrl.RunStatus, "r1") == "PAUSING" {
					actorspec.MapSet(&ctrl.RunStatus, "r1", "PAUSED")
					actorspec.MapSet(&ctrl.PauseSource, "r1", "ESTOP")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", 0)
					actorspec.MapSet(&ctrl.PriorOutbox, "r1", actorspec.MapGet(ctrl.OutboxReport, "r1"))
					if actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSING5_GLOBAL" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED6_ESTOP")
					} else {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED3_ESTOP")
					}
				} else if actorspec.MapGet(ctrl.RunStatus, "r1") == "PAUSED" {
					actorspec.MapSet(&ctrl.PauseSource, "r1", "ESTOP")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", 0)
					actorspec.MapSet(&ctrl.PriorOutbox, "r1", "NONE")
					if actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSED3_MANUAL" ||
						actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSED3_GLOBAL" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED3_ESTOP")
					} else if actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSED5_ESTOP" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED5_ESTOP")
					} else if actorspec.MapGet(ctrl.OutboxReport, "r1") == "PAUSED8_ESTOP" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED8_ESTOP")
					} else {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED6_ESTOP")
					}
				}
			}
		} else {
			if !actorspec.MapGet(ctrl.ManualPaused, "r1") && actorspec.MapGet(ctrl.PauseSource, "r1") != "MANUAL" {
				if actorspec.MapGet(ctrl.RunStatus, "r1") == "RUNNING" {
					actorspec.MapSet(&ctrl.RunStatus, "r1", "PAUSING")
					actorspec.MapSet(&ctrl.PauseSource, "r1", "GLOBAL")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", 0)
					actorspec.MapSet(&ctrl.PriorOutbox, "r1", "NONE")
					if actorspec.MapGet(ctrl.OutboxReport, "r1") == "RUNNING4" {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSING5_GLOBAL")
					} else {
						actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSING2_GLOBAL")
					}
				} else if actorspec.MapGet(ctrl.RunStatus, "r1") == "PAUSING" {
					actorspec.MapSet(&ctrl.PauseSource, "r1", "GLOBAL")
					actorspec.MapSet(&ctrl.QueuedResumeEpoch, "r1", 0)
				} else if actorspec.MapGet(ctrl.RunStatus, "r1") == "PAUSED" {
					actorspec.MapSet(&ctrl.PauseSource, "r1", "GLOBAL")
					actorspec.MapSet(&ctrl.PriorOutbox, "r1", "NONE")
					actorspec.MapSet(&ctrl.OutboxReport, "r1", "PAUSED3_GLOBAL")
				}
			}
		}
		actorspec.MapSet(&ctrl.PriorCmd, "r1", "NONE")
	} else {
		actorspec.MapSet(&ctrl.PriorCmd, "r1", "NONE")
	}
	return &RunControlAck{}
}

// OnDrainRunToOpOutboxR1 delivers the durable report token for r1 to the
// OperatorActor index. The receiver applies a report only when its ordered
// revision is strictly greater than the index revision, and records a monotonic
// witness when a settled PAUSED report is accepted (#154 / #149 QC-007).
//
//sofa:rpc method=DrainRunToOpOutboxR1 req=ReminderRequest resp=*RunControlAck reminder=operator-reconcile
func OnDrainRunToOpOutboxR1(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req ReminderRequest) *RunControlAck {
	s.ScheduleReminder("operator-reconcile", time.Minute)
	report := actorspec.MapGet(ctrl.OutboxReport, "r1")
	s.Require(report != "NONE")
	rev := actorspec.MapGet(ctrl.OpIndexRev, "r1")
	if report == "RUNNING1" {
		if 1 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r1", "RUNNING")
			actorspec.MapSet(&ctrl.OpIndexRev, "r1", 1)
		}
	} else if report == "PAUSING2_MANUAL" || report == "PAUSING2_GLOBAL" {
		if 2 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r1", "PAUSING")
			actorspec.MapSet(&ctrl.OpIndexRev, "r1", 2)
		}
	} else if report == "PAUSED3_MANUAL" || report == "PAUSED3_GLOBAL" || report == "PAUSED3_ESTOP" {
		if 3 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r1", "PAUSED")
			actorspec.MapSet(&ctrl.OpIndexRev, "r1", 3)
		}
		actorspec.MapSet(&ctrl.IndexSettled, "r1", true)
	} else if report == "SUCCEEDED3" {
		if 3 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r1", "SUCCEEDED")
			actorspec.MapSet(&ctrl.OpIndexRev, "r1", 3)
		}
	} else if report == "FAILED3" {
		if 3 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r1", "FAILED")
			actorspec.MapSet(&ctrl.OpIndexRev, "r1", 3)
		}
	} else if report == "RUNNING4" {
		if 4 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r1", "RUNNING")
			actorspec.MapSet(&ctrl.OpIndexRev, "r1", 4)
		}
	} else if report == "PAUSING5_GLOBAL" {
		if 5 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r1", "PAUSING")
			actorspec.MapSet(&ctrl.OpIndexRev, "r1", 5)
		}
	} else if report == "PAUSED5_ESTOP" {
		if 5 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r1", "PAUSED")
			actorspec.MapSet(&ctrl.OpIndexRev, "r1", 5)
		}
		actorspec.MapSet(&ctrl.IndexSettled, "r1", true)
	} else if report == "PAUSED6_GLOBAL" || report == "PAUSED6_ESTOP" {
		if 6 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r1", "PAUSED")
			actorspec.MapSet(&ctrl.OpIndexRev, "r1", 6)
		}
		actorspec.MapSet(&ctrl.IndexSettled, "r1", true)
	} else if report == "RUNNING7" {
		if 7 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r1", "RUNNING")
			actorspec.MapSet(&ctrl.OpIndexRev, "r1", 7)
		}
	} else if report == "PAUSED8_ESTOP" {
		if 8 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r1", "PAUSED")
			actorspec.MapSet(&ctrl.OpIndexRev, "r1", 8)
		}
		actorspec.MapSet(&ctrl.IndexSettled, "r1", true)
	}
	return &RunControlAck{}
}

// OnDrainPriorOutboxR1 delivers the bounded retained prior PAUSING report for
// r1. It uses the same revision guard, so a delayed or retried older PAUSING
// report can never regress a settled PAUSED index (#149 QC-007).
//
//sofa:rpc method=DrainPriorOutboxR1 req=ReminderRequest resp=*RunControlAck reminder=operator-reconcile
func OnDrainPriorOutboxR1(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req ReminderRequest) *RunControlAck {
	s.ScheduleReminder("operator-reconcile", time.Minute)
	prior := actorspec.MapGet(ctrl.PriorOutbox, "r1")
	s.Require(prior != "NONE")
	if prior == "PAUSING5_GLOBAL" {
		if 5 > actorspec.MapGet(ctrl.OpIndexRev, "r1") {
			actorspec.MapSet(&ctrl.OpIndex, "r1", "PAUSING")
			actorspec.MapSet(&ctrl.OpIndexRev, "r1", 5)
		}
	} else {
		if 2 > actorspec.MapGet(ctrl.OpIndexRev, "r1") {
			actorspec.MapSet(&ctrl.OpIndex, "r1", "PAUSING")
			actorspec.MapSet(&ctrl.OpIndexRev, "r1", 2)
		}
	}
	actorspec.MapSet(&ctrl.PriorOutbox, "r1", "NONE")
	return &RunControlAck{}
}

// OnDrainRunToOpOutboxR2 delivers the durable report token for r2 to the
// OperatorActor index with the same strict revision guard.
//
//sofa:rpc method=DrainRunToOpOutboxR2 req=ReminderRequest resp=*RunControlAck reminder=operator-reconcile
func OnDrainRunToOpOutboxR2(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req ReminderRequest) *RunControlAck {
	s.ScheduleReminder("operator-reconcile", time.Minute)
	report := actorspec.MapGet(ctrl.OutboxReport, "r2")
	s.Require(report != "NONE")
	rev := actorspec.MapGet(ctrl.OpIndexRev, "r2")
	if report == "RUNNING1" {
		if 1 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r2", "RUNNING")
			actorspec.MapSet(&ctrl.OpIndexRev, "r2", 1)
		}
	} else if report == "PAUSING2_GLOBAL" {
		if 2 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r2", "PAUSING")
			actorspec.MapSet(&ctrl.OpIndexRev, "r2", 2)
		}
	} else if report == "PAUSED3_GLOBAL" || report == "PAUSED3_ESTOP" {
		if 3 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r2", "PAUSED")
			actorspec.MapSet(&ctrl.OpIndexRev, "r2", 3)
		}
		actorspec.MapSet(&ctrl.IndexSettled, "r2", true)
	} else if report == "SUCCEEDED3" {
		if 3 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r2", "SUCCEEDED")
			actorspec.MapSet(&ctrl.OpIndexRev, "r2", 3)
		}
	} else if report == "FAILED3" {
		if 3 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r2", "FAILED")
			actorspec.MapSet(&ctrl.OpIndexRev, "r2", 3)
		}
	} else if report == "RUNNING4" {
		if 4 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r2", "RUNNING")
			actorspec.MapSet(&ctrl.OpIndexRev, "r2", 4)
		}
	} else if report == "PAUSED5_ESTOP" {
		if 5 > rev {
			actorspec.MapSet(&ctrl.OpIndex, "r2", "PAUSED")
			actorspec.MapSet(&ctrl.OpIndexRev, "r2", 5)
		}
		actorspec.MapSet(&ctrl.IndexSettled, "r2", true)
	}
	return &RunControlAck{}
}

// OnCrashRestart models an OperatorActor crash/restart: the volatile in-flight
// command slot is lost while durable pending intent and report tokens survive.
// Fair reconcile re-drives the intent afterwards (#149 QC-004).
//
//sofa:rpc method=CrashRestart req=ReminderRequest resp=*GlobalControlAck
func OnCrashRestart(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req ReminderRequest) *GlobalControlAck {
	s.Require(ctrl.CrashCount < 1)
	ctrl.CrashCount = ctrl.CrashCount + 1
	actorspec.MapSet(&ctrl.OpToRunCmd, "r1", "NONE")
	actorspec.MapSet(&ctrl.OpToRunCmd, "r2", "NONE")
	s.ScheduleReminder("operator-reconcile", time.Minute)
	return &GlobalControlAck{}
}

// OnReconcileRedriveR1 re-drives the durable pending intent for r1 into the
// volatile in-flight slot when that slot is empty or already delivered. It is
// fair, so a crash that dropped the slot always converges (#149 QC-004).
//
//sofa:rpc method=ReconcileRedriveR1 req=ReminderRequest resp=*GlobalControlAck reminder=operator-reconcile
func OnReconcileRedriveR1(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req ReminderRequest) *GlobalControlAck {
	pending := actorspec.MapGet(ctrl.PendingIntent, "r1")
	cmd := actorspec.MapGet(ctrl.OpToRunCmd, "r1")
	applied := actorspec.MapGet(ctrl.AppliedEpoch, "r1")
	s.Require(pending != "NONE")
	s.Require(!actorspec.MapGet(ctrl.ManualPaused, "r1") && !actorspec.MapGet(ctrl.ManualOrigin, "r1"))
	s.Require(actorspec.MapGet(ctrl.RunStatus, "r1") != "SUCCEEDED" &&
		actorspec.MapGet(ctrl.RunStatus, "r1") != "FAILED")
	s.Require((pending == "PAUSE" && ctrl.GlobalEpoch == 1) ||
		(pending == "RESUME" && ctrl.GlobalEpoch == 2) ||
		(pending == "ESTOP" && ctrl.GlobalEpoch >= 1 && ctrl.GlobalEpoch <= 3))
	s.Require(cmd == "NONE" ||
		(cmd == "PAUSE1" && 1 <= applied) ||
		(cmd == "ESTOP1" && 1 <= applied) ||
		(cmd == "ESTOP2" && 2 <= applied) ||
		(cmd == "ESTOP3" && 3 <= applied) ||
		(cmd == "RESUME2" && 2 <= applied))
	actorspec.MapSet(&ctrl.PriorCmd, "r1", cmd)
	if pending == "PAUSE" {
		actorspec.MapSet(&ctrl.OpToRunCmd, "r1", "PAUSE1")
	} else if pending == "RESUME" {
		actorspec.MapSet(&ctrl.OpToRunCmd, "r1", "RESUME2")
	} else if ctrl.GlobalEpoch == 1 {
		actorspec.MapSet(&ctrl.OpToRunCmd, "r1", "ESTOP1")
	} else if ctrl.GlobalEpoch == 2 {
		actorspec.MapSet(&ctrl.OpToRunCmd, "r1", "ESTOP2")
	} else {
		actorspec.MapSet(&ctrl.OpToRunCmd, "r1", "ESTOP3")
	}
	s.ScheduleReminder("operator-reconcile", time.Minute)
	return &GlobalControlAck{}
}

// OnReconcileRedriveR2 re-drives the durable pending intent for r2.
//
//sofa:rpc method=ReconcileRedriveR2 req=ReminderRequest resp=*GlobalControlAck reminder=operator-reconcile
func OnReconcileRedriveR2(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req ReminderRequest) *GlobalControlAck {
	pending := actorspec.MapGet(ctrl.PendingIntent, "r2")
	cmd := actorspec.MapGet(ctrl.OpToRunCmd, "r2")
	applied := actorspec.MapGet(ctrl.AppliedEpoch, "r2")
	s.Require(pending != "NONE")
	s.Require(!actorspec.MapGet(ctrl.ManualPaused, "r2") && !actorspec.MapGet(ctrl.ManualOrigin, "r2"))
	s.Require(actorspec.MapGet(ctrl.RunStatus, "r2") != "SUCCEEDED" &&
		actorspec.MapGet(ctrl.RunStatus, "r2") != "FAILED")
	s.Require((pending == "PAUSE" && ctrl.GlobalEpoch == 1) ||
		(pending == "RESUME" && ctrl.GlobalEpoch == 2) ||
		(pending == "ESTOP" && ctrl.GlobalEpoch >= 1 && ctrl.GlobalEpoch <= 3))
	s.Require(cmd == "NONE" ||
		(cmd == "PAUSE1" && 1 <= applied) ||
		(cmd == "ESTOP1" && 1 <= applied) ||
		(cmd == "ESTOP2" && 2 <= applied) ||
		(cmd == "ESTOP3" && 3 <= applied) ||
		(cmd == "RESUME2" && 2 <= applied))
	if pending == "PAUSE" {
		actorspec.MapSet(&ctrl.OpToRunCmd, "r2", "PAUSE1")
	} else if pending == "RESUME" {
		actorspec.MapSet(&ctrl.OpToRunCmd, "r2", "RESUME2")
	} else if ctrl.GlobalEpoch == 1 {
		actorspec.MapSet(&ctrl.OpToRunCmd, "r2", "ESTOP1")
	} else if ctrl.GlobalEpoch == 2 {
		actorspec.MapSet(&ctrl.OpToRunCmd, "r2", "ESTOP2")
	} else {
		actorspec.MapSet(&ctrl.OpToRunCmd, "r2", "ESTOP3")
	}
	s.ScheduleReminder("operator-reconcile", time.Minute)
	return &GlobalControlAck{}
}

// OnStutter models environment stuttering so terminal and bounded states are
// not reported as deadlocks. It changes no state and is not fair.
//
//sofa:rpc method=Stutter req=GlobalControlRequest resp=*GlobalControlAck
func OnStutter(s *actorspec.Ctx, ctrl *OperatorRunGlobalCtrl, dom OperatorRunGlobalDomain, req GlobalControlRequest) *GlobalControlAck {
	return &GlobalControlAck{}
}

// Inv_NoAdmitOrResumeWhilePaused asserts no run can be admitted or resumed
// under a non-NONE global mode: an un-paused RUNNING run during a global pause
// must still carry a stale applied epoch until delivery catches up.
func Inv_NoAdmitOrResumeWhilePaused(ctrl *OperatorRunGlobalCtrl) bool {
	return actorspec.MapForAll(ctrl.RunStatus, func(run string, status string) bool {
		return actorspec.Implies(
			ctrl.GlobalMode != "NONE" &&
				status == "RUNNING" &&
				actorspec.MapGet(ctrl.PauseSource, run) == "NONE",
			actorspec.MapGet(ctrl.AppliedEpoch, run) < ctrl.GlobalEpoch)
	})
}

// Inv_AdmissionFencedByRegistration asserts a run that left QUEUED was first
// registered in the OperatorActor index and no admission happened under the
// global lock. The AdmissionViolation witness is only reachable when a
// negative-control mutant removes OperatorAdmitRun's own lock guard (#149
// QC-005).
func Inv_AdmissionFencedByRegistration(ctrl *OperatorRunGlobalCtrl) bool {
	return ctrl.AdmissionViolation == "NONE" &&
		actorspec.MapForAll(ctrl.RunStatus, func(run string, status string) bool {
			return actorspec.Implies(
				status != "QUEUED",
				actorspec.MapGet(ctrl.OpIndex, run) != "NONE")
		})
}

// Inv_ManualPausePreserved asserts durable manual ownership is never relabeled
// by a global Pause, E-Stop or Resume and never auto-resumed. The sticky
// ManualOrigin witness keeps protecting the run even if current labels are
// overwritten, and source MANUAL always implies current manual ownership
// (#149 QC-001).
func Inv_ManualPausePreserved(ctrl *OperatorRunGlobalCtrl) bool {
	return actorspec.MapForAll(ctrl.PauseSource, func(run string, source string) bool {
		return actorspec.Implies(actorspec.MapGet(ctrl.ManualPaused, run),
			source == "MANUAL" &&
				actorspec.MapGet(ctrl.RunStatus, run) != "RUNNING" &&
				actorspec.MapGet(ctrl.PendingIntent, run) != "RESUME") &&
			actorspec.Implies(actorspec.MapGet(ctrl.ManualOrigin, run),
				actorspec.MapGet(ctrl.ManualPaused, run) &&
					source == "MANUAL" &&
					actorspec.MapGet(ctrl.RunStatus, run) != "RUNNING" &&
					actorspec.MapGet(ctrl.PendingIntent, run) != "RESUME") &&
			actorspec.Implies(source == "MANUAL", actorspec.MapGet(ctrl.ManualPaused, run))
	})
}

// Inv_NoStaleQueuedResume asserts no queued resume survives a newer global
// pause or E-Stop once the run has applied the newer lock epoch, and a
// queued resume only exists while the run is still settling (#149 QC-002 /
// QC-003).
func Inv_NoStaleQueuedResume(ctrl *OperatorRunGlobalCtrl) bool {
	return actorspec.MapForAll(ctrl.QueuedResumeEpoch, func(run string, queued uint64) bool {
		return actorspec.Implies(queued != 0, actorspec.MapGet(ctrl.RunStatus, run) == "PAUSING") &&
			actorspec.Implies(ctrl.GlobalMode != "NONE" && actorspec.MapGet(ctrl.AppliedEpoch, run) == ctrl.GlobalEpoch, queued == 0)
	})
}

// Inv_PendingIntentConsistent asserts that a globally pausing run under a
// cleared global mode must carry either a queued resume witness or a pending
// RESUME intent, and a pending intent is only ever durable global work. A stale
// delivery or stale replay that clears the newer pending intent or rewrites a
// resumed run violates this (#149 QC-002).
func Inv_PendingIntentConsistent(ctrl *OperatorRunGlobalCtrl) bool {
	return actorspec.MapForAll(ctrl.RunStatus, func(run string, status string) bool {
		return actorspec.Implies(
			ctrl.GlobalMode == "NONE" &&
				status == "PAUSING" &&
				actorspec.MapGet(ctrl.PauseSource, run) == "GLOBAL",
			actorspec.MapGet(ctrl.QueuedResumeEpoch, run) != 0 ||
				actorspec.MapGet(ctrl.PendingIntent, run) == "RESUME") &&
			actorspec.Implies(
				actorspec.MapGet(ctrl.PendingIntent, run) != "NONE",
				ctrl.GlobalMode != "NONE" ||
					actorspec.MapGet(ctrl.PendingIntent, run) == "RESUME")
	})
}

// Inv_TerminalImmutable asserts a terminal run keeps its exact chosen outcome
// and is never targeted by a later global intent or revived by a delayed
// message (#149 QC-006).
func Inv_TerminalImmutable(ctrl *OperatorRunGlobalCtrl) bool {
	return actorspec.MapForAll(ctrl.RunStatus, func(run string, status string) bool {
		return actorspec.Implies(actorspec.MapGet(ctrl.TerminalOutcome, run) != "NONE",
			status == actorspec.MapGet(ctrl.TerminalOutcome, run)) &&
			actorspec.Implies(status == "SUCCEEDED" || status == "FAILED",
				actorspec.MapGet(ctrl.PauseSource, run) == "NONE" &&
					!actorspec.MapGet(ctrl.ManualPaused, run) &&
					!actorspec.MapGet(ctrl.ManualOrigin, run) &&
					actorspec.MapGet(ctrl.PendingIntent, run) == "NONE" &&
					actorspec.MapGet(ctrl.QueuedResumeEpoch, run) == 0)
	})
}

// Inv_PendingIntentNotManualOrTerminal asserts durable global intent never
// targets a manually paused or terminal run (#149 QC-001 / QC-006).
func Inv_PendingIntentNotManualOrTerminal(ctrl *OperatorRunGlobalCtrl) bool {
	return actorspec.MapForAll(ctrl.PendingIntent, func(run string, intent string) bool {
		return actorspec.Implies(intent != "NONE",
			!actorspec.MapGet(ctrl.ManualPaused, run) &&
				!actorspec.MapGet(ctrl.ManualOrigin, run) &&
				actorspec.MapGet(ctrl.PauseSource, run) != "MANUAL" &&
				actorspec.MapGet(ctrl.RunStatus, run) != "SUCCEEDED" &&
				actorspec.MapGet(ctrl.RunStatus, run) != "FAILED")
	})
}

// Inv_IndexMonotonic asserts the OperatorActor index never regresses after a
// settled PAUSED report was accepted: a delayed or retried older PAUSING report
// cannot move the index revision below the settled revision (#149 QC-007).
func Inv_IndexMonotonic(ctrl *OperatorRunGlobalCtrl) bool {
	return actorspec.MapForAll(ctrl.IndexSettled, func(run string, settled bool) bool {
		return actorspec.Implies(settled, actorspec.MapGet(ctrl.OpIndexRev, run) >= 3)
	})
}

// Inv_OutboxCarriesSource asserts every durable report token carries the pause
// provenance that produced it, so a delayed report cannot be confused with a
// different owner (#149 QC-007).
func Inv_OutboxCarriesSource(ctrl *OperatorRunGlobalCtrl) bool {
	return actorspec.MapForAll(ctrl.OutboxReport, func(run string, report string) bool {
		return actorspec.Implies(report == "PAUSING2_MANUAL" || report == "PAUSED3_MANUAL",
			actorspec.MapGet(ctrl.PauseSource, run) == "MANUAL") &&
			actorspec.Implies(report == "PAUSING2_GLOBAL" || report == "PAUSING5_GLOBAL" ||
				report == "PAUSED3_GLOBAL" || report == "PAUSED6_GLOBAL",
				actorspec.MapGet(ctrl.PauseSource, run) == "GLOBAL") &&
			actorspec.Implies(report == "PAUSED3_ESTOP" || report == "PAUSED5_ESTOP" ||
				report == "PAUSED6_ESTOP" || report == "PAUSED8_ESTOP",
				actorspec.MapGet(ctrl.PauseSource, run) == "ESTOP") &&
			actorspec.Implies(report == "RUNNING1" || report == "RUNNING4" || report == "RUNNING7" ||
				report == "SUCCEEDED3" || report == "FAILED3",
				actorspec.MapGet(ctrl.PauseSource, run) == "NONE")
	})
}

// Live_PendingIntentConverges asserts every applicable durable global intent
// converges to the target run status/source, even across an OperatorActor
// crash/restart that drops the volatile in-flight command slot (#149 QC-001 /
// QC-004).
func Live_PendingIntentConverges(ctrl *OperatorRunGlobalCtrl) bool {
	return actorspec.MapForAll(ctrl.RunStatus, func(run string, status string) bool {
		return actorspec.LeadsTo(
			status != "QUEUED" && status != "SUCCEEDED" && status != "FAILED" &&
				!actorspec.MapGet(ctrl.ManualPaused, run) &&
				(ctrl.GlobalMode != "NONE" ||
					actorspec.MapGet(ctrl.PendingIntent, run) != "NONE" ||
					actorspec.MapGet(ctrl.QueuedResumeEpoch, run) != 0 ||
					actorspec.MapGet(ctrl.PauseSource, run) == "GLOBAL" ||
					actorspec.MapGet(ctrl.PauseSource, run) == "ESTOP"),
			status == "SUCCEEDED" || status == "FAILED" ||
				actorspec.MapGet(ctrl.ManualPaused, run) ||
				(ctrl.GlobalMode == "PAUSED" &&
					(status == "PAUSING" || status == "PAUSED") &&
					actorspec.MapGet(ctrl.PauseSource, run) == "GLOBAL") ||
				(ctrl.GlobalMode == "ESTOP" &&
					status == "PAUSED" &&
					actorspec.MapGet(ctrl.PauseSource, run) == "ESTOP") ||
				(ctrl.GlobalMode == "NONE" &&
					status == "RUNNING" &&
					actorspec.MapGet(ctrl.PauseSource, run) == "NONE"))
	})
}

// Live_OpIndexConverges asserts the OperatorActor index eventually converges to
// the RunActor status for both runs and never stays stuck at PAUSING after the
// run reached a settled state (#154 / #149 QC-007).
func Live_OpIndexConverges(ctrl *OperatorRunGlobalCtrl) bool {
	return actorspec.MapForAll(ctrl.RunStatus, func(run string, status string) bool {
		return actorspec.LeadsTo(
			actorspec.MapGet(ctrl.OpIndex, run) != "NONE" &&
				actorspec.MapGet(ctrl.OpIndex, run) != status,
			actorspec.MapGet(ctrl.OpIndex, run) == status)
	})
}
