// Package actors holds the model-driven actor specifications consumed by
// `sofa-spec-gen`. This file is never imported by production code: it is the
// single source of truth that generates both
// internal/actor/gen/publication/publication_actor.gen.go and the TLA+ model
// under verification/tla/generated/Publication.
//
// Issue #61 slice 1 specifies the dual-codegen Phase 2 publication handoff.
// The model is intentionally small but adversarial: one node publishes two
// candidate versions (v1 on epoch e1/worker w1, v2 on epoch e2/worker w2) to
// one shared work_branch, and the remote branch is allowed to lag, time out,
// replay old pushes, reorder callbacks, re-point to an older version (ABA), and
// survive a control-plane restart.
//
// Scale bounds (selected to keep TLC exhaustive while still covering every
// publication race named by the slice):
//
//	Nodes   = {n1}
//	Workers = {w1, w2}
//	Epochs  = 0..2 (0 is "no epoch"; e1 and e2 are the two real epochs)
//	Versions= {v0, v1, v2} (v0 is the empty/base branch tip)
//	Ops     = {o1, o2}
//	Leases  = {l1, l2}
//	RemoteGeneration = 0..3 (two legitimate updates + one ABA re-point, so the
//	                           generation fence never saturates into reuse)
//
// Allowed faults/events:
//
//   - `IssuePush` may time out after the durable `{OpID, Epoch, TargetVersion,
//     ExpectedOldVersion, ExpectedGeneration}` record was already persisted. The
//     outcome is then unknown and `NeedReconcile` becomes true.
//   - `RemoteUpdate` may be delivered for an old epoch, an old lease, an old op,
//     or an already-applied op; it may also arrive after the control plane
//     restarted. Such events must be rejected as stale.
//   - `RemoteRepoint` models a force-push that moves the shared branch back to a
//     previously published version and increments the remote generation. The
//     generation fence, not just the version, is what makes an ABA replay fail.
//   - `ObserveRemote`/`Reconcile` model the mandatory remote-state query after an
//     unknown outcome. No next publish may begin while reconciliation is owed.
//   - `Restart` models a control-plane crash between persistence and a Git write
//     or ack: the durable op record survives, but the in-memory turn is treated
//     as an unknown outcome.
//
// Fairness/progress assumptions:
//
//   - The actor-controlled transitions (`IssuePush`, `Reconcile`, `ReceiveAck`,
//     and both release reminders) receive weak fairness. External Git/worker
//     events (`RemoteUpdate`, `ObserveRemote`, `RemoteRepoint`, `Restart`) are
//     not assumed to be fair; the liveness properties only require progress
//     once the corresponding durable reminder exists and the remote is readable.
//   - `RemoteUpdate`, `ObserveRemote`, `RemoteRepoint`, and `Restart` may be
//     delayed indefinitely. The safety invariants therefore hold for every
//     interleaving, including runs where those events never occur.
//
// The publication pipeline is deliberately split into three separable
// transitions:
//
//	IssuePush    : persist {OpID, Epoch, TargetVersion, ExpectedOldVersion,
//	               ExpectedGeneration} and then call the Git push boundary.
//	RemoteUpdate : the remote ref update event, guarded by op/epoch/lease and a
//	               CAS on both the expected old version and the expected remote
//	               generation.
//	ReceiveAck   : the durable post-push watchdog that confirms the update only
//	               when the branch tip and generation still match the exact
//	               accepted transition.
//
// Merge and downstream release are separate durable reminders. They are gated on
// `ConfirmedVersion` and carry that exact confirmed version in the outbox
// correlation id, so neither can run before confirmation or run twice.
package actors

import (
	"time"

	"github.com/lonegunmanb/sofa/nib/actorspec"
)

//sofa:actor name=Publication type=PublicationActor package=publication domain_type=PublicationDomain constructor=manual
//tla:model_set Nodes = {n1}
//tla:model_set Workers = {w1, w2}
//tla:model_set Versions = {v0, v1, v2}
//tla:model_set ExpectedVersions = {v0, v1, v2}
//tla:model_set Tips = {v0, v1, v2}
//tla:model_set Ops = {o1, o2}
//tla:model_set Leases = {l1, l2}
//tla:bound MaxEpoch = 2
//tla:bound MaxGeneration = 3
//tla:bound MaxExpectedGeneration = 2
//tla:bound MaxObservedGeneration = 3
//tla:bound MaxRemoteGeneration = 3
//tla:bound MaxExpectedOpGeneration = 3
//tla:bound MaxConfirmedEpoch = 2
//tla:bound MaxOpEpoch = 2
//tla:bound MaxMergeReleaseCount = 1
//tla:bound MaxDownstreamReleaseCount = 1
// Two publications can emit at most four release handoffs (Merge + downstream
// for each confirmed version). Bounding the outbox at that exact maximum keeps
// an undrained channel from blocking the final release reminder.
//tla:bound MaxOutbox = 4

// AdmitCandidateRequest admits one worker's candidate version for one epoch.
type AdmitCandidateRequest struct {
	Node    string
	Worker  string
	Lease   string
	Epoch   uint64
	Version string
}

// AdmitCandidateAck reports whether the candidate was admitted.
type AdmitCandidateAck struct {
	Accepted bool
}

// AuthorizePublishRequest persists one publication operation before any Git
// write. ExpectedGeneration is the remote generation the caller observed; a
// mismatch forces reconciliation instead of a blind push.
type AuthorizePublishRequest struct {
	OpID               string
	Worker             string
	Lease              string
	Epoch              uint64
	Version            string
	ExpectedVersion    string
	ExpectedGeneration uint64
}

