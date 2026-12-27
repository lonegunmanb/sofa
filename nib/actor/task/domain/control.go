package domain

import (
	"strings"
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

// SubmitDecision records a human answer and parks the task in the static
// DECISION_ANSWERED state. It never enqueues or acquires a slot.
func SubmitDecision(st *State, req *tasktypes.SubmitDecisionReq, now time.Time) (DecisionVerdict, *tasktypes.SubmitDecisionResp) {
	if st == nil || req == nil || st.Task == nil {
		return DecisionRejected, &tasktypes.SubmitDecisionResp{Reason: "task does not exist"}
	}
	rec := st.Task
	if rec.Generation != req.Generation || req.DecisionID == "" {
		return DecisionRejected, &tasktypes.SubmitDecisionResp{Reason: "identity or decision_id mismatch"}
	}
	if rec.Status != model.TaskStatusWaitingHuman {
		return DecisionRejected, &tasktypes.SubmitDecisionResp{Reason: "task is not waiting for a human decision"}
	}
	if rec.PendingDecisionID != "" && req.DecisionID != rec.PendingDecisionID {
		return DecisionRejected, &tasktypes.SubmitDecisionResp{Reason: "decision_id does not match the pending decision"}
	}
	rec.Status = model.TaskStatusDecisionAnswered
	rec.PendingDecisionID = req.DecisionID
	rec.DecisionAnswer = cloneRaw(req.Answer)
	rec.UpdatedAt = now.UTC()
	return DecisionAccepted, &tasktypes.SubmitDecisionResp{Accepted: true}
}

// WaitHuman parks an active task into WAITING_HUMAN with zero leases. If the
// task still held a lease, a durable PendingRelease is queued so the claim key
// is closed by ProcessRegistryActor. It never enqueues or dispatches.
func WaitHuman(st *State, req *tasktypes.WaitHumanReq, now time.Time) (WaitHumanVerdict, *tasktypes.WaitHumanResp) {
	if st == nil || req == nil || st.Task == nil {
		return WaitHumanRejected, &tasktypes.WaitHumanResp{Reason: "task does not exist"}
	}
	rec := st.Task
	if rec.Generation != req.Generation || strings.TrimSpace(req.DecisionID) == "" {
		return WaitHumanRejected, &tasktypes.WaitHumanResp{Status: rec.Status, Reason: "identity or decision_id mismatch"}
	}
	if rec.Status.IsTerminal() || rec.Status == model.TaskStatusPaused {
		return WaitHumanRejected, &tasktypes.WaitHumanResp{Status: rec.Status, Reason: "task cannot wait for a human decision from its current status"}
	}
	if rec.Status == model.TaskStatusPausing {
		if !rec.WaitForHumanAfterRelease {
			return WaitHumanRejected, &tasktypes.WaitHumanResp{Status: rec.Status, Reason: "task cannot wait for a human decision from its current status"}
		}
		if rec.PendingDecisionID == req.DecisionID {
			return WaitHumanDuplicate, &tasktypes.WaitHumanResp{Accepted: true, Duplicate: true, Status: rec.Status}
		}
		if rec.PendingDecisionID != "" {
			return WaitHumanRejected, &tasktypes.WaitHumanResp{Status: rec.Status, Reason: "task is already waiting on a different decision"}
		}
		rec.PendingDecisionID = req.DecisionID
		rec.DecisionAnswer = nil
		rec.UpdatedAt = now.UTC()
		return WaitHumanAccepted, &tasktypes.WaitHumanResp{Accepted: true, Status: rec.Status}
	}
	if rec.Status == model.TaskStatusWaitingHuman {
		if rec.PendingDecisionID == req.DecisionID {
			return WaitHumanDuplicate, &tasktypes.WaitHumanResp{Accepted: true, Duplicate: true, Status: rec.Status}
		}
		if rec.PendingDecisionID == "" {
			rec.PendingDecisionID = req.DecisionID
			rec.DecisionAnswer = nil
			rec.UpdatedAt = now.UTC()
			return WaitHumanAccepted, &tasktypes.WaitHumanResp{Accepted: true, Status: rec.Status}
		}
		return WaitHumanRejected, &tasktypes.WaitHumanResp{Status: rec.Status, Reason: "task is already waiting on a different decision"}
	}
	if rec.Status == model.TaskStatusDecisionAnswered {
		return WaitHumanRejected, &tasktypes.WaitHumanResp{Status: rec.Status, Reason: "task already has an answered decision"}
	}
	if !isActiveTaskStatus(rec.Status) {
		return WaitHumanRejected, &tasktypes.WaitHumanResp{Status: rec.Status, Reason: "task is not active"}
	}
	if rec.LeaseID != "" || rec.LeaseKey != "" || rec.PendingClaimKey != "" {
		releaseActiveClaim(st, rec, now)
	}
	rec.Status = model.TaskStatusWaitingHuman
	rec.PendingDecisionID = req.DecisionID
	rec.DecisionAnswer = nil
	rec.RequeueAfterRelease = false
	rec.AttemptStarted = false
	rec.Ready = false
	rec.ReadinessMessage = ""
	rec.UpdatedAt = now.UTC()
	return WaitHumanAccepted, &tasktypes.WaitHumanResp{Accepted: true, Status: rec.Status}
}

func isActiveTaskStatus(status model.TaskStatus) bool {
	switch status {
	case model.TaskStatusQueued, model.TaskStatusClaiming, model.TaskStatusLaunching, model.TaskStatusRunning:
		return true
	default:
		return false
	}
}

// RequiresDecisionIDForResume reports whether a resume of the given task state
// must name the exact pending decision id. It is the single source of truth for
// both the actor's resume fence and the HTTP pre-flight gate.
func RequiresDecisionIDForResume(status model.TaskStatus, pendingDecisionID string, decisionAnswer []byte) bool {
	return status == model.TaskStatusDecisionAnswered ||
		(pendingDecisionID != "" && len(decisionAnswer) > 0)
}

// Resume applies the two-key recovery fence: ControlVersion must increase
// strictly and a decision resume must name the exact pending DecisionID.
// An evacuation resume is fenced by the persisted pause provenance and owning
// process instead, and never consumes AppliedControlVersion.
func Resume(st *State, req *tasktypes.ResumeTaskReq, now time.Time) (ResumeVerdict, *tasktypes.ResumeTaskResp) {
	if st == nil || req == nil || st.Task == nil {
		return ResumeRejected, &tasktypes.ResumeTaskResp{Reason: "task does not exist"}
	}
	rec := st.Task
	if rec.Generation != req.Generation {
		return ResumeStale, &tasktypes.ResumeTaskResp{Status: rec.Status, Reason: "generation mismatch"}
	}
	if req.Source == tasktypes.PauseSourceEvacuation {
		return resumeEvacuation(rec, req, now)
	}
	if req.ControlVersion <= rec.AppliedControlVersion {
		return ResumeStale, &tasktypes.ResumeTaskResp{Status: rec.Status, Reason: "control_version must strictly increase"}
	}
	if verdict, resp := resumeStatus(rec, req, now); verdict != "" {
		return verdict, resp
	}
	return ResumeAccepted, &tasktypes.ResumeTaskResp{Accepted: true, Status: rec.Status}
}

// resumeEvacuation restores a task paused by a draining worker without
// consuming AppliedControlVersion. Only the exact evacuation owner may resume
// it; any manual or E-Stop escalation permanently blocks this path.
func resumeEvacuation(rec *TaskRecord, req *tasktypes.ResumeTaskReq, now time.Time) (ResumeVerdict, *tasktypes.ResumeTaskResp) {
	if rec.Status != model.TaskStatusPaused {
		return ResumeRejected, &tasktypes.ResumeTaskResp{Status: rec.Status, Reason: "task is not paused"}
	}
	if rec.PauseSource != tasktypes.PauseSourceEvacuation || rec.EvacuationProcessID == "" ||
		rec.EvacuationProcessID != req.EvacuationProcessID {
		return ResumeRejected, &tasktypes.ResumeTaskResp{Status: rec.Status, Reason: "evacuation pause provenance does not match"}
	}
	if rec.ManualPaused || rec.EstopGeneration > 0 {
		return ResumeRejected, &tasktypes.ResumeTaskResp{Status: rec.Status, Reason: "task pause was escalated"}
	}
	rec.Attempt++
	rec.LastAttemptReason = model.AttemptReasonEvacuated
	rec.Status = model.TaskStatusQueued
	rec.PendingDecisionID = ""
	clearTaskLease(rec)
	rec.AttemptStarted = false
	rec.RequeueAfterRelease = false
	rec.WaitForHumanAfterRelease = false
	rec.ManualPaused = false
	rec.PauseSource = ""
	rec.EvacuationProcessID = ""
	rec.PauseFenceEscalated = false
	rec.EstopGeneration = 0
	rec.UpdatedAt = now.UTC()
	return ResumeAccepted, &tasktypes.ResumeTaskResp{Accepted: true, Status: rec.Status}
}

func resumeStatus(rec *TaskRecord, req *tasktypes.ResumeTaskReq, now time.Time) (ResumeVerdict, *tasktypes.ResumeTaskResp) {
	switch rec.Status {
	case model.TaskStatusDecisionAnswered, model.TaskStatusPaused:
	default:
		return ResumeRejected, &tasktypes.ResumeTaskResp{Status: rec.Status, Reason: "task is not resumable"}
	}
	needsDecision := RequiresDecisionIDForResume(rec.Status, rec.PendingDecisionID, rec.DecisionAnswer)
	if needsDecision && (req.DecisionID == "" || req.DecisionID != rec.PendingDecisionID) {
		return ResumeRejected, &tasktypes.ResumeTaskResp{Status: rec.Status, Reason: "decision_id does not match the pending answer"}
	}
	rec.AppliedControlVersion = req.ControlVersion
	rec.Attempt++
	rec.Status = model.TaskStatusQueued
	rec.PendingDecisionID = ""
	clearTaskLease(rec)
	rec.AttemptStarted = false
	rec.RequeueAfterRelease = false
	rec.WaitForHumanAfterRelease = false
	rec.ManualPaused = false
	rec.PauseSource = ""
	rec.EvacuationProcessID = ""
	rec.PauseFenceEscalated = false
	rec.EstopGeneration = 0
	rec.UpdatedAt = now.UTC()
	return "", nil
}

// WaitForHuman parks an active attempt for a human decision. The worker first
// saves its resumable checkpoint under the active lease, then calls this
// transition. Lease release is confirmed asynchronously; only then does the
// task converge to WAITING_HUMAN and accept SubmitDecision.
func WaitForHuman(st *State, req *tasktypes.WaitForHumanReq, now time.Time) (WaitHumanVerdict, *tasktypes.WaitForHumanResp) {
	if st == nil || req == nil || st.Task == nil {
		return WaitHumanRejected, &tasktypes.WaitForHumanResp{Reason: "task does not exist"}
	}
	rec := st.Task
	if rec.TaskID != req.TaskID || rec.Generation != req.Generation {
		return WaitHumanRejected, &tasktypes.WaitForHumanResp{Status: rec.Status, Reason: "task identity mismatch"}
	}
	if rec.Status == model.TaskStatusWaitingHuman ||
		(rec.Status == model.TaskStatusPausing && rec.WaitForHumanAfterRelease) {
		if req.Attempt != 0 && req.Attempt != rec.Attempt {
			return WaitHumanRejected, &tasktypes.WaitForHumanResp{Status: rec.Status, Reason: "attempt is not active"}
		}
		return WaitHumanDuplicate, &tasktypes.WaitForHumanResp{Accepted: true, Status: rec.Status, Reason: "human wait already requested"}
	}
	if verdict, reason := requireActiveFence(rec, req.Generation, req.Attempt, req.LeaseID); verdict != "" {
		return WaitHumanRejected, &tasktypes.WaitForHumanResp{Status: rec.Status, Reason: reason}
	}
	if rec.Status.IsTerminal() || rec.Status == model.TaskStatusPausing || rec.Status == model.TaskStatusPaused || isWaiting(rec.Status) {
		return WaitHumanRejected, &tasktypes.WaitForHumanResp{Status: rec.Status, Reason: "task is not actively executing"}
	}
	releaseActiveClaim(st, rec, now)
	rec.Status = model.TaskStatusPausing
	rec.PendingDecisionID = ""
	rec.DecisionAnswer = nil
	rec.RequeueAfterRelease = false
	rec.WaitForHumanAfterRelease = true
	rec.ManualPaused = false
	rec.AttemptStarted = false
	rec.UpdatedAt = now.UTC()
	return WaitHumanAccepted, &tasktypes.WaitForHumanResp{Accepted: true, Status: rec.Status}
}

// Pause converges an active task to zero leases. A waiting task pauses
// immediately; an executing task enters PAUSING until ClosedClaims confirmation.
func Pause(st *State, req *tasktypes.PauseTaskReq, now time.Time) (PauseVerdict, *tasktypes.PauseTaskResp) {
	if st == nil || req == nil {
		return PauseRejected, &tasktypes.PauseTaskResp{Reason: "nil request or state"}
	}
	if st.Task == nil {
		if req.Source == tasktypes.PauseSourceEvacuation {
			return PauseRejected, &tasktypes.PauseTaskResp{
				Reason: "evacuation pause requires an active task owned by expected_process_id",
			}
		}
		WriteTombstone(st, req.TaskID, req.Generation, "PAUSE", req.Reason, now)
		return PausePaused, &tasktypes.PauseTaskResp{Accepted: true, Status: model.TaskStatusPaused}
	}
	rec := st.Task
	if rec.Generation != req.Generation {
		return PauseRejected, &tasktypes.PauseTaskResp{Reason: "generation mismatch"}
	}
	if rec.Status == model.TaskStatusWaitingDeps {
		return PauseRejected, &tasktypes.PauseTaskResp{
			Status: rec.Status, Reason: "task is waiting on dependencies",
		}
	}
	if req.Source == tasktypes.PauseSourceEvacuation {
		return pauseEvacuation(st, rec, req, now)
	}
	if req.EstopGeneration > rec.EstopGeneration && !rec.Status.IsTerminal() {
		rec.EstopGeneration = req.EstopGeneration
		if rec.PauseSource == tasktypes.PauseSourceEvacuation {
			rec.PauseSource = tasktypes.PauseSourceEstop
			rec.ManualPaused = true
			rec.EvacuationProcessID = ""
			rec.PauseFenceEscalated = true
		}
		rec.UpdatedAt = now.UTC()
	}
	if rec.Status == model.TaskStatusPausing || rec.Status == model.TaskStatusPaused {
		return pauseAlreadyPausingOrPaused(rec, st, req, now)
	}
	if rec.Status.IsTerminal() {
		return PauseRejected, &tasktypes.PauseTaskResp{Status: rec.Status, Reason: "terminal task cannot pause"}
	}
	if rec.Status == model.TaskStatusDecisionAnswered {
		return PauseRejected, &tasktypes.PauseTaskResp{Status: rec.Status, Reason: "answered task cannot pause; resume or cancel instead"}
	}
	if req.ControlVersion <= rec.AppliedControlVersion {
		return PauseRejected, &tasktypes.PauseTaskResp{Status: rec.Status, Reason: "control_version must strictly increase"}
	}
	applyPause(rec, st, req, now)
	return PauseAccepted, &tasktypes.PauseTaskResp{Accepted: true, Status: rec.Status}
}

// pauseEvacuation pauses only the task owned by the draining worker without
// consuming AppliedControlVersion. It never overrides a manual or E-Stop pause
// and never touches a task that is already paused, waiting on a human, or
// terminal.
func pauseEvacuation(st *State, rec *TaskRecord, req *tasktypes.PauseTaskReq, now time.Time) (PauseVerdict, *tasktypes.PauseTaskResp) {
	if req.ExpectedProcessID == "" || rec.ProcessID != req.ExpectedProcessID {
		return PauseRejected, &tasktypes.PauseTaskResp{Status: rec.Status, Reason: "expected process does not match the active assignment"}
	}
	if !isActiveTaskStatus(rec.Status) {
		return PauseRejected, &tasktypes.PauseTaskResp{Status: rec.Status, Reason: "task is not active"}
	}
	if rec.ManualPaused || rec.EstopGeneration > 0 ||
		(rec.PauseSource != "" && rec.PauseSource != tasktypes.PauseSourceEvacuation) {
		return PauseRejected, &tasktypes.PauseTaskResp{Status: rec.Status, Reason: "task is held by a stronger pause owner"}
	}
	rec.PauseSource = tasktypes.PauseSourceEvacuation
	rec.EvacuationProcessID = req.ExpectedProcessID
	rec.ManualPaused = false
	rec.PauseFenceEscalated = false
	rec.RequeueAfterRelease = false
	rec.WaitForHumanAfterRelease = false
	rec.PendingDecisionID = ""
	rec.AttemptStarted = false
	rec.Ready = false
	rec.ReadinessMessage = ""
	rec.UpdatedAt = now.UTC()
	if rec.LeaseID != "" || rec.LeaseKey != "" || rec.PendingClaimKey != "" {
		releaseActiveClaim(st, rec, now)
	}
	if len(st.PendingReleases) > 0 {
		rec.Status = model.TaskStatusPausing
	} else {
		rec.Status = model.TaskStatusPaused
	}
	return PauseAccepted, &tasktypes.PauseTaskResp{Accepted: true, Status: rec.Status}
}

func pauseAlreadyPausingOrPaused(
	rec *TaskRecord,
	st *State,
	req *tasktypes.PauseTaskReq,
	now time.Time,
) (PauseVerdict, *tasktypes.PauseTaskResp) {
	if !rec.PauseFenceEscalated && rec.ManualPaused && req.ControlVersion == rec.AppliedControlVersion {
		rec.PendingDecisionID = ""
		if rec.Status == model.TaskStatusPausing && rec.WaitForHumanAfterRelease {
			rec.DecisionAnswer = nil
			rec.WaitForHumanAfterRelease = false
		}
		if rec.Status == model.TaskStatusPausing && len(st.PendingReleases) == 0 {
			rec.Status = model.TaskStatusPaused
			rec.UpdatedAt = now.UTC()
		}
		return PausePaused, &tasktypes.PauseTaskResp{Accepted: true, Status: rec.Status}
	}
	if req.ControlVersion <= rec.AppliedControlVersion {
		return PauseRejected, &tasktypes.PauseTaskResp{
			Status: rec.Status,
			Reason: "control_version must strictly increase",
		}
	}
	rec.AppliedControlVersion = req.ControlVersion
	rec.RequeueAfterRelease = false
	rec.WaitForHumanAfterRelease = false
	rec.ManualPaused = true
	rec.PauseSource = manualPauseSource(rec, req)
	rec.EvacuationProcessID = ""
	rec.PauseFenceEscalated = false
	rec.PendingDecisionID = ""
	if rec.Status == model.TaskStatusPausing {
		rec.DecisionAnswer = nil
	}
	rec.UpdatedAt = now.UTC()
	if rec.Status == model.TaskStatusPausing && len(st.PendingReleases) == 0 {
		rec.Status = model.TaskStatusPaused
	}
	rec.AttemptStarted = false
	return PausePaused, &tasktypes.PauseTaskResp{Accepted: true, Status: rec.Status}
}

func manualPauseSource(rec *TaskRecord, req *tasktypes.PauseTaskReq) tasktypes.PauseSource {
	if rec.EstopGeneration > 0 || req.EstopGeneration > 0 || req.Source == tasktypes.PauseSourceEstop {
		return tasktypes.PauseSourceEstop
	}
	return tasktypes.PauseSourceManual
}

func applyPause(rec *TaskRecord, st *State, req *tasktypes.PauseTaskReq, now time.Time) {
	rec.AppliedControlVersion = req.ControlVersion
	rec.RequeueAfterRelease = false
	rec.WaitForHumanAfterRelease = false
	rec.ManualPaused = true
	rec.PauseSource = manualPauseSource(rec, req)
	rec.EvacuationProcessID = ""
	rec.PauseFenceEscalated = false
	rec.PendingDecisionID = ""
	rec.UpdatedAt = now.UTC()
	if isWaiting(rec.Status) {
		rec.DecisionAnswer = nil
	}
	rec.AttemptStarted = false
	rec.Ready = false
	rec.ReadinessMessage = ""
	if rec.LeaseID != "" || rec.LeaseKey != "" || rec.PendingClaimKey != "" {
		// A queued pending claim is still an outstanding registry obligation:
		// enqueue its release and converge through PAUSING until ClosedClaims is
		// confirmed, exactly like an active lease.
		releaseActiveClaim(st, rec, now)
	}
	if len(st.PendingReleases) > 0 {
		rec.Status = model.TaskStatusPausing
		return
	}
	rec.Status = model.TaskStatusPaused
}

// Cancel terminates an active task or writes a pre-submit interception record.
func Cancel(st *State, req *tasktypes.CancelTaskReq, now time.Time) (CancelVerdict, *tasktypes.CancelTaskResp, error) {
	if st == nil || req == nil {
		return CancelRejected, &tasktypes.CancelTaskResp{Reason: "nil request or state"}, nil
	}
	if st.Task == nil {
		WriteTombstone(st, req.TaskID, req.Generation, "CANCEL", req.Reason, now)
		return CancelAccepted, &tasktypes.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
	}
	rec := st.Task
	if rec.Generation != req.Generation {
		return CancelRejected, &tasktypes.CancelTaskResp{Reason: "generation mismatch"}, nil
	}
	if rec.Status.IsTerminal() {
		resp := &tasktypes.CancelTaskResp{Accepted: true, Status: rec.Status}
		copyCancelAbortTargetToResp(resp, rec)
		return CancelTerminal, resp, nil
	}
	if req.ControlVersion <= rec.AppliedControlVersion && rec.AppliedControlVersion != 0 {
		return CancelRejected, &tasktypes.CancelTaskResp{Status: rec.Status, Reason: "control_version must strictly increase"}, nil
	}
	rec.AppliedControlVersion = req.ControlVersion
	resp := &tasktypes.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}
	captureCancelAbortTarget(rec)
	copyCancelAbortTargetToResp(resp, rec)
	if _, err := finalizeTerminal(st, model.TaskStatusCanceled, "", nil, "", "", now, now); err != nil {
		return CancelRejected, &tasktypes.CancelTaskResp{Reason: err.Error()}, err
	}
	rec.TerminalFromCancel = true
	return CancelAccepted, resp, nil
}

