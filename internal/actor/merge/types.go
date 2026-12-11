package merge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/protocol"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
)

const (
	// ActorType is the fixed Dapr Actor type name for target-branch serial merge queues.
	ActorType = "MergeActor"
	// DefaultSlotRetryInterval is the default reminder retry period when worker slots are saturated.
	DefaultSlotRetryInterval = 1 * time.Second
	// DefaultSlotRetryReminderName is the persistent Dapr reminder name driving queued merge retries.
	DefaultSlotRetryReminderName = "merge-slot-retry"
	// DefaultAckRetryReminderName is the persistent Dapr reminder name driving merge result acknowledgement retries.
	DefaultAckRetryReminderName = "merge-ack-retry"
	// mergeReleaseClaimAttempts bounds the immediate retries of one registry claim release. A key
	// that still fails after this many attempts is retained and retried on the next dispatch.
	mergeReleaseClaimAttempts = 3
	// DefaultClaimReleaseRetryReminderName is the persistent Dapr reminder name that retries a
	// cancelled ticket's unconfirmed registry claim release. It is independent of the slot retry
	// reminder: a cancelled merge queue keeps no dispatch loop, yet the claim must still be released
	// long before the registry's pending-claim TTL expires (FR-019).
	DefaultClaimReleaseRetryReminderName = "merge-claim-release-retry"
	// mergeClaimReleaseRetryInterval is the retained-release sweep cadence, kept far shorter than
	// registry.DefaultPendingClaimTTL and far longer than the immediate retry loop.
	mergeClaimReleaseRetryInterval = 2 * time.Second
)

var (
	// ErrInvalidTarget indicates an invalid repo_url, run_id, node address, or branch name.
	ErrInvalidTarget = errors.New("merge: invalid merge target")
)

// EffectiveTargetBranch resolves the effective target branch for a merge node. Every merge node
// always integrates onto the Run-exclusive managed branch git.WorkBranchName(runID, addr); the
// former explicit `merge.target_branch` shared branch was removed in 056b.
func EffectiveTargetBranch(runID, mergeNodeCanonicalAddr string) (string, error) {
	if strings.TrimSpace(runID) == "" {
		return "", fmt.Errorf("%w: run_id is required", ErrInvalidTarget)
	}
	if strings.TrimSpace(mergeNodeCanonicalAddr) == "" {
		return "", fmt.Errorf("%w: merge_node_addr is required", ErrInvalidTarget)
	}
	return git.WorkBranchName(runID, mergeNodeCanonicalAddr), nil
}

// MergeActorID computes the deterministic, URL-safe 64-char lowercase hex Dapr Actor ID for (repoURL, effectiveTargetBranch).
func MergeActorID(repoURL, effectiveTargetBranch string) (string, error) {
	if strings.TrimSpace(repoURL) == "" {
		return "", fmt.Errorf("%w: repo_url is required", ErrInvalidTarget)
	}
	normRepo := git.NormalizeRepoURL(repoURL)
	if normRepo == "" {
		return "", fmt.Errorf("%w: repo_url normalized to empty", ErrInvalidTarget)
	}
	cleanBranch, err := git.NormalizeBranchName(effectiveTargetBranch)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidTarget, err)
	}
	sum := sha256.Sum256([]byte(normRepo + "\x00" + cleanBranch))
	return hex.EncodeToString(sum[:]), nil
}

// TicketStatus represents the lifecycle state of a queued merge candidate ticket.
type TicketStatus string

const (
	TicketStatusPending        TicketStatus = "PENDING"
	TicketStatusInFlight       TicketStatus = "IN_FLIGHT"
	TicketStatusCompleted      TicketStatus = "COMPLETED"
	TicketStatusReworkRequired TicketStatus = "REWORK_REQUIRED"
	TicketStatusFailed         TicketStatus = "FAILED"
	TicketStatusCancelled      TicketStatus = "CANCELLED"
)

