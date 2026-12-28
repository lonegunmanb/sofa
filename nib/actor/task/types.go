// Package task holds the shared DTOs and boundary hooks of the model-driven
// nib.TaskActor. It is pure Go: the state machine lives in nib/actor/gen/task
// and the deterministic decision core lives in nib/actor/task/domain.
package task

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/lonegunmanb/sofa/nib/model"
)

const (
	// ActorType is the Dapr actor type name served by the generated TaskActor.
	ActorType = "TaskActor"

	// MaxSubmitLifetime bounds a caller-issued SubmitDeadline from IssuedAt.
	MaxSubmitLifetime = 15 * time.Minute
	// MaxClockSkew is the tolerated caller/actor clock difference.
	MaxClockSkew = 30 * time.Second
	// TombstoneTTL retains a pre-submit Cancel/Pause interception record.
	TombstoneTTL = time.Hour
	// UnackedTerminalRetention bounds an unacknowledged TerminalReceipt. It is
	// deliberately independent of SubmitDeadline: a finished task may never be
	// forgotten just because the submission RPC aged out.
	UnackedTerminalRetention = 7 * 24 * time.Hour
	// AckedTerminalRetention retains the short duplicate-ack tail.
	AckedTerminalRetention = time.Hour

	// MaxPendingOutboxEvents caps the durable outbox.
	MaxPendingOutboxEvents = 1024
	// RetryReminderName is the durable reminder driving retry/flush turns.
	RetryReminderName = "task-pending-retry"
	// RetryPeriod is the reminder cadence while a durable obligation remains.
	RetryPeriod = 5 * time.Second

	// TerminalPinHolderPrefix scopes the nib-owned artifact pin to one task.
	TerminalPinHolderPrefix = "nib.terminal:"
)

// ErrOutboxBackpressure refuses a transition that would exceed the durable
// outbox bound. It is a domain error, so the generated turn fails before any
// state is committed.
var ErrOutboxBackpressure = errors.New("task: pending outbox exceeded MaxPendingOutboxEvents")

// ErrNoReminderScheduler refuses to commit a durable obligation that has no
// retry wake. A nil scheduler in production would strand the obligation after
// the first crash, so it fails closed exactly like a failed registration.
var ErrNoReminderScheduler = errors.New("task: reminder scheduler is required for durable obligations")

// SubmitTaskReq asks the actor to create or idempotently re-confirm a task.
type SubmitTaskReq struct {
	Spec           model.TaskSpec `json:"spec"`
	IssuedAt       time.Time      `json:"issued_at"`
	SubmitDeadline time.Time      `json:"submit_deadline"`
}

// SubmitTaskResp reports the submission verdict.
type SubmitTaskResp struct {
	Accepted   bool             `json:"accepted"`
	TaskID     string           `json:"task_id"`
	Generation uint64           `json:"generation"`
	Status     model.TaskStatus `json:"status"`
	Reason     string           `json:"reason,omitempty"`
}

// CheckpointReq commits one two-phase checkpoint of the active attempt.
type CheckpointReq struct {
	TaskID        string    `json:"task_id"`
	Generation    uint64    `json:"generation"`
	Attempt       uint64    `json:"attempt"`
	LeaseID       string    `json:"lease_id"`
	CheckpointSeq uint64    `json:"checkpoint_seq"`
	OutcomeDigest string    `json:"outcome_digest,omitempty"`
	BlobKey       string    `json:"blob_key,omitempty"`
	SavedAt       time.Time `json:"saved_at"`
}

// CheckpointResp reports the checkpoint fence verdict.
type CheckpointResp struct {
	Accepted bool   `json:"accepted"`
	Reason   string `json:"reason,omitempty"`
}