// captureCancelAbortTarget persists the active assignment before terminal
// finalization clears the live lease fields, so a retried CancelTask after a
// lost actor reply can replay the fenced worker abort.
func captureCancelAbortTarget(rec *TaskRecord) {
	if rec == nil || (rec.LeaseID == "" && rec.LeaseKey == "") {
		return
	}
	rec.CancelAbortLeaseID = rec.LeaseID
	rec.CancelAbortGeneration = rec.Generation
	rec.CancelAbortAttempt = rec.Attempt
	rec.CancelAbortProcessID = rec.ProcessID
	rec.CancelAbortAppID = rec.AppID
}

func copyCancelAbortTargetToResp(resp *tasktypes.CancelTaskResp, rec *TaskRecord) {
	if resp == nil || rec == nil || rec.CancelAbortLeaseID == "" {
		return
	}
	resp.CanceledLeaseID = rec.CancelAbortLeaseID
	resp.CanceledGeneration = rec.CancelAbortGeneration
	resp.CanceledAttempt = rec.CancelAbortAttempt
	resp.CanceledProcessID = rec.CancelAbortProcessID
	resp.CanceledAppID = rec.CancelAbortAppID
}

// ConfirmRelease clears one PendingRelease obligation only after the registry
// confirms the claim key reached ClosedClaims. PAUSING converges to PAUSED once
// the last release is confirmed.
func ConfirmRelease(st *State, req *tasktypes.ConfirmReleaseReq, now time.Time) (ReleaseVerdict, *tasktypes.ConfirmReleaseResp) {
	if st == nil || req == nil || st.Task == nil {
		return ReleaseUnknown, &tasktypes.ConfirmReleaseResp{Reason: "task does not exist"}
	}
	if st.Task.Generation != req.Generation {
		return ReleaseRejected, &tasktypes.ConfirmReleaseResp{Status: st.Task.Status, Reason: "generation mismatch"}
	}
	if !req.Closed {
		return ReleaseRejected, &tasktypes.ConfirmReleaseResp{Status: st.Task.Status, Reason: "registry has not confirmed ClosedClaims"}
	}
	index := releaseIndex(st.PendingReleases, req.LeaseID, req.LeaseKey)
	if index < 0 {
		return ReleaseUnknown, &tasktypes.ConfirmReleaseResp{Status: st.Task.Status, Reason: "release obligation not found"}
	}
	st.PendingReleases = append(st.PendingReleases[:index], st.PendingReleases[index+1:]...)
	if st.Task.Status == model.TaskStatusPausing && len(st.PendingReleases) == 0 {
		if st.Task.WaitForHumanAfterRelease {
			st.Task.WaitForHumanAfterRelease = false
			st.Task.RequeueAfterRelease = false
			st.Task.Status = model.TaskStatusWaitingHuman
			st.Task.AttemptStarted = false
			st.Task.UpdatedAt = now.UTC()
			return ReleaseWaitingHuman, &tasktypes.ConfirmReleaseResp{Released: true, Status: model.TaskStatusWaitingHuman}
		}
		if st.Task.RequeueAfterRelease {
			st.Task.RequeueAfterRelease = false
			st.Task.Status = model.TaskStatusQueued
			st.Task.AttemptStarted = false
			st.Task.UpdatedAt = now.UTC()
			return ReleaseRequeued, &tasktypes.ConfirmReleaseResp{Released: true, Status: model.TaskStatusQueued}
		}
		st.Task.RequeueAfterRelease = false
		st.Task.Status = model.TaskStatusPaused
		st.Task.AttemptStarted = false
		st.Task.UpdatedAt = now.UTC()
		return ReleasePaused, &tasktypes.ConfirmReleaseResp{Released: true, Status: model.TaskStatusPaused}
	}
	return ReleaseCleared, &tasktypes.ConfirmReleaseResp{Released: true, Status: st.Task.Status}
}

func releaseIndex(releases []tasktypes.PendingRelease, leaseID, leaseKey string) int {
	for i, release := range releases {
		if leaseID != "" && release.LeaseID == leaseID {
			return i
		}
		if leaseKey != "" && release.LeaseKey == leaseKey {
			return i
		}
	}
	return -1
}