// CandidateTicket captures a single idempotent merge candidate request in the persistent FIFO queue.
type CandidateTicket struct {
	RequestID      string `json:"request_id"`
	RunID          string `json:"run_id"`
	MergeNodeAddr  string `json:"merge_node_addr"`
	MergeEpoch     uint64 `json:"merge_epoch"`
	SourceNodeAddr string `json:"source_node_addr"`
	SourceEpoch    uint64 `json:"source_epoch"`
	RepoURL        string `json:"repo_url"`
	// BasedSource carries the resolved upstream ref (ResolvedUpstream.Ref); the legacy HCL attribute was removed in 045.
	BasedSource     string `json:"based_source,omitempty"`
	BaseSHA         string `json:"base_sha,omitempty"`
	TargetBranch    string `json:"target_branch"`
	CandidateBranch string `json:"candidate_branch"`
	// CandidateCommitSHA is the publication-confirmed / control-plane-approved commit of
	// CandidateBranch. Merge execution verifies the fetched ref against it before any
	// rebase/merge/squash.
	CandidateCommitSHA string `json:"candidate_commit_sha,omitempty"`
	// Strategy is the normalized integration strategy (rebase, merge, squash).
	Strategy        string                        `json:"strategy,omitempty"`
	Namespace       string                        `json:"namespace,omitempty"`
	RunOverrides    map[string]string             `json:"run_overrides,omitempty"`
	RequiredEnvKeys []string                      `json:"required_env_keys,omitempty"`
	TokenRef        *string                       `json:"token_ref,omitempty"`
	SSHKeyRef       *string                       `json:"ssh_key_ref,omitempty"`
	Auth            git.AuthConfig                `json:"auth,omitempty"`
	RequiredArch    string                        `json:"required_arch,omitempty"`
	Sandbox         sandboxspec.SandboxConfig     `json:"sandbox"`
	Gatekeepers     []workerspec.GatekeeperConfig `json:"gatekeepers,omitempty"`
	// Tolerations is the merge node's dynamically evaluated toleration set (slice 146); it is
	// persisted with the ticket so a queued candidate re-claims with the same placement intent.
	Tolerations     []string     `json:"tolerations,omitempty"`
	PlanBlobKey     string       `json:"plan_blob_key,omitempty"`
	PlanSHA256      string       `json:"plan_sha256,omitempty"`
	BundlePath      string       `json:"bundle_path,omitempty"`
	ImportsDir      string       `json:"imports_dir,omitempty"`
	Status          TicketStatus `json:"status"`
	Attempt         uint64       `json:"attempt,omitempty"`
	LeaseID         string       `json:"lease_id,omitempty"`
	LeaseKey        string       `json:"lease_key,omitempty"`
	WorkerProcessID string       `json:"worker_process_id,omitempty"`
	WorkerAppID     string       `json:"worker_app_id,omitempty"`
	// AllocatedDevices records the device IDs the registry scheduler granted for this ticket's
	// lease (slice 066), so the dispatch payload forwards exactly what was assigned.
	AllocatedDevices []string  `json:"allocated_devices,omitempty"`
	MergedCommitSHA  string    `json:"merged_commit_sha,omitempty"`
	LatestTargetSHA  string    `json:"latest_target_sha,omitempty"`
	ErrorMessage     string    `json:"error_message,omitempty"`
	EnqueuedAt       time.Time `json:"enqueued_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// ConfigResolver resolves scoped minimal Env/Secret keys via ConfigActor.
type ConfigResolver interface {
	ResolveForNode(ctx context.Context, req *config.ResolveForNodeReq) (*config.ResolveForNodeResp, error)
}

// SlotManager allocates, releases, and suspects worker slots via ProcessRegistryActor.
type SlotManager interface {
	ClaimSlot(ctx context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error)
	ReleaseSlot(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error)
	ReportSuspect(ctx context.Context, req *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error)
}

// MergeWorkerDispatcher dispatches and aborts merge candidate checks on WorkerDaemon instances.
type MergeWorkerDispatcher interface {
	RunMergeCandidate(ctx context.Context, appID string, req daemon.RunMergeCandidateRequest) (daemon.RunMergeCandidateResponse, error)
	AbortMergeCandidate(ctx context.Context, appID string, req daemon.AbortMergeRequest) (daemon.AbortMergeResponse, error)
}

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
type MergeCandidateNotification struct {
	RequestID       string                      `json:"request_id"`
	RunID           string                      `json:"run_id"`
	MergeNodeAddr   string                      `json:"merge_node_addr"`
	MergeEpoch      uint64                      `json:"merge_epoch"`
	SourceNodeAddr  string                      `json:"source_node_addr"`
	SourceEpoch     uint64                      `json:"source_epoch"`
	CandidateBranch string                      `json:"candidate_branch"`
	TargetBranch    string                      `json:"target_branch"`
	Result          runner.MergeCandidateResult `json:"result"`
	ErrorMessage    string                      `json:"error_message,omitempty"`
	OccurredAt      time.Time                   `json:"occurred_at"`
}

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

// ReminderScheduler registers and unregisters slot retry reminders on MergeActor.
type ReminderScheduler interface {
	RegisterSlotRetryReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error
	UnregisterSlotRetryReminder(ctx context.Context, actorType, actorID, reminderName string) error
}

// EnqueueCandidateReq submits a candidate branch for serial integration onto the target branch.
type EnqueueCandidateReq struct {
	RunID          string `json:"run_id"`
	MergeNodeAddr  string `json:"merge_node_addr"`
	MergeEpoch     uint64 `json:"merge_epoch,omitempty"`
	SourceNodeAddr string `json:"source_node_addr"`
	SourceEpoch    uint64 `json:"source_epoch"`
	RepoURL        string `json:"repo_url"`
	// BasedSource carries the resolved upstream ref (ResolvedUpstream.Ref); the legacy HCL attribute was removed in 045.
	BasedSource         string `json:"based_source,omitempty"`
	BaseSHA             string `json:"base_sha,omitempty"`
	BranchPreRegistered bool   `json:"branch_pre_registered,omitempty"`
	CandidateBranch     string `json:"candidate_branch"`
	// CandidateCommitSHA is the exact commit confirmed/approved for this candidate branch.
	// Merge must fetch the branch and reject a different tip.
	CandidateCommitSHA  string `json:"candidate_commit_sha,omitempty"`
	// Strategy selects the integration strategy (rebase, merge, squash); empty normalizes to rebase.
	Strategy        string                        `json:"strategy,omitempty"`
	Namespace       string                        `json:"namespace,omitempty"`
	RunOverrides    map[string]string             `json:"run_overrides,omitempty"`
	RequiredEnvKeys []string                      `json:"required_env_keys,omitempty"`
	TokenRef        *string                       `json:"token_ref,omitempty"`
	SSHKeyRef       *string                       `json:"ssh_key_ref,omitempty"`
	Auth            git.AuthConfig                `json:"auth,omitempty"`
	RequiredArch    string                        `json:"required_arch,omitempty"`
	Sandbox         sandboxspec.SandboxConfig     `json:"sandbox"`
	Gatekeepers     []workerspec.GatekeeperConfig `json:"gatekeepers,omitempty"`
	// Tolerations is the merge node's dynamically evaluated toleration set (slice 146).
	Tolerations []string `json:"tolerations,omitempty"`
	PlanBlobKey string   `json:"plan_blob_key,omitempty"`
	PlanSHA256  string   `json:"plan_sha256,omitempty"`
	BundlePath  string   `json:"bundle_path,omitempty"`
	ImportsDir  string   `json:"imports_dir,omitempty"`
}

// EnqueueCandidateResp confirms queue acceptance and reports deduplication status.
type EnqueueCandidateResp struct {
	Accepted     bool            `json:"accepted"`
	Deduplicated bool            `json:"deduplicated,omitempty"`
	Ticket       CandidateTicket `json:"ticket"`
}

// ReportCandidateResultResp acknowledges worker outcome reporting or flags stale/cancelled reports.
type ReportCandidateResultResp struct {
	Accepted        bool         `json:"accepted"`
	IgnoredStale    bool         `json:"ignored_stale,omitempty"`
	Status          TicketStatus `json:"status,omitempty"`
	LatestTargetSHA string       `json:"latest_target_sha,omitempty"`
}

// CancelByRunReq cancels pending/in-flight merge tickets matching RunID and optional MergeNodeAddr/SourceNodeAddr.
type CancelByRunReq struct {
	RunID          string `json:"run_id"`
	MergeNodeAddr  string `json:"merge_node_addr,omitempty"`
	SourceNodeAddr string `json:"source_node_addr,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// CancelByRunResp reports how many pending and in-flight tickets were cancelled.
type CancelByRunResp struct {
	CancelledPending  int    `json:"cancelled_pending"`
	CancelledInFlight bool   `json:"cancelled_in_flight"`
	AbortedWorker     bool   `json:"aborted_worker,omitempty"`
	InFlightRequestID string `json:"in_flight_request_id,omitempty"`
}

// OnWorkerDeadResp reports whether an active IN_FLIGHT merge ticket was reset and re-dispatched.
type OnWorkerDeadResp struct {
	Handled   bool   `json:"handled"`
	RequestID string `json:"request_id,omitempty"`
}

// TryDispatchReq is the (empty) request of the wake-driven dispatch turn.
type TryDispatchReq struct{}

// TryDispatchResp reports that the wake-driven dispatch turn ran.
type TryDispatchResp struct {
	Dispatched bool `json:"dispatched"`
}

// GetMergeStateReq queries the current persistent state of a MergeActor.
type GetMergeStateReq struct{}

// GetMergeStateResp returns a defensive snapshot of the MergeActor queue and LatestTargetSHA.
type GetMergeStateResp struct {
	RepoURL         string            `json:"repo_url,omitempty"`
	TargetBranch    string            `json:"target_branch,omitempty"`
	LatestTargetSHA string            `json:"latest_target_sha,omitempty"`
	InFlight        *CandidateTicket  `json:"in_flight,omitempty"`
	Queue           []CandidateTicket `json:"queue,omitempty"`
	History         []CandidateTicket `json:"history,omitempty"`
}

// RecoverReq asks a MergeActor to reconcile a cold snapshot with its domain state.
type RecoverReq struct {
	Reason string `json:"reason,omitempty"`
}

// RecoverResp reports the repairs a cold-snapshot reconciliation applied.
type RecoverResp struct {
	Repaired        bool `json:"repaired"`
	ReleasedClaims  int  `json:"released_claims,omitempty"`
	RequeuedTickets int  `json:"requeued_tickets,omitempty"`
	RestoredNotices int  `json:"restored_notices,omitempty"`
}

const mergeOutboxMessageIDPrefix = "merge-to-run:"

// mergeOutboxMessageID derives the deterministic sender-side identity of one durable
// pending acknowledgement. It is stable across re-publishes of the same row and always
// distinct per ticket, so an acknowledgement can only ever clear its own row.
func mergeOutboxMessageID(notice MergeCandidateNotification) string {
	id := strings.TrimSpace(notice.RequestID)
	if id == "" {
		id = fmt.Sprintf("%s|%s|%d|%s|%d",
			strings.TrimSpace(notice.RunID),
			strings.TrimSpace(notice.MergeNodeAddr),
			notice.MergeEpoch,
			strings.TrimSpace(notice.SourceNodeAddr),
			notice.SourceEpoch,
		)
	}
	return mergeOutboxMessageIDPrefix + id
}

// buildMergeOutboxEnvelope snapshots the delivered copy of one pending acknowledgement.
// The authoritative target tip is refreshed only when the notice belongs to the same
// merge epoch that produced it; a late notice from an older epoch keeps its own tip.
func buildMergeOutboxEnvelope(
	actorID string,
	notice MergeCandidateNotification,
	latestTargetSHA string,
	latestTargetEpoch uint64,
) (protocol.OutboxEnvelope, error) {
	if notice.Result.Status == runner.MergeStatusSucceeded &&
		strings.TrimSpace(latestTargetSHA) != "" &&
		notice.MergeEpoch == latestTargetEpoch {
		notice.Result.LatestTargetSHA = latestTargetSHA
	}
	return mergeDurableOutboxRow(actorID, notice)
}

// mergeDurableOutboxRow renders the persisted form of one pending acknowledgement. It never
// stamps the target tip: the durable row must stay byte-identical to what the producer wrote,
// and only the delivered copy is refreshed (issue #16).
func mergeDurableOutboxRow(actorID string, notice MergeCandidateNotification) (protocol.OutboxEnvelope, error) {
	raw, err := json.Marshal(notice)
	if err != nil {
		return protocol.OutboxEnvelope{}, err
	}
	return protocol.OutboxEnvelope{
		MessageID:       mergeOutboxMessageID(notice),
		Boundary:        protocol.BoundaryMergeToRun,
		SenderActorType: ActorType,
		SenderActorID:   actorID,
		TargetActorType: "RunActor",
		TargetActorID:   notice.RunID,
		TargetMethod:    "OnMergeCandidateResult",
		Payload:         raw,
		CreatedAt:       notice.OccurredAt,
	}, nil
}

// mergeDurableOutboxRows renders the whole durable outbox. The slice order is the delivery
// order, so the head of the returned slice is the row the relay publishes next.
func mergeDurableOutboxRows(actorID string, notices []MergeCandidateNotification) ([]protocol.OutboxEnvelope, error) {
	if len(notices) == 0 {
		return nil, nil
	}
	rows := make([]protocol.OutboxEnvelope, 0, len(notices))
	for _, notice := range notices {
		row, err := mergeDurableOutboxRow(actorID, notice)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// ErrCorruptMergeOutbox reports a durable acknowledgement row that cannot be rehydrated. It is
// fail-closed on purpose: silently dropping the row would let the next save rewrite the outbox
// without it, permanently deleting an acknowledgement nobody ever delivered.
var ErrCorruptMergeOutbox = errors.New("merge: corrupt durable outbox row")

// mergeNoticesFromOutbox rehydrates the in-memory acknowledgement queue from the persisted
// envelope outbox. Every row must be a decodable merge notification: an empty payload, a foreign
// boundary, or an undecodable payload is an error rather than a silent drop, so a corrupt row is
// surfaced to the caller and left untouched in the store. A nil/empty outbox is valid and yields
// no notices.
func mergeNoticesFromOutbox(rows []protocol.OutboxEnvelope) ([]MergeCandidateNotification, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	notices := make([]MergeCandidateNotification, 0, len(rows))
	for i, row := range rows {
		if row.Boundary != "" && row.Boundary != protocol.BoundaryMergeToRun {
			return nil, fmt.Errorf("%w: row %d (message id %q) has boundary %q, want %q",
				ErrCorruptMergeOutbox, i, row.MessageID, row.Boundary, protocol.BoundaryMergeToRun)
		}
		if len(row.Payload) == 0 {
			return nil, fmt.Errorf("%w: row %d (message id %q) has an empty payload",
				ErrCorruptMergeOutbox, i, row.MessageID)
		}
		var notice MergeCandidateNotification
		if err := json.Unmarshal(row.Payload, &notice); err != nil {
			return nil, fmt.Errorf("%w: row %d (message id %q): %v",
				ErrCorruptMergeOutbox, i, row.MessageID, err)
		}
		notices = append(notices, notice)
	}
	return notices, nil
}