// CheckpointRef is one durable, exact reference to an accepted checkpoint blob.
// The task actor appends it atomically with the fenced checkpoint update so the
// control plane can reconstruct retained history without depending on blob
// listing permissions.
type CheckpointRef struct {
	Seq           uint64    `json:"seq"`
	Generation    uint64    `json:"generation,omitempty"`
	Attempt       uint64    `json:"attempt,omitempty"`
	BlobKey       string    `json:"blob_key,omitempty"`
	OutcomeDigest string    `json:"outcome_digest,omitempty"`
	SavedAt       time.Time `json:"saved_at,omitzero"`
}

// StartExecutionReq reports that the active attempt has begun executing. The
// transition is fenced by the lease identity recorded by BindLease.
type StartExecutionReq struct {
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation"`
	Attempt    uint64 `json:"attempt"`
	LeaseID    string `json:"lease_id"`
}

// StartExecutionResp reports whether the execution-start fence was accepted.
type StartExecutionResp struct {
	Accepted bool             `json:"accepted"`
	Status   model.TaskStatus `json:"status,omitempty"`
	Reason   string           `json:"reason,omitempty"`
}

// BindLeaseReq binds a ProcessRegistryActor lease to the task's next attempt
// before the worker is told to start. The actor is the single authority for
// the attempt number carried by the (Generation, Attempt, LeaseID,
// CheckpointSeq) fence.
type BindLeaseReq struct {
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation"`
	Attempt    uint64 `json:"attempt"`
	LeaseID    string `json:"lease_id"`
	LeaseKey   string `json:"lease_key"`
	ProcessID  string `json:"process_id,omitempty"`
	AppID      string `json:"app_id,omitempty"`
}

// BindLeaseResp reports the lease binding verdict. Attempt is the authoritative
// attempt number the worker must use on every checkpoint and settlement.
type BindLeaseResp struct {
	Accepted bool   `json:"accepted"`
	Attempt  uint64 `json:"attempt"`
	Reason   string `json:"reason,omitempty"`
}

// WorkerDeadReq is delivered by ProcessRegistryActor when the worker holding
// a lease transitions to DEAD. A matching LAUNCHING or replayable notice
// requeues the task, while a matching RUNNING non-replayable notice fails it
// with WORKER_LOST; stale or unrelated notices are accepted and ignored.
type WorkerDeadReq struct {
	LeaseID   string `json:"lease_id"`
	LeaseKey  string `json:"lease_key"`
	ProcessID string `json:"process_id,omitempty"`
	AppID     string `json:"app_id,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// WorkerDeadResp reports the outcome of a dead-worker notice.
type WorkerDeadResp struct {
	Accepted          bool   `json:"accepted"`
	Requeued          bool   `json:"requeued"`
	Failed            bool   `json:"failed,omitempty"`
	TerminationReason string `json:"termination_reason,omitempty"`
	Reason            string `json:"reason,omitempty"`
}

// ReportReadinessReq reports readiness for the active task attempt.
type ReportReadinessReq struct {
	TaskID      string            `json:"task_id"`
	Generation  uint64            `json:"generation"`
	Attempt     uint64            `json:"attempt"`
	LeaseID     string            `json:"lease_id"`
	Ready       bool              `json:"ready"`
	Message     string            `json:"message,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	ReportedAt  time.Time         `json:"reported_at,omitempty,omitzero"`
}

// ReportReadinessResp distinguishes accepted updates from readiness flips.
type ReportReadinessResp struct {
	Accepted bool   `json:"accepted"`
	Changed  bool   `json:"changed"`
	Ready    bool   `json:"ready"`
	Reason   string `json:"reason,omitempty"`
}

// ReadinessChangedPayload is the event journal payload for a readiness flip.
type ReadinessChangedPayload struct {
	TaskID            string            `json:"task_id"`
	Generation        uint64            `json:"generation"`
	Attempt           uint64            `json:"attempt"`
	Owner             model.OwnerRef    `json:"owner"`
	Ready             bool              `json:"ready"`
	ReadinessMessage  string            `json:"readiness_message,omitempty"`
	StatusAnnotations map[string]string `json:"status_annotations,omitempty"` //nolint:tmgocheck // optional diagnostics map omitted when empty by contract
	ChangedAt         time.Time         `json:"changed_at"`
}

