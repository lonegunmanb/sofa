package domain

import (
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

// Complete settles the active attempt. A terminal transition atomically records
// the nib-owned artifact pin, a durable terminal receipt and a PendingRelease
// obligation. The receipt is never deleted by SubmitDeadline expiry.
func Complete(st *State, req *tasktypes.CompleteTaskReq, now time.Time) (CompleteVerdict, *tasktypes.CompleteTaskResp, error) {
	if st == nil || req == nil || st.Task == nil {
		return CompleteRejected, &tasktypes.CompleteTaskResp{Reason: "task does not exist"}, nil
	}
	if !isTerminalStatus(req.Status) {
		return CompleteRejected, &tasktypes.CompleteTaskResp{Reason: "completion status must be terminal"}, nil
	}
	if duplicate, resp := completeDuplicate(st, req); duplicate != "" {
		return duplicate, resp, nil
	}
	if verdict, reason := requireActiveFence(st.Task, req.Generation, req.Attempt, req.LeaseID); verdict != "" {
		return CompleteStale, &tasktypes.CompleteTaskResp{Reason: reason}, nil
	}
	if st.Task.EstopGeneration > 0 {
		return CompleteStale, &tasktypes.CompleteTaskResp{Reason: "attempt fenced by global emergency stop"}, nil
	}
	if st.Task.Status.IsTerminal() || st.Task.Status == model.TaskStatusPausing ||
		st.Task.Status == model.TaskStatusPaused || isWaiting(st.Task.Status) ||
		st.Task.Status == model.TaskStatusQueued || st.Task.Status == model.TaskStatusClaiming {
		return CompleteRejected, &tasktypes.CompleteTaskResp{Reason: "task cannot settle from its current status"}, nil
	}
	return settleTerminal(st, req, now)
}

func isTerminalStatus(status model.TaskStatus) bool {
	return status == model.TaskStatusSucceeded || status == model.TaskStatusFailed || status == model.TaskStatusCanceled
}

func completeDuplicate(st *State, req *tasktypes.CompleteTaskReq) (CompleteVerdict, *tasktypes.CompleteTaskResp) {
	rec, receipt := st.Task, st.Terminal
	if rec == nil || receipt == nil || !rec.Status.IsTerminal() {
		return "", nil
	}
	if rec.TerminalFromCancel || receipt.TerminationReason != "" {
		return CompleteStale, &tasktypes.CompleteTaskResp{
			Reason: "terminal state was written by the control plane; a worker completion cannot rewrite it",
		}
	}
	if (req.TaskID != "" && rec.TaskID != req.TaskID) ||
		rec.Generation != req.Generation ||
		req.Attempt == 0 || rec.Attempt != req.Attempt ||
		receipt.Status != req.Status || receipt.OutcomeDigest != req.OutcomeDigest {
		return CompleteStale, &tasktypes.CompleteTaskResp{Reason: "terminal receipt belongs to a different settlement"}
	}
	return CompleteDuplicate, &tasktypes.CompleteTaskResp{
		Accepted: true, Terminal: true, Pinned: rec.ArtifactPin.Holder != "", Reason: "idempotent duplicate completion",
	}
}

func settleTerminal(st *State, req *tasktypes.CompleteTaskReq, now time.Time) (CompleteVerdict, *tasktypes.CompleteTaskResp, error) {
	if _, err := finalizeTerminal(st, req.Status, req.OutcomeDigest, req.ArtifactRefs, req.ErrorMessage, "", req.FinishedAt, now); err != nil {
		return CompleteRejected, &tasktypes.CompleteTaskResp{Reason: err.Error()}, err
	}
	return CompleteAccepted, &tasktypes.CompleteTaskResp{Accepted: true, Terminal: true, Pinned: true}, nil
}

// finalizeTerminal applies the shared terminal settlement: pin, receipt,
// lease-release obligation and one durable owner notification.
func finalizeTerminal(st *State, status model.TaskStatus, digest string, refs []model.ArtifactRef, errorMessage, terminationReason string, finishedAt, now time.Time) (*tasktypes.TerminalReceipt, error) {
	rec := st.Task
	refs = cloneRefs(refs)
	holder := tasktypes.TerminalPinHolder(rec.TaskID)
	rec.ArtifactPin = tasktypes.ArtifactPin{
		Holder: holder, TaskID: rec.TaskID, Generation: rec.Generation, Refs: refs, PinnedAt: now.UTC(),
	}
	if rec.LeaseID != "" || rec.LeaseKey != "" || rec.PendingClaimKey != "" {
		releaseActiveClaim(st, rec, now)
	}
	receipt := &tasktypes.TerminalReceipt{
		TaskID: rec.TaskID, Generation: rec.Generation, Status: status,
		TerminationReason: terminationReason,
		OutcomeDigest:     digest, ErrorMessage: tasktypes.NormalizeErrorMessage(errorMessage),
		ArtifactRefs: refs, FinishedAt: finishedAt.UTC(),
	}
	st.Terminal = receipt
	rec.Status = status
	rec.TerminalStatus = status
	rec.FinishedAt = finishedAt.UTC()
	rec.UpdatedAt = now.UTC()
	clearTaskLease(rec)
	rec.AttemptStarted = false
	rec.RequeueAfterRelease = false
	rec.WaitForHumanAfterRelease = false
	rec.ManualPaused = false
	rec.TerminalFromCancel = false
	if err := AppendEvent(st, TerminalEvent(rec, receipt), tasktypes.MaxPendingOutboxEvents); err != nil {
		return nil, err
	}
	return receipt, nil
}

// AckTerminal adopts one terminal receipt, releases the nib-owned pin and keeps
// the receipt in the short duplicate-ack tail.
func AckTerminal(st *State, req *tasktypes.AckTaskTerminalReq, now time.Time) (AckVerdict, *tasktypes.AckTaskTerminalResp) {
	if st == nil || req == nil || st.Terminal == nil || st.Task == nil {
		return AckRejected, &tasktypes.AckTaskTerminalResp{Reason: "no terminal receipt"}
	}
	receipt := st.Terminal
	if receipt.TaskID != req.TaskID || receipt.Generation != req.Generation {
		return AckRejected, &tasktypes.AckTaskTerminalResp{Reason: "terminal receipt generation mismatch"}
	}
	if receipt.AckedAt != nil {
		return AckDeduped, &tasktypes.AckTaskTerminalResp{Accepted: true, Deduped: true}
	}
	ackedAt := now.UTC()
	receipt.AckedAt = &ackedAt
	st.Task.ArtifactPin = tasktypes.ArtifactPin{}
	return AckAccepted, &tasktypes.AckTaskTerminalResp{Accepted: true}
}

// Sweep prunes tombstones and acknowledged receipts whose retention elapsed. An
// unacknowledged receipt is retained until UnackedTerminalRetention; it is never
// removed by SubmitDeadline expiry.
func Sweep(st *State, now time.Time) SweepVerdict {
	if st == nil {
		return SweepIdle
	}
	applied := false
	if st.Tombstone != nil && !now.Before(st.Tombstone.ExpiresAt) {
		st.Tombstone = nil
		applied = true
	}
	if st.Terminal != nil && terminalExpired(st.Terminal, now) {
		st.Terminal = nil
		st.Task = nil
		applied = true
	}
	if applied {
		return SweepApplied
	}
	return SweepIdle
}

func terminalExpired(receipt *tasktypes.TerminalReceipt, now time.Time) bool {
	if receipt == nil {
		return false
	}
	if receipt.AckedAt != nil {
		return now.After(receipt.AckedAt.Add(tasktypes.AckedTerminalRetention))
	}
	return now.After(receipt.FinishedAt.Add(tasktypes.UnackedTerminalRetention))
}
