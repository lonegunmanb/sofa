package domain

// AdmitRequest is one candidate admission decision input.
type AdmitRequest struct {
	Node    string
	Worker  string
	Lease   string
	Epoch   uint64
	Version string
}

// AdmitOutcome values.
type AdmitOutcome string

const (
	AdmitAccepted  AdmitOutcome = "accepted"
	AdmitDuplicate AdmitOutcome = "duplicate"
	AdmitRejected  AdmitOutcome = "rejected"
)

// AuthorizeRequest asks the domain to persist one publication operation before a
// Git write.
type AuthorizeRequest struct {
	OpID               string
	Worker             string
	Lease              string
	Epoch              uint64
	Version            string
	ExpectedVersion    string
	ExpectedGeneration uint64
}

// AuthorizeOutcome values.
type AuthorizeOutcome string

const (
	AuthorizeGranted        AuthorizeOutcome = "granted"
	AuthorizeNeedsReconcile AuthorizeOutcome = "needs_reconcile"
	AuthorizeRejected       AuthorizeOutcome = "rejected"
)

// RemoteUpdate is one remote ref update callback.
type RemoteUpdate struct {
	OpID               string
	Worker             string
	Lease              string
	Epoch              uint64
	Version            string
	ExpectedVersion    string
	ExpectedGeneration uint64
}

// RemoteUpdateOutcome values.
type RemoteUpdateOutcome string

const (
	RemoteUpdateApplied  RemoteUpdateOutcome = "applied"
	RemoteUpdateConflict RemoteUpdateOutcome = "conflict"
	RemoteUpdateStale    RemoteUpdateOutcome = "stale"
)

// ObserveRequest is one remote-state query response.
type ObserveRequest struct {
	Epoch      uint64
	Tip        string
	Generation uint64
	Readable   bool
}

// ObserveOutcome values.
type ObserveOutcome string

const (
	ObserveAccepted ObserveOutcome = "accepted"
	ObserveStale    ObserveOutcome = "stale"
)

// ReconcileRequest is the durable reconciliation retry reminder.
type ReconcileRequest struct {
	Epoch uint64
}

// ReconcileOutcome values.
type ReconcileOutcome string

const (
	ReconcileLanded      ReconcileOutcome = "landed"
	ReconcileAbsent      ReconcileOutcome = "absent"
	ReconcileUnavailable ReconcileOutcome = "unavailable"
)

// AckRequest is the durable confirmation watchdog input.
type AckRequest struct {
	Epoch uint64
}

// AckOutcome values.
type AckOutcome string

const (
	AckConfirmed AckOutcome = "confirmed"
	AckDuplicate AckOutcome = "duplicate"
	AckRejected  AckOutcome = "rejected"
)

// RepointRequest models an external force-push back to an older version.
type RepointRequest struct {
	Version string
}

// RepointOutcome values.
type RepointOutcome string

const (
	RepointApplied RepointOutcome = "applied"
	RepointStale   RepointOutcome = "stale"
)

// ReleaseRequest is the durable Merge/downstream release reminder.
type ReleaseRequest struct {
	Epoch uint64
}

// ReleaseOutcome values.
type ReleaseOutcome string

const (
	ReleaseReady     ReleaseOutcome = "ready"
	ReleaseDuplicate ReleaseOutcome = "duplicate"
	ReleaseBlocked   ReleaseOutcome = "blocked"
)

// Admit decides one candidate admission. A candidate is accepted only when it
// matches its epoch/worker/lease binding, no unknown publish is outstanding, and
// the admission cannot move the publication back to an older epoch.
func (s State) Admit(req AdmitRequest, phase string, needReconcile bool) (State, AdmitOutcome) {
	if !candidateValid(req.Version, req.Worker, req.Lease, req.Epoch) || req.Node == "" {
		return s, AdmitRejected
	}
	if s.Node == req.Node && s.Worker == req.Worker && s.Lease == req.Lease &&
		s.Epoch == req.Epoch && s.CandidateVersion == req.Version {
		return s, AdmitDuplicate
	}
	if needReconcile || (phase != PhaseIDLE && phase != PhaseConfirmed) {
		return s, AdmitRejected
	}
	if req.Epoch < s.Epoch {
		return s, AdmitRejected
	}
	next := s
	next.Node = req.Node
	next.Worker = req.Worker
	next.Lease = req.Lease
	next.Epoch = req.Epoch
	next.CandidateVersion = req.Version
	return next, AdmitAccepted
}

