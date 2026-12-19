package merge

import (
	"context"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/mergeapi"
	"github.com/lonegunmanb/sofa/internal/git"
	gitx "github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/brand"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

const (
	// ActorType is the fixed Dapr Actor type name for target-branch serial merge queues.
	ActorType = "MergeActor"
	// MergeTaskExecutor is the opaque executor id carried by merge task submissions.
	MergeTaskExecutor = "sofa.merge.v1"
	// MergeTaskOwnerKind is the nib OwnerRef.Kind of a merge task.
	MergeTaskOwnerKind = "sofa.merge"
	// DefaultSlotRetryInterval is retained for host option compatibility.
	DefaultSlotRetryInterval = 1 * time.Second
	// DefaultSlotRetryReminderName is retained for host reminder compatibility.
	DefaultSlotRetryReminderName = "merge-slot-retry"
	// DefaultAckRetryReminderName is the persistent reminder driving RunActor notification retries.
	DefaultAckRetryReminderName = "merge-ack-retry"
	// MaxMergeCheckpointBytes caps one merge checkpoint blob read during adoption.
	MaxMergeCheckpointBytes = 8 << 20
)

var (
	// ErrInvalidTarget indicates an invalid repo_url, run_id, node address, or branch name.
	//
	// Deprecated: use mergeapi.ErrInvalidTarget instead.
	ErrInvalidTarget = mergeapi.ErrInvalidTarget
)

// EffectiveTargetBranch resolves the effective target branch for a merge node. Every merge node
// always integrates onto the Run-exclusive managed work branch; the former explicit
// `merge.target_branch` shared branch was removed in 056b.
//
// Deprecated: use mergeapi.EffectiveTargetBranch instead.
func EffectiveTargetBranch(runID, mergeNodeCanonicalAddr string) (string, error) {
	return mergeapi.EffectiveTargetBranch(sofaNamespaces(), runID, mergeNodeCanonicalAddr)
}

// MergeActorID computes the deterministic, URL-safe 64-char lowercase hex Dapr Actor ID for (repoURL, effectiveTargetBranch).
//
// Deprecated: use mergeapi.MergeActorID instead.
func MergeActorID(repoURL, effectiveTargetBranch string) (string, error) {
	return mergeapi.MergeActorID(repoURL, effectiveTargetBranch)
}

// sofaNamespaces is the managed-ref namespace this host publishes.
func sofaNamespaces() gitx.Namespaces { return gitx.NamespacesFor(brand.DefaultSofa()) }

// TicketStatus represents the lifecycle state of a queued merge candidate ticket.
//
// Deprecated: use mergeapi.TicketStatus instead.
type TicketStatus = mergeapi.TicketStatus

const (
	// Deprecated: use mergeapi.TicketStatusPending instead.
	TicketStatusPending = mergeapi.TicketStatusPending
	// Deprecated: use mergeapi.TicketStatusInFlight instead.
	TicketStatusInFlight = mergeapi.TicketStatusInFlight
	// Deprecated: use mergeapi.TicketStatusCompleted instead.
	TicketStatusCompleted = mergeapi.TicketStatusCompleted
	// Deprecated: use mergeapi.TicketStatusReworkRequired instead.
	TicketStatusReworkRequired = mergeapi.TicketStatusReworkRequired
	// Deprecated: use mergeapi.TicketStatusFailed instead.
	TicketStatusFailed = mergeapi.TicketStatusFailed
	// Deprecated: use mergeapi.TicketStatusCancelled instead.
	TicketStatusCancelled = mergeapi.TicketStatusCancelled
)

// CandidateTicket captures a single idempotent merge candidate request in the persistent FIFO queue.
//
// Deprecated: use mergeapi.CandidateTicket instead.
type CandidateTicket = mergeapi.CandidateTicket

// ConfigResolver resolves scoped minimal Env/Secret keys via ConfigActor.
type ConfigResolver interface {
	ResolveForNode(ctx context.Context, req *config.ResolveForNodeReq) (*config.ResolveForNodeResp, error)
}

// MergeTaskClient is the narrow nib/client boundary used by MergeActor for
// submit, query, cancel, and terminal acknowledgement of sofa.merge.v1 tasks.
// *nib/client.Client satisfies it directly.
type MergeTaskClient interface {
	SubmitTask(ctx context.Context, spec model.TaskSpec, opts nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error)
	GetTask(ctx context.Context, taskID string, generation uint64) (*task.GetTaskResp, error)
	CancelTask(ctx context.Context, req task.CancelTaskReq) (*task.CancelTaskResp, error)
	AckTaskTerminal(ctx context.Context, req task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error)
}

// ArtifactPinner is the optional external blob-pin boundary invoked before a
// merge terminal receipt is adopted and acknowledged.
type ArtifactPinner = task.ArtifactPinner

// RegisterManagedBranchReq notifies RunActor to record a managed branch in the Run Git ledger before remote push.
type RegisterManagedBranchReq struct {
	RunID    string         `json:"run_id"`
	NodeAddr string         `json:"node_addr"`
	Epoch    uint64         `json:"epoch"`
	RepoURL  string         `json:"repo_url"`
	Branch   string         `json:"branch"`
	BaseSHA  string         `json:"base_sha"`
	Kind     git.BranchKind `json:"kind"`
}

// MergeCandidateNotification informs RunActor of a merge candidate's outcome (success, rework_source, or error).
//
// Deprecated: use mergeapi.MergeCandidateNotification instead.
type MergeCandidateNotification = mergeapi.MergeCandidateNotification

// MergeAckResult is the RunActor's wire-level acknowledgement of a merge candidate notification.
type MergeAckResult struct {
	Accepted     bool   `json:"accepted"`
	Duplicate    bool   `json:"duplicate,omitempty"`
	IgnoredStale bool   `json:"ignored_stale,omitempty"`
	RunStatus    string `json:"run_status,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
}

// RunMergeNotifier abstracts RunActor ledger registration and merge outcome callbacks.
type RunMergeNotifier interface {
	RegisterManagedBranch(ctx context.Context, req RegisterManagedBranchReq) error
	OnMergeCandidateResult(ctx context.Context, notice MergeCandidateNotification) (*MergeAckResult, error)
}

// ClassifyMergeAck maps a RunActor response into the frozen outbox acknowledgement verdict.
func ClassifyMergeAck(resp *MergeAckResult, err error) protocol.AckVerdict {
	if err != nil || resp == nil {
		return protocol.AckRetryableError
	}
	if resp.Accepted {
		if resp.Duplicate {
			return protocol.AckDuplicateNoOp
		}
		return protocol.AckAccepted
	}
	if resp.IgnoredStale || resp.ErrorCode == "NOT_FOUND" || resp.RunStatus == "DELETED" {
		return protocol.AckStaleOrDeleted
	}
	return protocol.AckRetryableError
}

// ReminderScheduler registers and unregisters durable reminders on MergeActor.
type ReminderScheduler interface {
	RegisterSlotRetryReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error
	UnregisterSlotRetryReminder(ctx context.Context, actorType, actorID, reminderName string) error
}

// EnqueueCandidateReq submits a candidate branch for serial integration onto the target branch.
//
// Deprecated: use mergeapi.EnqueueCandidateReq instead.
type EnqueueCandidateReq = mergeapi.EnqueueCandidateReq

// EnqueueCandidateResp confirms queue acceptance and reports deduplication status.
//
// Deprecated: use mergeapi.EnqueueCandidateResp instead.
type EnqueueCandidateResp = mergeapi.EnqueueCandidateResp

// ReportCandidateResultResp acknowledges worker outcome reporting or flags stale/cancelled reports.
type ReportCandidateResultResp struct {
	Accepted        bool         `json:"accepted"`
	IgnoredStale    bool         `json:"ignored_stale,omitempty"`
	Status          TicketStatus `json:"status,omitempty"`
	LatestTargetSHA string       `json:"latest_target_sha,omitempty"`
}

// CancelByRunReq cancels pending/in-flight merge tickets matching RunID and optional MergeNodeAddr/SourceNodeAddr.
//
// Deprecated: use mergeapi.CancelByRunReq instead.
type CancelByRunReq = mergeapi.CancelByRunReq

// CancelByRunResp reports how many pending and in-flight tickets were cancelled.
//
// Deprecated: use mergeapi.CancelByRunResp instead.
type CancelByRunResp = mergeapi.CancelByRunResp

// TryDispatchReq is the (empty) request of the wake-driven dispatch turn.
type TryDispatchReq struct{}

// TryDispatchResp reports that the wake-driven dispatch turn ran.
type TryDispatchResp struct {
	Dispatched bool `json:"dispatched"`
}

// GetMergeStateReq queries the current persistent state of a MergeActor.
//
// Deprecated: use mergeapi.GetMergeStateReq instead.
type GetMergeStateReq = mergeapi.GetMergeStateReq

// GetMergeStateResp returns a defensive snapshot of the MergeActor queue and LatestTargetSHA.
//
// Deprecated: use mergeapi.GetMergeStateResp instead.
type GetMergeStateResp = mergeapi.GetMergeStateResp

// RecoverReq asks a MergeActor to reconcile a cold snapshot with its domain state.
//
// Deprecated: use mergeapi.RecoverReq instead.
type RecoverReq = mergeapi.RecoverReq

// RecoverResp reports the repairs a cold-snapshot reconciliation applied.
//
// Deprecated: use mergeapi.RecoverResp instead.
type RecoverResp = mergeapi.RecoverResp

// MergeCheckpoint mirrors the JSON document written by sofa.merge.v1 into the
// task checkpoint blob. It is decoded during terminal adoption.
type MergeCheckpoint struct {
	Kind               string           `json:"kind,omitempty"`
	TaskID             string           `json:"task_id,omitempty"`
	Generation         uint64           `json:"generation,omitempty"`
	Attempt            uint64           `json:"attempt,omitempty"`
	Status             model.TaskStatus `json:"status,omitempty"`
	MergeStatus        string           `json:"merge_status,omitempty"`
	TargetBranch       string           `json:"target_branch,omitempty"`
	LatestTargetSHA    string           `json:"latest_target_sha,omitempty"`
	MergedCommitSHA    string           `json:"merged_commit_sha,omitempty"`
	CandidateBranch    string           `json:"candidate_branch,omitempty"`
	CandidateCommitSHA string           `json:"candidate_commit_sha,omitempty"`
	ConflictFiles      []string         `json:"conflict_files,omitempty"`
	GatekeeperFailure  string           `json:"gatekeeper_failure,omitempty"`
	FailureReport      string           `json:"failure_report,omitempty"`
	Error              string           `json:"error,omitempty"`
}

// MergeTaskOwner builds the deterministic nib OwnerRef of one merge ticket.
func MergeTaskOwner(candidate CandidateTicket, ticketID string) model.OwnerRef {
	namespace := strings.TrimSpace(candidate.Namespace)
	if namespace == "" {
		namespace = "sofa"
	}
	return model.OwnerRef{
		Namespace:     namespace,
		Kind:          MergeTaskOwnerKind,
		ID:            strings.TrimSpace(candidate.RunID),
		SubID:         strings.TrimSpace(candidate.MergeNodeAddr),
		CorrelationID: strings.TrimSpace(ticketID),
	}
}

// MergeArtifactPinHolder returns the merge-owned durable pin holder for one ticket.
func MergeArtifactPinHolder(actorID, ticketID string) string {
	return "merge.terminal:" + strings.TrimSpace(actorID) + ":" + strings.TrimSpace(ticketID)
}
