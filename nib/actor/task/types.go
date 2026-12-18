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
	// MaxTaskLogEvents caps the retained task-event ledger count.
	MaxTaskLogEvents = 2048
	// MaxTaskLogEventBytes caps the total serialized bytes retained in the ledger.
	MaxTaskLogEventBytes = 2 << 20
	// MaxTaskLogEventLineBytes caps one serialized log record.
	MaxTaskLogEventLineBytes = 256 << 10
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

// MarkRunningReq transitions a claimed task from LAUNCHING to RUNNING when the
// worker begins executing the bound lease.
type MarkRunningReq struct {
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation"`
	Attempt    uint64 `json:"attempt"`
	LeaseID    string `json:"lease_id"`
}

// MarkRunningResp reports the execution-start fence verdict.
type MarkRunningResp struct {
	Accepted  bool             `json:"accepted"`
	Duplicate bool             `json:"duplicate,omitempty"`
	Status    model.TaskStatus `json:"status,omitempty"`
	Reason    string           `json:"reason,omitempty"`
}

// TaskLogUsage is the token-usage projection carried by one task log event. It
// mirrors the wire shape of the harness runtime usage DTO without coupling the
// actor-task package to harness runtime internals.
type TaskLogUsage struct {
	Model            string `json:"model,omitempty"`
	APICallID        string `json:"api_call_id,omitempty"`
	InputTokens      int64  `json:"input_tokens,omitempty"`
	OutputTokens     int64  `json:"output_tokens,omitempty"`
	ReasoningTokens  int64  `json:"reasoning_tokens,omitempty"`
	CacheReadTokens  int64  `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64  `json:"cache_write_tokens,omitempty"`
}

// TaskLogEvent is the exact structured log-record shape projected by the
// control-plane node log REST/WS surfaces.
type TaskLogEvent struct {
	Timestamp   time.Time     `json:"timestamp"`
	RunID       string        `json:"run_id"`
	NodeAddr    string        `json:"node_addr"`
	Epoch       uint64        `json:"epoch"`
	ProcessID   string        `json:"process_id"`
	EventID     string        `json:"event_id,omitempty"`
	Kind        string        `json:"kind"`
	ToolCallID  string        `json:"tool_call_id,omitempty"`
	ToolName    string        `json:"tool_name,omitempty"`
	Text        string        `json:"text,omitempty"`
	Error       string        `json:"error,omitempty"`
	Usage       *TaskLogUsage `json:"usage,omitempty"`
	SessionRole string        `json:"session_role,omitempty"`
	Round       int           `json:"round,omitempty"`
	SessionID   string        `json:"session_id,omitempty"`
	Model       string        `json:"model,omitempty"`
}

// ReportTaskEventReq appends one batch of executor log events to the active
// attempt's fenced task ledger.
type ReportTaskEventReq struct {
	TaskID     string         `json:"task_id"`
	Generation uint64         `json:"generation"`
	Attempt    uint64         `json:"attempt"`
	LeaseID    string         `json:"lease_id"`
	Events     []TaskLogEvent `json:"events"`
}

// ReportTaskEventResp reports the batch append outcome.
type ReportTaskEventResp struct {
	Accepted   bool           `json:"accepted"`
	Reported   int            `json:"reported,omitempty"`
	Duplicates int            `json:"duplicates,omitempty"`
	Dropped    int            `json:"dropped,omitempty"`
	Reason     string         `json:"reason,omitempty"`
	Appended   []TaskLogEvent `json:"-"`
}

// GetTaskEventsReq queries the task's bounded event ledger.
type GetTaskEventsReq struct {
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation,omitempty"`
	Epoch      uint64 `json:"epoch,omitempty"`
	TailLines  int    `json:"tail_lines,omitempty"`
}

// GetTaskEventsResp reports the bounded retained event window.
type GetTaskEventsResp struct {
	Found      bool             `json:"found"`
	TaskID     string           `json:"task_id,omitempty"`
	Generation uint64           `json:"generation,omitempty"`
	Status     model.TaskStatus `json:"status,omitempty"`
	Events     []TaskLogEvent   `json:"events"`
	Total      int              `json:"total"`
	Truncated  bool             `json:"truncated,omitempty"`
}