// CompleteTaskReq settles one task attempt. Only the current
// (Generation, Attempt, LeaseID) quadruple may produce a terminal receipt.
type CompleteTaskReq struct {
	TaskID        string              `json:"task_id"`
	Generation    uint64              `json:"generation"`
	Attempt       uint64              `json:"attempt"`
	LeaseID       string              `json:"lease_id"`
	Status        model.TaskStatus    `json:"status"`
	OutcomeDigest string              `json:"outcome_digest,omitempty"`
	ErrorMessage  string              `json:"error_message,omitempty"`
	ArtifactRefs  []model.ArtifactRef `json:"artifact_refs,omitempty"`
	FinishedAt    time.Time           `json:"finished_at"`
	AckedAt       *time.Time          `json:"acked_at,omitempty"`
}

// CompleteTaskResp reports the terminal settlement verdict.
type CompleteTaskResp struct {
	Accepted bool   `json:"accepted"`
	Terminal bool   `json:"terminal"`
	Pinned   bool   `json:"pinned"`
	Reason   string `json:"reason,omitempty"`
}

// SubmitDecisionReq records one human answer without enqueueing the task.
type SubmitDecisionReq struct {
	TaskID     string          `json:"task_id"`
	Generation uint64          `json:"generation"`
	DecisionID string          `json:"decision_id"`
	Answer     json.RawMessage `json:"answer,omitempty"`
	AnsweredAt time.Time       `json:"answered_at"`
}

// SubmitDecisionResp reports the decision answer verdict.
type SubmitDecisionResp struct {
	Accepted bool   `json:"accepted"`
	Reason   string `json:"reason,omitempty"`
}

// RecordPendingClaimReq records the claim key a dispatcher queued in
// ProcessRegistryActor before any lease is granted. It lets Pause/Cancel queue a
// durable ReleaseSlot obligation for that pending claim.
type RecordPendingClaimReq struct {
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation"`
	LeaseKey   string `json:"lease_key"`
}

// RecordPendingClaimResp reports whether the pending claim key was recorded.
type RecordPendingClaimResp struct {
	Accepted bool   `json:"accepted"`
	Reason   string `json:"reason,omitempty"`
}

// WaitHumanReq parks an active task into WAITING_HUMAN bound to DecisionID.
// Repeating the same DecisionID is idempotent.
type WaitHumanReq struct {
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation"`
	DecisionID string `json:"decision_id"`
}

// WaitHumanResp reports the human-wait transition verdict.
type WaitHumanResp struct {
	Accepted  bool             `json:"accepted"`
	Duplicate bool             `json:"duplicate,omitempty"`
	Status    model.TaskStatus `json:"status,omitempty"`
	Reason    string           `json:"reason,omitempty"`
}

// ResumeTaskReq resumes a paused or decision-answered task. The two-key fence
// requires ControlVersion to increase strictly and, from DECISION_ANSWERED, the
// DecisionID to match exactly.
type ResumeTaskReq struct {
	TaskID              string      `json:"task_id"`
	Generation          uint64      `json:"generation"`
	ControlVersion      uint64      `json:"control_version"`
	DecisionID          string      `json:"decision_id,omitempty"`
	ResumedAt           time.Time   `json:"resumed_at"`
	Source              PauseSource `json:"source,omitempty"`
	EvacuationProcessID string      `json:"evacuation_process_id,omitempty"`
}

// ResumeTaskResp reports the resume fence verdict.
type ResumeTaskResp struct {
	Accepted bool             `json:"accepted"`
	Status   model.TaskStatus `json:"status"`
	Reason   string           `json:"reason,omitempty"`
}

// PauseTaskReq requests a cooperative pause of an active task.
// EstopGeneration is non-zero for a global E-Stop pause: the task records a
// durable fence that rejects late checkpoint/completion writes from the attempt
// that was active when the stop committed.
type PauseTaskReq struct {
	TaskID            string      `json:"task_id"`
	Generation        uint64      `json:"generation"`
	ControlVersion    uint64      `json:"control_version"`
	Reason            string      `json:"reason,omitempty"`
	EstopGeneration   uint64      `json:"estop_generation,omitempty"`
	Source            PauseSource `json:"source,omitempty"`
	ExpectedProcessID string      `json:"expected_process_id,omitempty"`
}

