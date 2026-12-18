// Package mergeapi owns the product-neutral wire contract of the serial merge queue.
//
// The MergeActor itself is a host actor; only the request/response shapes and the ticket
// lifecycle enum are substrate, so a control-plane run actor can speak to any merge queue
// without importing the host's actor implementation.
package mergeapi

import (
	"time"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	nibspec "github.com/lonegunmanb/sofa/internal/spec"
)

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
	Strategy        string                     `json:"strategy,omitempty"`
	Namespace       string                     `json:"namespace,omitempty"`
	RunOverrides    map[string]string          `json:"run_overrides,omitempty"`
	RequiredEnvKeys []string                   `json:"required_env_keys,omitempty"`
	TokenRef        *string                    `json:"token_ref,omitempty"`
	SSHKeyRef       *string                    `json:"ssh_key_ref,omitempty"`
	Auth            git.AuthConfig     `json:"auth,omitempty"`
	RequiredArch    string                     `json:"required_arch,omitempty"`
	Sandbox         sandboxspec.SandboxConfig  `json:"sandbox"`
	Gatekeepers     []nibspec.GatekeeperConfig `json:"gatekeepers,omitempty"`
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

// MergeCandidateNotification informs a run actor of a merge candidate's outcome.
type MergeCandidateNotification struct {
	RequestID       string                           `json:"request_id"`
	RunID           string                           `json:"run_id"`
	MergeNodeAddr   string                           `json:"merge_node_addr"`
	MergeEpoch      uint64                           `json:"merge_epoch"`
	SourceNodeAddr  string                           `json:"source_node_addr"`
	SourceEpoch     uint64                           `json:"source_epoch"`
	CandidateBranch string                           `json:"candidate_branch"`
	TargetBranch    string                           `json:"target_branch"`
	Result          runner.MergeCandidateResult `json:"result"`
	ErrorMessage    string                           `json:"error_message,omitempty"`
	OccurredAt      time.Time                        `json:"occurred_at"`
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
	CandidateCommitSHA string `json:"candidate_commit_sha,omitempty"`
	// Strategy selects the integration strategy (rebase, merge, squash); empty normalizes to rebase.
	Strategy        string                     `json:"strategy,omitempty"`
	Namespace       string                     `json:"namespace,omitempty"`
	RunOverrides    map[string]string          `json:"run_overrides,omitempty"`
	RequiredEnvKeys []string                   `json:"required_env_keys,omitempty"`
	TokenRef        *string                    `json:"token_ref,omitempty"`
	SSHKeyRef       *string                    `json:"ssh_key_ref,omitempty"`
	Auth            git.AuthConfig     `json:"auth,omitempty"`
	RequiredArch    string                     `json:"required_arch,omitempty"`
	Sandbox         sandboxspec.SandboxConfig  `json:"sandbox"`
	Gatekeepers     []nibspec.GatekeeperConfig `json:"gatekeepers,omitempty"`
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

// GetMergeStateReq queries the current persistent state of a merge queue actor.
type GetMergeStateReq struct{}

// GetMergeStateResp returns a defensive snapshot of the merge queue and LatestTargetSHA.
type GetMergeStateResp struct {
	RepoURL         string            `json:"repo_url,omitempty"`
	TargetBranch    string            `json:"target_branch,omitempty"`
	LatestTargetSHA string            `json:"latest_target_sha,omitempty"`
	InFlight        *CandidateTicket  `json:"in_flight,omitempty"`
	Queue           []CandidateTicket `json:"queue,omitempty"`
	History         []CandidateTicket `json:"history,omitempty"`
}

// RecoverReq asks a merge queue actor to reconcile a cold snapshot with its domain state.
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