// TaskEventNotification is emitted after a task-status or task-log commit so
// the nib server can fan live frames out to remote subscribers.
type TaskEventNotification struct {
	Type       string           `json:"type"`
	TaskID     string           `json:"task_id"`
	Generation uint64           `json:"generation,omitempty"`
	Status     model.TaskStatus `json:"status,omitempty"`
	RunID      string           `json:"run_id,omitempty"`
	NodeAddr   string           `json:"node_addr,omitempty"`
	Epoch      uint64           `json:"epoch,omitempty"`
	Event      *TaskLogEvent    `json:"event,omitempty"`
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
// a lease transitions to DEAD. Matching the active lease requeues the task;
// stale or unrelated notices are accepted and ignored.
type WorkerDeadReq struct {
	LeaseID   string `json:"lease_id"`
	LeaseKey  string `json:"lease_key"`
	ProcessID string `json:"process_id,omitempty"`
	AppID     string `json:"app_id,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// WorkerDeadResp reports whether the dead-worker notice requeued the task.
type WorkerDeadResp struct {
	Accepted bool   `json:"accepted"`
	Requeued bool   `json:"requeued"`
	Reason   string `json:"reason,omitempty"`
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
	TaskID         string    `json:"task_id"`
	Generation     uint64    `json:"generation"`
	ControlVersion uint64    `json:"control_version"`
	DecisionID     string    `json:"decision_id,omitempty"`
	ResumedAt      time.Time `json:"resumed_at"`
}

// ResumeTaskResp reports the resume fence verdict.
type ResumeTaskResp struct {
	Accepted bool             `json:"accepted"`
	Status   model.TaskStatus `json:"status"`
	Reason   string           `json:"reason,omitempty"`
}

// PauseTaskReq requests a cooperative pause of an active task.
type PauseTaskReq struct {
	TaskID         string `json:"task_id"`
	Generation     uint64 `json:"generation"`
	ControlVersion uint64 `json:"control_version"`
	Reason         string `json:"reason,omitempty"`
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

// CancelTaskResp reports the cancellation verdict.
type CancelTaskResp struct {
	Accepted bool             `json:"accepted"`
	Status   model.TaskStatus `json:"status"`
	Reason   string           `json:"reason,omitempty"`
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
	Found             bool             `json:"found"`
	Spec              model.TaskSpec   `json:"spec,omitempty"`
	Status            model.TaskStatus `json:"status,omitempty"`
	Generation        uint64           `json:"generation,omitempty"`
	Attempt           uint64           `json:"attempt,omitempty"`
	LeaseID           string           `json:"lease_id,omitempty"`
	LeaseKey          string           `json:"lease_key,omitempty"`
	CheckpointSeq     uint64           `json:"checkpoint_seq,omitempty"`
	CheckpointDigest  string           `json:"checkpoint_digest,omitempty"`
	CheckpointBlobKey string           `json:"checkpoint_blob_key,omitempty"`
	ControlVersion    uint64           `json:"control_version,omitempty"`
	PendingDecisionID string           `json:"pending_decision_id,omitempty"`
	DecisionAnswer    json.RawMessage  `json:"decision_answer,omitempty"`
	Terminal          *TerminalReceipt `json:"terminal,omitempty"`
	Reason            string           `json:"reason,omitempty"`
}

// TerminalReceipt is the hundred-byte terminal adoption record. It survives
// SubmitDeadline expiry and is deleted only after the ACK tail or the 7-day
// unacked retention bound.
type TerminalReceipt struct {
	TaskID        string              `json:"task_id"`
	Generation    uint64              `json:"generation"`
	Status        model.TaskStatus    `json:"status"`
	OutcomeDigest string              `json:"outcome_digest,omitempty"`
	ErrorMessage  string              `json:"error_message,omitempty"`
	ArtifactRefs  []model.ArtifactRef `json:"artifact_refs,omitempty"`
	FinishedAt    time.Time           `json:"finished_at"`
	AckedAt       *time.Time          `json:"acked_at,omitempty"`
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
