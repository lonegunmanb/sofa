package task

// ClearPendingClaimReq asks TaskActor to clear a recorded pending claim key
// that the dispatcher has definitively established was never admitted to the
// registry queue (for example because the task paused or canceled before
// ClaimSlot). It is only accepted while the task still holds that exact key
// and no active lease.
type ClearPendingClaimReq struct {
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation"`
	LeaseKey   string `json:"lease_key"`
}

// ClearPendingClaimResp reports whether the pending claim key was cleared or
// was already absent. Accepted is false only when the task holds a different
// key, an active lease, or is not in a queued/claiming state.
type ClearPendingClaimResp struct {
	Accepted bool   `json:"accepted"`
	Reason   string `json:"reason,omitempty"`
}
