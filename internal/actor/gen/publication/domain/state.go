// Package domain is the pure decision core of the generated PublicationActor.
//
// It holds no locks, clocks, transport or mutable package state. Every exported
// method is a total function over values, so the production turn and the TLA+
// model under verification/tla/generated/Publication share one publication
// semantics.
package domain

// Sentinel values used by the finite publication state machine. The generated
// control projection seeds the same strings, so a cloned domain can never leak a
// Go zero value into a modelled scalar.
const (
	None = "none"

	PhaseIDLE       = "IDLE"
	PhaseAuthorized = "AUTHORIZED"
	PhaseIssued     = "ISSUED"
	PhaseRemote     = "REMOTE"
	PhaseConfirmed  = "CONFIRMED"
	PhaseUnknown    = "UNKNOWN"

	VersionBase = "v0"
	VersionV1   = "v1"
	VersionV2   = "v2"

	maxRemoteGeneration = 3
)

// State is the persisted publication domain. It carries the rich candidate,
// operation, remote, confirmation and release records the control projection
// verifies. The control copy is a finite projection; this value is the durable
// audit trail.
type State struct {
	Node             string `json:"node,omitempty"`
	Worker           string `json:"worker,omitempty"`
	Lease            string `json:"lease,omitempty"`
	Epoch            uint64 `json:"epoch,omitempty"`
	CandidateVersion string `json:"candidate_version,omitempty"`

	OpID               string `json:"op_id,omitempty"`
	OpEpoch            uint64 `json:"op_epoch,omitempty"`
	TargetVersion      string `json:"target_version,omitempty"`
	ExpectedOldVersion string `json:"expected_old_version,omitempty"`
	ExpectedGeneration uint64 `json:"expected_generation,omitempty"`

	RemoteTip          string `json:"remote_tip,omitempty"`
	RemoteGeneration   uint64 `json:"remote_generation,omitempty"`
	ObservedTip        string `json:"observed_tip,omitempty"`
	ObservedGeneration uint64 `json:"observed_generation,omitempty"`
	RemoteReadable     bool   `json:"remote_readable,omitempty"`
	RemoteStable       bool   `json:"remote_stable,omitempty"`

	ConfirmedVersion string `json:"confirmed_version,omitempty"`
	ConfirmedEpoch   uint64 `json:"confirmed_epoch,omitempty"`

	MergeReleased          bool   `json:"merge_released,omitempty"`
	DownstreamReleased     bool   `json:"downstream_released,omitempty"`
	ReleaseVersion         string `json:"release_version,omitempty"`
	MergeReleaseCount      uint64 `json:"merge_release_count,omitempty"`
	DownstreamReleaseCount uint64 `json:"downstream_release_count,omitempty"`
}

// NewState returns the seeded publication domain of a fresh actor. The shared
// branch starts at the empty base version v0 and the remote is stable.
func NewState() State {
	return State{
		Node:               None,
		Worker:             None,
		Lease:              None,
		CandidateVersion:   None,
		OpID:               None,
		TargetVersion:      None,
		ExpectedOldVersion: None,
		RemoteTip:          VersionBase,
		ObservedTip:        VersionBase,
		RemoteStable:       true,
		ConfirmedVersion:   None,
		ReleaseVersion:     None,
	}
}

// Clone returns a deep copy. The domain has only value fields today, but the
// explicit copy keeps the generated cut-point contract intact if a map or slice
// is added later.
func (s State) Clone() State { return s }

// Projection is the read-only operator view returned by Project.
type Projection struct {
	Node                   string
	Worker                 string
	Lease                  string
	Epoch                  uint64
	CandidateVersion       string
	OpID                   string
	OpEpoch                uint64
	TargetVersion          string
	ExpectedOldVersion     string
	ExpectedGeneration     uint64
	RemoteTip              string
	RemoteGeneration       uint64
	RemoteStable           bool
	NeedReconcile          bool
	ConfirmedVersion       string
	ConfirmedEpoch         uint64
	MergeReleased          bool
	DownstreamReleased     bool
	ReleaseVersion         string
	MergeReleaseCount      uint64
	DownstreamReleaseCount uint64
}

// Project renders the durable domain. Phase/NeedReconcile are control-plane
// fields owned by PublicationCtrl; callers that need them read the envelope.
func (s State) Project() Projection {
	return Projection{
		Node:                   s.Node,
		Worker:                 s.Worker,
		Lease:                  s.Lease,
		Epoch:                  s.Epoch,
		CandidateVersion:       s.CandidateVersion,
		OpID:                   s.OpID,
		OpEpoch:                s.OpEpoch,
		TargetVersion:          s.TargetVersion,
		ExpectedOldVersion:     s.ExpectedOldVersion,
		ExpectedGeneration:     s.ExpectedGeneration,
		RemoteTip:              s.RemoteTip,
		RemoteGeneration:       s.RemoteGeneration,
		RemoteStable:           s.RemoteStable,
		ConfirmedVersion:       s.ConfirmedVersion,
		ConfirmedEpoch:         s.ConfirmedEpoch,
		MergeReleased:          s.MergeReleased,
		DownstreamReleased:     s.DownstreamReleased,
		ReleaseVersion:         s.ReleaseVersion,
		MergeReleaseCount:      s.MergeReleaseCount,
		DownstreamReleaseCount: s.DownstreamReleaseCount,
	}
}

// candidateValid reports whether one version is bound to its modeled epoch,
// worker and lease. The two candidates are the two publication epochs by design.
func candidateValid(version, worker, lease string, epoch uint64) bool {
	switch version {
	case VersionV1:
		return epoch == 1 && worker == "w1" && lease == "l1"
	case VersionV2:
		return epoch == 2 && worker == "w2" && lease == "l2"
	}
	return false
}