// PauseTaskResp reports the pause convergence verdict.
type PauseTaskResp struct {
	Accepted bool             `json:"accepted"`
	Status   model.TaskStatus `json:"status"`
	Reason   string           `json:"reason,omitempty"`
}

// WaitForHumanReq parks an actively executing attempt for a human decision.
// The transition is fenced by the exact active (Generation, Attempt, LeaseID)
// triple so a stale worker can never overwrite a newer attempt.
type WaitForHumanReq struct {
	TaskID     string    `json:"task_id"`
	Generation uint64    `json:"generation"`
	Attempt    uint64    `json:"attempt"`
	LeaseID    string    `json:"lease_id"`
	Reason     string    `json:"reason,omitempty"`
	ParkedAt   time.Time `json:"parked_at"`
}

// WaitForHumanResp reports the human-wait handoff verdict.
type WaitForHumanResp struct {
	Accepted bool             `json:"accepted"`
	Status   model.TaskStatus `json:"status"`
	Reason   string           `json:"reason,omitempty"`
}

// CancelTaskReq cancels an active task, or intercepts a not-yet-submitted one.
type CancelTaskReq struct {
	TaskID         string `json:"task_id"`
	Generation     uint64 `json:"generation"`
	ControlVersion uint64 `json:"control_version"`
	Reason         string `json:"reason,omitempty"`
}

// CancelTaskResp reports the cancellation verdict. Canceled* fields carry the
// authoritative assignment observed by the cancel transition so the server can
// abort the exact worker that held the lease even when its external snapshot
// predates lease binding.
type CancelTaskResp struct {
	Accepted           bool             `json:"accepted"`
	Status             model.TaskStatus `json:"status"`
	Reason             string           `json:"reason,omitempty"`
	CanceledLeaseID    string           `json:"canceled_lease_id,omitempty"`
	CanceledGeneration uint64           `json:"canceled_generation,omitempty"`
	CanceledAttempt    uint64           `json:"canceled_attempt,omitempty"`
	CanceledProcessID  string           `json:"canceled_process_id,omitempty"`
	CanceledAppID      string           `json:"canceled_app_id,omitempty"`
}

// AckTaskTerminalReq acknowledges one adopted terminal receipt.
type AckTaskTerminalReq struct {
	TaskID     string    `json:"task_id"`
	Generation uint64    `json:"generation"`
	AckedAt    time.Time `json:"acked_at"`
}

// AckTaskTerminalResp reports whether the pin was released and receipt adopted.
type AckTaskTerminalResp struct {
	Accepted bool   `json:"accepted"`
	Deduped  bool   `json:"deduped"`
	Reason   string `json:"reason,omitempty"`
}

// ConfirmReleaseReq confirms that ProcessRegistryActor closed the claim key.
type ConfirmReleaseReq struct {
	TaskID      string    `json:"task_id"`
	Generation  uint64    `json:"generation"`
	LeaseID     string    `json:"lease_id"`
	LeaseKey    string    `json:"lease_key"`
	Closed      bool      `json:"closed"`
	ConfirmedAt time.Time `json:"confirmed_at"`
}

// ConfirmReleaseResp reports the release obligation outcome.
type ConfirmReleaseResp struct {
	Released bool             `json:"released"`
	Status   model.TaskStatus `json:"status"`
	Reason   string           `json:"reason,omitempty"`
}

// RetryQueuesReq drives the durable reminder flush turn.
type RetryQueuesReq struct{}

// RetryQueuesResp reports the retry sweep result.
type RetryQueuesResp struct {
	Swept bool `json:"swept"`
}

// GetTaskReq queries one task.
type GetTaskReq struct {
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation"`
}

