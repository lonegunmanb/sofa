package publication

// The request and response DTOs below mirror
// contracts/actors/publication_spec.go one-for-one. The generator emits the
// actor, control state and logic/effects interfaces; these hand-written wire
// types stay reviewable and production code never imports the contracts package.

// AdmitCandidateRequest admits one worker's candidate version for one epoch.
type AdmitCandidateRequest struct {
	Node    string `json:"node"`
	Worker  string `json:"worker"`
	Lease   string `json:"lease"`
	Epoch   uint64 `json:"epoch"`
	Version string `json:"version"`
}

// AdmitCandidateAck reports whether the candidate was admitted.
type AdmitCandidateAck struct {
	Accepted bool `json:"accepted"`
}

// AuthorizePublishRequest persists one publication operation before any Git
// write.
type AuthorizePublishRequest struct {
	OpID               string `json:"op_id"`
	Worker             string `json:"worker"`
	Lease              string `json:"lease"`
	Epoch              uint64 `json:"epoch"`
	Version            string `json:"version"`
	ExpectedVersion    string `json:"expected_version"`
	ExpectedGeneration uint64 `json:"expected_generation"`
}

// AuthorizePublishAck reports whether an operation was authorized.
type AuthorizePublishAck struct {
	Authorized bool `json:"authorized"`
}

// IssuePushRequest is empty: the durable operation is read from PublicationCtrl.
type IssuePushRequest struct{}

// IssuePushAck acknowledges one push attempt.
type IssuePushAck struct {
	Issued bool `json:"issued"`
}

// RemoteUpdateRequest is one remote ref update callback.
type RemoteUpdateRequest struct {
	OpID               string `json:"op_id"`
	Worker             string `json:"worker"`
	Lease              string `json:"lease"`
	Epoch              uint64 `json:"epoch"` //nolint:tmgocheck // frozen publication actor RPC contract; pointer migration would break wire contract and callers
	Version            string `json:"version"`
	ExpectedVersion    string `json:"expected_version"`
	ExpectedGeneration uint64 `json:"expected_generation"` //nolint:tmgocheck // frozen publication actor RPC contract; pointer migration would break wire contract and callers
}

// RemoteUpdateAck reports whether the callback advanced the remote projection.
type RemoteUpdateAck struct {
	Applied bool `json:"applied"`
}

// ObserveRemoteRequest is the remote-state query response used to reconcile an
// unknown publish outcome.
type ObserveRemoteRequest struct {
	Epoch      uint64 `json:"epoch"`
	Tip        string `json:"tip"`
	Generation uint64 `json:"generation"`
	Readable   bool   `json:"readable"`
}

// ObserveRemoteAck reports whether the observation was accepted.
type ObserveRemoteAck struct {
	Observed bool `json:"observed"`
}

// ReconcileRequest is the durable reconciliation retry reminder.
type ReconcileRequest struct {
	Epoch uint64 `json:"epoch"`
}

// ReconcileAck reports whether reconciliation cleared the unknown outcome.
type ReconcileAck struct {
	Reconciled bool `json:"reconciled"`
}

// ReceiveAckRequest is the durable post-push ack watchdog.
type ReceiveAckRequest struct {
	Epoch uint64 `json:"epoch"`
}

// ReceiveAckAck reports whether the publication was confirmed.
type ReceiveAckAck struct {
	Confirmed bool `json:"confirmed"`
}

// ReleaseRequest is the durable Merge/downstream release reminder.
type ReleaseRequest struct {
	Epoch uint64 `json:"epoch"`
}

// ReleaseAck reports whether a release transition ran.
type ReleaseAck struct {
	Released bool `json:"released"`
}

// RemoteRepointRequest models an external force-push back to an older version.
type RemoteRepointRequest struct {
	Version string `json:"version"`
}

// RemoteRepointAck reports whether the re-point was admitted into the model.
type RemoteRepointAck struct {
	Repointed bool `json:"repointed"`
}

// RestartRequest models a control-plane restart of the actor instance.
type RestartRequest struct{}

// RestartAck acknowledges one restart transition.
type RestartAck struct{}

// PublicationGetStateRequest asks for the publication control projection.
type PublicationGetStateRequest struct{}

// PublicationStateResponse reports the persisted publication handoff state.
type PublicationStateResponse struct {
	Node                   string `json:"node,omitempty"`
	Worker                 string `json:"worker,omitempty"`
	Lease                  string `json:"lease,omitempty"`
	Epoch                  uint64 `json:"epoch,omitempty"`
	CandidateVersion       string `json:"candidate_version,omitempty"`
	OpID                   string `json:"op_id,omitempty"`
	OpEpoch                uint64 `json:"op_epoch,omitempty"`
	TargetVersion          string `json:"target_version,omitempty"`
	ExpectedOldVersion     string `json:"expected_old_version,omitempty"`
	ExpectedGeneration     uint64 `json:"expected_generation,omitempty"`
	RemoteTip              string `json:"remote_tip,omitempty"`
	RemoteGeneration       uint64 `json:"remote_generation,omitempty"`
	RemoteStable           bool   `json:"remote_stable,omitempty"`
	NeedReconcile          bool   `json:"need_reconcile,omitempty"`
	ConfirmedVersion       string `json:"confirmed_version,omitempty"`
	ConfirmedEpoch         uint64 `json:"confirmed_epoch,omitempty"`
	MergeReleased          bool   `json:"merge_released,omitempty"`
	DownstreamReleased     bool   `json:"downstream_released,omitempty"`
	ReleaseVersion         string `json:"release_version,omitempty"`
	MergeReleaseCount      uint64 `json:"merge_release_count,omitempty"`
	DownstreamReleaseCount uint64 `json:"downstream_release_count,omitempty"`
}