// AuthorizePublishAck reports whether an operation was authorized.
type AuthorizePublishAck struct {
	Authorized bool
}

// IssuePushRequest is empty: the durable operation is read from PublicationCtrl
// so the Git boundary can never be invoked with a payload that differs from the
// persisted record.
type IssuePushRequest struct{}

// IssuePushAck acknowledges one push attempt.
type IssuePushAck struct {
	Issued bool
}

// RemoteUpdateRequest is one remote ref update callback. It carries the exact
// operation identity and the CAS coordinates the writer believed when it began.
type RemoteUpdateRequest struct {
	OpID               string
	Worker             string
	Lease              string
	Epoch              uint64
	Version            string
	ExpectedVersion    string
	ExpectedGeneration uint64
}

// RemoteUpdateAck reports whether the callback advanced the remote projection.
type RemoteUpdateAck struct {
	Applied bool
}

// ObserveRemoteRequest is the remote-state query response used to reconcile an
// unknown publish outcome.
type ObserveRemoteRequest struct {
	Epoch      uint64
	Tip        string
	Generation uint64
	Readable   bool
}

// ObserveRemoteAck reports whether the observation was accepted.
type ObserveRemoteAck struct {
	Observed bool
}

// ReconcileRequest is the durable retry reminder that consumes a previously
// observed remote state.
type ReconcileRequest struct {
	Epoch uint64
}

// ReconcileAck reports whether reconciliation cleared the unknown outcome.
type ReconcileAck struct {
	Reconciled bool
}

// ReceiveAckRequest is the durable post-push ack watchdog. It is addressed by
// the operation epoch so a stale watchdog can never confirm a newer op.
type ReceiveAckRequest struct {
	Epoch uint64
}

// ReceiveAckAck reports whether the publication was confirmed.
type ReceiveAckAck struct {
	Confirmed bool
}

// ReleaseRequest is the durable Merge/downstream release reminder, addressed by
// the confirmed epoch.
type ReleaseRequest struct {
	Epoch uint64
}

// ReleaseAck reports whether a release transition ran.
type ReleaseAck struct {
	Released bool
}

// RemoteRepointRequest models an external force-push that moves the shared
// branch back to an older version.
type RemoteRepointRequest struct {
	Version string
}

// RemoteRepointAck reports whether the re-point was admitted into the model.
type RemoteRepointAck struct {
	Repointed bool
}

// RestartRequest models a control-plane restart of the actor instance.
type RestartRequest struct{}

// RestartAck acknowledges one restart transition.
type RestartAck struct{}

// PublicationGetStateRequest asks for the publication control projection.
type PublicationGetStateRequest struct{}