// GetTaskResp reports the durable task snapshot.
type GetTaskResp struct {
	IssuedAt            time.Time         `json:"issued_at,omitempty,omitzero"`
	UpdatedAt           time.Time         `json:"updated_at,omitempty,omitzero"`
	Found               bool              `json:"found"`
	Spec                model.TaskSpec    `json:"spec,omitempty"`
	Status              model.TaskStatus  `json:"status,omitempty"`
	Generation          uint64            `json:"generation,omitempty"`
	Attempt             uint64            `json:"attempt,omitempty"`
	LeaseID             string            `json:"lease_id,omitempty"`
	LeaseKey            string            `json:"lease_key,omitempty"`
	PendingClaimKey     string            `json:"pending_claim_key,omitempty"`
	ProcessID           string            `json:"process_id,omitempty"`
	AppID               string            `json:"app_id,omitempty"`
	ManualPaused        bool              `json:"manual_paused,omitempty"`
	EstopGeneration     uint64            `json:"estop_generation,omitempty"`
	PauseSource         PauseSource       `json:"pause_source,omitempty"`
	EvacuationProcessID string            `json:"evacuation_process_id,omitempty"`
	CheckpointSeq       uint64            `json:"checkpoint_seq,omitempty"`
	CheckpointDigest    string            `json:"checkpoint_digest,omitempty"`
	CheckpointBlobKey   string            `json:"checkpoint_blob_key,omitempty"`
	CheckpointHistory   []CheckpointRef   `json:"checkpoint_history,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	ControlVersion      uint64            `json:"control_version,omitempty"`
	PendingDecisionID   string            `json:"pending_decision_id,omitempty"`
	DecisionAnswer      json.RawMessage   `json:"decision_answer,omitempty"`
	LastAttemptReason   string            `json:"last_attempt_reason,omitempty"`
	Ready               bool              `json:"ready,omitempty"`
	ReadinessMessage    string            `json:"readiness_message,omitempty"`
	StatusAnnotations   map[string]string `json:"status_annotations,omitempty"` //nolint:tmgocheck // optional diagnostics map omitted when empty by contract
	Terminal            *TerminalReceipt  `json:"terminal,omitempty"`
	Reason              string            `json:"reason,omitempty"`
}

// TerminalReceipt is the hundred-byte terminal adoption record. It survives
// SubmitDeadline expiry and is deleted only after the ACK tail or the 7-day
// unacked retention bound.
type TerminalReceipt struct {
	TaskID            string              `json:"task_id"`
	Generation        uint64              `json:"generation"`
	Status            model.TaskStatus    `json:"status"`
	TerminationReason string              `json:"termination_reason,omitempty"`
	OutcomeDigest     string              `json:"outcome_digest,omitempty"`
	ErrorMessage      string              `json:"error_message,omitempty"`
	ArtifactRefs      []model.ArtifactRef `json:"artifact_refs,omitempty"`
	FinishedAt        time.Time           `json:"finished_at"`
	AckedAt           *time.Time          `json:"acked_at,omitempty"`
}

// AckedTerminal is the short dedupe tail written after AckTaskTerminal.
type AckedTerminal struct {
	TaskID     string    `json:"task_id"`
	Generation uint64    `json:"generation"`
	AckedAt    time.Time `json:"acked_at"`
}

// Tombstone intercepts a Cancel or Pause that arrived before Submit.
type Tombstone struct {
	TaskID     string    `json:"task_id"`
	Generation uint64    `json:"generation"`
	Action     string    `json:"action"`
	Reason     string    `json:"reason,omitempty"`
	IssuedAt   time.Time `json:"issued_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// PendingRelease is one durable claim-release obligation. It is cleared only
// after ProcessRegistryActor confirms the claim key reached ClosedClaims.
type PendingRelease struct {
	LeaseID     string    `json:"lease_id"`
	LeaseKey    string    `json:"lease_key"`
	RequestedAt time.Time `json:"requested_at"`
}

// ReleaseClaimReq names one durable release obligation handed back to the
// ProcessRegistryActor.
type ReleaseClaimReq struct {
	LeaseID  string `json:"lease_id,omitempty"`
	LeaseKey string `json:"lease_key,omitempty"`
}

// ReleaseClaimResp reports whether ProcessRegistryActor durably wrote the
// ClosedClaims tombstone for the request's canonical claim key. TaskActor keeps
// a PendingRelease unless Closed is true, so an ambiguous or transient reply
// can never drop the obligation.
type ReleaseClaimResp struct {
	Closed bool `json:"closed"`
}

// ClaimReleaser is the consumer-side boundary TaskActor uses to deliver a
// PendingRelease to ProcessRegistryActor. Implementations must set Closed only
// after the registry committed the ClosedClaims tombstone; a transport error or
// an unconfirmed reply must return an error or Closed=false so the durable
// retry reminder attempts the release again.
type ClaimReleaser interface {
	ReleaseClaim(ctx context.Context, req ReleaseClaimReq) (ReleaseClaimResp, error)
}

// PendingEvent is one business outbox event. EventID is never merged; only
// wake notifications may coalesce.
type PendingEvent struct {
	EventID         string          `json:"event_id"`
	Boundary        string          `json:"boundary"`
	TargetActorType string          `json:"target_actor_type"`
	TargetActorID   string          `json:"target_actor_id"`
	TargetMethod    string          `json:"target_method"`
	Payload         json.RawMessage `json:"payload,omitempty"`
	CreatedAt       time.Time       `json:"created_at"`
}

// ArtifactPin is the nib-owned terminal artifact lock.
type ArtifactPin struct {
	Holder     string              `json:"holder"`
	TaskID     string              `json:"task_id"`
	Generation uint64              `json:"generation"`
	Refs       []model.ArtifactRef `json:"refs,omitempty"`
	PinnedAt   time.Time           `json:"pinned_at"`
}

// ArtifactPinner is the optional external blob-pin boundary. The durable
// ArtifactPin record is always committed with the terminal state; the hook, when
// present, mirrors it into the blob store after commit.
type ArtifactPinner interface {
	PinArtifacts(ctx context.Context, pin ArtifactPin) error
	UnpinArtifacts(ctx context.Context, holder string) error
}

// TerminalPinHolder returns the deterministic holder of a task's terminal pin.
func TerminalPinHolder(taskID string) string { return TerminalPinHolderPrefix + taskID }

// PauseSource identifies why a task was paused.
type PauseSource string

const (
	PauseSourceManual     PauseSource = "manual"
	PauseSourceEvacuation PauseSource = "evacuation"
	PauseSourceEstop      PauseSource = "estop"
)

// DependenciesSatisfiedReq releases a task after all upstream conditions hold.
type DependenciesSatisfiedReq struct {
	TaskID      string    `json:"task_id"`
	Generation  uint64    `json:"generation"`
	SatisfiedAt time.Time `json:"satisfied_at,omitzero"`
}

// DependenciesSatisfiedResp reports the release or its replay.
type DependenciesSatisfiedResp struct {
	Accepted        bool             `json:"accepted"`
	AlreadyReleased bool             `json:"already_released,omitempty"`
	Status          model.TaskStatus `json:"status,omitempty"`
	Reason          string           `json:"reason,omitempty"`
}

// DependencyFailedReq settles a task whose upstream condition cannot be met.
type DependencyFailedReq struct {
	TaskID     string                      `json:"task_id"`
	Generation uint64                      `json:"generation"`
	Policy     model.UpstreamFailurePolicy `json:"policy,omitempty"`
	Reason     string                      `json:"reason,omitempty"`
	FailedAt   time.Time                   `json:"failed_at,omitzero"`
}

// DependencyFailedResp reports the settlement or its replay.
type DependencyFailedResp struct {
	Accepted  bool             `json:"accepted"`
	Duplicate bool             `json:"duplicate,omitempty"`
	Status    model.TaskStatus `json:"status,omitempty"`
	Reason    string           `json:"reason,omitempty"`
}
