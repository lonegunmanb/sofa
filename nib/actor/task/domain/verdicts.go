package domain

// SubmitVerdict is the total submission verdict.
type SubmitVerdict string

const (
	SubmitAccepted  SubmitVerdict = "accepted"
	SubmitDuplicate SubmitVerdict = "duplicate"
	SubmitRejected  SubmitVerdict = "rejected"
)

// CheckpointVerdict is the total checkpoint fence verdict.
type CheckpointVerdict string

const (
	CheckpointAccepted CheckpointVerdict = "accepted"
	CheckpointStale    CheckpointVerdict = "stale"
	CheckpointRejected CheckpointVerdict = "rejected"
)

// CompleteVerdict is the total terminal settlement verdict.
type CompleteVerdict string

const (
	CompleteAccepted  CompleteVerdict = "accepted"
	CompleteDuplicate CompleteVerdict = "duplicate"
	CompleteStale     CompleteVerdict = "stale"
	CompleteRejected  CompleteVerdict = "rejected"
)

// BindVerdict is the lease-binding verdict.
type BindVerdict string

const (
	BindAccepted  BindVerdict = "accepted"
	BindDuplicate BindVerdict = "duplicate"
	BindRejected  BindVerdict = "rejected"
)

// WorkerDeadVerdict is the dead-worker notice verdict.
type WorkerDeadVerdict string

const (
	WorkerDeadRequeued WorkerDeadVerdict = "requeued"
	WorkerDeadFailed   WorkerDeadVerdict = "failed"
	WorkerDeadIgnored  WorkerDeadVerdict = "ignored"
)

// ReportReadinessVerdict is the readiness report verdict.
type ReportReadinessVerdict string

const (
	ReadinessAccepted ReportReadinessVerdict = "accepted"
	ReadinessStale    ReportReadinessVerdict = "stale"
	ReadinessRejected ReportReadinessVerdict = "rejected"
)

// DecisionVerdict is the human-answer verdict.
type DecisionVerdict string

const (
	DecisionAccepted DecisionVerdict = "accepted"
	DecisionRejected DecisionVerdict = "rejected"
)

// RecordPendingClaimVerdict is the pending-claim recording verdict.
type RecordPendingClaimVerdict string

const (
	RecordPendingClaimAccepted RecordPendingClaimVerdict = "accepted"
	RecordPendingClaimRejected RecordPendingClaimVerdict = "rejected"
)

// ClearPendingClaimVerdict is the pending-claim clearing verdict.
type ClearPendingClaimVerdict string

const (
	ClearPendingClaimCleared  ClearPendingClaimVerdict = "cleared"
	ClearPendingClaimRejected ClearPendingClaimVerdict = "rejected"
)

// WaitHumanVerdict is the WaitHuman transition verdict.
type WaitHumanVerdict string

const (
	WaitHumanAccepted  WaitHumanVerdict = "accepted"
	WaitHumanDuplicate WaitHumanVerdict = "duplicate"
	WaitHumanRejected  WaitHumanVerdict = "rejected"
)

// ResumeVerdict is the two-key recovery verdict.
type ResumeVerdict string

const (
	ResumeAccepted ResumeVerdict = "accepted"
	ResumeStale    ResumeVerdict = "stale"
	ResumeRejected ResumeVerdict = "rejected"
)

// PauseVerdict is the pause convergence verdict.
type PauseVerdict string

const (
	PauseAccepted PauseVerdict = "accepted"
	PausePaused   PauseVerdict = "paused"
	PauseRejected PauseVerdict = "rejected"
)

// CancelVerdict is the cancellation verdict.
type CancelVerdict string

const (
	CancelAccepted CancelVerdict = "accepted"
	CancelTerminal CancelVerdict = "already_terminal"
	CancelRejected CancelVerdict = "rejected"
)

// AckVerdict is the terminal adoption verdict.
type AckVerdict string

const (
	AckAccepted AckVerdict = "accepted"
	AckDeduped  AckVerdict = "deduped"
	AckRejected AckVerdict = "rejected"
)

// ReleaseVerdict is the ClosedClaims confirmation verdict.
type ReleaseVerdict string

const (
	ReleaseCleared      ReleaseVerdict = "cleared"
	ReleasePaused       ReleaseVerdict = "paused"
	ReleaseRequeued     ReleaseVerdict = "requeued"
	ReleaseWaitingHuman ReleaseVerdict = "waiting_human"
	ReleaseUnknown      ReleaseVerdict = "unknown"
	ReleaseRejected     ReleaseVerdict = "rejected"
)

// SweepVerdict is the reminder flush verdict.
type SweepVerdict string

const (
	SweepApplied SweepVerdict = "applied"
	SweepIdle    SweepVerdict = "idle"
)

// DepsSatisfiedVerdict reports whether a dependency release was applied.
type DepsSatisfiedVerdict string

const (
	DepsSatisfiedReleased    DepsSatisfiedVerdict = "released"
	DepsSatisfiedAlreadyPast DepsSatisfiedVerdict = "already_past"
	DepsSatisfiedRejected    DepsSatisfiedVerdict = "rejected"
)

// DepsFailedVerdict reports how an upstream failure was handled.
type DepsFailedVerdict string

const (
	DepsFailedCanceled  DepsFailedVerdict = "canceled"
	DepsFailedFailed    DepsFailedVerdict = "failed"
	DepsFailedDuplicate DepsFailedVerdict = "duplicate"
	DepsFailedRejected  DepsFailedVerdict = "rejected"
)
