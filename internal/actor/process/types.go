package process

// The request and response DTOs below mirror contracts/actors/registry_spec.go
// one-for-one. The generator only emits the actor, the control state and the
// logic interface, so the wire types stay hand-written and reviewable.

// RegisterProcessRequest registers a worker, or refreshes the dynamic slot
// capacity it advertises.
type RegisterProcessRequest struct {
	WorkerID       string `json:"worker_id"`
	MaxConcurrency int    `json:"max_concurrency"`
	MilliCPU       int64  `json:"milli_cpu"`
	MemoryBytes    int64  `json:"memory_bytes"`
	GPUCount       int    `json:"gpu_count"`
}

// RegisterProcessAck reports which register transition fired.
type RegisterProcessAck struct {
	Accepted bool   `json:"accepted"`
	Code     string `json:"code"`
}

// HeartbeatRequest is one worker liveness ping.
type HeartbeatRequest struct {
	WorkerID string `json:"worker_id"`
}

// HeartbeatAck carries the probe generation the worker must echo.
type HeartbeatAck struct {
	Accepted   bool   `json:"accepted"`
	ProbeNonce uint64 `json:"probe_nonce"`
}

// ReportSuspectRequest marks a worker as suspected.
type ReportSuspectRequest struct {
	WorkerID string `json:"worker_id"`
	Reason   string `json:"reason"`
}

// ReportSuspectAck reports whether the suspect transition was applied.
type ReportSuspectAck struct {
	Marked bool `json:"marked"`
}

// ClaimSlotRequest asks for one worker slot.
type ClaimSlotRequest struct {
	Claim    string `json:"claim"`
	WorkerID string `json:"worker_id"`
}

// ClaimSlotAck reports the grant, including the idempotent replay case.
type ClaimSlotAck struct {
	Granted    bool   `json:"granted"`
	Idempotent bool   `json:"idempotent"`
	Reason     string `json:"reason"`
}

// ReleaseSlotRequest returns one previously granted claim.
type ReleaseSlotRequest struct {
	Claim    string `json:"claim"`
	WorkerID string `json:"worker_id"`
}

// ReleaseSlotAck reports whether a slot or a drain reservation was released.
type ReleaseSlotAck struct {
	Released bool `json:"released"`
}

// ProbeResultRequest reports one probe outcome. Nonce is the generation fence.
type ProbeResultRequest struct {
	WorkerID string `json:"worker_id"`
	Nonce    uint64 `json:"nonce"`
	Healthy  bool   `json:"healthy"`
}

// ProbeResultAck reports whether the report was accepted and the new status.
type ProbeResultAck struct {
	Accepted bool   `json:"accepted"`
	Status   string `json:"status"`
}

// DrainRequest reserves a drain fence on one healthy worker.
type DrainRequest struct {
	Claim    string `json:"claim"`
	WorkerID string `json:"worker_id"`
}

// DrainAck reports whether the drain reservation was opened.
type DrainAck struct {
	Reserved bool `json:"reserved"`
}

// LivenessSweepRequest is the durable reminder payload: the drain generation the
// reminder was scheduled for.
type LivenessSweepRequest struct {
	Epoch uint64 `json:"epoch"`
}

// LivenessSweepAck reports whether the reservation was swept.
type LivenessSweepAck struct {
	Swept bool `json:"swept"`
}

// AckOutboxRequest acknowledges one delivered dead-owner notice.
type AckOutboxRequest struct {
	MessageID string `json:"message_id"`
}

// AckOutboxAck reports whether the notice was still pending.
type AckOutboxAck struct {
	Acked bool `json:"acked"`
}

// ListProcessesRequest asks for the registry projection.
type ListProcessesRequest struct{}

// ListProcessesResponse is the operator projection of the registry.
type ListProcessesResponse struct {
	WorkerIDs  []string `json:"worker_ids"`
	DrainPhase string   `json:"drain_phase"`
	DrainEpoch uint64   `json:"drain_epoch"`
}

// PlacePlacementRequest asks the pure scheduler to choose a worker for a claim.
type PlacePlacementRequest struct {
	ClaimKey    string `json:"claim_key"`
	MilliCPU    int64  `json:"milli_cpu"`
	MemoryBytes int64  `json:"memory_bytes"`
	RequireGPU  bool   `json:"require_gpu"`
}

// PlacePlacementResponse is the read-only scheduler verdict.
type PlacePlacementResponse struct {
	WorkerID string `json:"worker_id"`
	Placed   bool   `json:"placed"`
	Reason   string `json:"reason"`
}