// PublicationStateResponse reports the persisted publication handoff state.
type PublicationStateResponse struct {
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

// AdmitOutcome is the total candidate admission verdict enum.
type AdmitOutcome string

// AdmitOutcome values.
const (
	AdmitAccepted  AdmitOutcome = "accepted"
	AdmitDuplicate AdmitOutcome = "duplicate"
	AdmitRejected  AdmitOutcome = "rejected"
)

// AuthorizeOutcome is the total publication authorization verdict enum.
type AuthorizeOutcome string

// AuthorizeOutcome values.
const (
	AuthorizeGranted        AuthorizeOutcome = "granted"
	AuthorizeNeedsReconcile AuthorizeOutcome = "needs_reconcile"
	AuthorizeRejected       AuthorizeOutcome = "rejected"
)

// PushOutcome is the total Git push boundary verdict enum.
type PushOutcome string

// PushOutcome values.
const (
	PushIssued   PushOutcome = "issued"
	PushTimedOut PushOutcome = "timed_out"
	PushRejected PushOutcome = "rejected"
)

// RemoteUpdateOutcome is the total remote ref update verdict enum.
type RemoteUpdateOutcome string

// RemoteUpdateOutcome values.
const (
	RemoteUpdateApplied  RemoteUpdateOutcome = "applied"
	RemoteUpdateConflict RemoteUpdateOutcome = "conflict"
	RemoteUpdateStale    RemoteUpdateOutcome = "stale"
)

// ObserveOutcome is the total remote observation verdict enum.
type ObserveOutcome string

// ObserveOutcome values.
const (
	ObserveAccepted ObserveOutcome = "accepted"
	ObserveStale    ObserveOutcome = "stale"
)

// ReconcileOutcome is the total reconciliation verdict enum.
type ReconcileOutcome string

// ReconcileOutcome values.
const (
	ReconcileLanded      ReconcileOutcome = "landed"
	ReconcileAbsent      ReconcileOutcome = "absent"
	ReconcileUnavailable ReconcileOutcome = "unavailable"
)

// AckOutcome is the total publication confirmation verdict enum.
type AckOutcome string

// AckOutcome values.
const (
	AckConfirmed AckOutcome = "confirmed"
	AckDuplicate AckOutcome = "duplicate"
	AckRejected  AckOutcome = "rejected"
)

// PublicationReleaseOutcome is the total Merge/downstream release verdict enum.
type PublicationReleaseOutcome string

// PublicationReleaseOutcome values.
const (
	ReleaseReady     PublicationReleaseOutcome = "ready"
	ReleaseDuplicate PublicationReleaseOutcome = "duplicate"
	ReleaseBlocked   PublicationReleaseOutcome = "blocked"
)

// RepointOutcome is the total external re-point verdict enum.
type RepointOutcome string

// RepointOutcome values.
const (
	RepointApplied RepointOutcome = "applied"
	RepointStale   RepointOutcome = "stale"
)

// PublicationCtrl is the finite control-state projection verified by TLA+. Every
// durable operation coordinate is copied here so the model can prove that no Git
// write ever precedes the persisted op record.
type PublicationCtrl struct {
	Node                   string `tla:"kind=Scalar, values={none,n1}, desc=Single publishing node" json:"node,omitempty"`
	Worker                 string `tla:"kind=Scalar, values={none,w1,w2}, desc=Worker that owns the admitted candidate lease" json:"worker,omitempty"`
	Lease                  string `tla:"kind=Scalar, values={none,l1,l2}, desc=Epoch/worker lease fence" json:"lease,omitempty"`
	Epoch                  uint64 `tla:"kind=Scalar, desc=Admitted candidate epoch" json:"epoch,omitempty"`
	CandidateVersion       string `tla:"kind=Scalar, values={none,v1,v2}, desc=Version admitted for publication" json:"candidate_version,omitempty"`
	OpID                   string `tla:"kind=Scalar, values={none,o1,o2}, desc=Persisted publication operation id" json:"op_id,omitempty"`
	OpEpoch                uint64 `tla:"kind=Scalar, desc=Epoch carried by the persisted operation" json:"op_epoch,omitempty"`
	TargetVersion          string `tla:"kind=Scalar, values={none,v1,v2}, desc=Version the operation must publish" json:"target_version,omitempty"`
	ExpectedOldVersion     string `tla:"kind=Scalar, values={none,v0,v1,v2}, desc=CAS expected old branch tip" json:"expected_old_version,omitempty"`
	ExpectedGeneration     uint64 `tla:"kind=Scalar, desc=CAS expected remote generation" json:"expected_generation,omitempty"`
	RemoteTip              string `tla:"kind=Scalar, values={v0,v1,v2}, desc=Last observed shared branch tip" json:"remote_tip,omitempty"`
	RemoteGeneration       uint64 `tla:"kind=Scalar, desc=Monotonic remote update generation" json:"remote_generation,omitempty"`
	ObservedTip            string `tla:"kind=Scalar, values={v0,v1,v2}, desc=Tip returned by the reconciliation query" json:"observed_tip,omitempty"`
	ObservedGeneration     uint64 `tla:"kind=Scalar, desc=Generation returned by the reconciliation query" json:"observed_generation,omitempty"`
	RemoteReadable         bool   `tla:"kind=Scalar, desc=Whether the remote-state query succeeded" json:"remote_readable,omitempty"`
	RemoteStable           bool   `tla:"kind=Scalar, desc=Whether no external ABA re-point happened" json:"remote_stable,omitempty"`
	NeedReconcile          bool   `tla:"kind=Scalar, desc=An in-flight publish outcome is unknown" json:"need_reconcile,omitempty"`
	Phase                  string `tla:"kind=Scalar, values={IDLE,AUTHORIZED,ISSUED,REMOTE,CONFIRMED,UNKNOWN}, desc=Publication pipeline phase" json:"phase,omitempty"`
	ConfirmedVersion       string `tla:"kind=Scalar, values={none,v1,v2}, desc=Version whose publication was confirmed" json:"confirmed_version,omitempty"`
	ConfirmedEpoch         uint64 `tla:"kind=Scalar, desc=Epoch whose publication was confirmed" json:"confirmed_epoch,omitempty"`
	MergeReleased          bool   `tla:"kind=Scalar, desc=Merge handoff emitted exactly once" json:"merge_released,omitempty"`
	DownstreamReleased     bool   `tla:"kind=Scalar, desc=Downstream release emitted exactly once" json:"downstream_released,omitempty"`
	ReleaseVersion         string `tla:"kind=Scalar, values={none,v1,v2}, desc=Exact version carried by both releases" json:"release_version,omitempty"`
	MergeReleaseCount      uint64 `tla:"kind=Scalar, desc=Number of Merge release transitions" json:"merge_release_count,omitempty"`
	DownstreamReleaseCount uint64 `tla:"kind=Scalar, desc=Number of downstream release transitions" json:"downstream_release_count,omitempty"`
}

// PublicationDomain is the pure decision core owned by
// internal/actor/gen/publication/domain. Every method returns a total verdict;
// none performs I/O, reads a clock or mutates receiver state.
type PublicationDomain interface {
	actorspec.Domain
	Admit(req AdmitCandidateRequest) AdmitOutcome
	Authorize(req AuthorizePublishRequest) AuthorizeOutcome
	ApplyRemoteUpdate(req RemoteUpdateRequest) RemoteUpdateOutcome
	ObserveRemote(req ObserveRemoteRequest) ObserveOutcome
	Reconcile(req ReconcileRequest) ReconcileOutcome
	Confirm(req ReceiveAckRequest) AckOutcome
	Repoint(req RemoteRepointRequest) RepointOutcome
	ReleaseMerge(req ReleaseRequest) PublicationReleaseOutcome
	ReleaseDownstream(req ReleaseRequest) PublicationReleaseOutcome
	Project(req PublicationGetStateRequest) *PublicationStateResponse
}

// PublicationEffects is the slow Git boundary. It is called only after
// `IssuePush` persisted the full operation record.
type PublicationEffects interface {
	actorspec.Effects
	IssuePush(opID string, epoch uint64, targetVersion string, expectedOldVersion string, expectedGeneration uint64, lease string) (PushOutcome, error)
}

// OnAdmitCandidate binds one candidate version to its epoch/worker/lease. The
// candidate must be v1/e1/w1/l1 or v2/e2/w2/l2; a lower epoch or an admission
// while an op is still awaiting reconciliation is rejected.
//
//sofa:rpc method=AdmitCandidate req=AdmitCandidateRequest resp=*AdmitCandidateAck
func OnAdmitCandidate(s *actorspec.Ctx, ctrl *PublicationCtrl, dom PublicationDomain, req AdmitCandidateRequest) *AdmitCandidateAck {
	outcome := actorspec.Eval[AdmitOutcome](dom.Admit(req))
	switch outcome {
	case AdmitAccepted:
		s.BranchRequire(req.Node == "n1" &&
			((req.Version == "v1" && req.Epoch == 1 && req.Worker == "w1" && req.Lease == "l1") ||
				(req.Version == "v2" && req.Epoch == 2 && req.Worker == "w2" && req.Lease == "l2")) &&
			req.Epoch >= ctrl.Epoch &&
			(ctrl.Phase == "IDLE" ||
				(ctrl.Phase == "CONFIRMED" && ctrl.MergeReleased && ctrl.DownstreamReleased)) &&
			!ctrl.NeedReconcile)
		ctrl.Node = req.Node
		ctrl.Worker = req.Worker
		ctrl.Lease = req.Lease
		ctrl.Epoch = req.Epoch
		ctrl.CandidateVersion = req.Version
		// A new candidate cannot be admitted while reconciliation is owed, so
		// the last observation is no longer a live input. Canonicalising it keeps
		// TLC from exploring stale observation values in unrelated phases.
		ctrl.ObservedTip = "v0"
		ctrl.ObservedGeneration = 0
		ctrl.RemoteReadable = false
	case AdmitDuplicate:
		s.BranchRequire(ctrl.Node == req.Node && ctrl.Worker == req.Worker &&
			ctrl.Lease == req.Lease && ctrl.Epoch == req.Epoch &&
			ctrl.CandidateVersion == req.Version)
	case AdmitRejected:
	}
	return &AdmitCandidateAck{Accepted: outcome == AdmitAccepted}
}

// OnAuthorizePublish persists the full operation record before any Git write and
// wakes the push transition. The expected tip and expected generation are the
// CAS coordinates; a caller that cannot prove the current remote state is told
// to reconcile instead of writing.
//
//sofa:rpc method=AuthorizePublish req=AuthorizePublishRequest resp=*AuthorizePublishAck
func OnAuthorizePublish(s *actorspec.Ctx, ctrl *PublicationCtrl, dom PublicationDomain, req AuthorizePublishRequest) *AuthorizePublishAck {
	outcome := actorspec.Eval[AuthorizeOutcome](dom.Authorize(req))
	switch outcome {
	case AuthorizeGranted:
		s.BranchRequire(req.OpID != "none" &&
			req.Worker == ctrl.Worker && req.Lease == ctrl.Lease && req.Epoch == ctrl.Epoch &&
			req.Version == ctrl.CandidateVersion &&
			req.ExpectedVersion == ctrl.RemoteTip &&
			req.ExpectedGeneration == ctrl.RemoteGeneration &&
			req.Version != req.ExpectedVersion &&
			req.Version != ctrl.ConfirmedVersion &&
			!ctrl.NeedReconcile &&
			(ctrl.Phase == "IDLE" ||
				(ctrl.Phase == "CONFIRMED" && ctrl.MergeReleased && ctrl.DownstreamReleased)))
		ctrl.OpID = req.OpID
		ctrl.OpEpoch = req.Epoch
		ctrl.TargetVersion = req.Version
		ctrl.ExpectedOldVersion = req.ExpectedVersion
		ctrl.ExpectedGeneration = req.ExpectedGeneration
		ctrl.Phase = "AUTHORIZED"
		// A new operation supersedes the previous publication's release and
		// observation state. Clearing it here keeps the canonical state small and
		// re-arms the release gate for this operation's eventual confirmation.
		ctrl.ObservedTip = "v0"
		ctrl.ObservedGeneration = 0
		ctrl.RemoteReadable = false
		ctrl.RemoteStable = false
		ctrl.MergeReleased = false
		ctrl.DownstreamReleased = false
		ctrl.ReleaseVersion = "none"
		ctrl.MergeReleaseCount = 0
		ctrl.DownstreamReleaseCount = 0
		// A release reminder belongs to the confirmation that scheduled it. The
		// new operation owns a fresh budget, so drop the old reminders instead of
		// carrying unreachable records into the next publication.
		s.CancelReminder("publication-release-merge")
		s.CancelReminder("publication-release-downstream")
		s.WakeSelf("IssuePush", "authorized")
	case AuthorizeNeedsReconcile:
		s.BranchRequire(ctrl.NeedReconcile)
		ctrl.Phase = "UNKNOWN"
	case AuthorizeRejected:
	}
	return &AuthorizePublishAck{Authorized: outcome == AuthorizeGranted}
}

// OnIssuePush is publication transition one. It persists the operation record
// (already written by Await/Authorize) and invokes the Git boundary. A timeout
// makes the outcome unknown; no next publish may start until Reconcile clears it.
//
//sofa:rpc method=IssuePush req=IssuePushRequest resp=*IssuePushAck
func OnIssuePush(s *actorspec.Ctx, ctrl *PublicationCtrl, dom PublicationDomain, eff PublicationEffects, req IssuePushRequest) *IssuePushAck {
	s.SingleFlight()
	s.Require(ctrl.Phase == "AUTHORIZED" && !ctrl.NeedReconcile)
	// Pin the full durable operation identity across the Git cut point. The
	// effect may complete after a restart, a conflicting update, or a
	// reconciliation cleared/replaced the operation; a post-cut resume whose
	// pinned identity no longer matches must be rejected instead of mutating the
	// newer state.
	opID := actorspec.PinID(ctrl.OpID)
	targetVersion := actorspec.PinID(ctrl.TargetVersion)
	expectedOldVersion := actorspec.PinID(ctrl.ExpectedOldVersion)
	lease := actorspec.PinID(ctrl.Lease)
	outcome := actorspec.Eval[PushOutcome](eff.IssuePush(opID, ctrl.OpEpoch, targetVersion, expectedOldVersion, ctrl.ExpectedGeneration, lease))
	switch outcome {
	case PushIssued:
		s.BranchRequire(ctrl.OpID == opID && ctrl.TargetVersion == targetVersion &&
			ctrl.ExpectedOldVersion == expectedOldVersion && ctrl.Lease == lease &&
			ctrl.Phase == "AUTHORIZED" && !ctrl.NeedReconcile)
		ctrl.Phase = "ISSUED"
		ctrl.NeedReconcile = false
	case PushTimedOut:
		s.BranchRequire(ctrl.OpID == opID && ctrl.TargetVersion == targetVersion &&
			ctrl.ExpectedOldVersion == expectedOldVersion && ctrl.Lease == lease &&
			ctrl.Phase == "AUTHORIZED" && !ctrl.NeedReconcile)
		ctrl.Phase = "UNKNOWN"
		ctrl.NeedReconcile = true
		s.ScheduleReminder("publication-reconcile-retry", time.Minute, ctrl.OpEpoch)
	case PushRejected:
		s.BranchRequire(ctrl.OpID == opID && ctrl.TargetVersion == targetVersion &&
			ctrl.ExpectedOldVersion == expectedOldVersion && ctrl.Lease == lease &&
			ctrl.Phase == "AUTHORIZED" && !ctrl.NeedReconcile)
		ctrl.Phase = "IDLE"
		ctrl.NeedReconcile = false
		ctrl.OpID = "none"
		ctrl.OpEpoch = 0
		ctrl.TargetVersion = "none"
		ctrl.ExpectedOldVersion = "none"
		ctrl.ExpectedGeneration = 0
	}
	return &IssuePushAck{Issued: outcome == PushIssued}
}

// OnRemoteUpdate is publication transition two: the remote ref update callback.
// It applies only when the operation identity, epoch, lease, CAS version, CAS
// generation and current phase all still match. Any other delivery is stale or
// forces reconciliation.
//
//sofa:rpc method=RemoteUpdate req=RemoteUpdateRequest resp=*RemoteUpdateAck
func OnRemoteUpdate(s *actorspec.Ctx, ctrl *PublicationCtrl, dom PublicationDomain, req RemoteUpdateRequest) *RemoteUpdateAck {
	outcome := actorspec.Eval[RemoteUpdateOutcome](dom.ApplyRemoteUpdate(req))
	switch outcome {
	case RemoteUpdateApplied:
		s.BranchRequire(req.OpID == ctrl.OpID && req.Epoch == ctrl.OpEpoch &&
			req.Version == ctrl.TargetVersion && req.ExpectedVersion == ctrl.ExpectedOldVersion &&
			req.ExpectedGeneration == ctrl.ExpectedGeneration &&
			req.Worker == ctrl.Worker && req.Lease == ctrl.Lease &&
			ctrl.Phase == "ISSUED" && !ctrl.NeedReconcile &&
			ctrl.RemoteTip == ctrl.ExpectedOldVersion &&
			ctrl.RemoteGeneration == ctrl.ExpectedGeneration &&
			ctrl.RemoteGeneration < 3)
		ctrl.RemoteTip = req.Version
		ctrl.RemoteGeneration = ctrl.RemoteGeneration + 1
		ctrl.Phase = "REMOTE"
		s.ScheduleReminder("publication-ack-watchdog", time.Minute, ctrl.OpEpoch)
	case RemoteUpdateConflict:
		s.BranchRequire(req.OpID == ctrl.OpID && req.Epoch == ctrl.OpEpoch &&
			req.Version == ctrl.TargetVersion && req.Lease == ctrl.Lease &&
			ctrl.Phase == "ISSUED" && !ctrl.NeedReconcile &&
			(ctrl.RemoteTip != ctrl.ExpectedOldVersion || ctrl.RemoteGeneration != ctrl.ExpectedGeneration))
		ctrl.Phase = "UNKNOWN"
		ctrl.NeedReconcile = true
		s.ScheduleReminder("publication-reconcile-retry", time.Minute, ctrl.OpEpoch)
	case RemoteUpdateStale:
	}
	return &RemoteUpdateAck{Applied: outcome == RemoteUpdateApplied}
}

// OnObserveRemote accepts a remote-state query response. It never advances the
// publication phase by itself; Reconcile consumes the observation and is the
// only transition allowed to clear NeedReconcile.
//
//sofa:rpc method=ObserveRemote req=ObserveRemoteRequest resp=*ObserveRemoteAck
func OnObserveRemote(s *actorspec.Ctx, ctrl *PublicationCtrl, dom PublicationDomain, req ObserveRemoteRequest) *ObserveRemoteAck {
	outcome := actorspec.Eval[ObserveOutcome](dom.ObserveRemote(req))
	switch outcome {
	case ObserveAccepted:
		s.BranchRequire(req.Epoch == ctrl.OpEpoch && ctrl.NeedReconcile)
		if req.Readable {
			ctrl.ObservedTip = req.Tip
			ctrl.ObservedGeneration = req.Generation
		} else {
			// An unreadable query carries no usable tip/generation; canonicalise
			// them so TLC does not explore twelve equivalent unreadable states.
			ctrl.ObservedTip = "v0"
			ctrl.ObservedGeneration = 0
		}
		ctrl.RemoteReadable = req.Readable
	case ObserveStale:
	}
	return &ObserveRemoteAck{Observed: outcome == ObserveAccepted}
}

// OnReconcile consumes the last observation. A landed write is reclassified as
// REMOTE (the remote branch already contains the target) and an absent write
// returns to IDLE after updating the remote projection, so the next publish is
// authorized against a fresh CAS generation. Unknown outcomes never advance.
//
//sofa:rpc method=Reconcile req=ReconcileRequest resp=*ReconcileAck reminder=publication-reconcile-retry
func OnReconcile(s *actorspec.Ctx, ctrl *PublicationCtrl, dom PublicationDomain, req ReconcileRequest) *ReconcileAck {
	outcome := actorspec.Eval[ReconcileOutcome](dom.Reconcile(req))
	switch outcome {
	case ReconcileLanded:
		s.BranchRequire(req.Epoch == ctrl.OpEpoch && ctrl.NeedReconcile && ctrl.RemoteReadable &&
			ctrl.ObservedTip == ctrl.TargetVersion &&
			ctrl.ObservedGeneration == ctrl.ExpectedGeneration+1 &&
			ctrl.ObservedGeneration <= 3)
		ctrl.RemoteTip = ctrl.ObservedTip
		ctrl.RemoteGeneration = ctrl.ObservedGeneration
		ctrl.NeedReconcile = false
		ctrl.Phase = "REMOTE"
		ctrl.ObservedTip = "v0"
		ctrl.ObservedGeneration = 0
		ctrl.RemoteReadable = false
		ctrl.RemoteStable = false
		s.CancelReminder("publication-reconcile-retry")
		s.ScheduleReminder("publication-ack-watchdog", time.Minute, ctrl.OpEpoch)
	case ReconcileAbsent:
		s.BranchRequire(req.Epoch == ctrl.OpEpoch && ctrl.NeedReconcile && ctrl.RemoteReadable &&
			!(ctrl.ObservedTip == ctrl.TargetVersion && ctrl.ObservedGeneration == ctrl.ExpectedGeneration+1) && //nolint:staticcheck // De Morgan rewrite changes the generated TLA+ proof fingerprint
			ctrl.ObservedGeneration <= 3)
		ctrl.RemoteTip = ctrl.ObservedTip
		ctrl.RemoteGeneration = ctrl.ObservedGeneration
		ctrl.NeedReconcile = false
		ctrl.Phase = "IDLE"
		ctrl.OpID = "none"
		ctrl.OpEpoch = 0
		ctrl.TargetVersion = "none"
		ctrl.ExpectedOldVersion = "none"
		ctrl.ExpectedGeneration = 0
		ctrl.ObservedTip = "v0"
		ctrl.ObservedGeneration = 0
		ctrl.RemoteReadable = false
		ctrl.RemoteStable = false
		ctrl.MergeReleased = false
		ctrl.DownstreamReleased = false
		ctrl.ReleaseVersion = "none"
		ctrl.MergeReleaseCount = 0
		ctrl.DownstreamReleaseCount = 0
		s.CancelReminder("publication-reconcile-retry")
		s.CancelReminder("publication-ack-watchdog")
	case ReconcileUnavailable:
	}
	return &ReconcileAck{Reconciled: outcome == ReconcileLanded || outcome == ReconcileAbsent}
}

// OnReceiveAck is publication transition three: the durable ack watchdog. It
// confirms only if the remote tip and generation still match the exact accepted
// transition. Duplicate watchdogs are idempotent.
//
//sofa:rpc method=ReceiveAck req=ReceiveAckRequest resp=*ReceiveAckAck reminder=publication-ack-watchdog
func OnReceiveAck(s *actorspec.Ctx, ctrl *PublicationCtrl, dom PublicationDomain, req ReceiveAckRequest) *ReceiveAckAck {
	outcome := actorspec.Eval[AckOutcome](dom.Confirm(req))
	switch outcome {
	case AckConfirmed:
		s.BranchRequire(req.Epoch == ctrl.OpEpoch && ctrl.Phase == "REMOTE" && !ctrl.NeedReconcile &&
			ctrl.RemoteTip == ctrl.TargetVersion &&
			ctrl.RemoteGeneration == ctrl.ExpectedGeneration+1 &&
			ctrl.RemoteGeneration <= 3)
		ctrl.ConfirmedVersion = ctrl.TargetVersion
		ctrl.ConfirmedEpoch = ctrl.OpEpoch
		ctrl.Phase = "CONFIRMED"
		ctrl.RemoteStable = true
		ctrl.ObservedTip = "v0"
		ctrl.ObservedGeneration = 0
		ctrl.RemoteReadable = false
		s.CancelReminder("publication-ack-watchdog")
		s.ScheduleReminder("publication-release-merge", time.Minute, ctrl.ConfirmedEpoch)
		s.ScheduleReminder("publication-release-downstream", time.Minute, ctrl.ConfirmedEpoch)
	case AckDuplicate:
		s.BranchRequire(req.Epoch == ctrl.ConfirmedEpoch && ctrl.Phase == "CONFIRMED" && ctrl.ConfirmedVersion != "none")
		s.CancelReminder("publication-ack-watchdog")
	case AckRejected:
	}
	return &ReceiveAckAck{Confirmed: outcome == AckConfirmed}
}

// OnReleaseMerge releases the confirmed version to MergeActor exactly once and
// carries the confirmed version as the outbox correlation id.
//
//sofa:rpc method=ReleaseMerge req=ReleaseRequest resp=*ReleaseAck reminder=publication-release-merge
func OnReleaseMerge(s *actorspec.Ctx, ctrl *PublicationCtrl, dom PublicationDomain, req ReleaseRequest) *ReleaseAck {
	outcome := actorspec.Eval[PublicationReleaseOutcome](dom.ReleaseMerge(req))
	switch outcome {
	case ReleaseReady:
		s.BranchRequire(req.Epoch == ctrl.ConfirmedEpoch && ctrl.Phase == "CONFIRMED" &&
			ctrl.ConfirmedVersion != "none" && !ctrl.MergeReleased && ctrl.MergeReleaseCount < 1)
		ctrl.MergeReleased = true
		ctrl.MergeReleaseCount = ctrl.MergeReleaseCount + 1
		ctrl.ReleaseVersion = ctrl.ConfirmedVersion
		s.CancelReminder("publication-release-merge")
		s.Emit("PUBLICATION_TO_MERGE", "MergeActor", "r1", "OnPublicationConfirmed", ctrl.ConfirmedVersion)
	case ReleaseDuplicate:
		s.BranchRequire(ctrl.MergeReleased && ctrl.ConfirmedVersion != "none")
		s.CancelReminder("publication-release-merge")
	case ReleaseBlocked:
	}
	return &ReleaseAck{Released: outcome == ReleaseReady}
}

// OnReleaseDownstream releases the confirmed version to the downstream run
// exactly once and carries the same confirmed version.
//
//sofa:rpc method=ReleaseDownstream req=ReleaseRequest resp=*ReleaseAck reminder=publication-release-downstream
func OnReleaseDownstream(s *actorspec.Ctx, ctrl *PublicationCtrl, dom PublicationDomain, req ReleaseRequest) *ReleaseAck {
	outcome := actorspec.Eval[PublicationReleaseOutcome](dom.ReleaseDownstream(req))
	switch outcome {
	case ReleaseReady:
		s.BranchRequire(req.Epoch == ctrl.ConfirmedEpoch && ctrl.Phase == "CONFIRMED" &&
			ctrl.ConfirmedVersion != "none" && !ctrl.DownstreamReleased && ctrl.DownstreamReleaseCount < 1)
		ctrl.DownstreamReleased = true
		ctrl.DownstreamReleaseCount = ctrl.DownstreamReleaseCount + 1
		ctrl.ReleaseVersion = ctrl.ConfirmedVersion
		s.CancelReminder("publication-release-downstream")
		s.Emit("PUBLICATION_TO_DOWNSTREAM", "RunActor", "r1", "OnPublicationReleased", ctrl.ConfirmedVersion)
	case ReleaseDuplicate:
		s.BranchRequire(ctrl.DownstreamReleased && ctrl.ConfirmedVersion != "none")
		s.CancelReminder("publication-release-downstream")
	case ReleaseBlocked:
	}
	return &ReleaseAck{Released: outcome == ReleaseReady}
}

// OnRemoteRepoint models an external force-push back to an earlier version. It
// bumps the remote generation and marks the remote unstable, which is exactly
// the ABA hazard. The generation fence in OnRemoteUpdate must reject a stale
// operation even when its ExpectedOldVersion appears at the branch tip again.
//
//sofa:rpc method=RemoteRepoint req=RemoteRepointRequest resp=*RemoteRepointAck
func OnRemoteRepoint(s *actorspec.Ctx, ctrl *PublicationCtrl, dom PublicationDomain, req RemoteRepointRequest) *RemoteRepointAck {
	outcome := actorspec.Eval[RepointOutcome](dom.Repoint(req))
	switch outcome {
	case RepointApplied:
		s.BranchRequire(req.Version != ctrl.RemoteTip && ctrl.RemoteGeneration < 3 &&
			(ctrl.Phase == "AUTHORIZED" || ctrl.Phase == "ISSUED" ||
				ctrl.Phase == "REMOTE" || ctrl.Phase == "CONFIRMED"))
		ctrl.RemoteTip = req.Version
		ctrl.RemoteGeneration = ctrl.RemoteGeneration + 1
		ctrl.RemoteStable = false
		ctrl.ObservedTip = "v0"
		ctrl.ObservedGeneration = 0
		ctrl.RemoteReadable = false
		if ctrl.Phase == "ISSUED" || ctrl.Phase == "REMOTE" || ctrl.Phase == "CONFIRMED" {
			ctrl.Phase = "UNKNOWN"
			ctrl.NeedReconcile = true
			s.ScheduleReminder("publication-reconcile-retry", time.Minute, ctrl.OpEpoch)
		}
	case RepointStale:
	}
	return &RemoteRepointAck{Repointed: outcome == RepointApplied}
}

// OnRestart models a control-plane crash between persistence and the Git write
// or ack. It never loses the durable operation; it only converts the in-memory
// turn into an unknown outcome that reconciliation must resolve.
//
//sofa:rpc method=Restart req=RestartRequest resp=*RestartAck
func OnRestart(s *actorspec.Ctx, ctrl *PublicationCtrl, dom PublicationDomain, req RestartRequest) *RestartAck {
	if ctrl.Phase == "AUTHORIZED" || ctrl.Phase == "ISSUED" {
		ctrl.Phase = "UNKNOWN"
		ctrl.NeedReconcile = true
		ctrl.ObservedTip = "v0"
		ctrl.ObservedGeneration = 0
		ctrl.RemoteReadable = false
		s.ScheduleReminder("publication-reconcile-retry", time.Minute, ctrl.OpEpoch)
	}
	return &RestartAck{}
}

// Query_GetPublicationState projects the publication control state.
//
//sofa:rpc method=GetPublicationState req=PublicationGetStateRequest resp=*PublicationStateResponse
func Query_GetPublicationState(s *actorspec.Ctx, ctrl *PublicationCtrl, dom PublicationDomain, req PublicationGetStateRequest) *PublicationStateResponse {
	return dom.Project(req)
}

// Inv_OpPersistedBeforeWrite asserts every write-capable phase carries a full
// durable operation record.
func Inv_OpPersistedBeforeWrite(ctrl *PublicationCtrl) bool {
	return actorspec.Implies(
		ctrl.Phase == "ISSUED" || ctrl.Phase == "REMOTE" || ctrl.Phase == "CONFIRMED",
		ctrl.OpID != "none" && ctrl.TargetVersion != "none" && ctrl.ExpectedOldVersion != "none")
}

// Inv_StaleWriteIsolated asserts the accepted transition is the only one that
// can move the remote projection: whenever the phase is REMOTE, the branch tip
// and generation exactly match the current operation's CAS coordinates plus one.
func Inv_StaleWriteIsolated(ctrl *PublicationCtrl) bool {
	return actorspec.Implies(
		ctrl.Phase == "REMOTE",
		ctrl.RemoteTip == ctrl.TargetVersion && ctrl.RemoteGeneration == ctrl.ExpectedGeneration+1)
}

// Inv_ConfirmedMatchesTip asserts that while the remote is stable, the confirmed
// version is the shared branch tip. An external re-point clears RemoteStable and
// forces reconciliation, so it can never masquerade as a stale accepted write.
func Inv_ConfirmedMatchesTip(ctrl *PublicationCtrl) bool {
	return actorspec.Implies(
		ctrl.Phase == "CONFIRMED" && ctrl.RemoteStable,
		ctrl.RemoteTip == ctrl.ConfirmedVersion && ctrl.ConfirmedVersion != "none")
}

// Inv_NoReleaseBeforeConfirmation asserts Merge and downstream release can only
// happen after confirmation and always carry the exact confirmed version.
func Inv_NoReleaseBeforeConfirmation(ctrl *PublicationCtrl) bool {
	return actorspec.Implies(
		ctrl.MergeReleased || ctrl.DownstreamReleased,
		ctrl.ConfirmedVersion != "none" && ctrl.ReleaseVersion == ctrl.ConfirmedVersion)
}

// Inv_NoDuplicateRelease asserts each release transition ran at most once.
func Inv_NoDuplicateRelease(ctrl *PublicationCtrl) bool {
	return ctrl.MergeReleaseCount <= 1 && ctrl.DownstreamReleaseCount <= 1 &&
		actorspec.Implies(ctrl.MergeReleased, ctrl.MergeReleaseCount == 1) &&
		actorspec.Implies(ctrl.DownstreamReleased, ctrl.DownstreamReleaseCount == 1)
}

// Inv_UnknownRequiresReconcile asserts an unknown outcome can never advance to a
// new publish before reconciliation.
func Inv_UnknownRequiresReconcile(ctrl *PublicationCtrl) bool {
	return actorspec.Implies(
		ctrl.Phase == "UNKNOWN" || ctrl.NeedReconcile,
		ctrl.NeedReconcile && ctrl.Phase == "UNKNOWN")
}

// Inv_WorkerEpochBinding asserts the two modeled candidates stay bound to their
// epoch, worker and lease, which is what makes late old-epoch reports stale.
func Inv_WorkerEpochBinding(ctrl *PublicationCtrl) bool {
	return actorspec.Implies(ctrl.CandidateVersion == "v1",
		ctrl.Epoch == 1 && ctrl.Worker == "w1" && ctrl.Lease == "l1") &&
		actorspec.Implies(ctrl.CandidateVersion == "v2",
			ctrl.Epoch == 2 && ctrl.Worker == "w2" && ctrl.Lease == "l2")
}

// Live_ReconcileProgress asserts an unknown outcome is cleared once the remote
// is readable and the reconciliation reminder can be retried. The consequent
// also accepts the remote becoming unreadable, because ObserveRemote is an
// external event with no fairness assumption and may break the antecedent.
func Live_ReconcileProgress(ctrl *PublicationCtrl) bool {
	return actorspec.LeadsTo(
		ctrl.NeedReconcile && ctrl.RemoteReadable && ctrl.Phase == "UNKNOWN",
		(!ctrl.NeedReconcile && ctrl.Phase != "UNKNOWN") || !ctrl.RemoteReadable)
}

// Live_ConfirmAfterRemoteUpdate asserts a remote update that is not yet
// confirmed is eventually confirmed by the ack watchdog. The consequent allows
// an external RemoteRepoint (or other environment fault) to move the model out
// of REMOTE and force reconciliation instead; those events are unfair, so a
// liveness claim that ignored them would be refutable.
func Live_ConfirmAfterRemoteUpdate(ctrl *PublicationCtrl) bool {
	return actorspec.LeadsTo(
		ctrl.Phase == "REMOTE" && !ctrl.NeedReconcile && ctrl.ConfirmedVersion != ctrl.TargetVersion,
		ctrl.ConfirmedVersion == ctrl.TargetVersion || ctrl.NeedReconcile || ctrl.Phase != "REMOTE")
}

// Live_ReleasesFollowConfirmation asserts confirmed publication eventually
// releases both Merge and downstream exactly once with the confirmed version.
// An external re-point or a newer authorized publish may change the phase before
// the release reminders fire, so those environment breaks satisfy the claim too.
func Live_ReleasesFollowConfirmation(ctrl *PublicationCtrl) bool {
	return actorspec.LeadsTo(
		ctrl.Phase == "CONFIRMED" && (!ctrl.MergeReleased || !ctrl.DownstreamReleased),
		(ctrl.MergeReleased && ctrl.DownstreamReleased && ctrl.ReleaseVersion == ctrl.ConfirmedVersion) ||
			ctrl.Phase != "CONFIRMED" || ctrl.NeedReconcile)
}