// Authorize validates and persists the full operation record. The expected tip
// and generation are a CAS lease on the shared branch: a caller that cannot
// prove both must reconcile first. Re-publishing an already confirmed version is
// rejected so version reuse cannot turn an ABA replay into a new authorization.
func (s State) Authorize(req AuthorizeRequest, phase string, needReconcile bool) (State, AuthorizeOutcome) {
	if needReconcile {
		return s, AuthorizeNeedsReconcile
	}
	if phase != PhaseIDLE && phase != PhaseConfirmed {
		return s, AuthorizeRejected
	}
	if req.OpID == "" || req.OpID == None {
		return s, AuthorizeRejected
	}
	if req.Worker != s.Worker || req.Lease != s.Lease || req.Epoch != s.Epoch {
		return s, AuthorizeRejected
	}
	if req.Version != s.CandidateVersion || req.Version == None {
		return s, AuthorizeRejected
	}
	if req.Version == s.ConfirmedVersion {
		return s, AuthorizeRejected
	}
	if req.ExpectedVersion != s.RemoteTip || req.ExpectedGeneration != s.RemoteGeneration {
		return s, AuthorizeRejected
	}
	if req.Version == req.ExpectedVersion {
		return s, AuthorizeRejected
	}
	next := s
	next.OpID = req.OpID
	next.OpEpoch = req.Epoch
	next.TargetVersion = req.Version
	next.ExpectedOldVersion = req.ExpectedVersion
	next.ExpectedGeneration = req.ExpectedGeneration
	return next, AuthorizeGranted
}

// ApplyRemoteUpdate is the CAS/lease check for one remote ref update. A stale
// operation is identified by its full op/epoch/lease/version identity before the
// CAS is considered. Once identity matches, a tip or generation mismatch is a
// conflict that requires reconciliation rather than a blind retry.
func (s State) ApplyRemoteUpdate(req RemoteUpdate, phase string, needReconcile bool) (State, RemoteUpdateOutcome) {
	stale := req.OpID != s.OpID ||
		req.Epoch != s.OpEpoch ||
		req.Version != s.TargetVersion ||
		req.ExpectedVersion != s.ExpectedOldVersion ||
		req.ExpectedGeneration != s.ExpectedGeneration ||
		req.Worker != s.Worker ||
		req.Lease != s.Lease
	if stale || needReconcile || phase != PhaseIssued {
		return s, RemoteUpdateStale
	}
	if s.RemoteTip != s.ExpectedOldVersion ||
		s.RemoteGeneration != s.ExpectedGeneration ||
		s.RemoteGeneration >= maxRemoteGeneration {
		return s, RemoteUpdateConflict
	}
	next := s
	next.RemoteTip = req.Version
	next.RemoteGeneration = s.RemoteGeneration + 1
	return next, RemoteUpdateApplied
}

// ObserveRemote accepts a query response only for the operation that is waiting
// for reconciliation. It never clears the unknown outcome itself.
func (s State) ObserveRemote(req ObserveRequest, _ string, needReconcile bool) (State, ObserveOutcome) {
	if !needReconcile || req.Epoch != s.OpEpoch {
		return s, ObserveStale
	}
	next := s
	next.ObservedTip = req.Tip
	next.ObservedGeneration = req.Generation
	next.RemoteReadable = req.Readable
	return next, ObserveAccepted
}

