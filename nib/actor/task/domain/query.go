package domain

import (
	"maps"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
)

// Project returns the durable task snapshot. A task is NOT_FOUND once its
// unacked 7-day window or its short acked tail has been swept.
func Project(st State, req tasktypes.GetTaskReq) *tasktypes.GetTaskResp {
	rec := st.Task
	if rec == nil || rec.TaskID != req.TaskID {
		return &tasktypes.GetTaskResp{Found: false, Reason: "NOT_FOUND"}
	}
	if req.Generation != 0 && rec.Generation != req.Generation {
		return &tasktypes.GetTaskResp{Found: false, Generation: rec.Generation, Reason: "NOT_FOUND"}
	}
	resp := &tasktypes.GetTaskResp{
		IssuedAt: rec.IssuedAt, UpdatedAt: rec.UpdatedAt,
		Found: true, Status: rec.Status, Generation: rec.Generation,
		Attempt: rec.Attempt, CheckpointSeq: rec.CheckpointSeq,
		Spec:                cloneSpec(rec.Spec),
		LeaseID:             rec.LeaseID,
		LeaseKey:            rec.LeaseKey,
		PendingClaimKey:     rec.PendingClaimKey,
		ProcessID:           rec.ProcessID,
		AppID:               rec.AppID,
		ManualPaused:        rec.ManualPaused,
		PauseSource:         rec.PauseSource,
		EvacuationProcessID: rec.EvacuationProcessID,
		EstopGeneration:     rec.EstopGeneration,
		CheckpointDigest:    rec.CheckpointDigest,
		CheckpointBlobKey:   rec.CheckpointBlobKey,
		ControlVersion:      rec.AppliedControlVersion,
		PendingDecisionID:   rec.PendingDecisionID,
		DecisionAnswer:      cloneRaw(rec.DecisionAnswer),
		LastAttemptReason:   rec.LastAttemptReason,
		Ready:               rec.Ready,
		ReadinessMessage:    rec.ReadinessMessage,
		StatusAnnotations:   maps.Clone(rec.StatusAnnotations),
	}
	if len(rec.CheckpointHistory) > 0 {
		resp.CheckpointHistory = append([]tasktypes.CheckpointRef(nil), rec.CheckpointHistory...)
	}
	if st.Terminal != nil {
		receipt := *st.Terminal
		receipt.ArtifactRefs = cloneRefs(st.Terminal.ArtifactRefs)
		if st.Terminal.AckedAt != nil {
			ackedAt := *st.Terminal.AckedAt
			receipt.AckedAt = &ackedAt
		}
		resp.Terminal = &receipt
	}
	if rec.TerminalStatus != "" {
		resp.Status = rec.TerminalStatus
	}
	return resp
}