// Reconcile consumes the last observation. A landed write is recognized only
// when the observed tip is the exact target and its generation is exactly one
// past the persisted expected generation. Anything else is treated as an absent
// write, updates the remote projection, and clears the operation so a fresh
// authorization can be issued against the new CAS generation.
func (s State) Reconcile(req ReconcileRequest, _ string, needReconcile bool) (State, ReconcileOutcome) {
	if !needReconcile || req.Epoch != s.OpEpoch || !s.RemoteReadable || s.ObservedGeneration > maxRemoteGeneration {
		return s, ReconcileUnavailable
	}
	next := s
	next.RemoteTip = s.ObservedTip
	next.RemoteGeneration = s.ObservedGeneration
	if s.ObservedTip == s.TargetVersion && s.ObservedGeneration == s.ExpectedGeneration+1 {
		return next, ReconcileLanded
	}
	next.OpID = None
	next.TargetVersion = None
	next.ExpectedOldVersion = None
	next.ExpectedGeneration = 0
	return next, ReconcileAbsent
}

// Confirm accepts the durable ack watchdog only when the remote tip and
// generation still match the exact accepted transition. A repeated watchdog for
// an already confirmed epoch is idempotent; anything else is rejected.
func (s State) Confirm(req AckRequest, phase string, needReconcile bool) (State, AckOutcome) {
	if phase == PhaseConfirmed && s.ConfirmedVersion != None && req.Epoch == s.ConfirmedEpoch {
		return s, AckDuplicate
	}
	if phase != PhaseRemote || needReconcile {
		return s, AckRejected
	}
	if req.Epoch != s.OpEpoch || s.TargetVersion == None {
		return s, AckRejected
	}
	if s.RemoteTip != s.TargetVersion || s.RemoteGeneration != s.ExpectedGeneration+1 {
		return s, AckRejected
	}
	next := s
	next.ConfirmedVersion = s.TargetVersion
	next.ConfirmedEpoch = s.OpEpoch
	// A fresh confirmation proves the branch is at the confirmed tip again, so
	// clear any RemoteStable=false left by an earlier ABA re-point. This keeps the
	// rich projection in agreement with the generated control field.
	next.RemoteStable = true
	return next, AckConfirmed
}

// Repoint models an external force-push to an earlier version. It bumps the
// remote generation so an old CAS expectation can never match again, even when
// the old version is once more the branch tip.
func (s State) Repoint(req RepointRequest, _ string) (State, RepointOutcome) {
	if req.Version == s.RemoteTip || s.RemoteGeneration >= maxRemoteGeneration {
		return s, RepointStale
	}
	next := s
	next.RemoteTip = req.Version
	next.RemoteGeneration = s.RemoteGeneration + 1
	next.RemoteStable = false
	return next, RepointApplied
}

// ReleaseMerge validates the Merge release gate and records exactly one release.
func (s State) ReleaseMerge(req ReleaseRequest, phase string) (State, ReleaseOutcome) {
	if phase != PhaseConfirmed || req.Epoch != s.ConfirmedEpoch || s.ConfirmedVersion == None {
		return s, ReleaseBlocked
	}
	if s.MergeReleased || s.MergeReleaseCount >= 1 {
		return s, ReleaseDuplicate
	}
	next := s
	next.MergeReleased = true
	next.MergeReleaseCount = s.MergeReleaseCount + 1
	next.ReleaseVersion = s.ConfirmedVersion
	return next, ReleaseReady
}

// ReleaseDownstream validates the downstream release gate and records exactly one
// release.
func (s State) ReleaseDownstream(req ReleaseRequest, phase string) (State, ReleaseOutcome) {
	if phase != PhaseConfirmed || req.Epoch != s.ConfirmedEpoch || s.ConfirmedVersion == None {
		return s, ReleaseBlocked
	}
	if s.DownstreamReleased || s.DownstreamReleaseCount >= 1 {
		return s, ReleaseDuplicate
	}
	next := s
	next.DownstreamReleased = true
	next.DownstreamReleaseCount = s.DownstreamReleaseCount + 1
	next.ReleaseVersion = s.ConfirmedVersion
	return next, ReleaseReady
}
