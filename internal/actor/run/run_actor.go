package run

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"io"
	"log/slog"
	"maps"
	"math"
	"math/big"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/google/uuid"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/lonegunmanb/golden"
	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/mergeapi"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git/substrate"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	coresession "github.com/lonegunmanb/sofa/internal/session"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	mcppkg "github.com/lonegunmanb/sofa/nib/mcp"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/lonegunmanb/sofa/nib/session"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/zclconf/go-cty/cty"
	"golang.org/x/sync/errgroup"
)

const runStateKey = "run_actor_v1"

// RunOptions configures RunActor dependencies and defaults.
type RunOptions struct {
	ClientProvider    func() daprclient.Client
	RelayPublisher    relay.Publisher
	BlobStore         blob.Store
	BundleCacheRoot   string
	NodeController    NodeController
	MergeController   MergeController
	OperatorIndex     OperatorIndex
	ConfigManager     ConfigManager
	EventPublisher    EventPublisher
	ReminderScheduler ReminderScheduler
	GitAdapter        git.GitAdapter
	// Hooks is the host seam of the orchestrator; nil means the behaviour-preserving NoopRunHooks.
	Hooks            RunHooks
	ProcessLister    ProcessLister
	ActionDispatcher WorkerActionDispatcher
	// DeleteBatchTimeout bounds one remote branch cleanup batch. Zero uses
	// DefaultDeleteBatchTimeout.
	DeleteBatchTimeout time.Duration
	// SlotManager is deprecated and ignored: after chains are zero-slot and never claim worker
	// slots. It remains only so pre-213d wiring compiles until its removal.
	SlotManager          AfterSlotManager
	WorkerCleaner        WorkerBundleCleaner
	WorkerCleanupTimeout time.Duration
	PubSubName           string
	EventsTopic          string
	ReconcileInterval    time.Duration
	ReconcileReminder    string
	// ReminderArmTimeout bounds one synchronous reconcile-reminder registration. Zero uses
	// protocol.DefaultFastActorRPCTimeout.
	ReminderArmTimeout time.Duration
	Clock              func() time.Time
	// TaskDispatcher, when set, moves the slow external side effects of a turn (branch SHA
	// resolution, `sofa/base` anchor publication, `after` step execution and trap polling) out of
	// the actor lock. A nil TaskDispatcher keeps every legacy synchronous path.
	TaskDispatcher TaskDispatcher
	// PublicationFactory, when set, routes worker branch publication through the generated
	// Publication state machine. A nil factory keeps the legacy immediate-release behaviour.
	PublicationFactory PublicationControllerFactory
	// NibClient, when set, routes every node task submission and lifecycle control call through the
	// standard nib/client task API instead of the legacy NodeController.
	NibClient NibTaskClient
	// DecisionClient, when set, routes taskless `trap "human"` decisions through the nib Decision
	// Center instead of the legacy NodeActor card path. A *nibclient.Client satisfies it directly.
	DecisionClient NibDecisionClient
	// NibBridge optionally overrides the bridge built from NibClient.
	NibBridge *NibTaskBridge
	// ArtifactPinner, when set, creates sofa-owned artifact pins before a terminal nib receipt is
	// acknowledged. Pin creation always precedes the upper state-store write and AckTaskTerminal.
	ArtifactPinner RunArtifactPinner
	// DivergeAdmissionCommitter overrides the source RunActor fence client used by StartRun when a
	// diverged child commits its admission. Nil resolves the source RunActor through ClientProvider.
	DivergeAdmissionCommitter func(context.Context, *DivergeAdmissionCommit) (*DivergeAdmissionResp, error)
	// DivergeAdmissionReleaser overrides the source RunActor fence client used by StartRun to
	// settle (release) the reservation once the child's durable admission decision is made or
	// abandoned. Nil resolves the source RunActor through ClientProvider.
	DivergeAdmissionReleaser func(context.Context, *DivergeAdmissionCommit) (*DivergeAdmissionResp, error)
	// DivergeAdmissionSettler overrides the child RunActor outcome client used by the source
	// RunActor to settle an expired committing diverge fence. Nil resolves the child RunActor
	// through ClientProvider; unavailable transport fails closed and keeps the fence active.
	DivergeAdmissionSettler func(context.Context, string, string) (*DivergeAdmissionSettleResp, error)
}

type sourceRecord struct {
	Address          string  `json:"address"`
	CanonicalAddress string  `json:"canonical_address"`
	Name             string  `json:"name"`
	URL              string  `json:"url"`
	Branch           string  `json:"branch"`
	CommitSHA        string  `json:"commit_sha"`
	TokenRef         *string `json:"token_ref,omitempty"`
	SSHKeyRef        *string `json:"ssh_key_ref,omitempty"`
}

// MergeCandidateTrack binds one merge candidate lifecycle to its source epoch.
type MergeCandidateTrack struct {
	SourceEpoch       uint64                   `json:"source_epoch"`
	TargetSourceEpoch uint64                   `json:"target_source_epoch,omitempty"`
	RequestID         string                   `json:"request_id,omitempty"`
	State             protocol.MergeTrackState `json:"state"`
	ReworkBaseSHA     string                   `json:"rework_base_sha,omitempty"`
	ReworkBasedSource string                   `json:"rework_based_source,omitempty"`
	ReworkReason      string                   `json:"rework_reason,omitempty"`
	// CandidateCommitSHA pins the submitted commit even if the source record changes.
	CandidateCommitSHA string `json:"candidate_commit_sha,omitempty"`
}

// fallbackAdvanceGuard protects the single source advancement authorized by one fallback event.
type fallbackAdvanceGuard struct {
	FallbackName    string                `json:"fallback_name"`
	TriggerNodeAddr string                `json:"trigger_node_addr"`
	SourceEpoch     uint64                `json:"source_epoch"`
	TargetNodeAddr  string                `json:"target_node_addr"`
	ExpectedEpoch   uint64                `json:"expected_epoch"`
	Reason          string                `json:"reason,omitempty"`
	ResetNodeAddrs  []string              `json:"reset_node_addrs,omitempty"`
	CancelMerges    []fallbackCancelMerge `json:"cancel_merges,omitempty"`
}

type fallbackCancelMerge struct {
	RepoURL      string                  `json:"repo_url"`
	TargetBranch string                  `json:"merge_branch,omitempty"`
	Request      mergeapi.CancelByRunReq `json:"request"`
}

type pendingRerunCancel struct {
	RepoURL      string                  `json:"repo_url"`
	TargetBranch string                  `json:"target_branch"`
	Request      mergeapi.CancelByRunReq `json:"request"`
}

type pendingRerunReset struct {
	NodeAddr          string           `json:"node_addr"`
	Request           ResetForRerunReq `json:"request"`
	NibTaskID         string           `json:"nib_task_id,omitempty"`
	NibGeneration     uint64           `json:"nib_generation,omitempty"`
	NibControlVersion uint64           `json:"nib_control_version,omitempty"`
}

// rerunResetTarget is one worker address reset by a rerun cascade plus the superseded nib
// task identity captured before the cascade advances that worker's generation and clears it.
type rerunResetTarget struct {
	Addr              string
	NibTaskID         string
	NibGeneration     uint64
	NibControlVersion uint64
}

type pendingRerunCascade struct {
	Sequence     uint64               `json:"sequence"`
	TargetAddr   string               `json:"target_addr"`
	CancelMerges []pendingRerunCancel `json:"cancel_merges,omitempty"`
	ResetNodes   []pendingRerunReset  `json:"reset_nodes,omitempty"`
}

// pendingSupersededNibCancel records a paused nib task identity superseded by a writable_paths
// refresh. The old task must be canceled after its checkpoint was captured so repeated grants do
// not accumulate nonterminal PAUSED records that nib retention cannot sweep.
type pendingSupersededNibCancel struct {
	NodeAddr          string `json:"node_addr"`
	NibTaskID         string `json:"nib_task_id"`
	NibGeneration     uint64 `json:"nib_generation,omitempty"`
	NibControlVersion uint64 `json:"nib_control_version,omitempty"`
}

// pendingRunProjection records the projection legs (OperatorActor index upsert and/or run event
// publish) that failed for one run status, so a later reconcile turn can retry them even while
// the run is parked and reminders no longer re-enter the planning loop.
type pendingRunProjection struct {
	Status  RunStatus `json:"status"`
	Upsert  bool      `json:"upsert,omitempty"`
	Publish bool      `json:"publish,omitempty"`
}

type nodeStateRecord struct {
	Address           string `json:"address"`
	CanonicalAddress  string `json:"canonical_address"`
	Kind              string `json:"kind"`
	ModulePath        string `json:"module_path,omitempty"`
	ParentDynamicAddr string `json:"parent_dynamic_addr,omitempty"`
	DynamicKey        string `json:"dynamic_key,omitempty"`
	// DependsOn is the canonical, sorted, deduplicated edge list this node consumes. It is
	// computed once at seed/expansion time from the plan dependencies and never mutated again.
	DependsOn    []string   `json:"depends_on,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Status       NodeStatus `json:"status"`
	CurrentEpoch uint64     `json:"current_epoch"`
	// Nib task tracking (slice 213b): deterministic TaskID, business Generation, last applied
	// ControlVersion, and the DecisionID required to resume a decision-answered task.
	TaskID         string `json:"task_id,omitempty"`
	Generation     uint64 `json:"generation,omitempty"`
	ControlVersion uint64 `json:"control_version,omitempty"`
	// IssuedAt is the original persisted nib submission issuance time. It is never extended on
	// retries and drives the 7d - 2*MaxClockSkew RESULT_UNKNOWN cutoff for missing tasks.
	IssuedAt time.Time `json:"issued_at,omitzero"`
	// ResultUnknown marks a missing nib task beyond the unacked terminal retention window.
	ResultUnknown bool `json:"result_unknown,omitempty"`
	// TerminalAckPending marks a terminal receipt whose adoption was persisted and whose
	// AckTaskTerminal has not yet been confirmed. A crash only retries the final ACK step.
	TerminalAckPending    bool      `json:"terminal_ack_pending,omitempty"`
	TerminalAdoptedGen    uint64    `json:"terminal_adopted_generation,omitempty"`
	TerminalFinishedAt    time.Time `json:"terminal_finished_at,omitzero"`
	TerminalOutcomeDigest string    `json:"terminal_outcome_digest,omitempty"`
	TerminalArtifactPin   string    `json:"terminal_artifact_pin,omitempty"`
	ReauthorizedAt        time.Time `json:"reauthorized_at,omitzero"`
	PendingDecisionID     string    `json:"pending_decision_id,omitempty"`
	// DecisionAnswered distinguishes a card answered in the Decision Center from the pending
	// card of the same ID. The ID is retained until an accepted nib ResumeTask consumes it.
	DecisionAnswered bool `json:"decision_answered,omitempty"`
	// SubmitUnconfirmed is true while a deterministic submit identity may still be in flight or
	// its outcome is ambiguous. Pause/cancel must keep fencing it until nib confirms or stops it.
	SubmitUnconfirmed bool `json:"submit_unconfirmed,omitempty"`
	// ResumeInFlight is true after a ResumeTask intent reserved ControlVersion and before its
	// reply is folded. A newer stop must fence that higher version instead of missing the node.
	ResumeInFlight bool `json:"resume_in_flight,omitempty"`
	// NibPaused is true while nib holds this generation in PAUSED. A dispatch of a rewound node
	// must ResumeTask the parked identity instead of issuing an idempotent SubmitTask.
	NibPaused bool `json:"nib_paused,omitempty"`
	// RerunEventFloor rejects late branch/event snapshots from an epoch superseded by an
	// asynchronously accepted rerun, including after the reset action has been checkpointed.
	RerunEventFloor uint64 `json:"rerun_event_floor,omitempty"`
	MergeEpoch      uint64 `json:"merge_epoch,omitempty"`
	// BasedSource carries the resolved upstream ref (ResolvedUpstream.Ref); the legacy HCL attribute was removed in 045.
	BasedSource string `json:"based_source,omitempty"`
	BaseSHA     string `json:"base_sha,omitempty"`
	RepoURL     string `json:"repo_url,omitempty"`
	WorkBranch  string `json:"work_branch,omitempty"`
	// CandidateBranch is the epoch-scoped ref a worker pushed. WorkBranch stays the shared
	// `sofa/work/<run>/<node>` downstream consumers clone once promotion publishes it.
	CandidateBranch string `json:"candidate_branch,omitempty"`
	// WorkPromotionPending is true after a nib worker/merge reports success but before the
	// attempt-scoped candidate has been resolved and promoted to the shared sofa/work ref.
	// The node stays non-SUCCEEDED until workPromotionPublished confirms the shared tip.
	WorkPromotionPending bool                         `json:"work_promotion_pending,omitempty"`
	CommitSHA            string                       `json:"commit_sha,omitempty"`
	Result               *string                      `json:"result,omitempty"`
	Artifacts            []artifact.PublishedArtifact `json:"artifacts,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// ExternalMergedBranch/ExternalMergedSHA record a CONFIRMED external merge (a `github_pr`
	// trap that reported the pull request merged upstream). They are tracked separately from a
	// generic after-step (branch, sha) update because only a confirmed merge makes the published
	// commit irreversible for any later rerun (Stage 5 §3.3).
	ExternalMergedBranch string               `json:"external_merged_branch,omitempty"`
	ExternalMergedSHA    string               `json:"external_merged_sha,omitempty"`
	DynamicExpanded      bool                 `json:"dynamic_expanded,omitempty"`
	DynamicKeys          []string             `json:"dynamic_keys,omitempty"`     //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	DynamicElements      map[string]WireValue `json:"dynamic_elements,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// ChildGenerationFloor records the next nib generation for children removed by a parent
	// rerun cascade so re-expansion never reuses a canceled deterministic task identity.
	ChildGenerationFloor map[string]uint64 `json:"child_generation_floor,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// InitialRepoURL/InitialRef/InitialBaseSHA pin the upstream triple of a serialized_worker
	// chain so slice 0 always restarts from the same base, even after a full cascade reset.
	InitialRepoURL           string                         `json:"initial_repo_url,omitempty"`
	InitialRef               string                         `json:"initial_ref,omitempty"`
	InitialBaseSHA           string                         `json:"initial_base_sha,omitempty"`
	Parallelism              *int                           `json:"parallelism,omitempty"`
	TargetBranch             string                         `json:"target_branch,omitempty"`
	LatestTargetSHA          string                         `json:"latest_target_sha,omitempty"`
	ExpectedSources          []string                       `json:"expected_sources,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	SourcesKnown             bool                           `json:"sources_known,omitempty"`
	MergeMaxReworks          int                            `json:"merge_max_reworks,omitempty"`
	MergeMaxReworksSet       bool                           `json:"merge_max_reworks_set,omitempty"`
	MergeMaxReworksExplicit  bool                           `json:"merge_max_reworks_explicit,omitempty"`
	EnqueuedSources          map[string]string              `json:"enqueued_sources,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	MergeCandidates          map[string]MergeCandidateTrack `json:"merge_candidates,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	ReworkCounts             map[string]int                 `json:"rework_counts,omitempty"`    //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	BoundInputs              map[string]WireValue           `json:"bound_inputs,omitempty"`     //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	ModuleOutputs            map[string]EvaluatedOutput     `json:"module_outputs,omitempty"`   //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	FallbackCounts           map[string]int                 `json:"fallback_counts,omitempty"`  //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	PendingFallbackReason    string                         `json:"pending_fallback_reason,omitempty"`
	PendingFallbackArtifacts []artifact.PublishedArtifact   `json:"pending_fallback_artifacts,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	FallbackAdvancing        *fallbackAdvanceGuard          `json:"fallback_advancing,omitempty"`
	LastAckedEventEpoch      uint64                         `json:"last_acked_event_epoch,omitempty"`
	LastAckedEventStatus     NodeStatus                     `json:"last_acked_event_status,omitempty"`
	// LastMergeGateFailures survives source epoch advances but is cleared by a merge rerun.
	LastMergeGateFailures map[string]mergeGateFailure `json:"last_merge_gate_failures,omitempty"` //nolint:tmgocheck // optional persistence field omitted when empty
	// LastAckedTrapCardID makes a redelivered trap answer idempotent: the same card id is
	// acknowledged as a duplicate instead of consuming a second rework budget round.
	LastAckedTrapCardID string            `json:"last_acked_trap_card_id,omitempty"`
	AfterSteps          []AfterStepRecord `json:"after_steps,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// AfterChainResolved latches the after chain evaluation of a host so an empty chain is
	// not re-evaluated on every reconcile.
	AfterChainResolved bool `json:"after_chain_resolved,omitempty"`
	// AfterChainArmed marks a host whose own work finished, so its chain may dispatch.
	AfterChainArmed bool   `json:"after_chain_armed,omitempty"`
	ErrorMessage    string `json:"error_message,omitempty"`
	// ReusedFrom records the parent Run node this record was seeded from by a diverged Run.
	ReusedFrom *ReusedNodeOrigin `json:"reused_from,omitempty"`
	// BaseAnchorRef/BaseAnchorSHA record the durable `sofa/base/<run>/<node>` anchor branch that
	// serves BaseSHA, and whether that anchor has already been published to the remote. Dispatch
	// clones from the anchor, not from the (rewritable) upstream ref, so a forced source rewrite can
	// never invalidate a pinned base.
	BaseAnchorRef       string `json:"base_anchor_ref,omitempty"`
	BaseAnchorSHA       string `json:"base_anchor_sha,omitempty"`
	BaseAnchorPublished bool   `json:"base_anchor_published,omitempty"`
	// BaseAnchorExpectedOldSHA is the remote tip the ledger authorised the pending publication to
	// replace. It is persisted next to BaseAnchorPublished=false because the reconcile pass saves
	// state before it calls Git: if the actor stops in that window, the reloaded record must still
	// be able to publish a divergent re-pin as a compare-and-swap instead of a plain push.
	BaseAnchorExpectedOldSHA string `json:"base_anchor_expected_old_sha,omitempty"`
	// BasePairPinned latches a seeded (BasedSource, BaseSHA) pair: reconcile must never re-derive
	// the ref from the plan while the pair is pinned, otherwise the ref and the SHA tear apart.
	BasePairPinned bool `json:"base_pair_pinned,omitempty"`
	// PendingGitOp is the single outstanding out-of-turn Git operation this node is suspended on.
	// It carries only ConfigActor key names, never a resolved credential, so the durable record can
	// never leak a token. A nil value means the node is not waiting on Git.
	PendingGitOp *PendingGitOpRecord `json:"pending_git_op,omitempty"`
	// TrapReworkCounts enforces `rework.max_reworks`. Keys are
	// "canonicalHost|trapAddress|reworkName" and the counters are deliberately NEVER cleared by
	// rerun/reset/cascade, otherwise an operator rerun would reset the rework budget.
	TrapReworkCounts map[string]int `json:"trap_rework_counts,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// PublicationPending is the durable outstanding publication of this node's work branch.
	PublicationPending *publicationPendingRecord `json:"publication_pending,omitempty"`
	// PublicationConfirmedSHA is the exact commit SHA the generated Publication state machine
	// confirmed. Merge and downstream gates require it to equal CommitSHA.
	PublicationConfirmedSHA string `json:"publication_confirmed_sha,omitempty"`
	// PublicationMergeReleased / PublicationDownstreamReleased are the two durable release
	// halves the generated actor emits after confirmation. Both are idempotent.
	PublicationMergeReleased      bool `json:"publication_merge_released,omitempty"`
	PublicationDownstreamReleased bool `json:"publication_downstream_released,omitempty"`
	// AfterChainCandidateRef/SHA record the distinct managed candidate ref pinned for an
	// after-chain final pair (for example a merged github_pr) that superseded the accepted
	// checkpoint. Pending is true until the Git dispatcher confirms the remote ref serves SHA;
	// Confirmed is true once that pin is verified. Unverified marks a final pair adopted from a
	// non-publishing step (for example a generic tool output), which must never become a merge
	// candidate or release the publication barrier.
	AfterChainCandidateRef       string `json:"after_chain_candidate_ref,omitempty"`
	AfterChainCandidateSHA       string `json:"after_chain_candidate_sha,omitempty"`
	AfterChainCandidatePending   bool   `json:"after_chain_candidate_pending,omitempty"`
	AfterChainCandidateConfirmed bool   `json:"after_chain_candidate_confirmed,omitempty"`
	AfterChainUnverified         bool   `json:"after_chain_unverified,omitempty"`
	// AfterChainUnverifiedBranch/SHA record a non-publishing after-step pair that was ignored
	// because the last confirmed pair stayed authoritative. They are diagnostic only and never
	// feed dispatch, publication, or merge selection.
	AfterChainUnverifiedBranch string `json:"after_chain_unverified_branch,omitempty"`
	AfterChainUnverifiedSHA    string `json:"after_chain_unverified_sha,omitempty"`
	// WorkerMaxQCRounds caches the configured QC round budget from the last dispatch so a
	// checkpoint-preserving resume can reset to the full configured budget.
	WorkerMaxQCRounds int `json:"worker_max_qc_rounds,omitempty"`
	// WorkerArtifacts persists the worker's declared artifact contract as of the last dispatch,
	// so force-succeed can validate and publish the accepted checkpoint's artifacts without
	// re-evaluating the plan.
	WorkerArtifacts []artifact.Artifact `json:"worker_artifacts,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// InitialWritablePaths snapshots the worker's static writable_paths allowlist at dispatch time
	// (nil means unrestricted). GrantedWritablePaths accumulates temporary grants approved for this
	// node epoch (Issue #167), and WritablePathsRefreshNeeded asks the running worker session to
	// refresh its writable scope. Conversation persists the Run-owned node board/timeline entries.
	InitialWritablePaths           []string                    `json:"initial_writable_paths,omitempty"` //nolint:tmgocheck // optional persistence field omitted when empty
	InitialWritablePathsRestricted bool                        `json:"initial_writable_paths_restricted,omitempty"`
	InitialWritablePathsResolved   bool                        `json:"initial_writable_paths_resolved,omitempty"`
	GrantedWritablePaths           []string                    `json:"granted_writable_paths,omitempty"` //nolint:tmgocheck // optional persistence field omitted when empty
	GrantedWritablePathsEpoch      uint64                      `json:"granted_writable_paths_epoch,omitempty"`
	WritablePathsRefreshNeeded     bool                        `json:"writable_paths_refresh_needed,omitempty"`
	BoardTimelineHighWater         uint64                      `json:"board_timeline_high_water,omitempty"`
	Conversation                   []session.ConversationEntry `json:"conversation,omitempty"` //nolint:tmgocheck // optional persistence field omitted when empty
	// Resume* fields carry the transient checkpoint + QC-reset context of a FAILED-node resume
	// bound to ResumeGeneration until that generation's nib dispatch accepts it.
	ResumeGeneration               uint64                      `json:"resume_generation,omitempty"`
	ResumeCheckpointSeq            uint64                      `json:"resume_checkpoint_seq,omitempty"`
	ResumeCheckpointDigest         string                      `json:"resume_checkpoint_digest,omitempty"`
	ResumeCheckpointBlobKey        string                      `json:"resume_checkpoint_blob_key,omitempty"`
	ResumeCheckpointGatekeeperTree string                      `json:"resume_checkpoint_gatekeeper_tree,omitempty"`
	ResumeResetQCRounds            bool                        `json:"resume_reset_qc_rounds,omitempty"`
	ResumeQCRoundBudget            int                         `json:"resume_qc_round_budget,omitempty"`
	ResumeGuidance                 string                      `json:"resume_guidance,omitempty"`
	ResumeGuidanceID               string                      `json:"resume_guidance_id,omitempty"`
	ResumeGuidanceSource           session.CallerSource        `json:"resume_guidance_source,omitempty"`
	ResumeConversation             []session.ConversationEntry `json:"resume_conversation,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	ResumeNextTimelineSeq          uint64                      `json:"resume_next_timeline_seq,omitempty"`
	ResumeConsumedQCRound          int                         `json:"resume_consumed_qc_round,omitempty"`
	// InheritedCheckpoint retains the last validated checkpoint across resumes until a newer
	// completed checkpoint supersedes it, and is cleared only by a deliberate full rerun.
	InheritedCheckpointSeq      uint64 `json:"inherited_checkpoint_seq,omitempty"`
	InheritedCheckpointActorSeq uint64 `json:"inherited_checkpoint_actor_seq,omitempty"`
	InheritedCheckpointDigest   string `json:"inherited_checkpoint_digest,omitempty"`
	InheritedCheckpointBlobKey  string `json:"inherited_checkpoint_blob_key,omitempty"`
	// LineageCheckpoints persists the nib task's checkpoint references on the run before the
	// terminal receipt is ACKed and later expires, so force-succeed and its projections reuse
	// the same lineage-scoped references instead of requiring a live nib task snapshot.
	LineageCheckpoints []task.CheckpointRef `json:"lineage_checkpoints,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// LastResume* is the durable accepted resume projection used for idempotent retries and the
	// control-plane board reconciliation.
	LastResumeGeneration      uint64               `json:"last_resume_generation,omitempty"`
	LastResumeQCRoundBudget   int                  `json:"last_resume_qc_round_budget,omitempty"`
	LastResumeCheckpointRef   string               `json:"last_resume_checkpoint_ref,omitempty"`
	LastResumeGuidanceID      string               `json:"last_resume_guidance_id,omitempty"`
	LastResumeGuidanceSource  session.CallerSource `json:"last_resume_guidance_source,omitempty"`
	LastResumeGuidanceMessage string               `json:"last_resume_guidance_message,omitempty"`
	// ForceAccept* record an operator override that force-accepted a FAILED node's latest
	// checkpoint commit as SUCCEEDED.
	ForceAccepted                 bool                 `json:"force_accepted,omitempty"`
	ForceAcceptReason             string               `json:"force_accept_reason,omitempty"`
	ForceAcceptSource             session.CallerSource `json:"force_accept_source,omitempty"`
	ForceAcceptCheckpointSeq      uint64               `json:"force_accept_checkpoint_seq,omitempty"`
	ForceAcceptCheckpointSHA      string               `json:"force_accept_checkpoint_sha,omitempty"`
	ForceAcceptGatekeeperVerified bool                 `json:"force_accept_gatekeeper_verified,omitempty"`
	ForceAcceptedAt               string               `json:"force_accepted_at,omitempty"`
	// ForceAcceptPending marks a force-accept whose shared work ref promotion has not yet been
	// confirmed. The node stays non-SUCCEEDED and downstream stays blocked until finalization.
	ForceAcceptPending            bool                         `json:"force_accept_pending,omitempty"`
	ForceAcceptArtifactsSnapshot  *blob.ObjectMeta             `json:"force_accept_artifacts_snapshot,omitempty"`
	ForceAcceptPendingArtifacts   []artifact.PublishedArtifact `json:"force_accept_pending_artifacts,omitempty"`   //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	ForceAcceptAwakenedDownstream []string                     `json:"force_accept_awakened_downstream,omitempty"` //nolint:tmgocheck // optional frozen persistence/API DTO field omitted when empty by contract
}

type persistedRunState struct {
	RunID              string    `json:"run_id"`
	Namespace          string    `json:"namespace"`
	Status             RunStatus `json:"status"`
	ManualPaused       bool      `json:"manual_paused"`
	PauseSource        string    `json:"pause_source,omitempty"`
	PauseGraceDeadline time.Time `json:"pause_grace_deadline,omitzero"`
	// ForcePause records an immediate or grace-expired cancellation intent until every
	// in-flight nod task is confirmed canceled. It keeps the run reconcilable after a
	// failed cancellation RPC instead of settling prematurely into PAUSED.
	ForcePause bool      `json:"force_pause,omitempty"`
	PausedAt   time.Time `json:"paused_at,omitzero"`
	// ResumeQueued records a ResumeRun that arrived while the run was still PAUSING. The resume is
	// applied by the reconcile turn that observes the settle into PAUSED, so a cooperative hand-in
	// is never raced by an immediate restart.
	ResumeQueued bool `json:"resume_queued,omitempty"`
	// ResumeQueuedSource records the provenance of the queued resume; a global resume never
	// revives FAILED nodes.
	ResumeQueuedSource string `json:"resume_queued_source,omitempty"`
	// ResumeQueuedGeneration fences a queued resume against a newer global pause intent.
	ResumeQueuedGeneration uint64 `json:"resume_queued_generation,omitempty"`
	// Revision is the monotonic state revision incremented on every durable save.
	Revision uint64 `json:"revision,omitempty"`
	// AppliedSystemGeneration is the newest global system intent generation this Run applied (or
	// deliberately skipped as stale). A stale opposite intent can never override it.
	AppliedSystemGeneration uint64                     `json:"applied_system_generation,omitempty"`
	ErrorMessage            string                     `json:"error_message,omitempty"`
	PlanBlobKey             string                     `json:"plan_blob_key,omitempty"`
	PlanSHA256              string                     `json:"plan_sha256,omitempty"`
	BundleExtractDir        string                     `json:"bundle_extract_dir,omitempty"`
	RunOverrides            map[string]string          `json:"run_overrides,omitempty"`
	RequiredArch            string                     `json:"required_arch,omitempty"`
	TargetPlatform          *harnessinstaller.Platform `json:"target_platform,omitempty"`
	MaxGatekeeperReworks    int                        `json:"max_gatekeeper_reworks,omitempty"`
	MaxArtifactReworks      int                        `json:"max_artifact_reworks,omitempty"`
	StallTimeout            time.Duration              `json:"stall_timeout,omitempty"`
	WatchdogCheckInterval   time.Duration              `json:"watchdog_check_interval,omitempty"`
	Sources                 map[string]sourceRecord    `json:"sources,omitempty"`
	Ledger                  gitx.LedgerSnapshot        `json:"ledger,omitempty"`
	// DeletedBranches records branches confirmed deleted by a partially completed DeleteRun. A
	// durable reminder retry ignores stale NodeActor snapshots that still report them registered.
	DeletedBranches    []gitx.BranchTarget                   `json:"deleted_branches,omitempty"`
	Nodes              map[string]*nodeStateRecord           `json:"nodes,omitempty"`
	PublishedArtifacts map[string]artifact.PublishedArtifact `json:"published_artifacts,omitempty"`
	// Lineage records the parent Run a diverged Run was cloned from.
	Lineage *DivergeLineage `json:"lineage,omitempty"`
	// DivergeOperation binds a diverged Run to the idempotent operation that created it.
	DivergeOperation *DivergeOperationOwnership `json:"diverge_operation,omitempty"`
	// DivergeGroups persists the configured multi-candidate fan-out of worker nodes.
	DivergeGroups map[string]DivergeGroupState `json:"diverge_groups,omitempty"`
	// NodeOverrides persists the operator HCL overlay of every node in the diverged reset
	// subgraph, keyed by canonical node address, so an override survives an Actor reload.
	NodeOverrides map[string]PersistedNodeOverride `json:"node_overrides,omitempty"`
	// SeedsApplied marks the one-time NodeActor seeding phase of a diverged Run as finished. It is
	// persisted before any other post-seed work, so a retried StartRun resumes a half-initialized
	// Run instead of reporting acceptance for a Run whose seeded snapshots were never installed.
	SeedsApplied bool `json:"seeds_applied,omitempty"`
	// PublicationRequired mirrors whether this RunActor was constructed with a
	// PublicationFactory. It is a control-plane hint for the dependency gates and is
	// refreshed on every load so a cold actor cannot inherit a stale value.
	PublicationRequired bool                        `json:"publication_required,omitempty"`
	EvaluatedPreserves  map[string]gitx.PreserveRef `json:"evaluated_preserves,omitempty"`
	Outputs             map[string]EvaluatedOutput  `json:"outputs,omitempty"`
	// WorkPromotions tracks the shared `sofa/work/<run>/<node>` publication per (repo, ref). It is
	// deliberately keyed independently of any node epoch: a rework must never erase an in-flight or
	// unreconciled promotion of the previous epoch.
	WorkPromotions map[string]workPromotionRecord `json:"work_promotions,omitempty"`
	// TrapDecisions holds `trap "human"` cards raised by hosts without a NodeActor (merge hosts).
	TrapDecisions []DecisionCard `json:"trap_decisions,omitempty"`
	// NibTrapDecisions holds the rich display metadata of taskless nib Decision Center human
	// traps. The Decision Center owns identity/status/answer, while these cards preserve the
	// evaluated trap options, review context and commit/artifact details for listings.
	NibTrapDecisions []DecisionCard `json:"nib_trap_decisions,omitempty"`
	// TrapTimerReminders maps a registered step reminder name to the suspended timer step it
	// wakes, so reminder routing survives a cold start without extra Dapr state.
	TrapTimerReminders map[string]trapTimerReminderRecord `json:"trap_timer_reminders,omitempty"`
	// TrapPollReminders maps a polling trap step's canonical host address to the due time of
	// its last registered periodic poll reminder.
	TrapPollReminders map[string]time.Time `json:"trap_poll_reminders,omitempty"`
	// TrapReworkSHAs records the head SHA a polling trap already requested a rework for, keyed
	// by "canonicalHost|trapAddress". The record outlives the after chain it lives in, so a
	// rework round whose upstream never moved cannot consume a second budget slot.
	TrapReworkSHAs map[string]string `json:"trap_rework_shas,omitempty"`
	// AwaitedStepCanon / AwaitedStepIndex bind a RunActor-owned human card to the exact after
	// step that is parked on it, so the answer resolves the right step after a cold start.
	AwaitedStepCanon string `json:"awaited_step_canon,omitempty"`
	AwaitedStepIndex int    `json:"awaited_step_index,omitempty"`
	// CreatedBy records the trusted caller identity minted by the server at StartRun.
	CreatedBy session.CallerSource `json:"created_by,omitempty"`
	// MCPLineageDepth is the agent self-replication depth of the Run.
	MCPLineageDepth uint32    `json:"mcp_lineage_depth,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	// RerunSequence identifies the latest accepted durable rerun. NodeActors use the same
	// sequence to discard a response-losing replay of an already-applied reset.
	RerunSequence uint64               `json:"rerun_sequence,omitempty"`
	PendingRerun  *pendingRerunCascade `json:"pending_rerun,omitempty"`
	// PendingSupersededNibCancels records nib task identities superseded by writable_paths refresh
	// generations. Draining is idempotent and survives restarts or lost cancel replies.
	PendingSupersededNibCancels []pendingSupersededNibCancel `json:"pending_superseded_nib_cancels,omitempty"`
	// PendingWritablePathsRefreshResume marks a grant-owned mount refresh whose cooperative pause
	// has settled and whose resume must converge even if checkpoint lookup fails transiently.
	PendingWritablePathsRefreshResume bool `json:"pending_writable_paths_refresh_resume,omitempty"`
	// PendingRunProjection retains an incomplete PAUSED (or later) run projection so the parked
	// run keeps retrying delivery instead of stranding OperatorActor and the dashboard.
	PendingRunProjection *pendingRunProjection `json:"pending_run_projection,omitempty"`
}

// trapTimerReminderRecord binds one per-step Dapr reminder to its suspended timer trap step.
type trapTimerReminderRecord struct {
	HostCanonical string     `json:"host_canonical"`
	StepIndex     int        `json:"step_index"`
	DeadlineAt    *time.Time `json:"deadline_at,omitempty"`
}

// RunActor orchestrates a single Run DAG non-blockingly across NodeActors and MergeActors.
type RunActor struct {
	actor.ServerImplBaseCtx

	mu sync.Mutex
	// mirrorMu serializes after-steps read-model mirror writes (record vs clear) so a stale
	// settle can never overwrite a rerun clear. Lock order is always mirrorMu before mu: callers
	// acquire mirrorMu outside mu and never hold mu while taking mirrorMu.
	mirrorMu sync.Mutex
	// projectionMu serializes out-of-lock read-model projections (OperatorActor upsert, run
	// events, node events, force-accepted events and topology events) with DeleteRun teardown so
	// an admitted stale frame can never land after DELETED. Lock order is projectionMu -> mu.
	projectionMu sync.Mutex
	// projCancelMu guards projCancels, the cancelable publish contexts of node projections. An
	// epoch advance cancels every older-epoch publish so an already-admitted frame cannot land
	// after the rerun cleared it.
	projCancelMu  sync.Mutex
	projCancelSeq uint64
	projCancels   map[uint64]nodeProjectionCancel
	// trapDrainMu serializes trap-card sink calls (Decision Center create / legacy raise) with
	// final deletion and rerun supersession. Lock order is trapDrainMu -> mu -> trapCancelMu.
	trapDrainMu   sync.Mutex
	trapCancelMu  sync.Mutex
	trapCancelSeq uint64
	trapCancels   map[uint64]trapCardCancel
	opts          RunOptions
	cachedArchive *plan.LoadedArchive
	reconciling   bool
	reconcileWake bool
	// lastSnapshot is the immutable, fully detached projection of the last durable state.
	// GetRunState serves it without taking mu, so a slow Reconcile (a merge upstream resolution,
	// a dispatch) can never stall a state read. It is only ever replaced, never mutated.
	lastSnapshot atomic.Pointer[GetRunStateResp]
	// deleteInFlight fences the async DeleteRun goroutine against a concurrently firing delete
	// reminder so the destructive cleanup can never run twice at the same time.
	deleteInFlight atomic.Bool
	// fallbackAdvanceInFlight fences concurrent replay of one persisted fallback guard while its
	// AdvanceForRework RPC is already on the wire, so a same-guard reconcile cannot advance twice.
	fallbackAdvanceInFlight sync.Map
	// nibTerminalAdoptions fences concurrent terminal receipt adoption/ACK for the same task
	// identity so duplicate notifications cannot double-pin, double-persist, or double-ACK.
	nibTerminalAdoptions sync.Map
	// pendingProjection mirrors the durable pending_run_projection marker for lock-free checks
	// during sync, and survives a failed state write so the reminder retry still runs.
	pendingProjection atomic.Pointer[pendingRunProjection]
	// gitDispatchTrackers tracks detached Git dispatches per run so DeleteRun can cancel and
	// drain them outside the actor lock. Guarded by mu.
	gitDispatchTrackers map[string]*gitDispatchRunTracker
	// deletingGitRuns fences new Git dispatch admission once deletion begins. Guarded by mu.
	deletingGitRuns map[string]struct{}
	// pubCursor tracks the last attempted pending publication address for deterministic
	// round-robin fairness across capped publication batches. Guarded by mu.
	pubCursor string
	// deleteCanceledGitOps records exact pending Git tokens canceled by deletion so a late
	// callback still settles safely after a run-level fence rollback. Guarded by mu.
	deleteCanceledGitOps map[gitDeleteCancelKey]struct{}
	// divergeFenceLoaded marks whether the in-memory diverge admission fence mirror has been
	// loaded from the state store during this actor activation. divergeFenceActive mirrors the
	// persisted committing-phase reservation so hot paths (every node event and reconcile pass)
	// do not pay an extra state-store read. Both are updated under mu whenever the persisted
	// reservation set changes; a fresh activation lazily reloads the authoritative set.
	divergeFenceLoaded atomic.Bool
	divergeFenceActive atomic.Bool
}

var _ actor.ReminderCallee = (*RunActor)(nil)

// NewRunActor constructs a RunActor instance.
func NewRunActor(opts RunOptions) *RunActor {
	if opts.Clock == nil {
		opts.Clock = func() time.Time { return time.Now().UTC() }
	}
	if opts.ReconcileInterval <= 0 {
		opts.ReconcileInterval = DefaultReconcileInterval
	}
	if strings.TrimSpace(opts.ReconcileReminder) == "" {
		opts.ReconcileReminder = DefaultReconcileReminderName
	}
	if strings.TrimSpace(opts.PubSubName) == "" {
		opts.PubSubName = DefaultPubSubName
	}
	if strings.TrimSpace(opts.EventsTopic) == "" {
		opts.EventsTopic = DefaultRunEventsTopic
	}
	if opts.NodeController == nil && opts.ClientProvider != nil && opts.NibClient == nil && opts.NibBridge == nil {
		opts.NodeController = NewDaprNodeController(opts.ClientProvider)
	}
	if opts.MergeController == nil && opts.ClientProvider != nil {
		opts.MergeController = NewDaprMergeController(opts.ClientProvider)
	}
	if opts.OperatorIndex == nil && opts.ClientProvider != nil {
		opts.OperatorIndex = NewDaprOperatorIndex(opts.ClientProvider)
	}
	if opts.ConfigManager == nil && opts.ClientProvider != nil {
		opts.ConfigManager = NewDaprConfigManager(opts.ClientProvider)
	}
	if opts.EventPublisher == nil && opts.ClientProvider != nil {
		opts.EventPublisher = NewDaprEventPublisher(opts.ClientProvider)
	}
	if opts.ReminderScheduler == nil && opts.ClientProvider != nil {
		opts.ReminderScheduler = NewDaprReminderScheduler(opts.ClientProvider)
	}
	if opts.GitAdapter == nil {
		opts.GitAdapter = opts.hooks().NewGitAdapter()
	}
	if opts.WorkerCleanupTimeout <= 0 {
		opts.WorkerCleanupTimeout = DefaultWorkerCleanupTimeout
	}
	if opts.ProcessLister == nil && opts.ClientProvider != nil {
		opts.ProcessLister = NewDaprProcessLister(opts.ClientProvider)
	}
	if opts.ActionDispatcher == nil && opts.ClientProvider != nil {
		opts.ActionDispatcher = NewDaprWorkerActionDispatcher(opts.ClientProvider)
	}
	if opts.WorkerCleaner == nil && opts.ClientProvider != nil {
		opts.WorkerCleaner = NewDaprWorkerBundleCleaner(opts.ClientProvider)
	}
	if opts.NibBridge == nil && opts.NibClient != nil {
		opts.NibBridge = NewNibTaskBridge(opts.NibClient, opts.Clock)
	}
	opts = opts.withDecisionClient()
	a := &RunActor{opts: opts}
	a.installFencedDecisionClient()
	return a
}

// withDecisionClient auto-detects the Decision Center surface on a NibTaskClient when possible.
func (o RunOptions) withDecisionClient() RunOptions {
	if o.DecisionClient != nil || o.NibClient == nil {
		return o
	}
	if dc, ok := o.NibClient.(NibDecisionClient); ok {
		o.DecisionClient = dc
	}
	return o
}

// nibBridge returns the configured nib task bridge, or nil when RunActor is in legacy mode.
func (a *RunActor) nibBridge() *NibTaskBridge {
	if a.opts.NibBridge != nil {
		return a.opts.NibBridge
	}
	if a.opts.NibClient != nil {
		return NewNibTaskBridge(a.opts.NibClient, a.opts.Clock)
	}
	return nil
}

// Type implements actor.ServerContext.
func (a *RunActor) Type() string {
	return RunActorType
}

// SetStateManager binds daprhost.NewActorStateManager when ClientProvider yields a Dapr client,
// preserving direct StateManagerContext injection in Tier 1 unit tests.
func (a *RunActor) SetStateManager(sm actor.StateManagerContext) {
	if a.opts.ClientProvider != nil {
		if c := a.opts.ClientProvider(); c != nil {
			if bound := daprhost.NewActorStateManager(a.Type(), a.ID(), c); bound != nil {
				a.ServerImplBaseCtx.SetStateManager(bound)
				return
			}
		}
	}
	a.ServerImplBaseCtx.SetStateManager(sm)
}

// ReminderCall implements actor.ReminderCallee. State mutations are saved explicitly.
func (a *RunActor) ReminderCall(reminderName string, _ []byte, _, _ string) {
	pollReminder := isTrapPollReminderName(reminderName)
	deleteReminder := reminderName == DefaultDeleteReminderName
	if !deleteReminder && reminderName != a.opts.ReconcileReminder && !isTrapTimerReminderName(reminderName) && !pollReminder {
		return
	}
	ctx := context.Background()
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	a.mu.Unlock()
	if err != nil {
		// A transient state read error must keep the reminder armed so Dapr retries it.
		return
	}
	if !exists {
		// The run is gone, so its reminders must unregister themselves instead of firing forever.
		a.unregisterFiredReminder(ctx, reminderName, pollReminder, deleteReminder)
		return
	}
	if deleteReminder {
		if st.Status == RunStatusDeleting {
			// Launch the retry off the reminder turn; the in-flight fence makes a concurrent
			// background attempt a cheap no-op, so the actor stays responsive during Git/S3 I/O.
			a.launchDeleteCleanup(ctx, st.RunID)
			return
		}
		a.unregisterDeleteReminder(ctx)
		return
	}
	if runHasPendingSupersededNibCancels(st) && st.Status != RunStatusDeleting {
		// Retirement must converge even when the run is parked or terminal; keep the retry wake
		// alive until the durable obligation is drained, and let Reconcile drain before dispatch.
		_, _ = a.Reconcile(ctx, &ReconcileReq{Reason: "superseded_retirement_retry"})
		a.settleParkedRetirementReminder(ctx, reminderName, pollReminder)
		return
	}
	if (isTerminalRunStatus(st.Status) && !hasPendingForceAccept(st)) || st.Status == RunStatusDeleting {
		a.unregisterReminder(ctx, reminderName, pollReminder)
		return
	}
	if st.Status == RunStatusPaused && !pollReminder {
		if st.PendingRunProjection != nil || a.pendingProjection.Load() != nil {
			_, _ = a.Reconcile(ctx, &ReconcileReq{Reason: "projection_retry"})
			return
		}
		if st.ResumeQueued {
			// A durable queued resume must stay wakeable while paused instead of unregistering
			// the reconcile reminder once projection delivery succeeds.
			_, _ = a.Reconcile(ctx, &ReconcileReq{Reason: "queued_resume_retry"})
			a.settleParkedRetirementReminder(ctx, reminderName, pollReminder)
			return
		}
		a.unregisterReminder(ctx, reminderName, pollReminder)
		return
	}
	if pollReminder && (st.ManualPaused || st.Status == RunStatusPausing || st.Status == RunStatusPaused) {
		// A paused run does not poll, but the reminder must stay registered: unregistering it would
		// make the resume re-arm a new name and lose the step's poll chain.
		return
	}
	if pollReminder && !a.prepareTrapPollReminder(ctx, st, reminderName) {
		return
	}
	// A trap reminder only wakes the reconciler: the planning pass itself decides whether the
	// deadline elapsed or a poll is really due, which keeps duplicate fires idempotent.
	_, _ = a.Reconcile(ctx, &ReconcileReq{Reason: "reminder"})
}

// unregisterFiredReminder tears down a reminder whose Run state no longer exists.
func (a *RunActor) unregisterFiredReminder(ctx context.Context, reminderName string, isStepReminder, isDeleteReminder bool) {
	if isDeleteReminder {
		a.unregisterDeleteReminder(ctx)
		return
	}
	a.unregisterReminder(ctx, reminderName, isStepReminder)
}

// unregisterDeleteReminder removes the deterministic async-delete retry reminder.
func (a *RunActor) unregisterDeleteReminder(ctx context.Context) {
	if a.opts.ReminderScheduler == nil || a.ID() == "" {
		return
	}
	_ = a.opts.ReminderScheduler.UnregisterDeleteReminder(ctx, RunActorType, a.ID(), DefaultDeleteReminderName)
}

// ensureDeleteReminder arms the deterministic retry reminder for a Run that is durably DELETING.
//
// The reminder is the only thing that can resume a run parked in DELETING after the call or
// acknowledging request is gone, so it is armed on a detached, bounded context: a client disconnect
// or CLI timeout must never cancel the registration mid-flight. Failures are logged and returned to
// the caller instead of being swallowed, because the acknowledgement then advertises a retry that
// does not exist.
func (a *RunActor) ensureDeleteReminder(ctx context.Context) error {
	if a.opts.ReminderScheduler == nil || a.ID() == "" {
		return nil
	}
	armCtx, cancel := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultFastActorRPCTimeout)
	defer cancel()
	if err := a.opts.ReminderScheduler.EnsureDeleteReminder(
		armCtx,
		RunActorType,
		a.ID(),
		DefaultDeleteReminderName,
		DefaultDeleteReminderInterval,
		DefaultDeleteReminderInterval,
	); err != nil {
		slog.Warn("run: arm delete reminder failed", "run_id", a.ID(), "error", err)
		return fmt.Errorf("arm delete reminder: %w", err)
	}
	return nil
}

// unregisterReminder tears down a fired reminder that must not survive the run or its step.
func (a *RunActor) unregisterReminder(ctx context.Context, reminderName string, isStepReminder bool) {
	if a.opts.ReminderScheduler == nil || a.ID() == "" {
		return
	}
	if isStepReminder {
		_ = a.opts.ReminderScheduler.UnregisterStepReminder(ctx, RunActorType, a.ID(), reminderName)
		return
	}
	_ = a.opts.ReminderScheduler.UnregisterReconcileReminder(ctx, RunActorType, a.ID(), a.opts.ReconcileReminder)
}

// prepareTrapPollReminder decides whether a fired polling reminder may wake the reconciler. A
// reminder whose step is gone, no longer armed, or still inside its cadence is dropped or kept
// without polling; a terminal or human-parked step unregisters its reminder instead.
func (a *RunActor) prepareTrapPollReminder(ctx context.Context, st persistedRunState, reminderName string) bool {
	canon, index, step, ok := findTrapPollStepByReminder(st, reminderName)
	if !ok {
		a.unregisterReminder(ctx, reminderName, true)
		return false
	}
	switch step.Status {
	case StatusArmed:
		// Keep the periodic reminder: only the cadence decides whether a poll is due.
		return true
	case StatusWaitingHuman:
		a.unregisterReminder(ctx, reminderName, true)
		return false
	default:
		_ = canon
		_ = index
		a.unregisterReminder(ctx, reminderName, true)
		return false
	}
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// findTrapPollStepByReminder locates the parked polling step a reminder name belongs to.
func findTrapPollStepByReminder(st persistedRunState, reminderName string) (string, int, AfterStepRecord, bool) {
	for _, canon := range sortedMapKeys(st.Nodes) {
		rec := st.Nodes[canon]
		if rec == nil {
			continue
		}
		for i := range rec.AfterSteps {
			step := rec.AfterSteps[i]
			if step.PollReminderName == "" || step.PollReminderName != reminderName {
				continue
			}
			return canon, i, step, true
		}
	}
	return "", 0, AfterStepRecord{}, false
}

func (a *RunActor) loadStateLocked(ctx context.Context) (persistedRunState, bool, error) {
	sm := a.GetStateManager()
	if sm == nil {
		return persistedRunState{}, false, errors.New("run: state manager not initialized")
	}
	ok, err := sm.Contains(ctx, runStateKey)
	if err != nil {
		return persistedRunState{}, false, fmt.Errorf("run: check state: %w", err)
	}
	if !ok {
		return persistedRunState{}, false, nil
	}
	var st persistedRunState
	if err := sm.Get(ctx, runStateKey, &st); err != nil {
		return persistedRunState{}, false, fmt.Errorf("run: load state: %w", err)
	}
	if st.Nodes == nil {
		st.Nodes = make(map[string]*nodeStateRecord)
	}
	if st.Sources == nil {
		st.Sources = make(map[string]sourceRecord)
	}
	st.PublicationRequired = a.opts.PublicationFactory != nil
	if st.PublishedArtifacts == nil {
		st.PublishedArtifacts = make(map[string]artifact.PublishedArtifact)
	}
	if st.EvaluatedPreserves == nil {
		st.EvaluatedPreserves = make(map[string]gitx.PreserveRef)
	}
	if st.Outputs == nil {
		st.Outputs = make(map[string]EvaluatedOutput)
	}
	if st.TrapPollReminders == nil {
		st.TrapPollReminders = make(map[string]time.Time)
	}
	// Refresh the detached projection so lock-free readers see the freshly loaded state.
	a.lastSnapshot.Store(buildRunStateRespLocked(&st))
	return st, true, nil
}

func ensureMergeCandidateTracking(rec *nodeStateRecord) {
	if rec == nil || rec.Kind != "merge" {
		return
	}
	if rec.MergeCandidates == nil {
		rec.MergeCandidates = make(map[string]MergeCandidateTrack)
	}
	for source, legacyState := range rec.EnqueuedSources {
		if _, ok := rec.MergeCandidates[source]; ok {
			continue
		}
		state := protocol.MergeTrackState(strings.TrimSpace(legacyState))
		switch state {
		case protocol.MergeTrackEnqueuing,
			protocol.MergeTrackEnqueued,
			protocol.MergeTrackReworkAdvancing,
			protocol.MergeTrackMerged,
			protocol.MergeTrackFailed,
			protocol.MergeTrackUntracked:
		default:
			continue
		}
		rec.MergeCandidates[source] = MergeCandidateTrack{State: state}
	}
	if rec.EnqueuedSources == nil {
		rec.EnqueuedSources = make(map[string]string)
	}
	for source, track := range rec.MergeCandidates {
		if track.State == "" {
			track.State = protocol.MergeTrackUntracked
			rec.MergeCandidates[source] = track
		}
		rec.EnqueuedSources[source] = string(track.State)
	}
}

func mergeTrackFor(rec *nodeStateRecord, source string, sourceEpoch uint64) MergeCandidateTrack {
	if rec.MergeCandidates == nil {
		rec.MergeCandidates = make(map[string]MergeCandidateTrack)
	}
	track, ok := rec.MergeCandidates[source]
	if !ok || track.SourceEpoch == 0 || sourceEpoch > track.SourceEpoch {
		return MergeCandidateTrack{SourceEpoch: sourceEpoch, State: protocol.MergeTrackUntracked}
	}
	return track
}

func lookupMergeTrack(rec *nodeStateRecord, source string, sourceEpoch uint64) MergeCandidateTrack {
	if rec == nil {
		return MergeCandidateTrack{SourceEpoch: sourceEpoch, State: protocol.MergeTrackUntracked}
	}
	if track, ok := rec.MergeCandidates[source]; ok {
		if track.SourceEpoch == 0 || sourceEpoch > track.SourceEpoch {
			return MergeCandidateTrack{SourceEpoch: sourceEpoch, State: protocol.MergeTrackUntracked}
		}
		return track
	}
	if legacy := strings.TrimSpace(rec.EnqueuedSources[source]); legacy != "" {
		state := protocol.MergeTrackState(legacy)
		switch state {
		case protocol.MergeTrackEnqueuing,
			protocol.MergeTrackEnqueued,
			protocol.MergeTrackReworkAdvancing,
			protocol.MergeTrackMerged,
			protocol.MergeTrackFailed,
			protocol.MergeTrackUntracked:
			return MergeCandidateTrack{SourceEpoch: sourceEpoch, State: state}
		}
	}
	return MergeCandidateTrack{SourceEpoch: sourceEpoch, State: protocol.MergeTrackUntracked}
}

func setMergeCandidateState(rec *nodeStateRecord, source string, track MergeCandidateTrack) {
	if rec.MergeCandidates == nil {
		rec.MergeCandidates = make(map[string]MergeCandidateTrack)
	}
	if rec.EnqueuedSources == nil {
		rec.EnqueuedSources = make(map[string]string)
	}
	if track.State == protocol.MergeTrackUntracked {
		delete(rec.MergeCandidates, source)
		delete(rec.EnqueuedSources, source)
		return
	}
	rec.MergeCandidates[source] = track
	rec.EnqueuedSources[source] = string(track.State)
}

func (a *RunActor) saveStateLocked(ctx context.Context, st persistedRunState) error {
	return a.saveStateLockedPtr(ctx, &st)
}

// saveStateLockedPtr saves st and leaves the committed revision on the caller's copy so an
// out-of-lock projection can fence against superseded generations without guessing.
func (a *RunActor) saveStateLockedPtr(ctx context.Context, st *persistedRunState) error {
	// A committing diverge admission fence freezes every source state write, including callbacks
	// that entered before the fence committed. Prime the mirror from the durable reservation when
	// this actor instance has not observed it yet (for example after a placement re-activation),
	// so no write can slip through before the atomics reflect the committed fence. Caller holds a.mu.
	if !a.divergeFenceLoaded.Load() {
		if _, err := a.divergeAdmissionFenceActiveLocked(ctx); err != nil {
			return err
		}
	}
	if a.divergeFenceLoaded.Load() && a.divergeFenceActive.Load() {
		return divergeAdmissionFenceError(&ErrorMeta{
			RunID:        st.RunID,
			ActualStatus: string(st.Status),
			Retryable:    retryablePtr(true),
		})
	}
	sm := a.GetStateManager()
	if sm == nil {
		return errors.New("run: state manager not initialized")
	}
	st.UpdatedAt = a.opts.Clock()
	if st.PendingRunProjection != nil && st.PendingRunProjection.Status != st.Status {
		st.PendingRunProjection = nil
	}
	st.Revision++
	if err := sm.Set(ctx, runStateKey, *st); err != nil {
		return fmt.Errorf("run: stage state: %w", err)
	}
	if err := sm.Save(ctx); err != nil {
		// The state manager keeps a rejected staged value readable through Get; discard it so
		// callers reload durable state and never project an uncommitted write.
		sm.Flush(ctx)
		return fmt.Errorf("run: save state: %w", err)
	}
	if prev := a.pendingProjection.Load(); prev != nil && prev.Status != st.Status {
		a.pendingProjection.Store(nil)
	}
	// The state is durable: publish the new detached projection for lock-free state reads.
	a.lastSnapshot.Store(buildRunStateRespLocked(st))
	return nil
}

type nodeProjectionCancel struct {
	addr   string
	epoch  uint64
	cancel context.CancelFunc
}

// projectionLeaseEpoch is the generation a node projection belongs to. Merge nodes advance
// MergeEpoch on rerun while leaving CurrentEpoch alone, so the newer of the two identifies the
// execution generation that owns a projection.
func projectionLeaseEpoch(rec *nodeStateRecord) uint64 {
	if rec == nil {
		return 0
	}
	if rec.MergeEpoch > rec.CurrentEpoch {
		return rec.MergeEpoch
	}
	return rec.CurrentEpoch
}

// projectionCancelEpoch is the exclusive upper bound of superseded node projections. Every lease
// with an older epoch is cancelled when a rerun or merge reset commits the new generation.
func projectionCancelEpoch(rec *nodeStateRecord) uint64 {
	if rec == nil {
		return 0
	}
	epoch := rec.CurrentEpoch + 1
	if rec.MergeEpoch > epoch {
		epoch = rec.MergeEpoch
	}
	return epoch
}

// authorizeNodeProjection validates a node projection against authoritative state. Workers are
// fenced by CurrentEpoch and ForceAccepted; merge nodes additionally require the matching
// MergeEpoch because a rerun resets a merge without touching CurrentEpoch. Caller holds a.mu.
func authorizeNodeProjection(st *persistedRunState, runID string, rec *nodeStateRecord) bool {
	if rec == nil {
		return false
	}
	if runID != "" && st.RunID != "" && runID != st.RunID {
		return false
	}
	if st.Status == RunStatusDeleting || st.Status == RunStatusDeleted {
		return false
	}
	addr := strings.TrimSpace(rec.Address)
	if addr == "" {
		addr = strings.TrimSpace(rec.CanonicalAddress)
	}
	canon := strings.TrimSpace(rec.CanonicalAddress)
	auth := st.Nodes[addr]
	if auth == nil && canon != "" {
		auth = st.Nodes[canon]
	}
	if auth == nil {
		return false
	}
	if auth.CurrentEpoch != rec.CurrentEpoch || auth.MergeEpoch != rec.MergeEpoch {
		return false
	}
	return auth.ForceAccepted == rec.ForceAccepted
}

// authorizeTopologySnapshot fences topology invalidations by run identity and every participating
// node's execution generation. Unrelated sibling epochs do not invalidate a bare node-event frame.
// Caller holds a.mu.
func authorizeTopologySnapshot(st *persistedRunState, runID string, snapshot topologySnapshot) bool {
	if runID != "" && st.RunID != "" && runID != st.RunID {
		return false
	}
	if st.Status == RunStatusDeleting || st.Status == RunStatusDeleted {
		return false
	}
	if !topologyParticipantCurrent(st, snapshot.NodeAddr, snapshot.Epoch, snapshot.MergeEpoch) {
		return false
	}
	for _, item := range snapshot.Added {
		if !topologyParticipantCurrent(st, item.NodeAddr, snapshot.Epoch, snapshot.MergeEpoch) ||
			!topologyParticipantCurrent(st, item.NodeID, snapshot.Epoch, snapshot.MergeEpoch) {
			return false
		}
	}
	return true
}

// findNodeRecordByAlias resolves a node by direct map key, then deterministically by either
// address alias. Caller holds a.mu (or owns st).
func findNodeRecordByAlias(st *persistedRunState, addr string) *nodeStateRecord {
	if st == nil {
		return nil
	}
	if rec := st.Nodes[addr]; rec != nil {
		return rec
	}
	for _, key := range sortedMapKeys(st.Nodes) {
		candidate := st.Nodes[key]
		if candidate == nil {
			continue
		}
		if candidate.Address == addr || candidate.CanonicalAddress == addr {
			return candidate
		}
	}
	return nil
}

// topologyParticipantCurrent fences one topology participant by node alias, worker epoch and
// merge generation. An address absent from authoritative state is not a live participant.
func topologyParticipantCurrent(st *persistedRunState, rawAddr string, epoch, mergeEpoch uint64) bool {
	addr := strings.TrimSpace(rawAddr)
	if addr == "" {
		return true
	}
	rec := findNodeRecordByAlias(st, addr)
	if rec == nil {
		return true
	}
	if rec.CurrentEpoch > epoch {
		return false
	}
	if rec.Kind == "merge" && rec.MergeEpoch != mergeEpoch {
		return false
	}
	return true
}

// beginNodeProjectionChecked atomically authorizes a projection against authoritative state and
// registers its cancellation lease. Validation and registration happen under the same a.mu
// critical section as an epoch advance, so there is no gap in which a superseded frame could
// register after the cancellation sweep.
func (a *RunActor) beginNodeProjectionChecked(
	ctx context.Context,
	epoch uint64,
	timeout time.Duration,
	authorize func(*persistedRunState) bool,
	addrs ...string,
) (context.Context, func(), bool) {
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	seen := make(map[string]struct{}, len(addrs))
	keys := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			continue
		}
		if _, dup := seen[addr]; dup {
			continue
		}
		seen[addr] = struct{}{}
		keys = append(keys, addr)
	}
	ids := make([]uint64, 0, len(keys))
	a.mu.Lock()
	st, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok || !authorize(&st) {
		a.mu.Unlock()
		cancel()
		return nil, nil, false
	}
	if epoch > 0 && len(keys) > 0 {
		a.projCancelMu.Lock()
		if a.projCancels == nil {
			a.projCancels = make(map[uint64]nodeProjectionCancel)
		}
		for _, addr := range keys {
			a.projCancelSeq++
			ids = append(ids, a.projCancelSeq)
			a.projCancels[a.projCancelSeq] = nodeProjectionCancel{addr: addr, epoch: epoch, cancel: cancel}
		}
		a.projCancelMu.Unlock()
	}
	a.mu.Unlock()
	return pubCtx, func() {
		if len(ids) > 0 {
			a.projCancelMu.Lock()
			for _, id := range ids {
				delete(a.projCancels, id)
			}
			a.projCancelMu.Unlock()
		}
		cancel()
	}, true
}

// cancelNodeProjectionsBefore cancels every registered projection for addr at an older epoch.
func (a *RunActor) cancelNodeProjectionsBefore(addr string, epoch uint64) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return
	}
	var cancels []context.CancelFunc
	a.projCancelMu.Lock()
	for id, entry := range a.projCancels {
		if entry.addr == addr && entry.epoch < epoch {
			cancels = append(cancels, entry.cancel)
			delete(a.projCancels, id)
		}
	}
	a.projCancelMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// cancelNodeProjectionAliases cancels older-epoch projections registered under either node alias.
func (a *RunActor) cancelNodeProjectionAliases(rec *nodeStateRecord, epoch uint64) {
	if rec == nil {
		return
	}
	a.cancelNodeProjectionsBefore(rec.Address, epoch)
	a.cancelNodeProjectionsBefore(rec.CanonicalAddress, epoch)
}

// invalidateAdvancedNodeEffectsLocked cancels projection and trap-card leases for one node whose
// execution generation advanced. Caller holds a.mu.
func (a *RunActor) invalidateAdvancedNodeEffectsLocked(rec *nodeStateRecord) {
	if rec == nil {
		return
	}
	a.cancelNodeProjectionAliases(rec, projectionCancelEpoch(rec))
	a.cancelAllTrapCardEffectsForNodeLocked(rec)
}

// cancelAdvancedNodeEffectsLocked invalidates every node whose worker or merge generation
// advanced relative to before. Caller holds a.mu.
func (a *RunActor) cancelAdvancedNodeEffectsLocked(before map[string]nodeExecutionEpochs, st *persistedRunState) {
	if st == nil {
		return
	}
	for addr, rec := range st.Nodes {
		if rec == nil {
			continue
		}
		prev, existed := before[addr]
		if existed && (rec.CurrentEpoch > prev.current || rec.MergeEpoch > prev.merge) {
			a.invalidateAdvancedNodeEffectsLocked(rec)
		}
	}
}

// captureNodeExecutionEpochsLocked snapshots the execution generations needed to detect a later
// epoch advance.
func (a *RunActor) captureNodeExecutionEpochs(ctx context.Context) map[string]nodeExecutionEpochs {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok {
		return nil
	}
	return captureNodeExecutionEpochs(&st)
}

// applyNibReworkAdvanceAndInvalidate wraps the nib-mode rework advance and invalidates any
// projection or trap-card leases superseded by the generation it commits.
func (a *RunActor) applyNibReworkAdvanceAndInvalidate(ctx context.Context, advance mergeReworkAdvanceAction) bool {
	before := a.captureNodeExecutionEpochs(ctx)
	if !a.applyNibReworkAdvance(ctx, advance) {
		return false
	}
	a.mu.Lock()
	if cur, ok, err := a.loadStateLocked(ctx); err == nil && ok {
		if before == nil {
			a.invalidateAdvancedNodeEffectsLocked(cur.Nodes[advance.sourceCanon])
			a.invalidateAdvancedNodeEffectsLocked(cur.Nodes[advance.mergeCanonAddr])
		} else {
			a.cancelAdvancedNodeEffectsLocked(before, &cur)
		}
	}
	a.mu.Unlock()
	return true
}

type trapCardCancel struct {
	runID     string
	hostCanon string
	epoch     uint64
	cardID    string
	cancel    context.CancelFunc
}

// trapCardEffectAuthorizedLocked verifies that a trap-card sink call still belongs to the
// authoritative host execution epoch and an outstanding WAITING_HUMAN step. Caller holds a.mu.
func trapCardEffectAuthorizedLocked(st *persistedRunState, runID, hostCanon string, epoch uint64, cardID string) (uint64, bool) {
	if st == nil || strings.TrimSpace(cardID) == "" {
		return 0, false
	}
	if runID != "" && st.RunID != "" && runID != st.RunID {
		return 0, false
	}
	if st.Status == RunStatusDeleting || st.Status == RunStatusDeleted {
		return 0, false
	}
	rec := findNodeRecordByAlias(st, hostCanon)
	if rec == nil {
		return 0, false
	}
	currentEpoch := trapExecutionEpoch(rec)
	if epoch != 0 && currentEpoch != epoch {
		return 0, false
	}
	for _, step := range rec.AfterSteps {
		if step.TrapCardID == cardID && step.Status == StatusWaitingHuman {
			return currentEpoch, true
		}
	}
	return 0, false
}

// beginTrapCardEffectChecked atomically validates a trap-card side effect and registers a
// cancelable lease. Rerun/delete supersession cancels the lease before the sink can commit.
func (a *RunActor) beginTrapCardEffectChecked(
	ctx context.Context,
	runID, hostCanon string,
	epoch uint64,
	cardID string,
	timeout time.Duration,
) (context.Context, func(), bool) {
	effectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	a.mu.Lock()
	st, ok, err := a.loadStateLocked(ctx)
	resolvedEpoch, authorized := trapCardEffectAuthorizedLocked(&st, runID, hostCanon, epoch, cardID)
	if err != nil || !ok || !authorized {
		a.mu.Unlock()
		cancel()
		return nil, nil, false
	}
	a.trapCancelMu.Lock()
	if a.trapCancels == nil {
		a.trapCancels = make(map[uint64]trapCardCancel)
	}
	a.trapCancelSeq++
	id := a.trapCancelSeq
	a.trapCancels[id] = trapCardCancel{
		runID: runID, hostCanon: hostCanon, epoch: resolvedEpoch, cardID: cardID, cancel: cancel,
	}
	a.trapCancelMu.Unlock()
	a.mu.Unlock()
	release := func() {
		a.trapCancelMu.Lock()
		delete(a.trapCancels, id)
		a.trapCancelMu.Unlock()
		cancel()
	}
	return effectCtx, release, true
}

// fencedDecisionClient routes taskless Decision Center creates through the same atomic
// admission, cancellation and drain fence as legacy trap raises. An epoch advance or deletion
// cancels the in-flight sink context so a superseded card cannot first commit afterwards.
type fencedDecisionClient struct {
	actor *RunActor
	inner NibDecisionClient
}

// installFencedDecisionClient wraps a directly assigned DecisionClient. Tests assign the client
// after NewRunActor, so Reconcile and applyTrapSuspensionActions call this before any create.
func (a *RunActor) installFencedDecisionClient() {
	if a.opts.DecisionClient == nil {
		return
	}
	if _, ok := a.opts.DecisionClient.(*fencedDecisionClient); ok {
		return
	}
	a.opts.DecisionClient = &fencedDecisionClient{actor: a, inner: a.opts.DecisionClient}
}

func (c *fencedDecisionClient) ListDecisions(ctx context.Context, filters ...nibclient.DecisionFilter) (*nibclient.ListDecisionsResponse, error) {
	return c.inner.ListDecisions(ctx, filters...)
}

func (c *fencedDecisionClient) CreateDecision(ctx context.Context, req nibclient.CreateDecisionRequest) (*nibclient.Decision, error) {
	runID := strings.TrimSpace(req.OwnerRef.ID)
	hostCanon := strings.TrimSpace(req.OwnerRef.SubID)
	epoch := nibDecisionEpoch(req.OwnerRef.CorrelationID)
	cardID := strings.TrimSpace(req.ID)
	c.actor.trapDrainMu.Lock()
	defer c.actor.trapDrainMu.Unlock()
	effectCtx, release, ok := c.actor.beginTrapCardEffectChecked(
		ctx, runID, hostCanon, epoch, cardID, protocol.DefaultStepRPCTimeout,
	)
	if !ok {
		return nil, context.Canceled
	}
	defer release()
	return c.inner.CreateDecision(effectCtx, req) //nolint:tmgocheck // trapDrainMu intentionally serializes sink create with rerun/delete drain
}

func (a *RunActor) detachTrapCardEffectsLocked(match func(trapCardCancel) bool) []context.CancelFunc {
	var cancels []context.CancelFunc
	a.trapCancelMu.Lock()
	for id, entry := range a.trapCancels {
		if match(entry) {
			cancels = append(cancels, entry.cancel)
			delete(a.trapCancels, id)
		}
	}
	a.trapCancelMu.Unlock()
	return cancels
}

func trapCardEffectMatchesNode(entry trapCardCancel, runID string, rec *nodeStateRecord, fallbackAddr string) bool {
	if entry.runID != "" && runID != "" && entry.runID != runID {
		return false
	}
	if rec == nil {
		return entry.hostCanon == fallbackAddr
	}
	return entry.hostCanon == rec.Address || entry.hostCanon == rec.CanonicalAddress
}

// cancelAllTrapCardEffectsForNodeLocked cancels every lease for a reset node, regardless of epoch.
func (a *RunActor) cancelAllTrapCardEffectsForNodeLocked(rec *nodeStateRecord) {
	if rec == nil {
		return
	}
	cancels := a.detachTrapCardEffectsLocked(func(entry trapCardCancel) bool {
		return trapCardEffectMatchesNode(entry, "", rec, "")
	})
	for _, cancel := range cancels {
		cancel()
	}
}

// cancelTrapCardEffectsForRunLocked cancels all in-flight trap-card calls of a run. Caller holds
// a.mu.
func (a *RunActor) cancelTrapCardEffectsForRunLocked(runID string) {
	cancels := a.detachTrapCardEffectsLocked(func(entry trapCardCancel) bool {
		return runID == "" || entry.runID == runID
	})
	for _, cancel := range cancels {
		cancel()
	}
}

// drainMutex waits for an admitted lock holder to finish while blocking new admissions. The
// empty critical section is the drain barrier.
func drainMutex(mu *sync.Mutex) {
	mu.Lock()
	mu.Unlock() //nolint:staticcheck // intentional empty critical section drains an admitted writer
}

// drainTrapCardEffects waits for an admitted trap-card sink call to return. Admission uses the
// same mutex, so new calls cannot start while deletion or supersession is draining an old one.
func (a *RunActor) drainTrapCardEffects() {
	drainMutex(&a.trapDrainMu)
}

// supersedeTrapCardEffectsForNode cancels and drains every admitted trap-card sink call for one
// rerun-reset host so no superseded card can first commit after the epoch advance.
func (a *RunActor) supersedeTrapCardEffectsForNode(ctx context.Context, runID, addr string) {
	a.mu.Lock()
	st, ok, err := a.loadStateLocked(ctx)
	if err == nil && ok {
		rec := st.Nodes[addr]
		a.cancelAllTrapCardEffectsForNodeLocked(rec)
	}
	a.mu.Unlock()
	a.drainTrapCardEffects()
}

// sameRunCommit reports whether two snapshots describe the same committed run state apart from
// revision, wall-clock timestamp and projection retry bookkeeping. A legacy by-value saveStateLocked
// caller leaves its local copy one revision behind the durable state it just committed.
func sameRunCommit(left, right persistedRunState) bool {
	left.Revision, right.Revision = 0, 0
	left.UpdatedAt, right.UpdatedAt = time.Time{}, time.Time{}
	left.PendingRunProjection, right.PendingRunProjection = nil, nil
	rawLeft, errLeft := json.Marshal(left)
	rawRight, errRight := json.Marshal(right)
	return errLeft == nil && errRight == nil && string(rawLeft) == string(rawRight)
}

// sameRunProjectionView is sameRunCommit for run projection failures: an unrelated Git ledger
// registration may advance the revision without changing the run view or projecting an update.
func sameRunProjectionView(left, right persistedRunState) bool {
	left.Ledger, right.Ledger = gitx.LedgerSnapshot{}, gitx.LedgerSnapshot{}
	return sameRunCommit(left, right)
}

// authoritativeRunProjection returns the durable state a projection snapshot describes. Native
// callers already carry the committed revision. Legacy by-value callers are normalized only when
// every committed field matches the durable state, so an arbitrary N-1 snapshot stays rejected.
func (a *RunActor) authoritativeRunProjection(ctx context.Context, st persistedRunState) (persistedRunState, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok {
		return persistedRunState{}, false
	}
	if cur.RunID != "" && st.RunID != "" && cur.RunID != st.RunID {
		return persistedRunState{}, false
	}
	if cur.Status == RunStatusDeleted || cur.Status != st.Status {
		return persistedRunState{}, false
	}
	if cur.Revision <= st.Revision {
		return cur, true
	}
	if !sameRunCommit(st, cur) {
		return persistedRunState{}, false
	}
	return cur, true
}

func (a *RunActor) runIDFallback(reqRunID string) string {
	if id := strings.TrimSpace(a.ID()); id != "" {
		return id
	}
	return strings.TrimSpace(reqRunID)
}

func clampUint64ToInt(v uint64) int {
	if v > math.MaxInt {
		return math.MaxInt
	}
	return int(v)
}

func clampUint64ToInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

func (a *RunActor) syncOperatorAndEvents(ctx context.Context, st persistedRunState) {
	st, ok := a.authoritativeRunProjection(ctx, st)
	if !ok {
		return
	}
	a.projectionMu.Lock()
	defer a.projectionMu.Unlock()
	st, ok = a.authoritativeRunProjection(ctx, st)
	if !ok {
		return
	}
	marker := st.PendingRunProjection
	if marker != nil && marker.Status != st.Status {
		marker = nil
	}
	pending := a.deliverRunProjection(ctx, st, marker)
	a.completeRunProjection(ctx, st, pending)
}

// completeRunProjection applies the result of one admitted delivery without erasing a newer
// revision's retry legs. Caller holds projectionMu so DeleteRun teardown cannot interleave.
func (a *RunActor) completeRunProjection(ctx context.Context, st persistedRunState, next *pendingRunProjection) {
	a.mu.Lock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok || cur.Status == RunStatusDeleted || cur.Status != st.Status {
		a.mu.Unlock()
		return
	}
	stale := cur.Revision > st.Revision
	if next == nil {
		if stale {
			a.mu.Unlock()
			return
		}
		if cur.PendingRunProjection != nil {
			cur.PendingRunProjection = nil
			_ = a.saveStateLocked(ctx, cur)
		}
		if prev := a.pendingProjection.Load(); prev != nil && prev.Status == st.Status {
			a.pendingProjection.Store(nil)
		}
		a.mu.Unlock()
		return
	}
	merged := *next
	merged.Status = cur.Status
	if stale && cur.PendingRunProjection != nil && cur.PendingRunProjection.Status == cur.Status {
		merged.Upsert = merged.Upsert || cur.PendingRunProjection.Upsert
		merged.Publish = merged.Publish || cur.PendingRunProjection.Publish
	}
	cp := merged
	a.pendingProjection.Store(&cp)
	if cur.PendingRunProjection == nil || *cur.PendingRunProjection != cp {
		cur.PendingRunProjection = &cp
		_ = a.saveStateLocked(ctx, cur)
	}
	a.mu.Unlock()
	a.armProjectionRetryReminder(ctx)
}

// deliverRunProjection attempts the still-pending projection legs of st and returns the marker
// for any leg that failed, or nil when the projection was fully delivered.
func (a *RunActor) deliverRunProjection(ctx context.Context, st persistedRunState, pending *pendingRunProjection) *pendingRunProjection {
	next := pendingRunProjection{Status: st.Status}
	if (pending == nil || pending.Upsert) && a.upsertOperatorRunChecked(ctx, st) != nil {
		next.Upsert = true
	}
	if (pending == nil || pending.Publish) && a.publishRunProjectionEventChecked(ctx, st) != nil {
		next.Publish = true
	}
	if !next.Upsert && !next.Publish {
		return nil
	}
	return &next
}

func (a *RunActor) upsertOperatorRunChecked(ctx context.Context, st persistedRunState) error {
	if a.opts.OperatorIndex == nil || st.Status == RunStatusDeleted {
		return nil
	}
	st, ok := a.authoritativeRunProjection(ctx, st)
	if !ok {
		return nil
	}
	opCtx, cancel := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultFastActorRPCTimeout)
	defer cancel()
	_, err := a.opts.OperatorIndex.UpsertRun(opCtx, &UpsertRunReq{Summary: summaryFromState(st)})
	return err
}

// storePendingRunProjection persists the retry marker alongside the latest state and keeps the
// reconcile reminder armed so a parked PAUSED run retries delivery. A marker is never written when
// the run has already moved to a different status: the newer status owns its own projection.
func (a *RunActor) storePendingRunProjection(ctx context.Context, st persistedRunState, pending *pendingRunProjection) {
	if pending == nil {
		a.clearPendingRunProjection(ctx, st.Status)
		return
	}
	cp := *pending
	a.mu.Lock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok || cur.Status != cp.Status || cur.Status == RunStatusDeleted || cur.Revision > st.Revision {
		a.mu.Unlock()
		return
	}
	a.pendingProjection.Store(&cp)
	if cur.PendingRunProjection == nil || *cur.PendingRunProjection != cp {
		cur.PendingRunProjection = &cp
		_ = a.saveStateLocked(ctx, cur)
	}
	a.mu.Unlock()
	a.armProjectionRetryReminder(ctx)
}

func (a *RunActor) clearPendingRunProjection(ctx context.Context, status RunStatus) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err == nil && ok && cur.PendingRunProjection != nil && cur.PendingRunProjection.Status == status {
		cur.PendingRunProjection = nil
		_ = a.saveStateLocked(ctx, cur)
	}
	if prev := a.pendingProjection.Load(); prev != nil && prev.Status == status {
		a.pendingProjection.Store(nil)
	}
}

func (a *RunActor) armProjectionRetryReminder(ctx context.Context) {
	a.ensureReconcileReminder(ctx)
}

// retryPendingRunProjection retries an incomplete run projection while the run is parked or
// between active passes. A marker whose status no longer matches the run is discarded without
// delivery so a stale PAUSED frame can never overwrite a superseding status.
func (a *RunActor) retryPendingRunProjection(ctx context.Context, st persistedRunState) persistedRunState {
	pending := st.PendingRunProjection
	if pending == nil {
		pending = a.pendingProjection.Load()
	}
	if pending == nil {
		return st
	}
	if pending.Status != st.Status || (st.Status == RunStatusPaused && st.ResumeQueued) {
		a.clearPendingRunProjection(ctx, pending.Status)
		st.PendingRunProjection = nil
		return st
	}
	st, ok := a.authoritativeRunProjection(ctx, st)
	if !ok {
		return st
	}
	a.projectionMu.Lock()
	defer a.projectionMu.Unlock()
	st, ok = a.authoritativeRunProjection(ctx, st)
	if !ok {
		return st
	}
	next := a.deliverRunProjection(ctx, st, pending)
	a.completeRunProjection(ctx, st, next)
	a.mu.Lock()
	if cur, ok, err := a.loadStateLocked(ctx); err == nil && ok {
		st.PendingRunProjection = cur.PendingRunProjection
	} else {
		st.PendingRunProjection = nil
	}
	a.mu.Unlock()
	return st
}

// isAsyncMode reports whether this RunActor must reduce inbound callbacks into persisted state and
// hand the next step to a follow-up turn (relay wake or reminder) instead of calling Node, Merge or
// Reconcile inline. Embedded Dapr (ClientProvider only) keeps the reminder fallback so a run can
// never stall, while a relay deployment publishes a wake envelope.
func (a *RunActor) isAsyncMode() bool {
	return a.opts.RelayPublisher != nil || a.opts.ClientProvider != nil
}

// wakeReconcileAsync schedules the next Reconcile turn without running it on the caller's turn. The
// relay wake is preferred; the reminder is the embedded-Dapr fallback so async mode never stalls.
func (a *RunActor) wakeReconcileAsync(ctx context.Context, reason string) {
	runID := a.ID()
	if strings.TrimSpace(runID) == "" {
		return
	}
	wakeCtx, cancel := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultFastActorRPCTimeout)
	defer cancel()
	if a.opts.RelayPublisher != nil {
		err := a.opts.RelayPublisher.PublishWake(wakeCtx, protocol.WakeEnvelope{
			TargetActorType: RunActorType,
			TargetActorID:   runID,
			TargetMethod:    "Reconcile",
			Reason:          reason,
		})
		if err == nil {
			return
		}
	}
	if a.opts.ReminderScheduler != nil {
		_ = a.opts.ReminderScheduler.EnsureReconcileReminder(
			wakeCtx,
			RunActorType,
			runID,
			a.opts.ReconcileReminder,
			protocol.DefaultRelayWakeDelay,
			a.opts.ReconcileInterval,
		)
	}
}

// publishRunProjectionEvent announces the run-level projection on the events topic. It must never
// be called while a.mu is held: the publish is a bus call, never a critical section. It never
// touches OperatorIndex, so a node-local progress event cannot turn into a cross-actor write.
func (a *RunActor) publishRunProjectionEvent(ctx context.Context, st persistedRunState) {
	st, ok := a.authoritativeRunProjection(ctx, st)
	if !ok {
		return
	}
	a.projectionMu.Lock()
	defer a.projectionMu.Unlock()
	st, ok = a.authoritativeRunProjection(ctx, st)
	if !ok {
		return
	}
	if err := a.publishRunProjectionEventChecked(ctx, st); err != nil {
		a.recordRunProjectionPublishFailure(ctx, st)
	}
}

// recordRunProjectionPublishFailure merges an event-only projection failure with the latest
// durable same-status marker so it never erases an unattempted OperatorActor upsert leg.
func (a *RunActor) recordRunProjectionPublishFailure(ctx context.Context, st persistedRunState) {
	a.mu.Lock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok || cur.Status == RunStatusDeleted || cur.Status != st.Status {
		a.mu.Unlock()
		return
	}
	if cur.Revision > st.Revision && !sameRunProjectionView(st, cur) {
		a.mu.Unlock()
		return
	}
	pending := &pendingRunProjection{Status: cur.Status, Publish: true}
	if prev := a.pendingProjection.Load(); prev != nil && prev.Status == cur.Status {
		pending.Upsert = prev.Upsert
	}
	if cur.PendingRunProjection != nil && cur.PendingRunProjection.Status == cur.Status {
		pending.Upsert = pending.Upsert || cur.PendingRunProjection.Upsert
	}
	cp := *pending
	a.pendingProjection.Store(&cp)
	if cur.PendingRunProjection == nil || *cur.PendingRunProjection != cp {
		cur.PendingRunProjection = &cp
		_ = a.saveStateLocked(ctx, cur)
	}
	a.mu.Unlock()
	a.armProjectionRetryReminder(ctx)
}

func (a *RunActor) publishRunProjectionEventChecked(ctx context.Context, st persistedRunState) error {
	if a.opts.EventPublisher == nil {
		return nil
	}
	st, ok := a.authoritativeRunProjection(ctx, st)
	if !ok {
		return nil
	}
	pubCtx, cancel := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultRelayPublishTimeout)
	defer cancel()
	err := a.opts.EventPublisher.PublishEvent(pubCtx, a.opts.PubSubName, a.opts.EventsTopic, map[string]any{
		"run_id":        st.RunID,
		"namespace":     st.Namespace,
		"status":        st.Status,
		"error_message": st.ErrorMessage,
		"updated_at":    st.UpdatedAt,
	})
	logRunEventPublishFailure("run_projection", st.RunID, err)
	return err
}

// topologyAddedNode is one node address that appeared because the planner expanded a coordinator
// block (dynamic_worker / serialized_worker) into its child instances.
type topologyAddedNode struct {
	NodeAddr string
	NodeID   string
	Kind     string
	Parent   string
}

// topologySnapshot is one pending `kind=topology_changed` publish: why the graph changed, which
// addresses appeared and the epoch the children were created at.
type topologySnapshot struct {
	Reason     string
	Added      []topologyAddedNode
	Epoch      uint64
	MergeEpoch uint64
	NodeAddr   string
}

const (
	topologyReasonDynamicWorkerExpanded    = "dynamic_worker_expanded"
	topologyReasonSerializedWorkerExpanded = "serialized_worker_expanded"
	topologyReasonNodeEvent                = "node_event"
	topologyReasonMergeCandidateResult     = "merge_candidate_result"
	topologyReasonMergeCandidateEnqueued   = "merge_candidate_enqueued"
)

// runEventTimestamp renders the event clock the same way for every run event frame.
func runEventTimestamp(now time.Time) string {
	return now.UTC().Format(time.RFC3339Nano)
}

// logRunEventPublishFailure keeps the event bus strictly best effort: a dashboard that cannot be
// notified must never fail a reconciliation or panic a run.
func logRunEventPublishFailure(kind, runID string, err error) {
	if err == nil {
		return
	}
	slog.Warn("run: publish event failed", "kind", kind, "run_id", runID, "error", err)
}

// publishNodeStateEvent announces one node status transition on the run events topic. It must be
// called with the actor mutex released: the publish is a bus call, never a critical section.
func (a *RunActor) publishNodeStateEvent(ctx context.Context, runID string, rec *nodeStateRecord, status, priorStatus NodeStatus, priorErr, errMsg string) {
	if a.opts.EventPublisher == nil || rec == nil {
		return
	}
	addr := strings.TrimSpace(rec.Address)
	if addr == "" {
		addr = strings.TrimSpace(rec.CanonicalAddress)
	}
	if addr == "" {
		return
	}
	a.projectionMu.Lock()
	defer a.projectionMu.Unlock()
	if priorStatus == status && strings.TrimSpace(priorErr) == strings.TrimSpace(errMsg) {
		return
	}
	// A status that did not move and an error that did not change carry no new information, so the
	// dashboard must not be woken for it. The prior error must be compared against the new one; the
	// record already holds the post-transition value, so comparing it to itself would suppress every
	// error-only transition (a re-failure that keeps its status but changes its message).
	pubCtx, releaseCtx, ok := a.beginNodeProjectionChecked(
		ctx,
		projectionLeaseEpoch(rec),
		protocol.DefaultRelayPublishTimeout,
		func(st *persistedRunState) bool { return authorizeNodeProjection(st, runID, rec) },
		rec.Address,
		rec.CanonicalAddress,
	)
	if !ok {
		return
	}
	defer releaseCtx()
	payload := map[string]any{
		"kind":         "node_status",
		"run_id":       runID,
		"node_addr":    addr,
		"block_kind":   rec.Kind,
		"status":       string(status),
		"prior_status": string(priorStatus),
		// The epoch is always present so the WebUI can render `e0` instead of hiding the badge.
		"epoch": clampUint64ToInt(rec.CurrentEpoch),
		"ts":    runEventTimestamp(a.opts.Clock()),
	}
	if nodeID := strings.TrimSpace(rec.CanonicalAddress); nodeID != "" && nodeID != addr {
		payload["node_id"] = nodeID
	}
	if trimmed := strings.TrimSpace(errMsg); trimmed != "" {
		payload["error"] = trimmed
	}
	if pubCtx.Err() != nil {
		return
	}
	if err := a.opts.EventPublisher.PublishEvent(pubCtx, a.opts.PubSubName, a.opts.EventsTopic, payload); err != nil { //nolint:tmgocheck // projectionMu intentionally serializes node projections with DeleteRun teardown
		logRunEventPublishFailure("node_status", runID, err)
	}
}

// publishTopologyChangedEvent announces that the run graph itself changed, so a client that only
// holds a node list must reload the run.
func (a *RunActor) publishTopologyChangedEvent(ctx context.Context, runID string, snapshot topologySnapshot) {
	if a.opts.EventPublisher == nil {
		return
	}
	a.projectionMu.Lock()
	defer a.projectionMu.Unlock()
	cancelAddrs := make([]string, 0, 1+2*len(snapshot.Added))
	cancelAddrs = append(cancelAddrs, snapshot.NodeAddr)
	for _, item := range snapshot.Added {
		cancelAddrs = append(cancelAddrs, item.NodeAddr, item.NodeID)
	}
	leaseEpoch := snapshot.Epoch
	if snapshot.MergeEpoch > leaseEpoch {
		leaseEpoch = snapshot.MergeEpoch
	}
	pubCtx, releaseCtx, ok := a.beginNodeProjectionChecked(
		ctx,
		leaseEpoch,
		protocol.DefaultRelayPublishTimeout,
		func(st *persistedRunState) bool { return authorizeTopologySnapshot(st, runID, snapshot) },
		cancelAddrs...,
	)
	if !ok {
		return
	}
	defer releaseCtx()
	added := make([]any, 0, len(snapshot.Added))
	for _, item := range snapshot.Added {
		entry := map[string]any{"node_addr": item.NodeAddr}
		if nodeID := strings.TrimSpace(item.NodeID); nodeID != "" && nodeID != item.NodeAddr {
			entry["node_id"] = nodeID
		}
		if kind := strings.TrimSpace(item.Kind); kind != "" {
			entry["kind"] = kind
		}
		if parent := strings.TrimSpace(item.Parent); parent != "" {
			entry["parent"] = parent
		}
		added = append(added, entry)
	}
	payload := map[string]any{
		"kind":   "topology_changed",
		"run_id": runID,
		"reason": snapshot.Reason,
		"added":  added,
		"epoch":  clampUint64ToInt(snapshot.Epoch),
		"ts":     runEventTimestamp(a.opts.Clock()),
	}
	if pubCtx.Err() != nil {
		return
	}
	if err := a.opts.EventPublisher.PublishEvent(pubCtx, a.opts.PubSubName, a.opts.EventsTopic, payload); err != nil { //nolint:tmgocheck // projectionMu intentionally serializes topology projections with DeleteRun teardown
		logRunEventPublishFailure("topology_changed", runID, err)
	}
}

// publishNodeTopologyFor is the node-scoped variant that carries the affected node address and
// merge generation so a delayed merge/topology frame is fenced by the same identity as its node.
func (a *RunActor) publishNodeTopologyFor(ctx context.Context, runID string, reason string, rec *nodeStateRecord) {
	if rec == nil {
		return
	}
	addr := strings.TrimSpace(rec.Address)
	if addr == "" {
		addr = strings.TrimSpace(rec.CanonicalAddress)
	}
	a.publishTopologyChangedEvent(ctx, runID, topologySnapshot{
		Reason:     reason,
		Epoch:      rec.CurrentEpoch,
		MergeEpoch: rec.MergeEpoch,
		NodeAddr:   addr,
	})
}

func (a *RunActor) publishNodeEventTopology(ctx context.Context, runID string, rec *nodeStateRecord, reason string) {
	if rec == nil {
		return
	}
	addr := strings.TrimSpace(rec.Address)
	if addr == "" {
		addr = strings.TrimSpace(rec.CanonicalAddress)
	}
	a.publishTopologyChangedEvent(ctx, runID, topologySnapshot{
		Reason:     reason,
		Epoch:      rec.CurrentEpoch,
		MergeEpoch: rec.MergeEpoch,
		NodeAddr:   addr,
	})
}

// snapshotNodeState copies a node record so a post-unlock publish can never read actor state.
// nodeProjectionFingerprint captures every part of a node/merge record that `GetRunState` exposes,
// so a mutation that leaves the node status and error text untouched still counts as a projection
// change. Without it a payload-only mutation (a multi-source merge that only advances its candidate
// track or its target tip, a trap step that settles under a RUNNING host, a serialized_worker chain
// whose rolling slice advances) would leave the cached projection stale, because the status-based
// gate never fires.
func nodeProjectionFingerprint(st *persistedRunState, rec *nodeStateRecord) string {
	if rec == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(rec.CommitSHA)
	b.WriteByte('|')
	b.WriteString(rec.WorkBranch)
	b.WriteByte('|')
	for _, k := range rec.DynamicKeys {
		b.WriteString(k)
		b.WriteByte(',')
	}
	b.WriteByte('|')
	// WorkBranches/Slices are derived from the child instance records (see attachSerializedSlices),
	// so a slice advance is a change of the host's exposed projection even though the sibling record
	// is the one that mutated.
	writeDynamicInstanceProjection(&b, st, rec)
	b.WriteByte('|')
	b.WriteString(rec.LatestTargetSHA)
	b.WriteByte('|')
	b.WriteString(rec.TargetBranch)
	b.WriteByte('|')
	if rec.Result != nil {
		b.WriteString(*rec.Result)
	}
	b.WriteByte('|')
	for _, art := range rec.Artifacts {
		b.WriteString(art.ID)
		b.WriteByte(':')
		b.WriteString(art.SHA256)
		b.WriteByte(',')
	}
	b.WriteByte('|')
	writeSortedCountMap(&b, rec.TrapReworkCounts)
	b.WriteByte('|')
	writeSortedMergeTracks(&b, rec.MergeCandidates)
	b.WriteByte('|')
	writeSortedStringMap(&b, rec.EnqueuedSources)
	b.WriteByte('|')
	writeAfterStepProjection(&b, rec.AfterSteps)
	return b.String()
}

func writeDynamicInstanceProjection(b *strings.Builder, st *persistedRunState, rec *nodeStateRecord) {
	if st == nil {
		return
	}
	for _, k := range rec.DynamicKeys {
		inst := st.Nodes[dynamicInstanceCanon(rec.CanonicalAddress, k)]
		if inst == nil {
			b.WriteByte('-')
			continue
		}
		b.WriteString(string(inst.Status))
		b.WriteByte(':')
		b.WriteString(inst.WorkBranch)
		b.WriteByte(':')
		b.WriteString(inst.CommitSHA)
		b.WriteByte(':')
		b.WriteString(inst.BaseSHA)
		b.WriteByte(',')
	}
}

func writeSortedCountMap(b *strings.Builder, counts map[string]int) {
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strconv.Itoa(counts[k]))
		b.WriteByte(',')
	}
}

func writeSortedMergeTracks(b *strings.Builder, tracks map[string]MergeCandidateTrack) {
	keys := make([]string, 0, len(tracks))
	for k := range tracks {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		track := tracks[k]
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strconv.FormatUint(track.SourceEpoch, 10))
		b.WriteByte(':')
		b.WriteString(string(track.State))
		b.WriteByte(':')
		b.WriteString(track.ReworkBaseSHA)
		b.WriteByte(',')
	}
}

func writeSortedStringMap(b *strings.Builder, values map[string]string) {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(values[k])
		b.WriteByte(',')
	}
}

func writeAfterStepProjection(b *strings.Builder, steps []AfterStepRecord) {
	for _, step := range steps {
		b.WriteString(strconv.Itoa(step.Index))
		b.WriteByte(':')
		b.WriteString(string(step.Status))
		b.WriteByte(':')
		b.WriteString(step.Outcome)
		b.WriteByte(':')
		b.WriteString(step.ErrorMessage)
		b.WriteByte(':')
		b.WriteString(step.TrapCardID)
		b.WriteByte(';')
	}
}

func snapshotNodeState(rec *nodeStateRecord) *nodeStateRecord {
	if rec == nil {
		return nil
	}
	cp := *rec
	cp.WorkerArtifacts = slices.Clone(rec.WorkerArtifacts)
	cp.LineageCheckpoints = slices.Clone(rec.LineageCheckpoints)
	cp.ForceAcceptArtifactsSnapshot = cloneBlobObjectMeta(rec.ForceAcceptArtifactsSnapshot)
	cp.ForceAcceptPendingArtifacts = slices.Clone(rec.ForceAcceptPendingArtifacts)
	cp.ForceAcceptAwakenedDownstream = slices.Clone(rec.ForceAcceptAwakenedDownstream)
	cp.InitialWritablePaths = rec.initialWritablePaths()
	cp.GrantedWritablePaths = slices.Clone(rec.GrantedWritablePaths)
	cp.Conversation = append([]session.ConversationEntry(nil), rec.Conversation...)
	return &cp
}

// teardownTerminalReminders unregisters the reconcile reminder and sweeps every armed poll reminder
// of a run that already reached a terminal status. It is idempotent, so both the terminal delivery
// tail (legacy mode) and the follow-up Reconcile turn (async mode) may call it.
func (a *RunActor) teardownTerminalReminders(ctx context.Context) {
	if a.opts.ReminderScheduler == nil || a.ID() == "" {
		return
	}
	_ = a.opts.ReminderScheduler.UnregisterReconcileReminder(
		context.WithoutCancel(ctx), RunActorType, a.ID(), a.opts.ReconcileReminder,
	)
	a.sweepTrapPollReminders(ctx)
}

// publishTerminalRun publishes a run that reached a terminal status outside the plan loop. The
// terminal reminder teardown (reconcile reminder plus every armed poll reminder) is opt-in: an async
// reducer turn must not perform reminder RPCs (C1), so it publishes with teardown=false and lets the
// woken Reconcile turn tear the reminders down.
func (a *RunActor) publishTerminalRun(ctx context.Context, teardownReminders bool) {
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	a.mu.Unlock()
	if err != nil || !exists {
		return
	}
	if teardownReminders && isTerminalRunStatus(st.Status) {
		a.teardownTerminalReminders(ctx)
	}
	a.syncOperatorAndEvents(ctx, st)
}

func summaryFromState(st persistedRunState) RunSummary {
	return RunSummary{
		RunID:              st.RunID,
		Namespace:          st.Namespace,
		Status:             st.Status,
		PlanBlobKey:        st.PlanBlobKey,
		PlanSHA256:         st.PlanSHA256,
		ErrorMessage:       st.ErrorMessage,
		CreatedAt:          st.CreatedAt,
		UpdatedAt:          st.UpdatedAt,
		CreatedBy:          st.CreatedBy,
		MCPLineageDepth:    st.MCPLineageDepth,
		ManualPaused:       st.ManualPaused,
		PauseSource:        effectivePauseSource(st),
		SystemGeneration:   st.AppliedSystemGeneration,
		Revision:           st.Revision,
		ResumeQueued:       st.ResumeQueued,
		ResumeQueuedSource: st.ResumeQueuedSource,
	}
}

// hasPendingForceAccept reports whether any node awaits shared work ref confirmation for a
// force-succeed. The run stays FAILED until confirmation, but reconciliation must still run the
// ref-scoped promotion and finalize work.
func hasPendingForceAccept(st persistedRunState) bool {
	for _, rec := range st.Nodes {
		if rec != nil && rec.ForceAcceptPending {
			return true
		}
	}
	return false
}

func isTerminalRunStatus(s RunStatus) bool {
	return s == RunStatusSucceeded || s == RunStatusFailed || s == RunStatusDeleted
}

func isRunDeletingOrDeleted(status RunStatus) bool {
	return status == RunStatusDeleting || status == RunStatusDeleted
}

func (a *RunActor) existingRunStatus(ctx context.Context) (RunStatus, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return "", false
	}
	return st.Status, true
}

func pausedStartRunResp(runID, reason string) *StartRunResp {
	msg := "system is globally paused; resume the system before starting new runs"
	if trimmed := strings.TrimSpace(reason); trimmed != "" {
		msg = "system is globally paused (" + trimmed + "); resume the system before starting new runs"
	}
	return &StartRunResp{
		RunID:        runID,
		Accepted:     false,
		ErrorCode:    ErrCodeSystemPaused,
		ErrorMessage: msg,
	}
}

// startRunRespFromReconcile maps a reconcile outcome to the StartRun reply. When the Run already won
// durable admission (registered in OperatorActor), a later global-pause refusal of its first
// reconcile must report it as accepted and parked so the caller preserves the admitted Run's archive
// and scoped inputs. A never-admitted submission is still refused with Accepted=false.
func startRunRespFromReconcile(runID string, recResp *ReconcileResp, admitted bool) *StartRunResp {
	if recResp != nil && recResp.ErrorCode == ErrCodeSystemPaused {
		if admitted {
			return &StartRunResp{
				RunID:    runID,
				Accepted: true,
				Parked:   true,
				Status:   recResp.Status,
			}
		}
		return &StartRunResp{
			RunID:        runID,
			Accepted:     false,
			Status:       recResp.Status,
			ErrorCode:    recResp.ErrorCode,
			ErrorMessage: recResp.ErrorMessage,
		}
	}
	resp := &StartRunResp{Accepted: true, RunID: runID}
	if recResp != nil {
		resp.Status = recResp.Status
		resp.ErrorCode = recResp.ErrorCode
		resp.ErrorMessage = recResp.ErrorMessage
	}
	return resp
}

func admittedParkedStartRunResp(runID string, status RunStatus) *StartRunResp {
	return &StartRunResp{
		RunID:    runID,
		Accepted: true,
		Parked:   true,
		Status:   status,
	}
}

// registerFreshRunAdmission atomically registers a newly created Run in OperatorActor("global"),
// refusing admission when the durable global pause lock is active. OperatorActor serializes the
// check with the global pause transition, so a Run can never be admitted between the pause target
// snapshot and the lock commit.
func (a *RunActor) registerFreshRunAdmission(ctx context.Context, st persistedRunState) (*StartRunResp, error) {
	if a.opts.OperatorIndex == nil {
		return nil, nil
	}
	opCtx, cancel := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultFastActorRPCTimeout)
	defer cancel()
	resp, err := a.opts.OperatorIndex.UpsertRun(opCtx, &UpsertRunReq{
		Summary:          summaryFromState(st),
		RequireNotPaused: true,
	})
	if err != nil {
		return nil, err
	}
	if resp == nil || (resp.OK && resp.ErrorCode == "") {
		return nil, nil
	}
	code := resp.ErrorCode
	if code == "" {
		code = ErrCodeConflict
	}
	msg := resp.ErrorMessage
	if msg == "" {
		msg = "run admission was rejected by the operator index"
	}
	return &StartRunResp{
		RunID:        st.RunID,
		Accepted:     false,
		ErrorCode:    code,
		ErrorMessage: msg,
	}, nil
}

var rejectedAdmissionCleanupTimeout = protocol.DefaultFastActorRPCTimeout

// cleanupRejectedRunAdmission removes the persisted Run state installed by a StartRun whose
// OperatorActor admission was refused, so a retry is not treated as an existing Run.
func (a *RunActor) cleanupRejectedRunAdmission(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cachedArchive = nil
	a.lastSnapshot.Store(nil)
	sm := a.GetStateManager()
	if sm == nil {
		return
	}
	remCtx, cancel := protocol.NewStepContext(context.WithoutCancel(ctx), rejectedAdmissionCleanupTimeout) //nolint:tmgocheck // fresh bounded persistence budget must start after acquiring a.mu
	defer cancel()
	_ = sm.Remove(remCtx, runStateKey) //nolint:tmgocheck // a.mu intentionally serializes actor state removal with cache invalidation
	_ = sm.Save(remCtx)                //nolint:tmgocheck // a.mu intentionally serializes actor state removal with cache invalidation
}

// StartRun initializes a Run from its .sofaplan archive, pins source SHAs, seeds gitx.Ledger,
// registers the Run in OperatorActor, starts the reconcile reminder, and dispatches ready nodes.
func (a *RunActor) StartRun(ctx context.Context, req *StartRunReq) (*StartRunResp, error) {
	if req == nil {
		return nil, errors.New("run: StartRun request is nil")
	}
	runID, planKey, badResp := startRunIdentity(req, a.runIDFallback(req.RunID))
	if badResp != nil {
		return badResp, nil
	}
	// The diverged child owns source fence settlement: every StartRun outcome (durable admission,
	// definitive rejection, early error, or a retry that finds an existing child) releases the
	// source reservation. Release is idempotent, and an ambiguous RPC reply leaves the child
	// running, so the child rather than the HTTP caller clears the committing fence.
	fenceSettled := false
	if req.DivergeAdmission != nil && strings.TrimSpace(req.DivergeAdmission.Token) != "" {
		defer func() {
			if !fenceSettled {
				a.releaseStartDivergeAdmission(ctx, req.DivergeAdmission)
			}
		}()
	}
	if resp, handled, err := a.existingStartRunState(ctx, req, runID); err != nil || handled {
		return resp, err
	}
	if gateResp, gateErr := a.systemPauseGate(ctx); gateErr != nil {
		return nil, gateErr
	} else if gateResp != nil && gateResp.Paused {
		return pausedStartRunResp(runID, gateResp.Reason), nil
	}
	// Prepare the child first (archive download, source resolution, state build). The source
	// fence is not committed until the final durable admission decision so a slow archive fetch
	// never freezes the source actor.
	st, loaded, badResp, err := a.initializeRunState(ctx, req, runID, planKey)
	if err != nil {
		return nil, err
	}
	if badResp != nil {
		return badResp, nil
	}
	// Re-check the durable lock after the slow archive download and source resolution so a pause
	// committed while this submission was staging can never be bypassed.
	if gateResp, gateErr := a.systemPauseGate(ctx); gateErr != nil {
		return nil, gateErr
	} else if gateResp != nil && gateResp.Paused {
		return pausedStartRunResp(runID, gateResp.Reason), nil
	}
	// A previous source settlement may have durably abandoned this token while the child was
	// delayed before commit. Reject before contacting the source so a stale retry cannot become
	// admissible; the tombstone is checked again under a.mu inside installInitialRunState.
	if abandonedResp, abandonedErr := a.rejectAbandonedDivergeAdmission(ctx, runID, req); abandonedErr != nil || abandonedResp != nil {
		return abandonedResp, abandonedErr
	}
	// Commit the source diverge admission fence atomically right before the durable child
	// admission decision. While the fence is committing, every source write (control operations
	// and node-event callbacks) is deferred, so the supplied source precondition cannot go stale
	// before the child becomes durable. A stale precondition rejects here, so no child state is
	// ever committed.
	if fenceResp, fenceErr := a.commitStartDivergeAdmission(ctx, req, runID); fenceErr != nil || fenceResp != nil {
		return fenceResp, fenceErr
	}
	if resp, handled, err := a.installInitialRunState(ctx, req, st, loaded); err != nil || handled {
		return resp, err
	}
	if resp, err := a.registerFreshRunAdmission(ctx, st); err != nil || resp != nil {
		a.cleanupRejectedRunAdmission(ctx)
		if err != nil {
			return nil, err
		}
		return resp, nil
	}
	// The child admission decision is durable. Release the source fence before any post-admission
	// work so the source actor is unfrozen as soon as the decision is final.
	if !fenceSettled {
		fenceSettled = true
		a.releaseStartDivergeAdmission(ctx, req.DivergeAdmission)
	}

	st, err = a.seedReusedNodeActorsAndMark(ctx, st)
	if err != nil {
		return nil, err
	}
	a.syncOperatorAndEvents(ctx, st)
	a.ensureReconcileReminder(ctx)

	recResp, err := a.Reconcile(ctx, &ReconcileReq{Reason: "start_run"})
	if err != nil {
		return nil, err
	}
	return startRunRespFromReconcile(runID, recResp, true), nil
}

func startRunIdentity(req *StartRunReq, fallbackRunID string) (string, string, *StartRunResp) {
	runID := fallbackRunID
	if runID == "" {
		return "", "", &StartRunResp{
			Accepted:     false,
			ErrorCode:    ErrCodeInvalidInput,
			ErrorMessage: "run_id is required",
		}
	}
	planKey := strings.TrimSpace(req.PlanBlobKey)
	if planKey == "" {
		planKey = fmt.Sprintf("runs/%s/plan/plan.sofaplan", runID)
	}
	return runID, planKey, nil
}

// existingStartRunState accepts or resumes an already initialized Run, or reports that the caller
// must continue with fresh initialization.
func (a *RunActor) existingStartRunState(ctx context.Context, req *StartRunReq, runID string) (*StartRunResp, bool, error) {
	a.mu.Lock()
	existing, exists, err := a.loadStateLocked(ctx)
	a.mu.Unlock()
	if err != nil {
		return nil, false, err
	}
	if !exists || existing.Status == "" {
		return nil, false, nil
	}
	if existing.Status == RunStatusDeleting || existing.Status == RunStatusDeleted {
		return &StartRunResp{
			Accepted:     false,
			RunID:        existing.RunID,
			Status:       existing.Status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeRunAlreadyExists,
			ErrorMessage: fmt.Sprintf("cannot start run in state %s", existing.Status),
			ErrorMeta:    &ErrorMeta{RunID: existing.RunID, ActualStatus: string(existing.Status)},
		}, true, nil
	}
	if conflict := divergeStartRunOwnershipConflict(existing, req); conflict != nil {
		return conflict, true, nil
	}
	existingSHA := strings.TrimSpace(existing.PlanSHA256)
	requestSHA := strings.TrimSpace(req.PlanSHA256)
	if existingSHA != "" && requestSHA != "" && !strings.EqualFold(existingSHA, requestSHA) {
		return &StartRunResp{
			Accepted:     false,
			RunID:        existing.RunID,
			Status:       existing.Status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeIdempotencyConflict,
			ErrorMessage: fmt.Sprintf("run %q already exists with a different plan digest", existing.RunID),
			ErrorMeta:    &ErrorMeta{RunID: existing.RunID, ActualStatus: string(existing.Status)},
		}, true, nil
	}
	// A pre-allocated run_id (upload ticket) is single-use: once its Run is initialized the
	// RunActor lock is the only authority that can cancel a replay, and it must do so on every
	// replica without an in-memory used-ticket table.
	if req.SingleUse && existing.SeedsApplied {
		return spentUploadTicketResp(existing), true, nil
	}
	// A previous StartRun may have committed the RUNNING state and then died mid-seed. Resume
	// the initialization phase instead of accepting a Run that is missing its seeded outcomes.
	resp, err := a.resumeRunInitialization(ctx, existing)
	return resp, true, err
}

// divergeStartRunOwnershipConflict rejects a StartRun that reuses an existing Run ID unless the
// Run carries the exact durable ownership marker of the same idempotent diverge operation. A
// keyless StartRun keeps the legacy resume semantics.
func divergeStartRunOwnershipConflict(st persistedRunState, req *StartRunReq) *StartRunResp {
	if req == nil || req.DivergeOperation == nil {
		return nil
	}
	requestedIdentity := strings.TrimSpace(req.DivergeOperation.OperationIdentity)
	requestedFingerprint := strings.TrimSpace(req.DivergeOperation.RequestFingerprint)
	if requestedIdentity != "" && requestedFingerprint != "" && st.DivergeOperation != nil &&
		strings.TrimSpace(st.DivergeOperation.OperationIdentity) == requestedIdentity &&
		strings.TrimSpace(st.DivergeOperation.RequestFingerprint) == requestedFingerprint {
		return nil
	}
	return &StartRunResp{
		Accepted:     false,
		RunID:        st.RunID,
		Status:       st.Status,
		ErrorCode:    ErrCodeConflict,
		StableCode:   ErrCodeConflict,
		ErrorMessage: fmt.Sprintf("run %q already exists and is not owned by this diverge operation", st.RunID),
		ErrorMeta:    &ErrorMeta{RunID: st.RunID, ActualStatus: string(st.Status)},
	}
}

func spentUploadTicketResp(st persistedRunState) *StartRunResp {
	return &StartRunResp{
		Accepted:     false,
		RunID:        st.RunID,
		Status:       st.Status,
		ErrorCode:    ErrCodeConflict,
		StableCode:   ErrCodeIdempotencyConflict,
		ErrorMessage: fmt.Sprintf("run %q was already created by a spent upload ticket", st.RunID),
		ErrorMeta:    &ErrorMeta{RunID: st.RunID, ActualStatus: string(st.Status)},
	}
}

// initializeRunState downloads the plan archive, resolves sources and builds the fresh Run state.
func (a *RunActor) initializeRunState(ctx context.Context, req *StartRunReq, runID, planKey string) (persistedRunState, *plan.LoadedArchive, *StartRunResp, error) {
	loaded, extractDir, err := a.downloadAndExtractArchive(ctx, runID, planKey, req.PlanSHA256)
	if err != nil {
		return persistedRunState{}, nil, &StartRunResp{ //nolint:nilerr // StartRun reports input failures in the RPC response
			Accepted:     false,
			RunID:        runID,
			Status:       RunStatusFailed,
			ErrorCode:    ErrCodeInvalidInput,
			ErrorMessage: err.Error(),
		}, nil
	}

	namespace := normalizeNamespace(req.Namespace)
	sources, protectedRefs, err := a.resolvePlanSources(ctx, runID, namespace, req.RunOverrides, loaded.Plan)
	if err != nil {
		return persistedRunState{}, nil, &StartRunResp{ //nolint:nilerr // StartRun reports input failures in the RPC response
			Accepted:     false,
			RunID:        runID,
			Status:       RunStatusFailed,
			ErrorCode:    ErrCodeInvalidInput,
			ErrorMessage: err.Error(),
		}, nil
	}

	ledger := gitx.NewLedger(runBranchNamespaces, protectedRefs...)
	now := a.opts.Clock()
	st := newPersistedRunState(req, runID, namespace, planKey, extractDir, sources, ledger.Snapshot(), now)
	seedPlanNodesRecursive(&st, loaded.Plan, "")
	st.Lineage = cloneDivergeLineage(req.Lineage)
	st.DivergeOperation = cloneDivergeOperationOwnership(req.DivergeOperation)
	if err := applyRunSeeds(&st, req); err != nil {
		return persistedRunState{}, nil, &StartRunResp{ //nolint:nilerr // StartRun reports input failures in the RPC response
			Accepted:     false,
			RunID:        runID,
			Status:       RunStatusFailed,
			ErrorCode:    ErrCodeInvalidInput,
			ErrorMessage: err.Error(),
		}, nil
	}
	if err := applyDivergeCandidates(&st, req.DivergeCandidates); err != nil {
		return persistedRunState{}, nil, &StartRunResp{ //nolint:nilerr // StartRun reports input failures in the RPC response
			Accepted:     false,
			RunID:        runID,
			Status:       RunStatusFailed,
			ErrorCode:    ErrCodeInvalidInput,
			ErrorMessage: err.Error(),
		}, nil
	}
	return st, loaded, nil, nil
}

func newPersistedRunState(req *StartRunReq, runID, namespace, planKey, extractDir string, sources map[string]sourceRecord, ledger gitx.LedgerSnapshot, now time.Time) persistedRunState {
	return persistedRunState{
		RunID:                 runID,
		Namespace:             namespace,
		Status:                RunStatusRunning,
		PlanBlobKey:           planKey,
		PlanSHA256:            strings.TrimSpace(req.PlanSHA256),
		BundleExtractDir:      extractDir,
		RunOverrides:          maps.Clone(req.RunOverrides),
		RequiredArch:          req.RequiredArch,
		TargetPlatform:        req.TargetPlatform,
		MaxGatekeeperReworks:  req.MaxGatekeeperReworks,
		MaxArtifactReworks:    req.MaxArtifactReworks,
		StallTimeout:          req.StallTimeout,
		WatchdogCheckInterval: req.WatchdogCheckInterval,
		Sources:               sources,
		Ledger:                ledger,
		Nodes:                 make(map[string]*nodeStateRecord),
		PublishedArtifacts:    make(map[string]artifact.PublishedArtifact),
		EvaluatedPreserves:    make(map[string]gitx.PreserveRef),
		Outputs:               make(map[string]EvaluatedOutput),
		CreatedAt:             now,
		UpdatedAt:             now,
		CreatedBy:             req.CreatedBy,
		MCPLineageDepth:       req.MCPLineageDepth,
	}
}

// installInitialRunState persists the freshly built state unless a racing StartRun already won.
func (a *RunActor) installInitialRunState(ctx context.Context, req *StartRunReq, st persistedRunState, loaded *plan.LoadedArchive) (*StartRunResp, bool, error) {
	a.mu.Lock()
	if token := divergeAdmissionToken(req); token != "" {
		abandoned, abandonedErr := a.divergeAdmissionAbandonedLocked(ctx, token)
		if abandonedErr != nil {
			a.mu.Unlock()
			return nil, false, abandonedErr
		}
		if abandoned {
			a.mu.Unlock()
			return divergeAdmissionAbandonedResp(st.RunID), true, nil
		}
	}
	// Re-check under lock in case StartRun raced with itself.
	if again, okAgain, lErr := a.loadStateLocked(ctx); lErr == nil && okAgain && again.Status != "" {
		a.mu.Unlock()
		if conflict := divergeStartRunOwnershipConflict(again, req); conflict != nil {
			return conflict, true, nil
		}
		if req.SingleUse && again.SeedsApplied {
			return spentUploadTicketResp(again), true, nil
		}
		resp, err := a.resumeRunInitialization(ctx, again)
		return resp, true, err
	}
	a.cachedArchive = loaded
	if err := a.saveStateLocked(ctx, st); err != nil {
		a.mu.Unlock()
		return nil, false, err
	}
	a.mu.Unlock()
	return nil, false, nil
}

func (a *RunActor) seedReusedNodeActorsAndMark(ctx context.Context, st persistedRunState) (persistedRunState, error) {
	if err := a.seedReusedNodeActors(ctx, st); err != nil {
		return st, err
	}
	return a.markSeedsApplied(ctx, st)
}

// resumeRunInitialization finishes a StartRun that already committed its RUNNING state but never
// completed the NodeActor seeding phase. It is idempotent: a fully initialized Run is accepted
// as-is, and a half-initialized one re-runs the seeding fan-out before anything observes it.
func (a *RunActor) resumeRunInitialization(ctx context.Context, st persistedRunState) (*StartRunResp, error) {
	admitted := st.SeedsApplied
	if !st.SeedsApplied {
		// A recovered partial upload may have been persisted before its first OperatorActor index
		// registration. Route it through the same atomic guarded UpsertRun as fresh StartRun BEFORE
		// seeding or acceptance, so a Pause All committing mid-recovery can neither omit the Run
		// from its target set nor let the retry answer 201 under the active lock.
		if resp, err := a.registerFreshRunAdmission(ctx, st); err != nil || resp != nil {
			if err != nil {
				return nil, err
			}
			a.cleanupRejectedRunAdmission(ctx)
			return resp, nil
		}
		admitted = true
		resumed, err := a.completeSeedingPhase(ctx, st)
		if err != nil {
			return nil, err
		}
		st = resumed
	}
	if gateResp, gateErr := a.systemPauseGate(ctx); gateErr != nil {
		return nil, gateErr
	} else if gateResp != nil && gateResp.Paused {
		if admitted {
			// Admission already won; preserve this Run's archive/scoped inputs and report it parked
			// instead of rejecting an admitted Run.
			return admittedParkedStartRunResp(st.RunID, st.Status), nil
		}
		return pausedStartRunResp(st.RunID, gateResp.Reason), nil
	}

	a.syncOperatorAndEvents(ctx, st)
	a.ensureReconcileReminder(ctx)
	recResp, err := a.Reconcile(ctx, &ReconcileReq{Reason: "resume_start_run"})
	if err != nil {
		return nil, err
	}
	return startRunRespFromReconcile(st.RunID, recResp, admitted), nil
}

// completeSeedingPhase finishes the NodeActor seeding phase of a Run whose initialization never
// completed and latches the marker. It is the shared recovery step of StartRun's retry path and of
// Reconcile's seeding gate, and it is idempotent: SeedReusedNode is a no-op once a node is seeded.
func (a *RunActor) completeSeedingPhase(ctx context.Context, st persistedRunState) (persistedRunState, error) {
	if st.SeedsApplied {
		return st, nil
	}
	if err := a.seedReusedNodeActors(ctx, st); err != nil {
		return st, err
	}
	return a.markSeedsApplied(ctx, st)
}

// markSeedsApplied latches the seeding phase as finished before the Run is reconciled.
func (a *RunActor) markSeedsApplied(ctx context.Context, st persistedRunState) (persistedRunState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return st, err
	}
	if !exists {
		return st, nil
	}
	if !cur.SeedsApplied {
		cur.SeedsApplied = true
		if err := a.saveStateLockedPtr(ctx, &cur); err != nil {
			return st, err
		}
	}
	return cur, nil
}

// applyRunSeeds overlays the reused upstream subgraph of a diverged Run onto the freshly seeded
// plan records: restored ledger entries, seeded node snapshots, cloned published artifacts, and
// pinned base pairs. It never dispatches anything; StartRun seeds the NodeActors afterwards.
func applyRunSeeds(st *persistedRunState, req *StartRunReq) error {
	if st == nil || req == nil {
		return nil
	}
	if err := validateNodeOverrides(st, req); err != nil {
		return err
	}
	storeNodeOverrides(st, req)
	if err := restoreSeededLedger(st, req.SeededLedgerEntries); err != nil {
		return err
	}
	if st.PublishedArtifacts == nil {
		st.PublishedArtifacts = make(map[string]artifact.PublishedArtifact)
	}
	if err := applySeededNodes(st, req.SeededNodes); err != nil {
		return err
	}
	for id, art := range req.SeededArtifacts {
		st.PublishedArtifacts[id] = art
	}
	applyPinnedNodeBases(st, req.PinnedNodeBases)
	return nil
}

func restoreSeededLedger(st *persistedRunState, entries []gitx.BranchEntry) error {
	if len(entries) == 0 {
		return nil
	}
	ledger, err := restoreLedger(st.Ledger)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		// A diverged Run only ever owns refs under its own ID. Registering a parent's ref here
		// would hand the child the authority to delete that ref on its own cleanup.
		if err := validateSeededLedgerEntryRun(st.RunID, entry); err != nil {
			return err
		}
		entry = normalizeSeededMergeBranchKind(st, entry)
		if err := ledger.Register(entry.RepoURL, entry.Branch, entry.BaseSHA, entry.Kind, entry.OwnerNode, entry.Epoch); err != nil {
			return fmt.Errorf("restore seeded ledger entry %q: %w", entry.Branch, err)
		}
	}
	st.Ledger = ledger.Snapshot()
	return nil
}

// normalizeSeededMergeBranchKind corrects a seeded merge node's work ref to its authoritative
// merge_branch ownership kind. Older diverge callers seeded every node's work ref as work_branch,
// which later collided with the merge node's own merge_branch pre-registration. Workers and
// mismatched owners keep their seeded kind so ownership conflicts stay enforced.
func normalizeSeededMergeBranchKind(st *persistedRunState, entry gitx.BranchEntry) gitx.BranchEntry {
	if st == nil || entry.Kind != gitx.KindWorkBranch {
		return entry
	}
	owner := strings.TrimSpace(entry.OwnerNode)
	if owner == "" {
		return entry
	}
	rec := st.Nodes[owner]
	if rec == nil || rec.Kind != "merge" {
		return entry
	}
	if entry.Branch != git.WorkBranchName(st.RunID, owner) {
		return entry
	}
	entry.Kind = gitx.KindMergeBranch
	return entry
}

func applySeededNodes(st *persistedRunState, seeded map[string]SeededNodeSpec) error {
	for addr, spec := range seeded {
		canon := strings.TrimSpace(addr)
		if canon == "" {
			continue
		}
		rec := ensureSeededNodeRecord(st, canon, spec)
		applySeededNodeSpec(rec, spec)
		for _, art := range spec.Artifacts {
			st.PublishedArtifacts[art.ID] = art
		}
	}
	return nil
}

func ensureSeededNodeRecord(st *persistedRunState, canon string, spec SeededNodeSpec) *nodeStateRecord {
	if rec := st.Nodes[canon]; rec != nil {
		return rec
	}
	kind := spec.Kind
	if kind == "" {
		kind = "worker"
	}
	parentCanon, dynamicKey := resolveDynamicParent(canon, st.Nodes)
	rec := &nodeStateRecord{
		Address:           canon,
		CanonicalAddress:  canon,
		Kind:              kind,
		ParentDynamicAddr: parentCanon,
		DynamicKey:        dynamicKey,
		CurrentEpoch:      1,
		MergeEpoch:        1,
	}
	st.Nodes[canon] = rec
	return rec
}

func applySeededNodeSpec(rec *nodeStateRecord, spec SeededNodeSpec) {
	if spec.Kind != "" {
		rec.Kind = spec.Kind
	}
	rec.Status = spec.Status
	if rec.Status == "" {
		rec.Status = StatusSucceeded
	}
	if rec.CurrentEpoch == 0 {
		rec.CurrentEpoch = 1
	}
	rec.BasedSource = spec.BasedSource
	rec.BaseSHA = spec.BaseSHA
	rec.RepoURL = spec.RepoURL
	rec.WorkBranch = spec.WorkBranch
	if rec.Kind == "worker" && strings.TrimSpace(spec.WorkBranch) != "" && rec.CandidateBranch == "" {
		// A reused node was seeded from an already-published pair on the shared work ref; it
		// owns no epoch-scoped candidate, so merge sources must fetch the confirmed work ref.
		rec.CandidateBranch = spec.WorkBranch
	}
	rec.CommitSHA = spec.CommitSHA
	rec.Result = spec.Result
	rec.Artifacts = slices.Clone(spec.Artifacts)
	rec.DynamicExpanded = spec.DynamicExpanded
	rec.DynamicKeys = slices.Clone(spec.DynamicKeys)
	rec.DynamicElements = maps.Clone(spec.DynamicElements)
	rec.ModuleOutputs = maps.Clone(spec.ModuleOutputs)
	rec.ReusedFrom = cloneReusedNodeOrigin(spec.ReusedFrom)
}

func applyPinnedNodeBases(st *persistedRunState, bases map[string]PinnedBaseSpec) {
	for addr, base := range bases {
		canon := strings.TrimSpace(addr)
		if canon == "" {
			continue
		}
		rec := ensurePinnedNodeRecord(st, canon)
		rec.BasedSource = base.BasedSource
		rec.BaseSHA = base.BaseSHA
		if base.RepoURL != "" {
			rec.RepoURL = base.RepoURL
		}
		// Latch the seeded pair so reconcile never re-derives the ref from the plan and tears it
		// away from the SHA it was pinned to.
		rec.BasePairPinned = strings.TrimSpace(base.BaseSHA) != ""
	}
}

// ensurePinnedNodeRecord resolves the record a pinned base applies to, initializing an absent
// dynamic instance exactly like the dynamic_worker expansion does. Without the aggregate metadata
// the instance would be detached from its parent: dependency gating, locate scope, module
// resolution and the parent's fan-in all key off ParentDynamicAddr.
func ensurePinnedNodeRecord(st *persistedRunState, canon string) *nodeStateRecord {
	if rec, ok := st.Nodes[canon]; ok {
		return rec
	}
	parentCanon, dynamicKey := resolveDynamicParent(canon, st.Nodes)
	rec := &nodeStateRecord{
		Address:           canon,
		CanonicalAddress:  canon,
		Kind:              "worker",
		ParentDynamicAddr: parentCanon,
		DynamicKey:        dynamicKey,
		Status:            StatusPending,
		CurrentEpoch:      1,
		MergeEpoch:        1,
	}
	if parentCanon != "" {
		if parent, ok := st.Nodes[parentCanon]; ok {
			rec.Address = fmt.Sprintf("%s[%s]", parent.Address, dynamicKey)
			rec.ModulePath = parent.ModulePath
			rec.DependsOn = []string{parentCanon}
		}
	}
	st.Nodes[canon] = rec
	return rec
}

// validateSeededLedgerEntryRun rejects a seeded ledger entry whose ref is not one of the new Run's
// own deterministic branch names for the declared kind.
func validateSeededLedgerEntryRun(runID string, entry gitx.BranchEntry) error {
	runSeg := gitx.RunBranchSegment(runID)
	branch := strings.TrimSpace(entry.Branch)
	if branch == "" {
		return errors.New("seeded ledger entry requires a branch")
	}
	var prefix string
	switch entry.Kind {
	case gitx.KindBaseBranch:
		prefix = "sofa/base/" + runSeg + "/"
	case gitx.KindCheckpointBranch:
		prefix = "sofa/ckpt/" + runSeg + "/"
	case gitx.KindWorkBranch, gitx.KindMergeBranch:
		prefix = "sofa/work/" + runSeg + "/"
	case gitx.KindCandidateBranch:
		prefix = "sofa/candidate/" + runSeg + "/"
	default:
		return fmt.Errorf("seeded ledger entry %q has unsupported kind %q", branch, entry.Kind)
	}
	if !strings.HasPrefix(branch, prefix) {
		return fmt.Errorf("%w: seeded ledger entry %q is not owned by run %q (expected prefix %q)",
			gitx.ErrBranchOwnershipConflict, branch, runID, prefix)
	}
	return nil
}

// seedReusedNodeActors pushes every reused worker snapshot into its NodeActor so a diverged Run
// never re-executes upstream work. The fan-out is bounded to keep the Actor mesh from serializing
// dozens of remote calls.
func (a *RunActor) seedReusedNodeActors(ctx context.Context, st persistedRunState) error {
	if a.opts.NodeController == nil || len(st.Nodes) == 0 {
		return nil
	}
	type seedTarget struct {
		canon string
		rec   *nodeStateRecord
	}
	targets := make([]seedTarget, 0, len(st.Nodes))
	for canon, rec := range st.Nodes {
		if rec == nil || rec.ReusedFrom == nil || rec.Kind != "worker" {
			continue
		}
		targets = append(targets, seedTarget{canon: canon, rec: rec})
	}
	if len(targets) == 0 {
		return nil
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].canon < targets[j].canon })

	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(8)
	for _, target := range targets {
		target := target
		group.Go(func() error {
			req := &SeedReusedNodeReq{
				RunID:       st.RunID,
				NodeAddr:    target.canon,
				BasedSource: target.rec.BasedSource,
				BaseSHA:     target.rec.BaseSHA,
				CommitSHA:   target.rec.CommitSHA,
				Result:      target.rec.Result,
				Artifacts:   slices.Clone(target.rec.Artifacts),
				ReusedFrom:  *target.rec.ReusedFrom,
			}
			resp, err := a.opts.NodeController.SeedReusedNode(groupCtx, st.RunID, target.canon, req)
			if err != nil {
				return fmt.Errorf("seed reused node %s: %w", target.canon, err)
			}
			if resp == nil {
				return fmt.Errorf("seed reused node %s: empty response", target.canon)
			}
			if resp.Seeded || resp.AlreadySeeded {
				return nil
			}
			if resp.Epoch > 1 {
				// The node already advanced past its initialization epoch, so the seed is obsolete
				// by design: the rerun owns the node now and must not be converted back to a reuse.
				return nil
			}
			return fmt.Errorf("seed reused node %s was refused at epoch %d (status %s)",
				target.canon, resp.Epoch, resp.Status)
		})
	}
	return group.Wait()
}

func (a *RunActor) downloadAndExtractArchive(ctx context.Context, runID, planKey, expectedSHA string) (*plan.LoadedArchive, string, error) {
	if a.opts.BlobStore == nil {
		return nil, "", errors.New("blob store is required to load .sofaplan")
	}
	rc, _, err := a.opts.BlobStore.Get(ctx, planKey, strings.TrimSpace(expectedSHA))
	if err != nil {
		return nil, "", fmt.Errorf("fetch plan %q from blob store: %w", planKey, err)
	}
	defer func() { _ = rc.Close() }()

	tmpFile, err := os.CreateTemp("", "sofa-plan-*.sofaplan")
	if err != nil {
		return nil, "", fmt.Errorf("create temp plan file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}()

	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmpFile, hasher), rc); err != nil {
		return nil, "", fmt.Errorf("stream plan %q: %w", planKey, err)
	}
	if err := tmpFile.Close(); err != nil {
		return nil, "", fmt.Errorf("close temp plan file: %w", err)
	}
	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if exp := strings.TrimSpace(expectedSHA); exp != "" && !strings.EqualFold(actualSHA, exp) {
		return nil, "", fmt.Errorf("plan sha256 mismatch: expected %s, got %s", exp, actualSHA)
	}

	cacheRoot := strings.TrimSpace(a.opts.BundleCacheRoot)
	if cacheRoot == "" {
		cacheRoot = filepath.Join(os.TempDir(), "sofa-bundles")
	}
	extractDir := filepath.Join(cacheRoot, sanitizePathSegment(runID)+"-"+actualSHA[:12])
	loaded, err := plan.LoadArchive(tmpPath, extractDir, plan.LoadArchiveOptions{})
	if err != nil {
		return nil, "", fmt.Errorf("load plan archive: %w", err)
	}
	return loaded, extractDir, nil
}

func (a *RunActor) ensureArchiveLoaded(ctx context.Context, st persistedRunState) (*plan.LoadedArchive, error) {
	a.mu.Lock()
	cached := a.cachedArchive
	a.mu.Unlock()
	if cached != nil && cached.Plan != nil {
		return cached, nil
	}
	loaded, _, err := a.downloadAndExtractArchive(ctx, st.RunID, st.PlanBlobKey, st.PlanSHA256)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	if a.cachedArchive == nil {
		a.cachedArchive = loaded
	} else {
		loaded = a.cachedArchive
	}
	a.mu.Unlock()
	return loaded, nil
}

// SourceRecord is one resolved source declaration. It is exported so hosts and integration tests
// can inspect the control plane's source resolution without reaching into actor state.
type SourceRecord = sourceRecord

// ResolvePlanSources resolves every source block of a plan through the configured config manager
// and Git adapter. It is a thin exported delegate of the production startup path.
func (a *RunActor) ResolvePlanSources(
	ctx context.Context,
	runID, namespace string,
	runOverrides map[string]string,
	root *plan.Plan,
) (map[string]SourceRecord, []gitx.SourceRef, error) {
	return a.resolvePlanSources(ctx, runID, namespace, runOverrides, root)
}

func (a *RunActor) resolvePlanSources(
	ctx context.Context,
	runID, namespace string,
	runOverrides map[string]string,
	root *plan.Plan,
) (map[string]sourceRecord, []gitx.SourceRef, error) {
	out := make(map[string]sourceRecord)
	refs := make([]gitx.SourceRef, 0)
	var collect func(p *plan.Plan, prefix string) error
	collect = func(p *plan.Plan, prefix string) error {
		if p == nil {
			return nil
		}
		for _, n := range p.Nodes() {
			canon := canonicalForNode(n, prefix)
			switch n.Kind {
			case "source":
				rec, ref, err := a.resolvePlanSourceNode(ctx, runID, namespace, runOverrides, canon, n)
				if err != nil {
					return err
				}
				out[canon] = rec
				refs = append(refs, ref)
			case "module":
				if n.Module != nil && n.Module.Plan != nil {
					if err := collect(n.Module.Plan, canon); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if err := collect(root, ""); err != nil {
		return nil, nil, err
	}
	return out, refs, nil
}

func (a *RunActor) resolvePlanSourceNode(
	ctx context.Context,
	runID, namespace string,
	runOverrides map[string]string,
	canon string,
	n plan.NodeSpec,
) (sourceRecord, gitx.SourceRef, error) {
	urlStr := readCtyStringAttr(n.Config, "url")
	branch := readCtyStringAttr(n.Config, "branch")
	tokenRef := readOptionalCtyStringPtr(n.Config, "token_ref")
	sshKeyRef := readOptionalCtyStringPtr(n.Config, "ssh_key_ref")
	auth, err := a.resolveSourceAuth(ctx, runID, namespace, runOverrides, canon, tokenRef, sshKeyRef)
	if err != nil {
		return sourceRecord{}, gitx.SourceRef{}, err
	}
	commitSHA, err := a.opts.GitAdapter.ResolveBranchSHA(ctx, urlStr, branch, auth)
	if err != nil {
		return sourceRecord{}, gitx.SourceRef{}, fmt.Errorf("resolve source %s (%s@%s): %w", canon, urlStr, branch, err)
	}
	return sourceRecord{
		Address:          n.Address,
		CanonicalAddress: canon,
		Name:             nodeSimpleName(n),
		URL:              urlStr,
		Branch:           branch,
		CommitSHA:        commitSHA,
		TokenRef:         tokenRef,
		SSHKeyRef:        sshKeyRef,
	}, gitx.SourceRef{URL: urlStr, Branch: branch}, nil
}

func (a *RunActor) resolveSourceAuth(
	ctx context.Context,
	runID, namespace string,
	runOverrides map[string]string,
	canon string,
	tokenRef, sshKeyRef *string,
) (git.AuthConfig, error) {
	auth := git.AuthConfig{TokenRef: tokenRef, SSHKeyRef: sshKeyRef}
	var envKeys []string
	if tokenRef != nil {
		envKeys = append(envKeys, *tokenRef)
	}
	if sshKeyRef != nil {
		envKeys = append(envKeys, *sshKeyRef)
	}
	if len(envKeys) == 0 || a.opts.ConfigManager == nil {
		return auth, nil
	}
	resolved, err := a.opts.ConfigManager.ResolveForNode(ctx, &actorcfg.ResolveForNodeReq{
		RunID:        runID,
		Namespace:    namespace,
		RunOverrides: runOverrides,
		Keys:         envKeys,
	})
	if err != nil {
		return git.AuthConfig{}, fmt.Errorf("resolve source credentials for %s: %w", canon, err)
	}
	if len(resolved.MissingKeys) > 0 {
		return git.AuthConfig{}, fmt.Errorf("missing source credentials for %s: %s", canon, strings.Join(resolved.MissingKeys, ", "))
	}
	if tokenRef != nil {
		v := resolved.Values[*tokenRef]
		auth.TokenRef = &v
	}
	if sshKeyRef != nil {
		v := resolved.Values[*sshKeyRef]
		auth.SSHKeyRef = &v
	}
	return auth, nil
}

// dagEdgeKinds lists the only plan kinds that form DAG vertices. Every other kind (sources,
// sandboxes, harnesses, model providers, tools, MCP servers, actions, traps) is a declarative
// resource resolved at plan time, so it can never be an upstream edge of the exported topology.
var dagEdgeKinds = map[string]struct{}{
	"worker":            {},
	"dynamic_worker":    {},
	"serialized_worker": {},
	"merge":             {},
	"module":            {},
	"preserve":          {},
}

// dependsOnForPlanNode derives the canonical, sorted, deduplicated upstream edge list of a single
// plan node. plan.NodeSpec.Dependencies holds addresses local to p, so each dependency is
// re-canonicalized with the prefix of the plan that declares it; child module plans always carry
// their module host address as the prefix.
func dependsOnForPlanNode(p *plan.Plan, n plan.NodeSpec, modulePrefix string) []string {
	if p == nil {
		return nil
	}
	// An empty Dependencies list must still reach the module-root injection below: a child-module
	// root with no in-module upstream is entered through its module host exactly like one whose
	// dependencies were all filtered out for being non-DAG resources.
	local := make(map[string]plan.NodeSpec, len(p.Nodes()))
	for _, candidate := range p.Nodes() {
		local[candidate.Address] = candidate
	}
	self := canonicalForNode(n, modulePrefix)
	edges := make([]string, 0, len(n.Dependencies))
	for _, dep := range n.Dependencies {
		depNode, ok := local[dep]
		if !ok {
			continue
		}
		if _, isVertex := dagEdgeKinds[depNode.Kind]; !isVertex {
			continue
		}
		canon := canonicalForNode(depNode, modulePrefix)
		if canon == self {
			continue
		}
		edges = append(edges, canon)
	}
	if len(edges) == 0 {
		if modulePrefix == "" {
			return nil
		}
		// A child-module node with no in-module upstream is entered through its module host.
		return []string{modulePrefix}
	}
	slices.Sort(edges)
	return slices.Compact(edges)
}

func seedPlanNodesRecursive(st *persistedRunState, p *plan.Plan, modulePrefix string) {
	if p == nil {
		return
	}
	for _, n := range p.Nodes() {
		canon := canonicalForNode(n, modulePrefix)
		switch n.Kind {
		case "worker", "dynamic_worker", "serialized_worker", "merge", "module", "preserve":
			if _, exists := st.Nodes[canon]; !exists {
				epoch := uint64(1)
				if n.Kind != "worker" {
					epoch = 0
				}
				st.Nodes[canon] = &nodeStateRecord{
					Address:          n.Address,
					CanonicalAddress: canon,
					Kind:             n.Kind,
					ModulePath:       modulePrefix,
					DependsOn:        dependsOnForPlanNode(p, n, modulePrefix),
					Status:           StatusPending,
					CurrentEpoch:     epoch,
					MergeEpoch:       1,
				}
			}
			if n.Kind == "module" && n.Module != nil && n.Module.Plan != nil {
				seedPlanNodesRecursive(st, n.Module.Plan, canon)
			}
		case "action", "trap":
			// action and trap blocks are pure declarative resources (Stage 5 slice 050 §3.1 and
			// slice 051 §3.2): they never own a nodeStateRecord or a NodeActor and are only
			// executed through the `after` chain of a worker/dynamic_worker/merge host.
		}
	}
}

// RegisterManagedBranch enforces Run-level gitx.Ledger protected-source and ownership invariants.
func (a *RunActor) RegisterManagedBranch(ctx context.Context, req *RegisterManagedBranchReq) (*RegisterManagedBranchResp, error) {
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	if req == nil {
		return &RegisterManagedBranchResp{OK: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: "request is nil"}, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &RegisterManagedBranchResp{OK: false, ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if active, fenceErr := a.divergeAdmissionFenceActiveLocked(ctx); fenceErr != nil {
		return nil, fenceErr
	} else if active {
		return &RegisterManagedBranchResp{
			OK:           false,
			ErrorCode:    ErrCodeConflict,
			ErrorMessage: divergeAdmissionFenceMessage,
		}, nil
	}
	if rerunEventFenceRejects(&st, req.NodeAddr, req.Epoch) {
		// A reset-fenced outbox delivery is acknowledged but never merged into the authoritative
		// ledger. The NodeActor can then discard it without reviving a branch from the old epoch.
		return &RegisterManagedBranchResp{OK: true}, nil
	}
	ledger, lErr := restoreLedger(st.Ledger)
	if lErr != nil {
		return &RegisterManagedBranchResp{OK: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: lErr.Error()}, nil
	}
	if branchAlreadyDeleted(&st, req.RepoURL, req.Branch) {
		return &RegisterManagedBranchResp{OK: true}, nil
	}
	// A replay of an already-settled registration must be a no-op success: the node outbox and the
	// RelayBus both redeliver, and a redelivery must never look like a conflict.
	if existing, ok := ledger.Lookup(req.RepoURL, req.Branch); ok {
		if existing.Epoch > req.Epoch || sameBranchRegistration(existing, req) {
			return &RegisterManagedBranchResp{OK: true}, nil
		}
	}
	if err := ledger.Register(req.RepoURL, req.Branch, req.BaseSHA, req.Kind, req.NodeAddr, req.Epoch); err != nil {
		return &RegisterManagedBranchResp{
			OK:           false,
			ErrorCode:    mapGitLedgerErrorCode(err),
			ErrorMessage: err.Error(),
		}, nil
	}
	st.Ledger = ledger.Snapshot()
	if err := a.saveStateLocked(ctx, st); err != nil {
		return nil, err
	}
	return &RegisterManagedBranchResp{OK: true}, nil
}

func mapGitLedgerErrorCode(err error) string {
	switch {
	case errors.Is(err, gitx.ErrProtectedSourceBranch):
		return ErrCodeProtectedSourceBranch
	case errors.Is(err, gitx.ErrBranchOwnershipConflict):
		return ErrCodeBranchOwnershipConflict
	case errors.Is(err, gitx.ErrInvalidBaseSHA):
		return ErrCodeInvalidBaseSHA
	default:
		return ErrCodeInvalidInput
	}
}

// sameBranchRegistration reports whether an outbox redelivery matches the entry already recorded in
// the ledger field by field, which makes the redelivery an idempotent no-op instead of a conflict.
func sameBranchRegistration(existing gitx.BranchEntry, req *RegisterManagedBranchReq) bool {
	return existing.Epoch == req.Epoch &&
		existing.BaseSHA == req.BaseSHA &&
		existing.Kind == req.Kind &&
		existing.OwnerNode == req.NodeAddr
}

// mergeBranchEntriesIntoLedgerLocked merges a node's locally registered branches into the
// authoritative run ledger. The merge is monotonic: entries older than what the ledger already
// knows, and exact repeats, are skipped, so an out-of-order or duplicated node snapshot can never
// roll the ledger back or raise a false ownership conflict.
func mergeBranchEntriesIntoLedgerLocked(st *persistedRunState, entries []RefEntry) bool {
	if st == nil || len(entries) == 0 {
		return false
	}
	ledger, err := restoreLedger(st.Ledger)
	if err != nil {
		return false
	}
	changed := false
	for _, entry := range entries {
		if !entry.Registered || branchAlreadyDeleted(st, entry.RepoURL, entry.Branch) {
			continue
		}
		if existing, ok := ledger.Lookup(entry.RepoURL, entry.Branch); ok {
			if entry.Epoch < existing.Epoch {
				continue
			}
			if entry.Epoch == existing.Epoch && entry.BaseSHA == existing.BaseSHA {
				continue
			}
		}
		if regErr := ledger.Register(entry.RepoURL, entry.Branch, entry.BaseSHA, gitx.BranchKind(entry.Kind), entry.OwnerNode, entry.Epoch); regErr != nil {
			continue
		}
		changed = true
	}
	if !changed {
		return false
	}
	st.Ledger = ledger.Snapshot()
	return true
}

type dispatchNodeAction struct {
	canonAddr      string
	taskID         string
	candidateID    string
	req            *StartOrResumeReq
	generation     uint64
	controlVersion uint64
	epoch          uint64
	resume         *NibResumeRequest
	reauthorize    bool
}

// anchorCapableGit is the narrow consumer-boundary surface a RunActor needs to publish the durable
// anti-GC base anchor. It is deliberately not part of git.GitAdapter so host-only fakes of the wider
// interface keep compiling, and a RunActor refuses to dispatch a pinned base when its adapter does
// not implement it.
type anchorCapableGit interface {
	AnchorBranchAtCommit(ctx context.Context, repoURL, commitSHA, targetBranch, expectedOldSHA string, auth git.AuthConfig) error
}

// baseAnchorAction publishes one `sofa/base/<run>/<node>` anchor after the actor lock is released.
type baseAnchorAction struct {
	canonAddr string
	repoURL   string
	baseSHA   string
	anchorRef string
	// expectedOldSHA is the tip the ledger authorised a re-pin to move away from. It makes the
	// publication a compare-and-swap instead of an unconditional overwrite.
	expectedOldSHA string
	auth           git.AuthConfig
}

type enqueueMergeAction struct {
	mergeCanonAddr string
	sourceCanon    string
	sourceEpoch    uint64
	mergeEpoch     uint64
	repoURL        string
	targetBranch   string
	sharedTarget   bool
	recovery       bool
	req            *mergeapi.EnqueueCandidateReq
}

type mergeReworkAdvanceAction struct {
	mergeCanonAddr string
	sourceCanon    string
	targetEpoch    uint64
	baseSHA        string
	basedSource    string
	reason         string
}

// mergeRecoverAction asks a target MergeActor to reconcile a cold snapshot. The
// RunActor collects it under its own lock but executes it outside, so the
// cross-actor RPC never extends the critical section.
type mergeRecoverAction struct {
	repoURL        string
	targetBranch   string
	mergeCanonAddr string
}

type cancelMergeAction struct {
	repoURL      string
	targetBranch string
	req          *mergeapi.CancelByRunReq
}

// pausingTickActions are the RPCs one PAUSING reconcile tick wants to perform after a.mu is
// released. A tick either re-asks the in-flight workers to hand in (resend) or force-terminates
// them because the pause grace window expired (force).
type pausingTickActions struct {
	force       bool
	resendNodes []string
	forceNodes  []string
	forceMerges []cancelMergeAction
}

type fallbackAdvanceAction struct {
	runID           string
	triggerNodeAddr string
	targetNodeAddr  string
	sourceEpoch     uint64
	expectedEpoch   uint64
	reason          string
	resetNodeAddrs  []string
	cancelMerges    []fallbackCancelMerge
}

// Reconcile evaluates the Run DAG non-blockingly and dispatches ready workers & streaming merges.
// reconcileTotals accumulates the dispatch/enqueue counters of one Reconcile call.
type reconcileTotals struct {
	dispatched int
	enqueued   int
}

// reconcilePass carries the state and plan of one planning pass.
type reconcilePass struct {
	st     persistedRunState
	loaded *plan.LoadedArchive
}

func (a *RunActor) Reconcile(ctx context.Context, req *ReconcileReq) (*ReconcileResp, error) {
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	if resp, handled, err := a.enterReconcile(ctx); handled {
		return resp, err
	}
	defer a.exitReconcile(ctx, req)
	a.installFencedDecisionClient()

	blocked, resp, err := a.resumePendingRerun(ctx)
	if err != nil {
		return nil, err
	}
	if blocked {
		return resp, nil
	}
	blocked, resp, err = a.resumePendingSupersededNibCancels(ctx)
	if err != nil {
		return nil, err
	}
	if blocked {
		return resp, nil
	}

	var totals reconcileTotals
	var lastSt persistedRunState

	// Drive every durable publication before planning so a restart that lost the
	// in-memory callbacks can still release this pass.
	a.advancePendingPublications(ctx)

	for {
		// Poll answered human traps each iteration: a coalesced wake lands after the first poll.
		a.reconcileNibHumanTrapAnswers(ctx)
		st, resp, err := a.loadReconcileLoopState(ctx)
		if err != nil {
			return nil, err
		}
		if resp != nil {
			return resp, nil
		}
		lastSt = st
		if (st.Status != RunStatusPaused || !st.ResumeQueued) &&
			(st.PendingRunProjection != nil || a.pendingProjection.Load() != nil) {
			st = a.retryPendingRunProjection(ctx, st)
			lastSt = st
		}

		preResp, action, err := a.reconcilePreDispatch(ctx, st, totals)
		if err != nil {
			return nil, err
		}
		switch action {
		case reconcilePreStepReturn:
			return preResp, nil
		case reconcilePreStepContinue:
			continue
		}

		it, err := a.runReconcileIteration(ctx, req, st, &totals)
		if err != nil {
			return nil, err
		}
		if it.done != nil {
			return it.done, nil
		}
		if it.last.RunID != "" {
			lastSt = it.last
		}
		if !it.wake {
			break
		}
	}

	return &ReconcileResp{
		RunID:           lastSt.RunID,
		Status:          lastSt.Status,
		DispatchedNodes: totals.dispatched,
		EnqueuedMerges:  totals.enqueued,
	}, nil
}

type pendingRerunWork struct {
	runID   string
	cascade pendingRerunCascade
}

type reconcilePreStep int

const (
	reconcilePreStepProceed reconcilePreStep = iota
	reconcilePreStepContinue
	reconcilePreStepReturn
)

// reconcilePreDispatch applies the paused/queued-resume and durable global-pause gates before any
// dispatch, returning a terminal response, a directive to continue the loop, or a clean proceed.
func (a *RunActor) reconcilePreDispatch(
	ctx context.Context,
	st persistedRunState,
	totals reconcileTotals,
) (*ReconcileResp, reconcilePreStep, error) {
	if st.Status == RunStatusPaused && st.ResumeQueued {
		// A ResumeRun that arrived while the run was still PAUSING is applied here, in an owned
		// reconcile turn: the settle that parked the run and the resume can never interleave.
		resp, progressed, err := a.reconcileQueuedResume(ctx, st, totals)
		if err != nil {
			return nil, reconcilePreStepProceed, err
		}
		if progressed {
			return nil, reconcilePreStepContinue, nil
		}
		return resp, reconcilePreStepReturn, nil
	}
	if (isTerminalRunStatus(st.Status) && !hasPendingForceAccept(st)) || st.Status == RunStatusPaused || st.Status == RunStatusDeleting {
		return a.haltedReconcileResp(ctx, st, totals), reconcilePreStepReturn, nil
	}
	// A pause that commits between StartRun admission and the asynchronous PauseRun RPC must never
	// let this run dispatch.
	fenceResp, fenceErr := a.reconcileGlobalPauseFence(ctx, st)
	if fenceErr != nil {
		return nil, reconcilePreStepProceed, fenceErr
	}
	if fenceResp != nil {
		return fenceResp, reconcilePreStepReturn, nil
	}
	return nil, reconcilePreStepProceed, nil
}

func (a *RunActor) reconcileQueuedResume(
	ctx context.Context,
	st persistedRunState,
	totals reconcileTotals,
) (*ReconcileResp, bool, error) {
	progressed, err := a.applyQueuedResume(ctx)
	if err != nil {
		return nil, false, err
	}
	if !progressed {
		return a.haltedReconcileResp(ctx, st, totals), false, nil
	}
	// A mount refresh applied by applyQueuedResume may have recorded a new superseded-task
	// retirement obligation; drain it before the reconcile loop can plan or dispatch.
	blocked, resp, err := a.resumePendingSupersededNibCancels(ctx)
	if err != nil {
		return nil, false, err
	}
	if blocked {
		return resp, false, nil
	}
	return nil, true, nil
}

func (a *RunActor) reconcileGlobalPauseFence(
	ctx context.Context,
	st persistedRunState,
) (*ReconcileResp, error) {
	if st.Status == RunStatusPausing {
		return nil, nil
	}
	gateResp, gateErr := a.systemPauseGate(ctx)
	if gateErr != nil {
		return nil, gateErr
	}
	if gateResp == nil || !gateResp.Paused {
		return nil, nil
	}
	return &ReconcileResp{
		RunID:        st.RunID,
		Status:       st.Status,
		ErrorCode:    ErrCodeSystemPaused,
		ErrorMessage: "system is globally paused; reconcile is fenced until SystemResume",
	}, nil
}

// durableGlobalPauseActive reads the durable global pause lock at a side-effect admission
// boundary. OperatorActor commits the lock inside its own actor turn before issuing the
// asynchronous per-Run pause RPC, so rechecking here serializes fresh task/merge/after admission
// against that commit: a pause committed before this read always fences the side effect.
func (a *RunActor) durableGlobalPauseActive(ctx context.Context) (bool, error) {
	gateResp, gateErr := a.systemPauseGate(ctx)
	if gateErr != nil {
		return false, gateErr
	}
	return gateResp != nil && gateResp.Paused, nil
}

type pendingRerunStep struct {
	blocked bool
	resp    *ReconcileResp
}

// resumePendingRerun completes the durable side-effect phase of RerunNode before normal planning.
// Each successful action is checkpointed independently so a cold restart retries only unfinished
// work. This method owns no acceptance turn lock: it is entered by a separate Reconcile wake.
func (a *RunActor) resumePendingRerun(ctx context.Context) (bool, *ReconcileResp, error) {
	for {
		work, step, err := a.loadPendingRerunWork(ctx)
		if err != nil {
			return true, nil, err
		}
		if step != nil {
			return step.blocked, step.resp, nil
		}
		step, err = a.advancePendingRerun(ctx, work)
		if err != nil {
			return true, nil, err
		}
		if step != nil {
			return step.blocked, step.resp, nil
		}
	}
}

// loadPendingRerunWork snapshots the next pending action while holding the actor lock.
func (a *RunActor) loadPendingRerunWork(ctx context.Context) (*pendingRerunWork, *pendingRerunStep, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !exists {
		return nil, &pendingRerunStep{
			blocked: true,
			resp:    &ReconcileResp{RunID: a.runIDFallback(""), ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"},
		}, nil
	}
	if st.Status == RunStatusDeleting || st.Status == RunStatusDeleted {
		if st.PendingRerun != nil {
			st.PendingRerun = nil
			if saveErr := a.saveStateLocked(ctx, st); saveErr != nil {
				return nil, nil, saveErr
			}
		}
		return nil, &pendingRerunStep{
			blocked: true,
			resp:    &ReconcileResp{RunID: st.RunID, Status: st.Status},
		}, nil
	}
	pending := st.PendingRerun
	if pending == nil {
		return nil, &pendingRerunStep{}, nil
	}
	work := &pendingRerunWork{runID: st.RunID, cascade: *pending}
	work.cascade.CancelMerges = slices.Clone(pending.CancelMerges)
	work.cascade.ResetNodes = slices.Clone(pending.ResetNodes)
	return work, nil, nil
}

// advancePendingRerun applies exactly one durable action from the snapshot.
func (a *RunActor) advancePendingRerun(ctx context.Context, work *pendingRerunWork) (*pendingRerunStep, error) {
	switch {
	case len(work.cascade.CancelMerges) > 0:
		return a.cancelPendingRerunMerge(ctx, work)
	case len(work.cascade.ResetNodes) == 0:
		return a.finishPendingRerunWork(ctx, work)
	default:
		return a.resetPendingRerunNode(ctx, work)
	}
}

func (a *RunActor) cancelPendingRerunMerge(ctx context.Context, work *pendingRerunWork) (*pendingRerunStep, error) {
	action := work.cascade.CancelMerges[0]
	stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	resp, cancelErr := a.opts.MergeController.CancelByRun(
		stepCtx,
		action.RepoURL,
		action.TargetBranch,
		&action.Request,
	)
	cancelStep()
	if cancelErr != nil || resp == nil {
		if cancelErr == nil {
			cancelErr = errors.New("rerun merge cancellation returned no response")
		}
		return a.pendingRerunRetryStep(ctx, work.cascade.TargetAddr, cancelErr)
	}
	if err := a.consumePendingRerunCancel(ctx, work.cascade.Sequence); err != nil {
		return nil, err
	}
	return nil, nil
}

func (a *RunActor) finishPendingRerunWork(ctx context.Context, work *pendingRerunWork) (*pendingRerunStep, error) {
	completed, err := a.finishPendingRerun(ctx, work.cascade.Sequence)
	if err != nil {
		return nil, err
	}
	a.syncOperatorAndEvents(ctx, completed)
	return &pendingRerunStep{}, nil
}

func (a *RunActor) resetPendingRerunNode(ctx context.Context, work *pendingRerunWork) (*pendingRerunStep, error) {
	action := work.cascade.ResetNodes[0]
	var resp *ResetForRerunResp
	switch {
	case a.opts.NodeController != nil:
		stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		var resetErr error
		resp, resetErr = a.opts.NodeController.ResetForRerun(
			stepCtx,
			work.runID,
			action.NodeAddr,
			&action.Request,
		)
		cancelStep()
		if resetErr != nil || resp == nil {
			if resetErr == nil {
				resetErr = errors.New("rerun node reset returned no response")
			}
			return a.pendingRerunRetryStep(ctx, work.cascade.TargetAddr, resetErr)
		}
	case strings.TrimSpace(action.NibTaskID) != "":
		if cancelErr := a.cancelSupersededNibTask(ctx, work.cascade.TargetAddr, action); cancelErr != nil {
			return a.pendingRerunRetryStep(ctx, work.cascade.TargetAddr, cancelErr)
		}
	}
	state, err := a.consumePendingRerunReset(ctx, work.cascade.Sequence, action, resp)
	if err != nil {
		return nil, err
	}
	a.clearAfterStepsMirror(ctx, state, action.NodeAddr)
	return nil, nil
}

// cancelSupersededNibTask cancels the old nib task identity captured before the rerun reset
// advanced the worker generation. A missing bridge has nothing to cancel; nib treats a missing
// task as an idempotent tombstone, so retrying after a lost reply is safe.
func (a *RunActor) cancelSupersededNibTask(ctx context.Context, targetAddr string, action pendingRerunReset) error {
	return a.cancelSupersededNibTaskWithReason(ctx, pendingSupersededNibCancel{
		NodeAddr:          targetAddr,
		NibTaskID:         action.NibTaskID,
		NibGeneration:     action.NibGeneration,
		NibControlVersion: action.NibControlVersion,
	}, "rerun:"+targetAddr)
}

func (a *RunActor) cancelSupersededNibTaskWithReason(ctx context.Context, action pendingSupersededNibCancel, reason string) error {
	bridge := a.nibBridge()
	if bridge == nil || strings.TrimSpace(action.NibTaskID) == "" {
		return nil
	}
	stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	defer cancelStep()
	controlVersion := action.NibControlVersion
	current, getErr := bridge.GetTask(stepCtx, action.NibTaskID, action.NibGeneration)
	if getErr != nil && !isNibTaskNotFound(getErr) {
		return fmt.Errorf("run: inspect superseded nib task %s: %w", action.NibTaskID, getErr)
	}
	if getErr == nil && current != nil && current.Found {
		if current.Status == model.TaskStatusCanceled {
			return nil
		}
		controlVersion = current.ControlVersion + 1
	}
	_, err := bridge.Cancel(
		stepCtx,
		action.NibTaskID,
		action.NibGeneration,
		controlVersion,
		reason,
	)
	if err != nil && !isNibTaskNotFound(err) {
		return fmt.Errorf("run: cancel superseded nib task %s: %w", action.NibTaskID, err)
	}
	return nil
}

func (a *RunActor) loadPendingSupersededNibCancel(ctx context.Context) (pendingSupersededNibCancel, string, RunStatus, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return pendingSupersededNibCancel{}, "", "", false, err
	}
	if !exists {
		return pendingSupersededNibCancel{}, "", "", false, nil
	}
	if st.Status == RunStatusDeleted {
		if len(st.PendingSupersededNibCancels) > 0 {
			st.PendingSupersededNibCancels = nil
			if saveErr := a.saveStateLocked(ctx, st); saveErr != nil {
				return pendingSupersededNibCancel{}, "", "", false, saveErr
			}
		}
		return pendingSupersededNibCancel{}, st.RunID, st.Status, false, nil
	}
	if st.Status == RunStatusDeleting {
		// Delete cleanup owns retirement of pending superseded tasks; keep the obligation durable
		// so a failed delete can retry instead of abandoning the paused task.
		return pendingSupersededNibCancel{}, st.RunID, st.Status, false, nil
	}
	if len(st.PendingSupersededNibCancels) == 0 {
		return pendingSupersededNibCancel{}, st.RunID, "", false, nil
	}
	return st.PendingSupersededNibCancels[0], st.RunID, "", true, nil
}

func (a *RunActor) resumePendingSupersededNibCancels(ctx context.Context) (bool, *ReconcileResp, error) {
	for {
		action, runID, status, has, err := a.loadPendingSupersededNibCancel(ctx)
		if err != nil {
			a.ensureReconcileReminder(ctx)
			return true, nil, err
		}
		if status != "" {
			return true, &ReconcileResp{RunID: runID, Status: status}, nil
		}
		if !has {
			return false, nil, nil
		}
		if err := a.cancelSupersededNibTaskWithReason(ctx, action, "writable_paths_refresh:"+action.NodeAddr); err != nil {
			a.ensureReconcileReminder(ctx)
			return true, &ReconcileResp{RunID: runID, ErrorMessage: err.Error()}, nil //nolint:nilerr // error is intentionally surfaced via ReconcileResp.ErrorMessage
		}
		if err := a.consumePendingSupersededNibCancel(ctx, action); err != nil {
			a.ensureReconcileReminder(ctx)
			return true, nil, err
		}
	}
}

func (a *RunActor) consumePendingSupersededNibCancel(ctx context.Context, action pendingSupersededNibCancel) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return err
	}
	for i, cur := range st.PendingSupersededNibCancels {
		if cur.NodeAddr == action.NodeAddr && cur.NibTaskID == action.NibTaskID && cur.NibGeneration == action.NibGeneration {
			st.PendingSupersededNibCancels = slices.Delete(st.PendingSupersededNibCancels, i, i+1)
			return a.saveStateLocked(ctx, st)
		}
	}
	return nil
}

func (a *RunActor) pendingRerunRetryStep(ctx context.Context, targetAddr string, cause error) (*pendingRerunStep, error) {
	blocked, resp, err := a.pendingRerunRetry(ctx, targetAddr, cause)
	return &pendingRerunStep{blocked: blocked, resp: resp}, err
}

func (a *RunActor) consumePendingRerunCancel(ctx context.Context, sequence uint64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		if err != nil {
			return err
		}
		return nil
	}
	if st.PendingRerun == nil || st.PendingRerun.Sequence != sequence || len(st.PendingRerun.CancelMerges) == 0 {
		return nil
	}
	st.PendingRerun.CancelMerges = slices.Delete(st.PendingRerun.CancelMerges, 0, 1)
	return a.saveStateLocked(ctx, st)
}

func (a *RunActor) consumePendingRerunReset(
	ctx context.Context,
	sequence uint64,
	action pendingRerunReset,
	resp *ResetForRerunResp,
) (persistedRunState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return st, err
	}
	if !exists {
		return st, nil
	}
	if st.PendingRerun == nil || st.PendingRerun.Sequence != sequence || len(st.PendingRerun.ResetNodes) == 0 {
		return st, nil
	}
	current := st.PendingRerun.ResetNodes[0]
	if current.NodeAddr != action.NodeAddr || current.Request.RerunSequence != action.Request.RerunSequence {
		return st, nil
	}
	if rec := st.Nodes[action.NodeAddr]; rec != nil {
		prevEpoch := rec.CurrentEpoch
		if resp != nil && resp.Epoch > rec.CurrentEpoch {
			rec.CurrentEpoch = resp.Epoch
		}
		if rec.CurrentEpoch > rec.RerunEventFloor {
			rec.RerunEventFloor = rec.CurrentEpoch
		}
		if resp != nil && resp.Status != "" {
			rec.Status = resp.Status
		} else {
			rec.Status = StatusPending
		}
		rec.ErrorMessage = ""
		if rec.CurrentEpoch > prevEpoch {
			carryWritablePathGrantsAcrossEpoch(rec, prevEpoch, rec.CurrentEpoch)
			a.invalidateAdvancedNodeEffectsLocked(rec)
		}
	}
	st.PendingRerun.ResetNodes = slices.Delete(st.PendingRerun.ResetNodes, 0, 1)
	return st, a.saveStateLocked(ctx, st)
}

func (a *RunActor) finishPendingRerun(ctx context.Context, sequence uint64) (persistedRunState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return st, err
	}
	if st.PendingRerun != nil && st.PendingRerun.Sequence == sequence {
		st.PendingRerun = nil
		if err := a.saveStateLockedPtr(ctx, &st); err != nil {
			return st, err
		}
	}
	return st, nil
}

func (a *RunActor) pendingRerunRetry(
	ctx context.Context,
	targetAddr string,
	cause error,
) (bool, *ReconcileResp, error) {
	if a.opts.ReminderScheduler != nil && a.ID() != "" {
		reminderCtx, cancelReminder := protocol.NewStepContext(
			context.WithoutCancel(ctx),
			protocol.DefaultFastActorRPCTimeout,
		)
		_ = a.opts.ReminderScheduler.EnsureReconcileReminder(
			reminderCtx,
			RunActorType,
			a.ID(),
			a.opts.ReconcileReminder,
			a.opts.ReconcileInterval,
			a.opts.ReconcileInterval,
		)
		cancelReminder()
	}
	a.mu.Lock()
	st, exists, loadErr := a.loadStateLocked(ctx)
	a.mu.Unlock()
	if loadErr != nil {
		return true, nil, loadErr
	}
	if !exists {
		return true, &ReconcileResp{RunID: a.runIDFallback(""), ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	slog.Warn("run: pending rerun action retry",
		"run_id", st.RunID,
		"target_node", targetAddr,
		"error", cause)
	return true, &ReconcileResp{
		RunID:        st.RunID,
		Status:       st.Status,
		ErrorMessage: cause.Error(),
	}, nil
}

// enterReconcile claims the reconciling flag, absorbing a re-entrant call into a wake.
func (a *RunActor) enterReconcile(ctx context.Context) (*ReconcileResp, bool, error) {
	a.mu.Lock()
	if !a.reconciling {
		// A committing diverge admission fence defers every source write (including reconcile
		// planning/dispatch) so the source snapshot cannot move before the child is admitted.
		if active, fenceErr := a.divergeAdmissionFenceActiveLocked(ctx); fenceErr != nil {
			a.mu.Unlock()
			return nil, true, fenceErr
		} else if active {
			st, exists, lErr := a.loadStateLocked(ctx)
			a.mu.Unlock()
			if lErr != nil {
				return nil, true, lErr
			}
			runID := a.runIDFallback("")
			status := RunStatus("")
			if exists {
				runID = st.RunID
				status = st.Status
			}
			return &ReconcileResp{
				RunID:        runID,
				Status:       status,
				ErrorCode:    ErrCodeConflict,
				ErrorMessage: divergeAdmissionFenceMessage,
			}, true, nil
		}
		a.reconciling = true
		a.reconcileWake = false
		a.mu.Unlock()
		return nil, false, nil
	}
	a.reconcileWake = true
	st, exists, err := a.loadStateLocked(ctx)
	a.mu.Unlock()
	if err != nil {
		return nil, true, err
	}
	if !exists {
		return &ReconcileResp{RunID: a.runIDFallback(""), ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, true, nil
	}
	return &ReconcileResp{RunID: st.RunID, Status: st.Status}, true, nil
}

// exitReconcile releases the reconciling flag and replays a wake that arrived too late.
func (a *RunActor) exitReconcile(ctx context.Context, req *ReconcileReq) {
	a.mu.Lock()
	a.reconciling = false
	// A re-entrant call can arrive after the final loop iteration already consumed the wake
	// flag (e.g. an after-chain callback lands while this pass is unwinding). Dropping that
	// wake would strand the run in RUNNING forever, so replay the pass once.
	wake := a.reconcileWake
	a.reconcileWake = false
	a.mu.Unlock()
	if !wake {
		return
	}
	if a.isAsyncMode() {
		// Async mode never re-enters the turn on its own stack: the wake (or its reminder
		// fallback) replays the pass so the Dapr turn lock is released first.
		a.wakeReconcileAsync(context.WithoutCancel(ctx), "reconcile_wake")
		return
	}
	go func() { _, _ = a.Reconcile(context.WithoutCancel(ctx), req) }()
}

// reconcileIteration is the outcome of one planning+execution pass.
type reconcileIteration struct {
	last persistedRunState
	done *ReconcileResp
	wake bool
}

// runReconcileIteration plans and executes one pass of the reconcile loop.
func (a *RunActor) runReconcileIteration(ctx context.Context, req *ReconcileReq, st persistedRunState, totals *reconcileTotals) (reconcileIteration, error) {
	pass, resp, err := a.prepareReconcilePass(ctx, st)
	if err != nil {
		return reconcileIteration{}, err
	}
	if resp != nil {
		return reconcileIteration{done: resp}, nil
	}
	if resp, err := a.reconcileDivergeFenceConflict(ctx, st); err != nil || resp != nil {
		return reconcileIteration{done: resp}, err
	}
	st, resp, err = a.reloadReconcileState(ctx, *totals)
	if err != nil {
		return reconcileIteration{}, err
	}
	if resp != nil {
		return reconcileIteration{done: resp}, nil
	}

	prevStatus := st.Status
	planResult, resp, err := a.planReconcilePassLocked(ctx, &st, pass.loaded, *totals)
	if err != nil {
		return reconcileIteration{}, err
	}
	if resp != nil {
		return reconcileIteration{done: resp}, nil
	}
	state := &reconcilePassState{req: req, st: st, prevStatus: prevStatus, loaded: pass.loaded, plan: planResult, totals: *totals}

	if resp, err := a.publishReconcilePromotions(ctx, state); err != nil || resp != nil {
		return reconcileIteration{done: resp}, err
	}
	a.recoverMergeTargets(ctx, req, state.st, planResult)
	if err := a.runPausingTick(ctx, req, state); err != nil {
		return reconcileIteration{}, err
	}
	a.dispatchReconcileSideEffects(ctx, state.st, planResult)
	a.publishReconcileProjections(ctx, req, state.st, state.prevStatus, planResult)
	state.projectedStatus = state.st.Status
	if resp, err := a.publishReconcileAnchors(ctx, state, *totals); err != nil || resp != nil {
		return reconcileIteration{done: resp}, err
	}
	// The durable global lock is committed by OperatorActor before its asynchronous per-Run
	// PauseRun RPC, which cannot interrupt this in-flight turn. Re-check it after the anchor push
	// and immediately before fresh task admission so a pause that committed during archive load or
	// the base-anchor push fences dispatch instead of losing the race.
	if paused, pauseErr := a.durableGlobalPauseActive(ctx); pauseErr != nil {
		return reconcileIteration{}, pauseErr
	} else if paused {
		return reconcileIteration{done: &ReconcileResp{
			RunID:        state.st.RunID,
			Status:       state.st.Status,
			ErrorCode:    ErrCodeSystemPaused,
			ErrorMessage: "system is globally paused; reconcile dispatch is fenced until SystemResume",
		}}, nil
	}

	dispatched, failed, err := a.applyReconcileDispatches(ctx, state.st.RunID, &state.st, planResult)
	if err != nil {
		return reconcileIteration{}, err
	}
	totals.dispatched += dispatched
	// Base always enters the enqueue phase, even after a terminal dispatch failure: it runs the
	// first enqueue iteration and only then stops. Preserve that observable RPC ordering.
	enqueued, enqFailed, enqErr := a.applyReconcileEnqueues(ctx, &state.st, state.loaded, &planResult, failed)
	if enqErr != nil {
		return reconcileIteration{}, enqErr
	}
	totals.enqueued += enqueued
	if enqFailed {
		failed = true
	}
	if failed {
		return reconcileIteration{last: state.st, done: a.failReconcileDispatch(ctx, state.st, *totals)}, nil
	}

	last := a.applyReconcileReworkAdvances(ctx, &state.st, planResult)
	a.applyReconcileFallbackAdvances(ctx, planResult)
	if resp, err := a.reconcileDivergeFenceConflict(ctx, state.st); err != nil || resp != nil {
		return reconcileIteration{done: resp}, err
	}
	if afterErr := a.dispatchAfterChainSteps(ctx, planResult); afterErr != nil {
		return reconcileIteration{}, afterErr
	}
	latest, wake := a.reconcileLoopShouldContinue(ctx, planResult)
	if latest.RunID != "" {
		last = latest
		// Post-projection folds (for example a superseded resume settling PAUSED, or a paused
		// node releasing its last lease) can move the run without another planning pass. Sync
		// the run index and broadcast the transition so the list never strands on PAUSING.
		if last.Status != state.projectedStatus {
			a.syncOperatorAndEvents(ctx, last)
		}
	}
	return reconcileIteration{last: last, wake: wake}, nil
}

// runPausingTick applies any due pausing tick actions and projects a status change on failure.
func (a *RunActor) runPausingTick(ctx context.Context, req *ReconcileReq, state *reconcilePassState) error {
	tick := state.plan.pausingTick
	if !tick.force && len(tick.resendNodes) == 0 {
		return nil
	}
	st, err := a.executePausingTickActions(ctx, state.st, tick)
	state.st = st
	if err == nil {
		return nil
	}
	if state.st.Status != state.prevStatus {
		a.publishReconcileProjections(ctx, req, state.st, state.prevStatus, state.plan)
	}
	return err
}

// loadReconcileLoopState loads the run snapshot that drives one loop iteration.
func (a *RunActor) loadReconcileLoopState(ctx context.Context) (persistedRunState, *ReconcileResp, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return st, nil, err
	}
	if !exists {
		return st, &ReconcileResp{RunID: a.runIDFallback(""), ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if active, fenceErr := a.divergeAdmissionFenceActiveLocked(ctx); fenceErr != nil {
		return st, nil, fenceErr
	} else if active {
		return st, &ReconcileResp{
			RunID:        st.RunID,
			Status:       st.Status,
			ErrorCode:    ErrCodeConflict,
			ErrorMessage: divergeAdmissionFenceMessage,
		}, nil
	}
	return st, nil, nil
}

func (a *RunActor) recheckQueuedResumeGateLocked(ctx context.Context, cur *persistedRunState) (proceed, cont bool, err error) {
	a.mu.Unlock()
	gateResp, gateErr := a.systemPauseGate(ctx)
	if gateErr != nil {
		return false, false, gateErr
	}
	if gateResp != nil && gateResp.Paused {
		return false, false, nil
	}
	a.mu.Lock()
	reloaded, ok, lErr := a.loadStateLocked(ctx)
	if lErr != nil {
		a.mu.Unlock()
		return false, false, lErr
	}
	if !ok || reloaded.Status != RunStatusPaused || !reloaded.ResumeQueued {
		a.mu.Unlock()
		return false, false, nil
	}
	if reloaded.ResumeQueuedSource == PauseSourceGlobal && reloaded.ResumeQueuedGeneration > 0 {
		a.mu.Unlock()
		return false, true, nil
	}
	*cur = reloaded
	return true, false, nil
}

func (a *RunActor) refreshQueuedResumeTargetsLocked(
	ctx context.Context,
	cur *persistedRunState,
	refreshTargets []writablePathsRefreshTarget,
	queuedGlobal bool,
	queuedSource string,
	queuedGeneration uint64,
) (proceed, cont bool, err error) {
	a.mu.Unlock()
	resolved, rErr := a.resolveWritablePathsRefreshCheckpoints(ctx, refreshTargets)
	if rErr != nil {
		a.ensureReconcileReminder(ctx)
		return false, false, rErr
	}
	// Recheck the durable manual gate after the fallible lookup: an operator can commit a
	// system pause while this turn is outside a.mu, and the queued intent must stay parked.
	if !queuedGlobal {
		gateResp, gateErr := a.systemPauseGate(ctx)
		if gateErr != nil {
			return false, false, gateErr
		}
		if gateResp != nil && gateResp.Paused {
			return false, false, nil
		}
	}
	a.mu.Lock()
	reloaded, ok, lErr := a.loadStateLocked(ctx)
	if lErr != nil {
		a.mu.Unlock()
		return false, false, lErr
	}
	if !ok || reloaded.Status != RunStatusPaused || !reloaded.ResumeQueued ||
		reloaded.ResumeQueuedSource != queuedSource || reloaded.ResumeQueuedGeneration != queuedGeneration {
		a.mu.Unlock()
		return false, false, nil
	}
	if reloaded.ResumeQueuedSource == PauseSourceGlobal && reloaded.ResumeQueuedGeneration > 0 &&
		reloaded.ResumeQueuedGeneration < reloaded.AppliedSystemGeneration {
		reloaded.ResumeQueued = false
		reloaded.ResumeQueuedSource = ""
		reloaded.ResumeQueuedGeneration = 0
		if sErr := a.saveStateLocked(ctx, reloaded); sErr != nil {
			a.mu.Unlock()
			return false, false, sErr
		}
		a.mu.Unlock()
		return false, true, nil
	}
	applyWritablePathsRefreshTargetsLocked(&reloaded, resolved)
	*cur = reloaded
	return true, false, nil
}

// applyQueuedResume applies a ResumeRun that arrived while the run was still PAUSING. It reports
// whether the reconcile loop should continue. A manual queued resume is fenced by the durable
// global pause lock and stays queued (preserving manual provenance) until SystemResume.
func (a *RunActor) applyQueuedResume(ctx context.Context) (bool, error) {
	a.mu.Lock()
	cur, ok, lErr := a.loadStateLocked(ctx)
	if lErr != nil {
		a.mu.Unlock()
		return false, lErr
	}
	if !ok || cur.Status != RunStatusPaused || !cur.ResumeQueued {
		a.mu.Unlock()
		return false, nil
	}
	queuedGlobal := cur.ResumeQueuedSource == PauseSourceGlobal && cur.ResumeQueuedGeneration > 0
	if queuedGlobal && cur.ResumeQueuedGeneration < cur.AppliedSystemGeneration {
		cur.ResumeQueued = false
		cur.ResumeQueuedSource = ""
		cur.ResumeQueuedGeneration = 0
		if sErr := a.saveStateLocked(ctx, cur); sErr != nil {
			a.mu.Unlock()
			return false, sErr
		}
		a.mu.Unlock()
		return true, nil
	}
	if !queuedGlobal {
		proceed, cont, err := a.recheckQueuedResumeGateLocked(ctx, &cur)
		if !proceed {
			return cont, err
		}
	}
	queuedSource := cur.ResumeQueuedSource
	queuedGeneration := cur.ResumeQueuedGeneration
	if refreshTargets := collectWritablePathsRefreshTargetsLocked(cur); len(refreshTargets) > 0 {
		proceed, cont, err := a.refreshQueuedResumeTargetsLocked(ctx, &cur, refreshTargets, queuedGlobal, queuedSource, queuedGeneration)
		if !proceed {
			return cont, err
		}
	}
	waitingWorkers := a.applyResumeReducerLockedWithMode(&cur, cur.ResumeQueuedSource == PauseSourceGlobal)
	if !runHasPendingWritablePathsRefresh(cur) {
		cur.PendingWritablePathsRefreshResume = false
	}
	if sErr := a.saveStateLocked(ctx, cur); sErr != nil {
		a.mu.Unlock()
		return false, sErr
	}
	a.mu.Unlock()
	if wErr := a.wakeAnsweredWaitingWorkers(ctx, cur.RunID, waitingWorkers); wErr != nil {
		return false, wErr
	}

	a.mu.Lock()
	if latest, latestOK, latestErr := a.loadStateLocked(ctx); latestErr == nil && latestOK {
		cur = latest
	}
	a.mu.Unlock()
	a.syncOperatorAndEvents(ctx, cur)
	a.ensureReconcileReminder(ctx)
	return true, nil
}

// haltedReconcileResp renders the early return of a paused, deleting or terminal run.
func (a *RunActor) haltedReconcileResp(ctx context.Context, st persistedRunState, totals reconcileTotals) *ReconcileResp {
	if a.isAsyncMode() && isTerminalRunStatus(st.Status) {
		// Async deliveries deliberately skip the teardown on the intake turn, so this
		// follow-up turn owns it: without this sweep a run that went terminal inside a
		// reducer would keep a live reconcile/poll reminder forever.
		a.teardownTerminalReminders(ctx)
	}
	return &ReconcileResp{
		RunID:           st.RunID,
		Status:          st.Status,
		DispatchedNodes: totals.dispatched,
		EnqueuedMerges:  totals.enqueued,
	}
}

// prepareReconcilePass finishes seeding and loads the plan archive before planning.
func (a *RunActor) prepareReconcilePass(ctx context.Context, st persistedRunState) (reconcilePass, *ReconcileResp, error) {
	// 075b §3.2: NodeActor seeding must finish before the first reconciliation. A Run whose
	// RUNNING snapshot is persisted but whose seed fan-out never completed (a crash or an RPC
	// failure during StartRun) must never be planned or dispatched: finish the initialization
	// phase here so a reminder-driven Reconcile recovers it instead of running with missing
	// seeded outcomes.
	if !st.SeedsApplied {
		seeded, sErr := a.completeSeedingPhase(ctx, st)
		if sErr != nil {
			return reconcilePass{}, nil, sErr
		}
		st = seeded
	}
	loaded, archErr := a.ensureArchiveLoaded(ctx, st)
	if archErr != nil {
		return reconcilePass{}, a.failReconcileArchive(ctx, archErr), nil
	}
	return reconcilePass{st: st, loaded: loaded}, nil, nil
}

// failReconcileArchive latches a run whose plan archive cannot be loaded.
func (a *RunActor) failReconcileArchive(ctx context.Context, archErr error) *ReconcileResp {
	a.mu.Lock()
	st, _, _ := a.loadStateLocked(ctx)
	if isRunDeletingOrDeleted(st.Status) {
		a.mu.Unlock()
		return &ReconcileResp{RunID: st.RunID, Status: st.Status}
	}
	st.Status = RunStatusFailed
	st.ErrorMessage = archErr.Error()
	_ = a.saveStateLockedPtr(ctx, &st)
	a.mu.Unlock()
	a.syncOperatorAndEvents(ctx, st)
	return &ReconcileResp{
		RunID:        st.RunID,
		Status:       RunStatusFailed,
		ErrorCode:    ErrCodeInvalidInput,
		ErrorMessage: archErr.Error(),
	}
}

// reloadReconcileState reloads the run after the archive load and re-checks for a halt. It returns
// with a.mu held on the planning path.
func (a *RunActor) reloadReconcileState(ctx context.Context, totals reconcileTotals) (persistedRunState, *ReconcileResp, error) {
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return st, nil, err
	}
	if !exists || (isTerminalRunStatus(st.Status) && !hasPendingForceAccept(st)) ||
		st.Status == RunStatusPaused || st.Status == RunStatusDeleting {
		a.mu.Unlock()
		return st, &ReconcileResp{
			RunID:           st.RunID,
			Status:          st.Status,
			DispatchedNodes: totals.dispatched,
			EnqueuedMerges:  totals.enqueued,
		}, nil
	}
	if active, fenceErr := a.divergeAdmissionFenceActiveLocked(ctx); fenceErr != nil {
		a.mu.Unlock()
		return st, nil, fenceErr
	} else if active {
		a.mu.Unlock()
		return st, &ReconcileResp{
			RunID:           st.RunID,
			Status:          st.Status,
			ErrorCode:       ErrCodeConflict,
			ErrorMessage:    divergeAdmissionFenceMessage,
			DispatchedNodes: totals.dispatched,
			EnqueuedMerges:  totals.enqueued,
		}, nil
	}
	return st, nil, nil
}

// planReconcilePassLocked plans and persists the pass. It releases a.mu on every path.
func (a *RunActor) planReconcilePassLocked(ctx context.Context, st *persistedRunState, loaded *plan.LoadedArchive, totals reconcileTotals) (reconcilePlanResult, *ReconcileResp, error) {
	planResult, err := a.planReconcileActionsLocked(ctx, st, loaded)
	if err != nil {
		st.Status = RunStatusFailed
		st.ErrorMessage = err.Error()
		_ = a.saveStateLockedPtr(ctx, st)
		a.mu.Unlock()
		a.syncOperatorAndEvents(ctx, *st)
		return planResult, &ReconcileResp{RunID: st.RunID, Status: st.Status, ErrorCode: ErrCodeInvalidInput, ErrorMessage: err.Error()}, nil //nolint:nilerr // planning failures are reported in the RPC response
	}
	if reconcilePlanNeedsSave(&planResult) {
		if err := a.saveStateLockedPtr(ctx, st); err != nil {
			a.mu.Unlock()
			return planResult, nil, err
		}
	}
	a.mu.Unlock()
	return planResult, nil, nil
}

// reconcilePlanNeedsSave reports whether the planning pass moved persisted state.
func reconcilePlanNeedsSave(r *reconcilePlanResult) bool {
	return r.statusChanged || len(r.dispatches) > 0 || len(r.enqueues) > 0 ||
		len(r.gitTasks) > 0 || len(r.afterDispatches) > 0 ||
		len(r.trapCards) > 0 || len(r.nibDecisions) > 0 || len(r.trapReminders) > 0 ||
		len(r.trapPolls) > 0 || len(r.trapPollReminders) > 0 ||
		r.mutated || r.persist
}

// reconcilePassState carries one planning pass across the outside-the-lock phases.
type reconcilePassState struct {
	req             *ReconcileReq
	st              persistedRunState
	prevStatus      RunStatus
	projectedStatus RunStatus
	loaded          *plan.LoadedArchive
	plan            reconcilePlanResult
	totals          reconcileTotals
}

// publishReconcilePromotions publishes the shared work refs before any gated consumer dispatches.
func (a *RunActor) publishReconcilePromotions(ctx context.Context, p *reconcilePassState) (*ReconcileResp, error) {
	if pauseFencesGitWork(&p.st) {
		return nil, nil
	}
	// The shared work ref is the promotion barrier: publish (or reconcile) it before any
	// after-chain trap/action or downstream consumer can observe the epoch's commit.
	if aErr := a.publishWorkCandidateResolves(ctx, p.plan.workCandidateResolves); aErr != nil {
		return a.handleSyncWorkPromotionFailure(ctx, p.st, aErr, p.totals)
	}
	if aErr := a.publishWorkPromotions(ctx, p.plan.promotions, p.plan.promotionReconciles); aErr != nil {
		return a.handleSyncWorkPromotionFailure(ctx, p.st, aErr, p.totals)
	}
	if aErr := a.publishAfterChainCandidatePins(ctx, p.plan.afterChainCandidatePins); aErr != nil {
		return a.handleSyncWorkPromotionFailure(ctx, p.st, aErr, p.totals)
	}
	if len(p.plan.workCandidateResolves) > 0 {
		a.mu.Lock()
		a.reconcileWake = true
		a.mu.Unlock()
	}
	if len(p.plan.promotions) > 0 || len(p.plan.promotionReconciles) > 0 ||
		len(p.plan.afterChainCandidatePins) > 0 {
		if a.publicationEnabled() {
			a.advancePendingPublications(ctx)
		}
		if a.publicationEnabled() || a.hasForceAcceptPending(ctx) ||
			len(p.plan.afterChainCandidatePins) > 0 {
			a.mu.Lock()
			a.reconcileWake = true
			a.mu.Unlock()
		}
	}
	return nil, nil
}

// hasForceAcceptPending reports whether any node still awaits shared-ref confirmation for a
// force-accept, so a synchronous promotion schedules the follow-up finalize pass in the same call.
func (a *RunActor) hasForceAcceptPending(ctx context.Context) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return false
	}
	for _, rec := range st.Nodes {
		if rec != nil && rec.ForceAcceptPending {
			return true
		}
	}
	return false
}

// handleSyncWorkPromotionFailure keeps transient candidate-resolution and promotion failures
// retryable: the node's promotion intent and the run's RUNNING status stay untouched, no gated
// consumer dispatches in this pass, and a later reconcile retries the Git step.
func (a *RunActor) handleSyncWorkPromotionFailure(
	ctx context.Context,
	st persistedRunState,
	cause error,
	totals reconcileTotals,
) (*ReconcileResp, error) {
	var retryErr *workPromotionRetryError
	if !errors.As(cause, &retryErr) {
		return nil, cause
	}
	a.mu.Lock()
	latest := st
	if cur, ok, lErr := a.loadStateLocked(ctx); lErr == nil && ok {
		latest = cur
	}
	a.mu.Unlock()
	slog.Warn("run: work promotion retry scheduled",
		"run_id", latest.RunID,
		"error", retryErr.Error())
	if a.isAsyncMode() {
		a.wakeReconcileAsync(ctx, "work_promotion_retry")
	} else {
		a.scheduleReconcileReminder(ctx)
	}
	return &ReconcileResp{
		RunID:           latest.RunID,
		Status:          latest.Status,
		DispatchedNodes: totals.dispatched,
		EnqueuedMerges:  totals.enqueued,
	}, nil
}

// failReconcileRun latches a run that failed outside a planning pass.
func (a *RunActor) failReconcileRun(ctx context.Context, st persistedRunState, runErr error, totals reconcileTotals) *ReconcileResp {
	a.mu.Lock()
	failed := st
	if cur, ok, lErr := a.loadStateLocked(ctx); lErr == nil && ok {
		if isRunDeletingOrDeleted(cur.Status) {
			a.mu.Unlock()
			return &ReconcileResp{RunID: cur.RunID, Status: cur.Status}
		}
		cur.Status = RunStatusFailed
		cur.ErrorMessage = runErr.Error()
		_ = a.saveStateLockedPtr(ctx, &cur)
		failed = cur
	}
	a.mu.Unlock()
	if a.opts.ReminderScheduler != nil && a.ID() != "" {
		_ = a.opts.ReminderScheduler.UnregisterReconcileReminder(ctx, RunActorType, a.ID(), a.opts.ReconcileReminder)
	}
	a.syncOperatorAndEvents(ctx, failed)
	return &ReconcileResp{
		RunID:           failed.RunID,
		Status:          failed.Status,
		DispatchedNodes: totals.dispatched,
		EnqueuedMerges:  totals.enqueued,
		ErrorMessage:    failed.ErrorMessage,
	}
}

// failReconcileDispatch renders the early return after a failed dispatch/enqueue batch.
func (a *RunActor) failReconcileDispatch(ctx context.Context, st persistedRunState, totals reconcileTotals) *ReconcileResp {
	a.syncOperatorAndEvents(ctx, st)
	if a.opts.ReminderScheduler != nil && a.ID() != "" {
		_ = a.opts.ReminderScheduler.UnregisterReconcileReminder(ctx, RunActorType, a.ID(), a.opts.ReconcileReminder)
	}
	return &ReconcileResp{
		RunID:           st.RunID,
		Status:          st.Status,
		DispatchedNodes: totals.dispatched,
		EnqueuedMerges:  totals.enqueued,
		ErrorMessage:    st.ErrorMessage,
	}
}

// recoverMergeTargets heals every non-terminal merge target before new work competes for a slot.
func (a *RunActor) recoverMergeTargets(ctx context.Context, req *ReconcileReq, st persistedRunState, plan reconcilePlanResult) {
	if a.opts.MergeController == nil || len(plan.mergeRecoveries) == 0 {
		return
	}
	reason := "run-reconcile"
	if req != nil && strings.TrimSpace(req.Reason) != "" {
		reason = req.Reason
	}
	for _, recovery := range plan.mergeRecoveries {
		stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		_, recErr := a.opts.MergeController.Recover(stepCtx, recovery.repoURL, recovery.targetBranch, &mergeapi.RecoverReq{Reason: reason})
		cancelStep()
		if recErr != nil {
			slog.Warn("run: merge cold recovery failed",
				"run_id", st.RunID,
				"merge_node", recovery.mergeCanonAddr,
				"target_branch", recovery.targetBranch,
				"error", recErr)
		}
	}
}

// dispatchReconcileSideEffects hands off out-of-turn Git work and trap suspension actions.
func (a *RunActor) dispatchReconcileSideEffects(ctx context.Context, st persistedRunState, plan reconcilePlanResult) {
	// The pending Git operations are durable now: hand them to the dispatcher so the slow
	// remote work happens outside this turn and the callback resumes the node.
	// A pause that committed in this turn fences every promotion token, so discard its handoff.
	if !pauseFencesGitWork(&st) {
		a.dispatchGitTasks(ctx, plan.gitTasks)
	}
	if len(plan.trapCards) > 0 || len(plan.nibDecisions) > 0 || len(plan.trapReminders) > 0 ||
		len(plan.trapPolls) > 0 || len(plan.trapPollReminders) > 0 {
		a.applyTrapSuspensionActions(ctx, st, plan)
	}
}

// publishReconcileProjections streams status, projection and topology changes of the pass.
func (a *RunActor) publishReconcileProjections(ctx context.Context, req *ReconcileReq, st persistedRunState, prevStatus RunStatus, plan reconcilePlanResult) {
	if status, ok := a.existingRunStatus(ctx); ok && isRunDeletingOrDeleted(status) {
		return
	}
	if plan.statusChanged || st.Status != prevStatus {
		if req != nil && req.Reason == "operator-recovery" {
			snapshot := st
			go a.syncOperatorAndEvents(context.WithoutCancel(ctx), snapshot)
		} else {
			a.syncOperatorAndEvents(ctx, st)
		}
	} else if plan.mutated {
		// The run projection moved (new node state, artifacts) without a status transition.
		a.publishRunProjectionEvent(ctx, st)
	}
	for _, finalized := range plan.forceFinalized {
		cp := forceSucceedCheckpoint{
			Ref:                resumeCheckpointRef{Seq: finalized.rec.ForceAcceptCheckpointSeq},
			CommitSHA:          finalized.rec.ForceAcceptCheckpointSHA,
			GatekeeperVerified: finalized.rec.ForceAcceptGatekeeperVerified,
		}
		a.publishNodeStateEvent(ctx, st.RunID, finalized.rec, finalized.rec.Status,
			finalized.priorStatus, finalized.priorErr, finalized.rec.ErrorMessage)
		a.publishNodeForceAcceptedEvent(ctx, st.RunID, finalized.rec, cp,
			finalized.rec.ForceAcceptReason, finalized.rec.ForceAcceptSource, finalized.priorStatus)
	}
	// The graph itself grew: announce every expanded instance so a dashboard that only holds a
	// node list can reload the run instead of showing a stale DAG.
	for _, snapshot := range plan.topology {
		if req != nil && req.Reason == "operator-recovery" {
			go a.publishTopologyChangedEvent(context.WithoutCancel(ctx), st.RunID, snapshot)
			continue
		}
		a.publishTopologyChangedEvent(ctx, st.RunID, snapshot)
	}
	if isTerminalRunStatus(st.Status) && !hasPendingForceAccept(st) && a.opts.ReminderScheduler != nil && a.ID() != "" {
		_ = a.opts.ReminderScheduler.UnregisterReconcileReminder(ctx, RunActorType, a.ID(), a.opts.ReconcileReminder)
		// A run can terminate while other hosts are still armed on a polling trap: sweep
		// every recorded poll reminder so nothing wakes the finished run.
		a.sweepTrapPollReminders(ctx)
	}
}

// publishReconcileAnchors registers the base-branch anchors of this pass.
func (a *RunActor) publishReconcileAnchors(ctx context.Context, p *reconcilePassState, totals reconcileTotals) (*ReconcileResp, error) {
	if aErr := a.publishBaseAnchors(ctx, p.plan.anchors); aErr != nil {
		return a.failReconcileRun(ctx, p.st, aErr, totals), nil
	}
	return nil, nil
}

// dispatchFoldResult captures the state change folded back from one dispatch RPC.
type dispatchFoldResult struct {
	changed          *nodeStateRecord
	priorStatus      NodeStatus
	priorErr         string
	dispatched       bool
	failedRun        bool
	invalidated      bool
	supersededResume bool
}

// foldDispatchOutcomeLocked folds one StartOrResume result into the persisted run.
func foldDispatchOutcomeLocked(cur *persistedRunState, act dispatchNodeAction, out dispatchCallOutcome) dispatchFoldResult {
	rec, exists := cur.Nodes[act.canonAddr]
	if !exists {
		return dispatchFoldResult{}
	}
	// A pre-submit tombstone is authoritative proof that nib never created this generation.
	// It can arrive after a pause already advanced ControlVersion, so handle it before the
	// generic stale-version fence: preserving the stopped state while abandoning the identity
	// lets an explicit resume submit a fresh generation instead of resuming a nonexistent task.
	if rec.TaskID == act.taskID && nibNodeGeneration(rec) == act.generation &&
		isNibPreSubmitInterception(out.err) {
		res := dispatchFoldResult{priorStatus: rec.Status, priorErr: rec.ErrorMessage}
		invalidateNibTaskIdentityLocked(rec, act.generation)
		rec.ErrorMessage = ""
		res.invalidated = true
		if res.priorStatus != rec.Status || res.priorErr != rec.ErrorMessage {
			res.changed = snapshotNodeState(rec)
		}
		return res
	}
	// A resume RPC may be delayed in transit across a newer pause. Nib's pause of an already
	// paused task returns PAUSED without advancing AppliedControlVersion, so the delayed resume
	// can still queue the task after the pause settled locally. Treat that accepted reply as a
	// superseded resume and issue a fresh stop with a higher version before reconciling again.
	if act.resume != nil && out.err == nil && out.resp != nil && out.resp.Accepted &&
		rec.TaskID == act.taskID && nibNodeGeneration(rec) == act.generation && cur.ManualPaused {
		res := dispatchFoldResult{
			priorStatus: rec.Status, priorErr: rec.ErrorMessage, supersededResume: true,
		}
		rec.Status = StatusRunning
		rec.SubmitUnconfirmed = false
		rec.ResumeInFlight = false
		rec.NibPaused = false
		cur.Status = RunStatusPausing
		if res.priorStatus != rec.Status || res.priorErr != rec.ErrorMessage {
			res.changed = snapshotNodeState(rec)
		}
		return res
	}
	// Fence the entire fold against the persisted dispatch intent before touching identity,
	// decision state, status or error: a stop/resume that advanced the generation or control
	// version owns the node now and this late reply is stale.
	if rec.TaskID != act.taskID || nibNodeGeneration(rec) != act.generation ||
		rec.ControlVersion != act.controlVersion {
		return dispatchFoldResult{}
	}
	if out.taskID != "" && out.taskID != act.taskID {
		return dispatchFoldResult{}
	}
	res := dispatchFoldResult{priorStatus: rec.Status, priorErr: rec.ErrorMessage}
	switch {
	case out.err == nil && out.resp != nil && out.resp.Status == StatusFailed:
		rec.SubmitUnconfirmed = false
		rec.ResumeInFlight = false
		rec.NibPaused = false
		rec.Status = StatusFailed
		rec.ErrorMessage = out.resp.ErrorMessage
		if !isDivergeCandidateRecord(rec) {
			cur.Status = RunStatusFailed
			cur.ErrorMessage = fmt.Sprintf("node %s failed: %s", act.canonAddr, rec.ErrorMessage)
			res.failedRun = true
		}
	case out.err != nil || out.resp == nil || !out.resp.Accepted:
		res.invalidated = foldDispatchFailureLocked(rec, act, out)
	default:
		foldDispatchAcceptedLocked(rec, act, out)
		res.dispatched = true
	}
	if res.priorStatus != rec.Status || res.priorErr != rec.ErrorMessage {
		res.changed = snapshotNodeState(rec)
	}
	return res
}

// foldDispatchFailureLocked records a rejected or failed dispatch outcome. A confirmed pre-submit
// interception or a missing resume target clears the unusable identity so a later pass submits a
// fresh generation instead of retrying a tombstoned task forever.
func foldDispatchFailureLocked(rec *nodeStateRecord, act dispatchNodeAction, out dispatchCallOutcome) bool {
	if isNibPreSubmitInterception(out.err) ||
		(act.resume != nil && (isNibTaskNotFound(out.err) || errors.Is(out.err, errNibResumeTaskMissing))) {
		invalidateNibTaskIdentityLocked(rec, act.generation)
		rec.ErrorMessage = ""
		return true
	}
	if out.err == nil && out.resp != nil {
		rec.SubmitUnconfirmed = false
	}
	if act.resume != nil && out.err == nil {
		rec.ResumeInFlight = false
	}
	if rec.Status == StatusQueuedSlot {
		rec.Status = StatusPending
	}
	if out.err != nil {
		rec.ErrorMessage = out.err.Error()
	} else if out.resp != nil && out.resp.ErrorMessage != "" {
		rec.ErrorMessage = out.resp.ErrorMessage
	}
	return false
}

// foldDispatchAcceptedLocked applies an accepted SubmitTask or ResumeTask verdict.
func foldDispatchAcceptedLocked(rec *nodeStateRecord, act dispatchNodeAction, out dispatchCallOutcome) {
	rec.SubmitUnconfirmed = false
	rec.ResumeInFlight = false
	rec.NibPaused = false
	rec.ReauthorizedAt = time.Time{}
	if act.resume != nil && act.resume.RequireDecision {
		rec.PendingDecisionID = ""
		rec.DecisionAnswered = false
	}
	// Monotonic write-back: a node that already reported progress through OnNodeEvent
	// while the RPC was in flight must never regress.
	applyDispatchStatusLocked(rec, out.resp)
	rec.ErrorMessage = ""
	clearTransientResumeFields(rec)
}

func clearTransientResumeFields(rec *nodeStateRecord) {
	rec.ResumeGeneration = 0
	rec.ResumeCheckpointSeq = 0
	rec.ResumeCheckpointDigest = ""
	rec.ResumeCheckpointBlobKey = ""
	rec.ResumeCheckpointGatekeeperTree = ""
	rec.ResumeResetQCRounds = false
	rec.ResumeQCRoundBudget = 0
	rec.ResumeGuidance = ""
	rec.ResumeGuidanceID = ""
	rec.ResumeGuidanceSource = session.CallerSource{}
	rec.ResumeConversation = nil
	rec.ResumeNextTimelineSeq = 0
	rec.ResumeConsumedQCRound = 0
}

func clearResumeLineageFields(rec *nodeStateRecord) {
	clearTransientResumeFields(rec)
	rec.InheritedCheckpointSeq = 0
	rec.InheritedCheckpointActorSeq = 0
	rec.InheritedCheckpointDigest = ""
	rec.InheritedCheckpointBlobKey = ""
	rec.LineageCheckpoints = nil
	rec.LastResumeGeneration = 0
	rec.LastResumeQCRoundBudget = 0
	rec.LastResumeCheckpointRef = ""
	rec.LastResumeGuidanceID = ""
	rec.LastResumeGuidanceSource = session.CallerSource{}
	rec.LastResumeGuidanceMessage = ""
}

// invalidateNibTaskIdentityLocked abandons a nib identity nib confirmed was never created.
func invalidateNibTaskIdentityLocked(rec *nodeStateRecord, generation uint64) {
	if rec == nil {
		return
	}
	if generation == 0 {
		generation = nibNodeGeneration(rec)
	}
	rec.TaskID = ""
	rec.Generation = generation + 1
	rec.ControlVersion = 0
	rec.IssuedAt = time.Time{}
	rec.ResultUnknown = false
	rec.TerminalAckPending = false
	rec.TerminalAdoptedGen = 0
	rec.TerminalFinishedAt = time.Time{}
	rec.TerminalOutcomeDigest = ""
	rec.TerminalArtifactPin = ""
	rec.ReauthorizedAt = time.Time{}
	rec.PendingDecisionID = ""
	rec.DecisionAnswered = false
	rec.SubmitUnconfirmed = false
	rec.ResumeInFlight = false
	rec.NibPaused = false
	rec.WorkPromotionPending = false
	if rec.Status == StatusQueuedSlot {
		rec.Status = StatusPending
	}
}

// applyReconcileDispatches fans out the pass' dispatches and folds the results in plan order.
func (a *RunActor) applyReconcileDispatches(ctx context.Context, runID string, st *persistedRunState, plan reconcilePlanResult) (int, bool, error) {
	dispatchedNow := 0
	if status, ok := a.existingRunStatus(ctx); ok && isRunDeletingOrDeleted(status) {
		return dispatchedNow, false, nil
	}
	if err := a.applyNibTerminalChecks(ctx, plan.nibTerminalChecks); err != nil {
		return dispatchedNow, false, err
	}
	if len(plan.dispatches) == 0 {
		return a.foldReconcileDispatches(ctx, st, plan, nil, dispatchedNow)
	}
	lease, paused, pauseErr := a.beginSchedulingAdmission(ctx, runID)
	if pauseErr != nil {
		return dispatchedNow, false, pauseErr
	}
	if paused {
		return dispatchedNow, false, nil
	}
	if blocked, err := a.reconcileDispatchBlocked(ctx); blocked || err != nil {
		lease.release(ctx)
		return dispatchedNow, false, err
	}
	outcomes := a.dispatchNodes(ctx, runID, plan.dispatches)
	lease.release(ctx)
	return a.foldReconcileDispatches(ctx, st, plan, outcomes, dispatchedNow)
}

// reconcileDispatchBlocked checks the current run after the scheduling lease
// was granted. PauseRun may have committed since the worker dispatch was planned.
func (a *RunActor) reconcileDispatchBlocked(ctx context.Context) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	current, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists || isRunDeletingOrDeleted(current.Status) || current.Status == RunStatusPaused {
		return true, err
	}
	if active, fenceErr := a.divergeAdmissionFenceActiveLocked(ctx); fenceErr != nil {
		return true, fenceErr
	} else if active {
		return true, nil
	}
	return pauseFencesGitWork(&current), nil
}

// foldReconcileDispatches writes the concurrent dispatch batch back in plan order.
func (a *RunActor) foldReconcileDispatches(ctx context.Context, st *persistedRunState, plan reconcilePlanResult, outcomes []dispatchCallOutcome, dispatchedNow int) (int, bool, error) {
	// The calls ran concurrently, but the write-back is serialized in plan order: every node is
	// folded into the same persisted state, so a fast neighbour can never be overwritten by a
	// slow one, and a single failing node never cancels the batch.
	for i, act := range plan.dispatches {
		if terminal := outcomes[i].terminal; terminal != nil {
			failed, aErr := a.adoptReconcileTerminalOutcome(ctx, st, act, terminal)
			if aErr != nil {
				return dispatchedNow, false, aErr
			}
			dispatchedNow++
			if failed {
				return dispatchedNow, true, nil
			}
			continue
		}
		res, cur, ok := a.foldOneDispatchOutcome(ctx, st, act, outcomes[i])
		if !ok {
			continue
		}
		if res.changed != nil {
			// Publish immediately after the unlock and before the failure early return, so a
			// terminal dispatch failure is still streamed to the dashboard.
			a.publishNodeStateEvent(ctx, cur.RunID, res.changed, res.changed.Status, res.priorStatus, res.priorErr, res.changed.ErrorMessage)
		}
		if res.dispatched {
			dispatchedNow++
		}
		if res.failedRun {
			return dispatchedNow, true, nil
		}
		if res.supersededResume {
			if err := a.pauseSupersededResume(ctx, plan.dispatches[i].canonAddr); err != nil {
				return dispatchedNow, false, err
			}
		}
	}
	return dispatchedNow, false, nil
}

// foldOneDispatchOutcome folds one dispatch result under the actor lock. It reports false when
// the run no longer exists or has entered delete, so a late dispatch reply can never mutate a
// DELETING or DELETED tombstone.
func (a *RunActor) foldOneDispatchOutcome(
	ctx context.Context,
	st *persistedRunState,
	act dispatchNodeAction,
	outcome dispatchCallOutcome,
) (dispatchFoldResult, persistedRunState, bool) {
	var res dispatchFoldResult
	var cur persistedRunState
	a.mu.Lock()
	defer a.mu.Unlock()
	loaded, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok || isRunDeletingOrDeleted(loaded.Status) {
		return res, cur, false
	}
	cur = loaded
	res = foldDispatchOutcomeLocked(&cur, act, outcome)
	if res.invalidated && cur.Status == RunStatusRunning && !cur.ManualPaused {
		// A confirmed tombstone/404 abandoned the dispatch identity. Re-plan once so an
		// explicit resume submits the fresh generation in this same reconcile turn.
		a.reconcileWake = true
	}
	_ = a.saveStateLockedPtr(ctx, &cur)
	if res.failedRun {
		*st = cur
	}
	return res, cur, true
}

// adoptReconcileTerminalOutcome adopts a settled nib task discovered by a rejected resume
// through the same pin -> persist -> ACK pipeline as ordinary terminal reconciliation. Keeping
// the original generation preserves the promotion barrier for gated Git workers and never
// releases downstream nodes before the receipt is adopted.
func (a *RunActor) adoptReconcileTerminalOutcome(
	ctx context.Context, st *persistedRunState, act dispatchNodeAction, live *task.GetTaskResp,
) (bool, error) {
	bridge := a.nibBridge()
	if bridge == nil {
		return false, nil
	}
	prior := a.nodeSnapshot(act.canonAddr)
	check := nibTerminalCheck{
		canonAddr: act.canonAddr, taskID: act.taskID, generation: act.generation,
	}
	changed, err := a.adoptNibTerminalReceipt(ctx, bridge, check, live)
	if err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	a.mu.Lock()
	a.reconcileWake = true
	cur, ok, lErr := a.loadStateLocked(ctx)
	if lErr != nil || !ok {
		a.mu.Unlock()
		return false, lErr
	}
	rec := cur.Nodes[act.canonAddr]
	failedRun := rec != nil && rec.Status == StatusFailed && cur.Status == RunStatusFailed
	if failedRun {
		*st = cur
	}
	var publish *nodeStateRecord
	var priorStatus NodeStatus
	var priorErr, runID string
	if rec != nil && prior != nil && (prior.Status != rec.Status || prior.ErrorMessage != rec.ErrorMessage) {
		publish = snapshotNodeState(rec)
		priorStatus = prior.Status
		priorErr = prior.ErrorMessage
		runID = cur.RunID
	}
	a.mu.Unlock()
	if publish != nil {
		a.publishNodeStateEvent(ctx, runID, publish, publish.Status, priorStatus, priorErr, publish.ErrorMessage)
	}
	return failedRun, nil
}

// applyReconcileEnqueues submits every queued merge candidate and folds the tickets back.
// When stopAfterFirst is set (a dispatch already failed the run), it mirrors base by running
// exactly one enqueue iteration before returning.
func (a *RunActor) applyReconcileEnqueues(ctx context.Context, st *persistedRunState, loaded *plan.LoadedArchive, plan *reconcilePlanResult, stopAfterFirst bool) (int, bool, error) {
	enqueuedNow := 0
	for _, enq := range plan.enqueues {
		lease, paused, pauseErr := a.beginSchedulingAdmission(ctx, st.RunID)
		if pauseErr != nil {
			return enqueuedNow, false, pauseErr
		}
		if paused {
			return enqueuedNow, false, nil
		}
		blocked, err := a.reconcileEnqueueBlocked(ctx, enq)
		if blocked || err != nil {
			lease.release(ctx)
			if err != nil {
				return enqueuedNow, false, err
			}
			continue
		}
		stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		resp, eErr := a.opts.MergeController.EnqueueCandidate(stepCtx, enq.repoURL, enq.targetBranch, enq.req)
		cancelStep()
		lease.release(ctx)
		// The completion ticket already carries the merged tip, so the reducer never needs a
		// second cross-actor merge-state round trip on the enqueue path.
		latestTip := ""
		if eErr == nil && resp != nil && resp.Ticket.Status == mergeapi.TicketStatusCompleted && !enq.sharedTarget {
			latestTip = strings.TrimSpace(resp.Ticket.LatestTargetSHA)
		}
		var changed *nodeStateRecord
		var changedRunID string
		var failed bool
		a.mu.Lock()
		cur, ok, lErr := a.loadStateLocked(ctx)
		if lErr == nil && ok {
			if isRunDeletingOrDeleted(cur.Status) {
				a.mu.Unlock()
				continue
			}
			_, mergeHostExists := cur.Nodes[enq.mergeCanonAddr]
			var enqueuedOne int
			changed, enqueuedOne, failed = a.foldMergeEnqueueLocked(&cur, enq, resp, eErr, latestTip, loaded, plan)
			changedRunID = cur.RunID
			enqueuedNow += enqueuedOne
			_ = a.saveStateLockedPtr(ctx, &cur)
			if mergeHostExists && (failed || stopAfterFirst) {
				*st = cur
			}
		}
		a.mu.Unlock()
		if changed != nil {
			// A settled merge candidate can unlock downstream nodes and always moves the merge
			// host, so the graph is re-announced rather than patched.
			a.publishNodeTopologyFor(ctx, changedRunID, topologyReasonMergeCandidateEnqueued, changed)
		}
		if failed || stopAfterFirst {
			return enqueuedNow, failed, nil
		}
	}
	return enqueuedNow, false, nil
}

// reconcileEnqueueBlocked rechecks pause and ownership after acquiring the
// scheduling lease. A recovery plan can outlive the force tick that retired it.
func (a *RunActor) reconcileEnqueueBlocked(ctx context.Context, enq enqueueMergeAction) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists || isRunDeletingOrDeleted(st.Status) || st.Status == RunStatusPaused {
		return true, err
	}
	if active, fenceErr := a.divergeAdmissionFenceActiveLocked(ctx); fenceErr != nil {
		return true, fenceErr
	} else if active {
		return true, nil
	}
	if st.Status == RunStatusPausing && (st.ForcePause || pauseGraceExpired(a, &st)) {
		return true, nil
	}
	merge := st.Nodes[enq.mergeCanonAddr]
	if merge != nil && merge.Status == StatusFailed {
		return true, nil
	}
	if st.Status != RunStatusPausing && !enq.recovery {
		return false, nil
	}
	source := st.Nodes[enq.sourceCanon]
	if merge == nil || source == nil || merge.MergeEpoch != enq.mergeEpoch || source.CurrentEpoch != enq.sourceEpoch {
		return true, nil
	}
	track := merge.MergeCandidates[enq.sourceCanon]
	return track.SourceEpoch != enq.sourceEpoch || track.State != protocol.MergeTrackEnqueuing, nil
}

// foldMergeEnqueueLocked folds one EnqueueCandidate response into its merge host record.
func (a *RunActor) foldMergeEnqueueLocked(cur *persistedRunState, enq enqueueMergeAction, resp *mergeapi.EnqueueCandidateResp, eErr error, latestTip string, loaded *plan.LoadedArchive, plan *reconcilePlanResult) (*nodeStateRecord, int, bool) {
	mRec := cur.Nodes[enq.mergeCanonAddr]
	if mRec == nil || mRec.Status == StatusFailed || mRec.MergeEpoch > enq.mergeEpoch {
		return nil, 0, false
	}
	// A result callback can consume this ticket and advance the worker before the enqueue
	// reply returns. The retired track no longer carries the old epoch; fence on the source.
	if src := cur.Nodes[enq.sourceCanon]; src != nil && mergeCandidateEpoch(src) > enq.sourceEpoch {
		return nil, 0, false
	}
	priorStatus := mRec.Status
	priorErr := mRec.ErrorMessage
	ensureMergeCandidateTracking(mRec)
	enqueued, failed := 0, false
	ambiguousRecovery := enq.recovery && (eErr != nil || resp == nil)
	switch {
	case ambiguousRecovery:
		// A recovery reply can be lost after MergeActor accepted the ticket. Keep the
		// durable ENQUEUING identity as a pause blocker until a later recovery pass learns
		// the accepted request id; folding it to UNTRACKED here would settle PAUSING with
		// the merge still outstanding.
		if eErr != nil {
			mRec.ErrorMessage = eErr.Error()
		} else {
			mRec.ErrorMessage = "merge enqueue recovery returned no response"
		}
	case eErr != nil || resp == nil || !resp.Accepted:
		applyMergeTrackTransition(
			mRec,
			enq.sourceCanon,
			enq.sourceEpoch,
			"",
			protocol.MergeEvEnqueueRPCFailed,
			true,
		)
		if eErr != nil {
			mRec.ErrorMessage = eErr.Error()
		} else if resp != nil && resp.Ticket.ErrorMessage != "" {
			mRec.ErrorMessage = resp.Ticket.ErrorMessage
		}
	default:
		enqueued, failed = a.applyMergeEnqueueTicketLocked(cur, mRec, enq, resp.Ticket, latestTip, loaded, plan)
	}
	if finalizeMergedTracksLocked(cur) {
		a.reconcileWake = true
	}
	if merged, seedErr := a.seedAfterChainsLocked(cur, loaded); seedErr == nil && merged {
		a.reconcileWake = true
	}
	var changed *nodeStateRecord
	if priorStatus != mRec.Status || priorErr != mRec.ErrorMessage {
		changed = snapshotNodeState(mRec)
	}
	return changed, enqueued, failed
}

// applyMergeEnqueueTicketLocked applies one accepted merge candidate ticket to its host.
func (a *RunActor) applyMergeEnqueueTicketLocked(cur *persistedRunState, mRec *nodeStateRecord, enq enqueueMergeAction, ticket mergeapi.CandidateTicket, latestTip string, loaded *plan.LoadedArchive, plan *reconcilePlanResult) (int, bool) {
	if ticket.SourceEpoch == 0 {
		ticket.SourceEpoch = enq.sourceEpoch
	}
	currentTrack := lookupMergeTrack(mRec, enq.sourceCanon, enq.sourceEpoch)
	sameEpoch := currentTrack.SourceEpoch == 0 || enq.sourceEpoch >= currentTrack.SourceEpoch
	switch mergeEventForTicketStatus(ticket.Status) {
	case protocol.MergeEvTicketCompleted:
		progressTip := latestTip
		if progressTip == "" {
			progressTip = nonEmptyString(ticket.LatestTargetSHA, ticket.MergedCommitSHA)
		}
		applyMergeCompletedLocked(
			cur,
			mRec,
			enq.sourceCanon,
			enq.sourceEpoch,
			ticket.RequestID,
			progressTip,
			ticket.MergedCommitSHA,
			sameEpoch,
		)
		a.reconcileWake = true
		return 1, false
	case protocol.MergeEvTicketReworkRequired:
		tip := nonEmptyString(ticket.LatestTargetSHA, latestTip)
		candidate := nonEmptyString(ticket.CandidateCommitSHA, mergeNoticeCandidateSHA(cur, currentTrack, enq.sourceCanon, enq.sourceEpoch))
		failure := mergeGateFailureFor(candidate, tip, ticket.ErrorMessage, runner.MergeCandidateResult{})
		decision := decideMergeRework(mRec, enq.sourceCanon, currentTrack, sameEpoch,
			effectiveMergeMaxReworks(loaded.Plan, enq.mergeCanonAddr, mRec), failure)
		action, terminal := applyMergeReworkLocked(
			cur,
			loaded,
			mRec,
			enq.sourceCanon,
			enq.sourceEpoch,
			ticket.RequestID,
			tip,
			nonEmptyString(ticket.TargetBranch, enq.targetBranch),
			nonEmptyString(ticket.ErrorMessage, "merge source requires rework"),
			decision,
			sameEpoch,
		)
		if action != nil {
			plan.reworkAdvances = append(plan.reworkAdvances, *action)
		}
		return 0, terminal
	case protocol.MergeEvTicketFailed:
		return 0, applyMergeFailedLocked(
			cur,
			mRec,
			enq.sourceCanon,
			enq.sourceEpoch,
			ticket.RequestID,
			ticket.ErrorMessage,
			sameEpoch,
		)
	case protocol.MergeEvTicketCancelled:
		applyMergeCancelledLocked(mRec, enq.sourceCanon, enq.sourceEpoch, ticket.RequestID, sameEpoch)
		return 0, false
	default:
		applyMergeTrackTransition(
			mRec,
			enq.sourceCanon,
			enq.sourceEpoch,
			ticket.RequestID,
			protocol.MergeEvTicketActive,
			true,
		)
		return 1, false
	}
}

// applyReconcileReworkAdvances advances every merge source that requires rework.
func (a *RunActor) applyReconcileReworkAdvances(ctx context.Context, st *persistedRunState, plan reconcilePlanResult) persistedRunState {
	last := *st
	for _, advance := range plan.reworkAdvances {
		if a.opts.NodeController == nil {
			if a.applyNibReworkAdvanceAndInvalidate(ctx, advance) {
				a.mu.Lock()
				if cur, ok, loadErr := a.loadStateLocked(ctx); loadErr == nil && ok {
					last = cur
				}
				a.mu.Unlock()
			}
			continue
		}
		if isSerializedMergeSource(st, advance.sourceCanon) {
			// The coordinator has no NodeActor: only its publishing slice is advanced, so the
			// RPC targets the slice while the persistent state still belongs to the run.
			if a.advanceSerializedMergeRework(ctx, st.RunID, advance.mergeCanonAddr, advance.sourceCanon, advance.targetEpoch) {
				a.mu.Lock()
				if cur, ok, loadErr := a.loadStateLocked(ctx); loadErr == nil && ok {
					last = cur
				}
				a.mu.Unlock()
			}
			continue
		}
		stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		resp, advanceErr := a.opts.NodeController.AdvanceForRework(stepCtx, st.RunID, advance.sourceCanon, &AdvanceForReworkReq{
			BaseSHA:       advance.baseSHA,
			BasedSource:   advance.basedSource,
			Reason:        advance.reason,
			ExpectedEpoch: advance.targetEpoch,
		})
		cancelStep()
		if advanceErr != nil || resp == nil {
			continue
		}
		a.mu.Lock()
		if cur, ok, lErr := a.loadStateLocked(ctx); lErr == nil && ok && !isRunDeletingOrDeleted(cur.Status) &&
			applyMergeSourceEpochAdvancedLocked(&cur, advance.mergeCanonAddr, advance.sourceCanon, advance.targetEpoch, resp.Epoch) {
			a.invalidateAdvancedNodeEffectsLocked(cur.Nodes[advance.sourceCanon])
			_ = a.saveStateLockedPtr(ctx, &cur)
			a.reconcileWake = true
			last = cur
		}
		a.mu.Unlock()
	}
	return last
}

// applyReconcileFallbackAdvances replays every armed fallback advance.
func (a *RunActor) applyReconcileFallbackAdvances(ctx context.Context, plan reconcilePlanResult) {
	if status, ok := a.existingRunStatus(ctx); ok && isRunDeletingOrDeleted(status) {
		return
	}
	for _, advance := range plan.fallbackAdvances {
		a.applyFallbackAdvance(ctx, advance)
	}
}

// applyFallbackAdvance cancels, resets and advances one fallback cascade.
func (a *RunActor) applyFallbackAdvance(ctx context.Context, advance fallbackAdvanceAction) {
	for _, cm := range advance.cancelMerges {
		stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		_, _ = a.opts.MergeController.CancelByRun(stepCtx, cm.RepoURL, cm.TargetBranch, &cm.Request)
		cancelStep()
	}
	if a.resetFallbackNodes(ctx, advance) > 0 {
		// The guard stays armed and only the unconfirmed resets are retried later. The retry
		// must NOT be scheduled through a.reconcileWake: that flag re-runs this very turn, so
		// a persistently failing NodeActor would spin the actor forever.
		a.wakeReconcileAsync(ctx, "fallback_reset_retry")
		return
	}
	if len(advance.cancelMerges) > 0 || len(advance.resetNodeAddrs) > 0 {
		a.clearFallbackCascadeActions(ctx, advance.triggerNodeAddr, advance.sourceEpoch, advance.targetNodeAddr)
	}
	a.advanceFallbackTarget(ctx, advance)
}

// resetFallbackNodes resets every suffix node of one fallback cascade, returning the failures.
// Every suffix reset is fenced individually: a confirmed reset is pruned from the persisted guard
// right away (ResetForRerun bumps the NodeActor epoch, so repeating it is not harmless) and a failed
// one stays pending.
func (a *RunActor) resetFallbackNodes(ctx context.Context, advance fallbackAdvanceAction) int {
	resetFailures := 0
	for _, nodeAddr := range advance.resetNodeAddrs {
		stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		resp, resetErr := a.opts.NodeController.ResetForRerun(stepCtx, advance.runID, nodeAddr, &ResetForRerunReq{
			ClearBaseSHA: true,
			Reason:       "upstream fallback cascade",
		})
		cancelStep()
		if resetErr != nil || resp == nil {
			resetFailures++
			continue
		}
		a.updateNodeEpochFromRPC(ctx, nodeAddr, resp.Epoch, StatusPending)
		a.confirmFallbackReset(ctx, advance.triggerNodeAddr, advance.sourceEpoch, advance.targetNodeAddr, nodeAddr)
	}
	return resetFailures
}

// advanceFallbackTarget sends the final AdvanceForRework once every reset is confirmed.
func (a *RunActor) advanceFallbackTarget(ctx context.Context, advance fallbackAdvanceAction) {
	a.mu.Lock()
	cur, ok, loadErr := a.loadStateLocked(ctx)
	var baseSHA, basedSource, runID string
	if loadErr == nil && ok {
		if targetRec := cur.Nodes[advance.targetNodeAddr]; targetRec != nil {
			baseSHA = targetRec.BaseSHA
			basedSource = targetRec.BasedSource
		}
		runID = cur.RunID
	}
	a.mu.Unlock()
	if loadErr != nil || runID == "" {
		return
	}
	req := &AdvanceForReworkReq{
		BaseSHA:       baseSHA,
		BasedSource:   basedSource,
		Reason:        advance.reason,
		ExpectedEpoch: advance.expectedEpoch,
	}
	if !a.runFallbackAdvanceRPC(ctx, runID, advance.triggerNodeAddr, advance.sourceEpoch, advance.targetNodeAddr, req) {
		return
	}
	a.mu.Lock()
	a.reconcileWake = true
	a.mu.Unlock()
}

// dispatchAfterChainSteps hands every planned after step to its out-of-turn dispatcher.
func (a *RunActor) dispatchAfterChainSteps(ctx context.Context, plan reconcilePlanResult) error {
	if status, ok := a.existingRunStatus(ctx); ok && isRunDeletingOrDeleted(status) {
		return nil
	}
	// After chain steps run outside the actor turn; the callback re-enters Reconcile. Each step
	// acquires a durable scheduling admission lease before its worker side effect and releases it
	// only after execute_action returns, so a pending Pause All commits after the in-flight step.
	for _, act := range plan.afterDispatches {
		lease, paused, pauseErr := a.beginSchedulingAdmission(ctx, act.req.RunID)
		if pauseErr != nil {
			return pauseErr
		}
		if paused {
			return nil
		}
		if a.opts.TaskDispatcher != nil {
			a.dispatchAfterStepLeased(ctx, act, lease)
			continue
		}
		go a.dispatchAfterStep(ctx, act, lease)
	}
	return nil
}

// dispatchAfterStepLeased hands one after step to the configured dispatcher, releasing the
// admission lease after the worker side effect completes.
func (a *RunActor) dispatchAfterStepLeased(ctx context.Context, act afterStepDispatch, lease *schedulingAdmissionLease) {
	req := AfterStepTaskRequest{
		RunID:        act.req.RunID,
		HostNodeAddr: act.hostCanon,
		Epoch:        act.epoch,
		StepIndex:    act.stepIndex,
		Req:          act.req,
		Tolerations:  act.tolerations,
	}
	release := func(releaseCtx context.Context) { lease.release(releaseCtx) }
	if admitted, ok := a.opts.TaskDispatcher.(AfterStepAdmissionDispatcher); ok {
		admitted.DispatchAfterStepAdmitted(ctx, req, release)
		return
	}
	a.opts.TaskDispatcher.DispatchAfterStep(ctx, req)
	release(ctx)
}

// reconcileLoopShouldContinue decides whether another planning pass is required.
func (a *RunActor) reconcileLoopShouldContinue(ctx context.Context, plan reconcilePlanResult) (persistedRunState, bool) {
	a.mu.Lock()
	latest, latestOK, _ := a.loadStateLocked(ctx)
	wake := a.reconcileWake || (latestOK && latest.Status == RunStatusRunning && plan.mutated && len(plan.dispatches) == 0 && len(plan.enqueues) == 0)
	if latestOK && isRunDeletingOrDeleted(latest.Status) {
		wake = false
	}
	a.reconcileWake = false
	a.mu.Unlock()
	return latest, wake
}

// dispatchNodes fans the pass' StartOrResume calls out concurrently, bounded by
// defaultConcurrentDispatchLimit. The group is deliberately built without a derived context and
// every call gets its own fast timeout: a transient failure of one node must never cancel its
// neighbours' dispatches.
func (a *RunActor) dispatchNodes(ctx context.Context, runID string, actions []dispatchNodeAction) []dispatchCallOutcome {
	outs := make([]dispatchCallOutcome, len(actions))
	if len(actions) == 0 {
		return outs
	}
	limit := defaultConcurrentDispatchLimit
	if limit > len(actions) {
		limit = len(actions)
	}
	g := new(errgroup.Group)
	g.SetLimit(limit)
	for i := range actions {
		idx := i
		g.Go(func() error {
			outs[idx] = a.startOrResumeNode(ctx, runID, actions[idx])
			return nil
		})
	}
	_ = g.Wait()
	return outs
}

// startOrResumeNode performs one StartOrResume call with its own timeout budget.
func (a *RunActor) startOrResumeNode(ctx context.Context, runID string, act dispatchNodeAction) dispatchCallOutcome {
	stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultFastActorRPCTimeout)
	defer cancelStep()
	_ = runID
	bridge := a.nibBridge()
	if bridge == nil {
		return dispatchCallOutcome{err: ErrNibTaskClientMissing, taskID: act.taskID}
	}
	return startNibTaskNode(stepCtx, bridge, act)
}

// startNibTaskNode submits one node dispatch through nib/client and adapts the verdict.
func startNibTaskNode(ctx context.Context, bridge *NibTaskBridge, act dispatchNodeAction) dispatchCallOutcome {
	if act.resume != nil {
		resp, err := bridge.Resume(ctx, *act.resume)
		if err != nil {
			if isNibResumeNotResumable(err) {
				return resolveNibResumeRejected(ctx, bridge, act)
			}
			return dispatchCallOutcome{err: err, taskID: act.taskID}
		}
		return dispatchCallOutcome{resp: nibResumeRespToStartResp(resp, act.epoch), taskID: act.taskID}
	}
	if act.reauthorize {
		resp, taskID, err := bridge.reauthorizeNibWorker(ctx, act.generation, act.epoch, act.req, act.candidateID)
		if err != nil {
			return dispatchCallOutcome{err: err, taskID: taskID}
		}
		return dispatchCallOutcome{resp: nibSubmitRespToStartResp(resp, act.epoch), taskID: taskID}
	}
	if act.candidateID != "" {
		nibReq, err := bridge.buildWorkerNibRequest(act.generation, act.epoch, act.req, act.candidateID)
		if err != nil {
			return dispatchCallOutcome{err: err, taskID: act.taskID}
		}
		submissions, err := bridge.DispatchDivergeCandidates(ctx, []NibTaskRequest{nibReq})
		taskID := act.taskID
		if len(submissions) > 0 && submissions[0].Spec.TaskID != "" {
			taskID = submissions[0].Spec.TaskID
		}
		if err != nil {
			return dispatchCallOutcome{err: err, taskID: taskID}
		}
		if len(submissions) == 0 || submissions[0].Resp == nil {
			return dispatchCallOutcome{err: fmt.Errorf("run: empty diverge submit response"), taskID: taskID}
		}
		return dispatchCallOutcome{
			resp: nibSubmitRespToStartResp(submissions[0].Resp, act.epoch), taskID: taskID,
		}
	}
	resp, taskID, err := bridge.DispatchWorker(ctx, act.generation, act.epoch, act.req)
	if err != nil {
		return dispatchCallOutcome{err: err, taskID: taskID}
	}
	return dispatchCallOutcome{resp: nibSubmitRespToStartResp(resp, act.epoch), taskID: taskID}
}

var errNibResumeTaskMissing = errors.New("run: nib task missing after RESUME_REJECTED")

// resolveNibResumeRejected reconciles a 409 RESUME_REJECTED against nib's authoritative task
// snapshot. A live active task means an earlier resume already took effect (for example after a
// lost reply), so the rejection is an idempotent no-op that restores the active status. A settled
// task carries its terminal snapshot into the reconcile fold so the normal receipt adoption path
// pins artifacts, persists the result and ACKs nib before releasing success or failure.
func resolveNibResumeRejected(ctx context.Context, bridge *NibTaskBridge, act dispatchNodeAction) dispatchCallOutcome {
	live, err := bridge.GetTask(ctx, act.taskID, act.generation)
	if err != nil {
		return dispatchCallOutcome{err: err, taskID: act.taskID}
	}
	if live == nil || !live.Found {
		return dispatchCallOutcome{err: errNibResumeTaskMissing, taskID: act.taskID}
	}
	if live.Terminal != nil || live.Status.IsTerminal() {
		return dispatchCallOutcome{terminal: live, taskID: act.taskID}
	}
	return dispatchCallOutcome{
		resp: &StartOrResumeResp{
			Accepted: true, Epoch: act.epoch, Status: nibTaskStatusToNodeStatus(live.Status),
		},
		taskID: act.taskID,
	}
}

// nibTaskStatusActive reports whether nib's live task state already reflects a successful
// resume, making a RESUME_REJECTED retry an idempotent no-op instead of an identity failure.
func nibTaskStatusActive(status model.TaskStatus) bool {
	switch status {
	case model.TaskStatusQueued, model.TaskStatusClaiming, model.TaskStatusLaunching,
		model.TaskStatusRunning, model.TaskStatusPausing:
		return true
	default:
		return false
	}
}

type reconcilePlanResult struct {
	dispatches        []dispatchNodeAction
	nibTerminalChecks []nibTerminalCheck
	enqueues          []enqueueMergeAction
	mergeRecoveries   []mergeRecoverAction
	reworkAdvances    []mergeReworkAdvanceAction
	fallbackAdvances  []fallbackAdvanceAction
	afterDispatches   []afterStepDispatch
	// trapReminders are per-step trap-timer reminders to (un)register after the actor lock is
	// released; they never run inside the planning pass.
	trapReminders []trapReminderAction
	// trapCards are `trap "human"` cards to raise on a host NodeActor after the lock is released.
	trapCards []trapCardAction
	// nibDecisions are taskless `trap "human"` Decision Center records to create after the lock
	// is released. They never create a Task or claim a worker slot.
	nibDecisions []nibDecisionCreateAction
	// trapPolls are single poll attempts of `trap "probe"` / `trap "github_pr"` steps to dispatch
	// after the actor lock is released; a poll never runs inside the planning pass.
	trapPolls []trapPollAction
	// trapPollReminders are periodic polling reminders to (un)register after the lock is released.
	trapPollReminders []trapPollReminderAction
	// anchors are base-branch anchors registered during planning and pushed after the lock is
	// released, before any pinned node is dispatched.
	anchors []baseAnchorAction
	// gitTasks are the out-of-turn Git operations queued by this pass (async mode only). They are
	// dispatched right after the actor lock is released; the durable intent lives in PendingGitOp.
	gitTasks []gitTaskAction
	// promotions are the synchronous shared-work-ref publications of this pass, executed after the
	// actor lock is released and before any gated consumer may dispatch.
	promotions []workPromotionAction
	// workCandidateResolves are synchronous candidate-branch lookups that feed the promotion gate.
	workCandidateResolves []workCandidateResolveAction
	// promotionReconciles are the synchronous lost-callback `ls-remote` checks of this pass.
	promotionReconciles []workPromotionReconcileAction
	// afterChainCandidatePins are the synchronous create-only pins of after-chain final pairs.
	afterChainCandidatePins []workPromotionAction
	// pausingTick carries the PAUSING resend / grace-expiry intents of this pass. They are executed
	// right after the actor lock is released, never inside the planning pass.
	pausingTick pausingTickActions
	mutated     bool
	// persist forces a state write without waking the reconciler loop. Arming a trap step must
	// survive a crash but must never spin `Reconcile`.
	persist       bool
	statusChanged bool
	// topology holds the graph expansions discovered while planning. They are published only
	// after the actor mutex is released so no bus call ever runs inside the critical section.
	topology []topologySnapshot
	// forceFinalized carries force-accepted nodes whose shared work ref promotion just confirmed,
	// so their status and audit events publish only after the mutation is durable and unlocked.
	forceFinalized []forceSucceedFinalizedNotice
}

// forceSucceedFinalizedNotice describes one force-accepted node finalized after promotion confirmation.
type forceSucceedFinalizedNotice struct {
	rec         *nodeStateRecord
	priorStatus NodeStatus
	priorErr    string
}

// addMergeRecovery records one target MergeActor cold-snapshot reconciliation,
// deduplicated by repository and effective target branch.
func (r *reconcilePlanResult) addMergeRecovery(repoURL, targetBranch, mergeCanonAddr string) {
	if r == nil {
		return
	}
	repoURL = strings.TrimSpace(repoURL)
	targetBranch = strings.TrimSpace(targetBranch)
	if repoURL == "" || targetBranch == "" {
		return
	}
	for _, existing := range r.mergeRecoveries {
		if existing.repoURL == repoURL && existing.targetBranch == targetBranch {
			return
		}
	}
	r.mergeRecoveries = append(r.mergeRecoveries, mergeRecoverAction{
		repoURL:        repoURL,
		targetBranch:   targetBranch,
		mergeCanonAddr: mergeCanonAddr,
	})
}

// addTopologyNode records one expanded instance under its reason so the reconciler can publish a
// single `topology_changed` frame per reason after the lock is released.
func (r *reconcilePlanResult) addTopologyNode(reason string, rec *nodeStateRecord) {
	if r == nil || rec == nil {
		return
	}
	addr := strings.TrimSpace(rec.Address)
	if addr == "" {
		return
	}
	entry := topologyAddedNode{
		NodeAddr: addr,
		NodeID:   strings.TrimSpace(rec.CanonicalAddress),
		Kind:     strings.TrimSpace(rec.Kind),
		Parent:   strings.TrimSpace(rec.ParentDynamicAddr),
	}
	for i := range r.topology {
		if r.topology[i].Reason != reason {
			continue
		}
		r.topology[i].Added = append(r.topology[i].Added, entry)
		if rec.CurrentEpoch > r.topology[i].Epoch {
			r.topology[i].Epoch = rec.CurrentEpoch
		}
		return
	}
	r.topology = append(r.topology, topologySnapshot{
		Reason: reason,
		Added:  []topologyAddedNode{entry},
		Epoch:  rec.CurrentEpoch,
	})
}

// trapReminderAction (un)registers one per-step trap-timer reminder outside the actor lock.
type trapReminderAction struct {
	name       string
	dueTime    time.Duration
	unregister bool
}

// trapCardAction raises one `trap "human"` decision card on a host NodeActor.
type trapCardAction struct {
	hostCanon string
	req       *RaiseTrapDecisionReq
}

func (a *RunActor) planReconcileActionsLocked(
	ctx context.Context,
	st *persistedRunState,
	loaded *plan.LoadedArchive,
) (reconcilePlanResult, error) {
	var res reconcilePlanResult
	rootPlan := loaded.Plan
	// While a FAILED run carries a pending force-accept, only the accepted node's promotion may
	// advance. Ordinary DAG planning resumes after confirmation makes the run RUNNING.
	if isTerminalRunStatus(st.Status) && hasPendingForceAccept(*st) {
		if err := a.planPendingForceAcceptPromotionsLocked(st, &res); err != nil {
			return res, err
		}
		if err := a.planAfterChainCandidatePinsLocked(st, &res); err != nil {
			return res, err
		}
		if err := a.finalizeWorkPromotionPendingLocked(st, loaded, &res, true); err != nil {
			return res, err
		}
		if isTerminalRunStatus(st.Status) {
			return res, nil
		}
	}
	// Resolve outstanding `after` chains first so hosts that just completed stay RUNNING and
	// keep gating their downstream nodes in this very pass.
	if seeded, err := a.seedAfterChainsLocked(st, loaded); err != nil {
		return res, err
	} else if seeded {
		res.mutated = true
	}
	res.fallbackAdvances = a.collectReplayableFallbackAdvances(st)
	if len(res.fallbackAdvances) > 0 {
		res.mutated = true
	}
	a.reconcileDivergeGroupsLocked(st, &res)

	// Check for PAUSING -> PAUSED before planning promotion Git work or any new work. A
	// forced-pause reminder must never re-arm a promotion that its own settle fences.
	if pauseFencesGitWork(st) {
		return a.planPausedReconcileLocked(ctx, st, loaded, rootPlan, res)
	}

	if err := a.planWorkPromotionsLocked(st, &res); err != nil {
		return res, err
	}
	if err := a.planAfterChainCandidatePinsLocked(st, &res); err != nil {
		return res, err
	}
	if err := a.finalizeWorkPromotionPendingLocked(st, loaded, &res, false); err != nil {
		return res, err
	}
	a.planNibTerminalChecksLocked(st, &res)

	if err := a.reconcilePlanScopeLocked(ctx, st, loaded, rootPlan, nil, "", nil, &res); err != nil {
		return res, err
	}
	// A merge can become SUCCEEDED during this pass; resolve its chain before the DAG gates run.
	if seeded, err := a.seedAfterChainsLocked(st, loaded); err != nil {
		return res, err
	} else if seeded {
		res.mutated = true
	}
	if err := a.planAfterStepDispatchesLocked(st, loaded, &res); err != nil {
		return res, err
	}

	// Evaluate top-level preserves & outputs when DAG nodes complete.
	evalCtx, err := a.buildScopeEvalContext(st, rootPlan, nil, "")
	if err != nil {
		return res, err
	}
	if a.evaluatePreservesRecursive(st, rootPlan, nil, "", evalCtx) {
		res.mutated = true
	}
	if done, err := a.completeRunIfSucceeded(st, rootPlan, evalCtx, &res); err != nil {
		return res, err
	} else if done {
		return res, nil
	}
	updateWaitingHumanStatusLocked(st, &res)
	return res, nil
}

// planPausedReconcileLocked handles the PAUSING -> PAUSED path without planning new work.
func (a *RunActor) planPausedReconcileLocked(
	ctx context.Context,
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	rootPlan *plan.Plan,
	res reconcilePlanResult,
) (reconcilePlanResult, error) {
	// Discard any promotion plan that an earlier pass segment may have queued before the pause
	// state was observed: the settle fences those tokens in this same turn.
	res.workCandidateResolves = nil
	res.promotions = nil
	res.promotionReconciles = nil
	res.afterChainCandidatePins = nil
	res.gitTasks = nil
	if finalizeMergedTracksLocked(st) {
		res.mutated = true
	}
	if seeded, err := a.seedAfterChainsLocked(st, loaded); err != nil {
		return res, err
	} else if seeded {
		res.mutated = true
	}
	res.reworkAdvances = collectMergeReworkAdvanceLocked(st)
	if len(res.reworkAdvances) > 0 {
		res.mutated = true
	}
	// A persisted ENQUEUING track may have lost its sender ticket if the actor restarted
	// before the enqueue RPC reached MergeActor, or before its reply was folded. Re-issuing
	// the same persisted identity is idempotent at MergeActor: it either admits the missing
	// ticket or returns the accepted one without duplicate admission. Do this only while the
	// pause is still cooperative; a forced pause cancels and retires in-flight tracks below.
	if st.Status == RunStatusPausing && !st.ForcePause && !pauseGraceExpired(a, st) {
		recovered, err := a.planPausedMergeEnqueueRecoveryLocked(ctx, st, loaded, rootPlan, &res)
		if err != nil {
			return res, err
		}
		if recovered {
			res.mutated = true
		}
	}
	if allDAGNodesSucceeded(st) {
		evalCtx, err := a.buildScopeEvalContext(st, rootPlan, nil, "")
		if err != nil {
			return res, err
		}
		if done, err := a.completeRunIfSucceeded(st, rootPlan, evalCtx, &res); err != nil {
			return res, err
		} else if done {
			return res, nil
		}
	}
	if st.Status != RunStatusPaused && pauseSettled(st) {
		st.Status = RunStatusPaused
		st.PauseGraceDeadline = time.Time{}
		st.ForcePause = false
		clearPendingGitOps(st)
		markPausedProjectionPending(st)
		res.mutated = true
		res.statusChanged = true
	}
	if st.Status == RunStatusPausing {
		// Design D9: the reconcile reminder is the only clock. Re-ask every in-flight worker on
		// each tick, or force-terminate the stragglers once the pause grace window expired.
		res.pausingTick = a.pausingTickActionsLocked(st)
		if res.pausingTick.force {
			res.mutated = true
			res.statusChanged = true
		}
	}
	if st.Status == RunStatusPaused && st.ResumeQueued {
		// The settle observed inside this very pass hands the run over to the queued resume, so
		// the caller replays the loop instead of returning a PAUSED the operator already undid.
		a.reconcileWake = true
	}
	return res, nil
}

// planPausedMergeEnqueueRecoveryLocked re-plans persisted ENQUEUING merge tracks while a
// cooperative pause is waiting for their intake. Fresh candidates are never started here;
// only identities already durably recorded as ENQUEUING are re-issued so a lost pre-RPC or
// pre-reply sender ticket cannot strand PAUSING indefinitely. The traversal walks child
// module scopes as well as the root so a paused run cannot be stranded by a merge nested in
// a module.
func (a *RunActor) planPausedMergeEnqueueRecoveryLocked(
	ctx context.Context,
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	rootPlan *plan.Plan,
	res *reconcilePlanResult,
) (bool, error) {
	if a.opts.MergeController == nil || rootPlan == nil {
		return false, nil
	}
	return a.planPausedMergeEnqueueRecoveryScopeLocked(ctx, st, loaded, rootPlan, nil, "", res)
}

func (a *RunActor) planPausedMergeEnqueueRecoveryScopeLocked(
	ctx context.Context,
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	currentPlan *plan.Plan,
	parentPlans []*plan.Plan,
	modulePrefix string,
	res *reconcilePlanResult,
) (bool, error) {
	if currentPlan == nil || !scopeHasEnqueuingMerge(st, currentPlan, modulePrefix) {
		return false, nil
	}
	evalCtx, err := a.buildScopeEvalContext(st, currentPlan, parentPlans, modulePrefix)
	if err != nil {
		return false, err
	}
	evalScope := &EvalScope{
		Plan:        currentPlan,
		ParentPlans: parentPlans,
		BaseDir:     bundleDirForPlan(loaded, currentPlan),
	}
	recovered := false
	for _, n := range currentPlan.Nodes() {
		canon := canonicalForNode(n, modulePrefix)
		switch n.Kind {
		case "merge":
			rec := st.Nodes[canon]
			if rec == nil || rec.Kind != "merge" || !mergeRecordHasEnqueuing(rec) {
				continue
			}
			changed, err := a.planPausedMergeEnqueueRecoveryNodeLocked(
				ctx, st, loaded, currentPlan, parentPlans, modulePrefix, n, rec, evalCtx, evalScope, res,
			)
			if err != nil {
				return recovered, err
			}
			recovered = recovered || changed
		case "module":
			if n.Module == nil || n.Module.Plan == nil || !scopeHasEnqueuingMerge(st, n.Module.Plan, canon) {
				continue
			}
			bound, err := a.runHooks().EvalModuleInputs(ctx, EvalModuleRequest{
				EvalCtx: evalCtx,
				Scope:   evalScope,
				Node:    n,
			})
			if err != nil {
				return recovered, err
			}
			childPlan := bound.Plan
			if childPlan == nil {
				childPlan = n.Module.Plan
			}
			childParents := append(slices.Clone(parentPlans), currentPlan)
			changed, err := a.planPausedMergeEnqueueRecoveryScopeLocked(
				ctx, st, loaded, childPlan, childParents, canon, res,
			)
			if err != nil {
				return recovered, err
			}
			recovered = recovered || changed
		}
	}
	return recovered, nil
}

// mergeRecordHasEnqueuing reports whether a merge record still owns a durable ENQUEUING
// identity that cooperative pause recovery must resolve.
func mergeRecordHasEnqueuing(rec *nodeStateRecord) bool {
	if rec == nil || rec.Kind != "merge" {
		return false
	}
	ensureMergeCandidateTracking(rec)
	for _, track := range rec.MergeCandidates {
		if track.State == protocol.MergeTrackEnqueuing {
			return true
		}
	}
	return false
}

// scopeHasEnqueuingMerge walks the static plan tree (including nested modules) so pause
// recovery can skip scopes that hold no persisted ENQUEUING merge identity without
// evaluating module inputs that may not be bound yet.
func scopeHasEnqueuingMerge(st *persistedRunState, p *plan.Plan, modulePrefix string) bool {
	if st == nil || p == nil {
		return false
	}
	for _, n := range p.Nodes() {
		canon := canonicalForNode(n, modulePrefix)
		switch n.Kind {
		case "merge":
			if mergeRecordHasEnqueuing(st.Nodes[canon]) {
				return true
			}
		case "module":
			if n.Module != nil && n.Module.Plan != nil && scopeHasEnqueuingMerge(st, n.Module.Plan, canon) {
				return true
			}
		}
	}
	return false
}

func (a *RunActor) planPausedMergeEnqueueRecoveryNodeLocked(
	ctx context.Context,
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	currentPlan *plan.Plan,
	parentPlans []*plan.Plan,
	modulePrefix string,
	n plan.NodeSpec,
	rec *nodeStateRecord,
	evalCtx *hcl.EvalContext,
	evalScope *EvalScope,
	res *reconcilePlanResult,
) (bool, error) {
	if !mergeRecordHasEnqueuing(rec) {
		return false, nil
	}
	mat, err := a.runHooks().EvalMergeBase(ctx, EvalMergeRequest{
		EvalCtx: evalCtx,
		Scope:   evalScope,
		Node:    n,
	})
	if err != nil {
		return false, err
	}
	mat, err = a.applyMergeNodeOverride(st, n, rec, evalCtx, mat, res)
	if err != nil {
		return false, err
	}
	repoURL := resolveMergeRepoURL(st, currentPlan, rec, mat)
	if strings.TrimSpace(rec.RepoURL) != "" {
		repoURL = rec.RepoURL
	}
	targetBranch := strings.TrimSpace(rec.TargetBranch)
	if repoURL == "" || targetBranch == "" {
		return false, nil
	}
	sandboxCfg, err := extractMergeSandboxConfig(mat.Sandbox, evalCtx, currentPlan, parentPlans)
	if err != nil {
		return false, err
	}
	envKeys, _ := actorcfg.ExtractNodeEnvRefs(loaded.Plan, rec.CanonicalAddress)
	tokenRef, sshKeyRef := findSourceCredentialRefs(st, repoURL)
	candidates := prepareMergeCandidates(st, currentPlan, modulePrefix, n, rec)
	return planPausedMergeEnqueueRecoveryTracksLocked(
		st, currentPlan, rec, mat, repoURL, targetBranch, sandboxCfg, envKeys, tokenRef, sshKeyRef, candidates, res,
	), nil
}

// planPausedMergeEnqueueRecoveryTracksLocked re-issues every persisted ENQUEUING identity
// whose candidate still matches, and retires identities whose source epoch has moved on.
func planPausedMergeEnqueueRecoveryTracksLocked(
	st *persistedRunState,
	currentPlan *plan.Plan,
	rec *nodeStateRecord,
	mat MergePolicy,
	repoURL, targetBranch string,
	sandboxCfg sandboxspec.SandboxConfig,
	envKeys []string,
	tokenRef, sshKeyRef *string,
	candidates []mergeCandidateSource,
	res *reconcilePlanResult,
) bool {
	bySource := make(map[string]mergeCandidateSource, len(candidates))
	for _, cand := range candidates {
		bySource[cand.canonAddr] = cand
	}
	recovered := false
	for source, track := range rec.MergeCandidates {
		if track.State != protocol.MergeTrackEnqueuing {
			continue
		}
		srcRec := st.Nodes[source]
		cand, ok := bySource[source]
		if srcRec == nil || !ok || cand.epoch != track.SourceEpoch || cand.workBranch == "" {
			// The identity can no longer match any live candidate (for example after a
			// rework advanced the source epoch). Retire it so PAUSING is not stranded.
			setMergeCandidateState(rec, source, MergeCandidateTrack{})
			recovered = true
			continue
		}
		ensureMergeEpoch(rec)
		res.enqueues = append(res.enqueues, enqueueMergeAction{
			mergeCanonAddr: rec.CanonicalAddress,
			sourceCanon:    source,
			sourceEpoch:    track.SourceEpoch,
			mergeEpoch:     rec.MergeEpoch,
			repoURL:        repoURL,
			targetBranch:   targetBranch,
			recovery:       true,
			req: &mergeapi.EnqueueCandidateReq{
				RunID:               st.RunID,
				MergeNodeAddr:       rec.CanonicalAddress,
				MergeEpoch:          rec.MergeEpoch,
				SourceNodeAddr:      source,
				SourceEpoch:         track.SourceEpoch,
				RepoURL:             repoURL,
				BasedSource:         resolveMergeBaseSource(rec, ""),
				BaseSHA:             rec.BaseSHA,
				BranchPreRegistered: rec.BaseSHA != "" && repoURL != "",
				CandidateBranch:     cand.candidateBranch,
				CandidateCommitSHA:  cand.commitSHA,
				Strategy:            string(git.NormalizeMergeStrategy(mat.Strategy)),
				Namespace:           st.Namespace,
				RunOverrides:        maps.Clone(st.RunOverrides),
				RequiredEnvKeys:     envKeys,
				TokenRef:            tokenRef,
				SSHKeyRef:           sshKeyRef,
				Auth:                git.AuthConfig{TokenRef: tokenRef, SSHKeyRef: sshKeyRef},
				RequiredArch:        st.RequiredArch,
				Sandbox:             sandboxCfg,
				Gatekeepers:         slices.Clone(mat.Gatekeepers),
				Tolerations:         slices.Clone(mat.Tolerations),
				PlanBlobKey:         st.PlanBlobKey,
				PlanSHA256:          st.PlanSHA256,
				BundlePath:          currentPlan.BundlePath(),
			},
		})
		recovered = true
	}
	return recovered
}

func pauseGraceExpired(a *RunActor, st *persistedRunState) bool {
	return st != nil && !st.PauseGraceDeadline.IsZero() && !a.opts.Clock().Before(st.PauseGraceDeadline)
}

// completeRunIfSucceeded evaluates outputs and latches SUCCEEDED once every DAG node is done.
func (a *RunActor) completeRunIfSucceeded(st *persistedRunState, rootPlan *plan.Plan, evalCtx *hcl.EvalContext, res *reconcilePlanResult) (bool, error) {
	if !allDAGNodesSucceeded(st) {
		return false, nil
	}
	outputs, err := a.evaluatePlanOutputsMap(rootPlan, evalCtx)
	if err != nil {
		return false, err
	}
	st.Outputs = outputs
	st.Status = RunStatusSucceeded
	st.ErrorMessage = ""
	res.mutated = true
	res.statusChanged = true
	return true, nil
}

func updateWaitingHumanStatusLocked(st *persistedRunState, res *reconcilePlanResult) {
	// Update WAITING_HUMAN vs RUNNING status dynamically.
	if hasWaitingHuman(st) {
		if st.Status != RunStatusWaitingHuman {
			st.Status = RunStatusWaitingHuman
			res.mutated = true
			res.statusChanged = true
		}
		return
	}
	if st.Status == RunStatusWaitingHuman || st.Status == RunStatusPending {
		st.Status = RunStatusRunning
		res.mutated = true
		res.statusChanged = true
	}
}

// reconcileScope carries the per-plan-scope state threaded through the node planners.
type reconcileScope struct {
	ctx            context.Context
	st             *persistedRunState
	loaded         *plan.LoadedArchive
	currentPlan    *plan.Plan
	parentPlans    []*plan.Plan
	modulePrefix   string
	parallelBudget *int
	nodeByLocal    map[string]plan.NodeSpec
	evalCtx        *hcl.EvalContext
	evalScope      *EvalScope
	res            *reconcilePlanResult
	activeInModule int
}

func (a *RunActor) reconcilePlanScopeLocked(
	ctx context.Context,
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	currentPlan *plan.Plan,
	parentPlans []*plan.Plan,
	modulePrefix string,
	parallelBudget *int,
	res *reconcilePlanResult,
) error {
	if currentPlan == nil {
		return nil
	}
	scope, err := a.newReconcileScope(ctx, st, loaded, currentPlan, parentPlans, modulePrefix, parallelBudget, res)
	if err != nil {
		return err
	}
	for _, n := range currentPlan.Nodes() {
		if err := a.reconcileOnePlanNode(scope, n, canonicalForNode(n, modulePrefix)); err != nil {
			return err
		}
	}
	return nil
}

// newReconcileScope snapshots the scope eval context and the module parallelism bookkeeping.
func (a *RunActor) newReconcileScope(
	ctx context.Context,
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	currentPlan *plan.Plan,
	parentPlans []*plan.Plan,
	modulePrefix string,
	parallelBudget *int,
	res *reconcilePlanResult,
) (*reconcileScope, error) {
	nodes := currentPlan.Nodes()
	scope := &reconcileScope{
		ctx:            ctx,
		st:             st,
		loaded:         loaded,
		currentPlan:    currentPlan,
		parentPlans:    parentPlans,
		modulePrefix:   modulePrefix,
		parallelBudget: parallelBudget,
		nodeByLocal:    make(map[string]plan.NodeSpec, len(nodes)),
		res:            res,
	}
	for _, n := range nodes {
		scope.nodeByLocal[n.Address] = n
	}
	scope.activeInModule = countActiveModuleSlots(st, nodes, modulePrefix, parallelBudget != nil)
	evalCtx, err := a.buildScopeEvalContext(st, currentPlan, parentPlans, modulePrefix)
	if err != nil {
		return nil, err
	}
	scope.evalCtx = evalCtx
	scope.evalScope = &EvalScope{
		Plan:        currentPlan,
		ParentPlans: parentPlans,
		BaseDir:     bundleDirForPlan(loaded, currentPlan),
	}
	return scope, nil
}

// countActiveModuleSlots counts the slots this scope already occupies, if module.parallelism is set.
func countActiveModuleSlots(st *persistedRunState, nodes []plan.NodeSpec, modulePrefix string, parallelEnabled bool) int {
	if !parallelEnabled {
		return 0
	}
	active := 0
	for _, n := range nodes {
		canon := canonicalForNode(n, modulePrefix)
		switch n.Kind {
		case "worker", "merge":
			if rec := st.Nodes[canon]; rec != nil && isNodeSlotActive(rec.Status) {
				active++
			}
		case "dynamic_worker", "serialized_worker":
			if rec := st.Nodes[canon]; rec != nil && rec.DynamicExpanded {
				for _, k := range rec.DynamicKeys {
					if inst := st.Nodes[dynamicInstanceCanon(canon, k)]; inst != nil && isNodeSlotActive(inst.Status) {
						active++
					}
				}
			}
		}
	}
	return active
}

// reconcileOnePlanNode dispatches one plan node to its kind-specific planner.
func (a *RunActor) reconcileOnePlanNode(scope *reconcileScope, n plan.NodeSpec, canon string) error {
	switch n.Kind {
	case "worker":
		return a.reconcileWorkerNodeLocked(scope, n, canon)
	case "dynamic_worker":
		return a.reconcileDynamicWorkerNodeLocked(scope, n, canon)
	case "serialized_worker":
		return a.reconcileSerializedWorkerNodeLocked(scope, n, canon)
	case "action", "trap":
		// Declarative only: no top-level dispatch, see seedPlanNodesRecursive. A trap step is
		// suspended from planAfterStepDispatchesLocked instead.
		return nil
	case "merge":
		return a.reconcileMergePlanNodeLocked(scope, n)
	case "module":
		return a.reconcileModuleNodeLocked(scope, n, canon)
	}
	return nil
}

// reconcileMergePlanNodeLocked plans one merge host.
func (a *RunActor) reconcileMergePlanNodeLocked(scope *reconcileScope, n plan.NodeSpec) error {
	rec := ensureNodeRecord(scope.st, scope.currentPlan, n, scope.modulePrefix)
	if rec.Status == StatusSucceeded || rec.Status == StatusFailed {
		return nil
	}
	return a.reconcileMergeNodeLocked(
		scope.ctx,
		scope.st,
		scope.loaded,
		scope.currentPlan,
		scope.parentPlans,
		scope.modulePrefix,
		scope.nodeByLocal,
		scope.evalCtx,
		scope.evalScope,
		n,
		rec,
		scope.res,
	)
}

// reconcileWorkerNodeLocked plans one plain worker node.
func (a *RunActor) reconcileWorkerNodeLocked(scope *reconcileScope, n plan.NodeSpec, canon string) error {
	rec := ensureNodeRecord(scope.st, scope.currentPlan, n, scope.modulePrefix)
	if rec.Status != StatusPending {
		return nil
	}
	if isFallbackAdvanceTarget(scope.st, canon) {
		return nil
	}
	if !areLocalDepsSucceeded(scope.st, scope.nodeByLocal, scope.modulePrefix, n.Dependencies) {
		return nil
	}
	if scope.parallelBudget != nil && scope.activeInModule >= *scope.parallelBudget {
		return nil
	}
	mat, err := a.runHooks().EvalReadyWorker(scope.ctx, EvalWorkerRequest{EvalCtx: scope.evalCtx, Scope: scope.evalScope, Node: n})
	if err != nil {
		return err
	}
	if group, ok := scope.st.DivergeGroups[canon]; ok {
		return a.reconcileDivergeWorkerNodeLocked(scope, n, rec, mat, group)
	}
	ready, err := a.prepareWorkerDispatchLocked(scope.ctx, scope.st, scope.loaded, scope.currentPlan, scope.parentPlans, scope.evalCtx, scope.evalScope, n, rec, mat, nil, scope.res)
	if err != nil {
		return err
	}
	if !ready {
		// Suspended on an out-of-turn Git operation: the node stays PENDING and consumes no
		// parallelism budget until the callback re-plans it.
		return nil
	}
	rec.Status = StatusQueuedSlot
	scope.activeInModule++
	scope.res.mutated = true
	return nil
}

// reconcileDivergeWorkerNodeLocked prepares the shared baseline once and dispatches each pending
// candidate through its own isolated record, TaskID and OwnerRef.SubID.
func (a *RunActor) reconcileDivergeWorkerNodeLocked(
	scope *reconcileScope,
	plannedNode plan.NodeSpec,
	parent *nodeStateRecord,
	mat WorkerConfig,
	group DivergeGroupState,
) error {
	pending := make([]DivergeCandidateSpec, 0, len(group.Candidates))
	for _, spec := range group.Candidates {
		candRec := ensureDivergeCandidateRecord(scope.st, parent, spec)
		if candRec != nil && candRec.Status == StatusPending {
			pending = append(pending, spec)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	probe := *parent
	before := len(scope.res.dispatches)
	ready, err := a.prepareWorkerDispatchLocked(
		scope.ctx, scope.st, scope.loaded, scope.currentPlan, scope.parentPlans,
		scope.evalCtx, scope.evalScope, plannedNode, &probe, mat, nil, scope.res,
	)
	var base dispatchNodeAction
	if len(scope.res.dispatches) > before {
		base = scope.res.dispatches[before]
		scope.res.dispatches = scope.res.dispatches[:before]
	}
	if err != nil {
		return err
	}
	copyDivergeParentResolution(parent, &probe)
	if !ready {
		return nil
	}
	if base.req == nil {
		return fmt.Errorf("run: prepare diverge node %s produced no dispatch request", parent.CanonicalAddress)
	}
	for _, spec := range pending {
		candRec := ensureDivergeCandidateRecord(scope.st, parent, spec)
		if candRec == nil {
			continue
		}
		candRec.Status = StatusQueuedSlot
		candRec.RepoURL = parent.RepoURL
		candRec.BasedSource = parent.BasedSource
		candRec.BaseSHA = parent.BaseSHA
		if candRec.CurrentEpoch == 0 {
			candRec.CurrentEpoch = parent.CurrentEpoch
		}
		action := a.divergeCandidateAction(scope.st, parent, candRec, spec, base)
		scope.res.dispatches = append(scope.res.dispatches, action)
	}
	scope.activeInModule++
	scope.res.mutated = true
	return nil
}

// reconcileDynamicWorkerNodeLocked plans one fan-out dynamic_worker host and its instances.
func (a *RunActor) reconcileDynamicWorkerNodeLocked(scope *reconcileScope, n plan.NodeSpec, canon string) error {
	rec := ensureNodeRecord(scope.st, scope.currentPlan, n, scope.modulePrefix)
	if !areLocalDepsSucceeded(scope.st, scope.nodeByLocal, scope.modulePrefix, n.Dependencies) {
		return nil
	}
	if p := plannedDynamicParallelism(n.Config); p != nil && (rec.Parallelism == nil || *rec.Parallelism != *p) {
		rec.Parallelism = p
		scope.res.mutated = true
	}
	if !rec.DynamicExpanded {
		if err := a.expandDynamicWorkerLocked(scope, n, canon, rec); err != nil {
			return err
		}
	}
	if len(rec.DynamicKeys) == 0 {
		if rec.Status != StatusSucceeded {
			rec.Status = StatusSucceeded
			scope.res.mutated = true
		}
		return nil
	}
	agg := summarizeDynamicWorker(scope.st, canon, rec)
	if agg.allDone {
		if rec.Status != StatusSucceeded {
			rec.Status = StatusSucceeded
			scope.res.mutated = true
		}
		return nil
	}
	target := StatusRunning
	if agg.anyWaiting {
		target = StatusWaitingHuman
	}
	if rec.Status != target {
		rec.Status = target
		scope.res.mutated = true
	}
	return a.dispatchDynamicPendingInstances(scope, n, canon, rec, agg.active)
}

// expandDynamicWorkerLocked materializes the evaluated workers list of a dynamic_worker.
func (a *RunActor) expandDynamicWorkerLocked(scope *reconcileScope, n plan.NodeSpec, canon string, rec *nodeStateRecord) error {
	items, err := a.runHooks().EvalDynamicWorkerList(scope.ctx, EvalDynamicWorkerRequest{EvalCtx: scope.evalCtx, Scope: scope.evalScope, Node: n})
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(items))
	rec.DynamicExpanded = true
	rec.DynamicElements = make(map[string]WireValue, len(items))
	for _, item := range items {
		k := item.Name
		keys = append(keys, k)
		wv, wErr := EncodeWireValue(item.Value)
		if wErr != nil {
			return fmt.Errorf("encode dynamic_worker %s[%s]: %w", canon, k, wErr)
		}
		rec.DynamicElements[k] = wv
		instCanon := dynamicInstanceCanon(canon, k)
		if _, ok := scope.st.Nodes[instCanon]; !ok {
			scope.st.Nodes[instCanon] = &nodeStateRecord{
				Address:           fmt.Sprintf("%s[%s]", n.Address, k),
				CanonicalAddress:  instCanon,
				Kind:              "worker",
				ModulePath:        scope.modulePrefix,
				ParentDynamicAddr: canon,
				DynamicKey:        k,
				DependsOn:         []string{canon},
				Status:            StatusPending,
				CurrentEpoch:      1,
				Generation:        rec.ChildGenerationFloor[instCanon],
			}
			scope.res.addTopologyNode(topologyReasonDynamicWorkerExpanded, scope.st.Nodes[instCanon])
		}
		// Capture the instance `after` chain while the bound workers value is still in scope; it
		// is armed once the instance completes.
		if seedErr := a.seedExpandedInstanceChainLocked(scope.evalCtx, n, k, scope.st.Nodes[instCanon]); seedErr != nil {
			return seedErr
		}
	}
	rec.DynamicKeys = keys
	if len(keys) != 0 {
		rec.Status = StatusRunning
	}
	scope.res.mutated = true
	return nil
}

// dynamicWorkerAggregate summarizes the instance states of one dynamic_worker.
type dynamicWorkerAggregate struct {
	allDone    bool
	anyWaiting bool
	active     int
}

func summarizeDynamicWorker(st *persistedRunState, canon string, rec *nodeStateRecord) dynamicWorkerAggregate {
	agg := dynamicWorkerAggregate{allDone: true}
	for _, k := range rec.DynamicKeys {
		inst := st.Nodes[dynamicInstanceCanon(canon, k)]
		if inst == nil {
			agg.allDone = false
			continue
		}
		if inst.Status != StatusSucceeded {
			agg.allDone = false
		}
		if inst.Status == StatusWaitingHuman {
			agg.anyWaiting = true
		}
		if isDynamicSiblingActive(inst.Status) {
			agg.active++
		}
	}
	return agg
}

// dispatchDynamicPendingInstances starts every PENDING instance within the chain and module budgets.
func (a *RunActor) dispatchDynamicPendingInstances(scope *reconcileScope, n plan.NodeSpec, canon string, rec *nodeStateRecord, activeInDyn int) error {
	dynLimit := dynamicWorkerDispatchLimit(n.Config, rec.Parallelism)
	var dynConfigs map[string]WorkerConfig
	for _, k := range rec.DynamicKeys {
		inst := scope.st.Nodes[dynamicInstanceCanon(canon, k)]
		if inst == nil || inst.Status != StatusPending {
			continue
		}
		if scope.parallelBudget != nil && scope.activeInModule >= *scope.parallelBudget {
			break
		}
		if dynLimit > 0 && activeInDyn >= dynLimit {
			break
		}
		if dynConfigs == nil {
			items, err := a.runHooks().EvalDynamicWorkerList(scope.ctx, EvalDynamicWorkerRequest{EvalCtx: scope.evalCtx, Scope: scope.evalScope, Node: n})
			if err != nil {
				return err
			}
			dynConfigs = make(map[string]WorkerConfig, len(items))
			for _, item := range items {
				dynConfigs[item.Name] = item.Config
			}
		}
		mat, ok := dynConfigs[k]
		if !ok {
			return fmt.Errorf("dynamic_worker %s: worker %q is missing from the evaluated workers list", canon, k)
		}
		ready, err := a.prepareWorkerDispatchLocked(scope.ctx, scope.st, scope.loaded, scope.currentPlan, scope.parentPlans, scope.evalCtx, scope.evalScope, n, inst, mat, nil, scope.res)
		if err != nil {
			return err
		}
		if !ready {
			continue
		}
		inst.Status = StatusQueuedSlot
		scope.activeInModule++
		activeInDyn++
		scope.res.mutated = true
	}
	return nil
}

// reconcileSerializedWorkerNodeLocked plans one rolling serialized_worker chain.
func (a *RunActor) reconcileSerializedWorkerNodeLocked(scope *reconcileScope, n plan.NodeSpec, canon string) error {
	rec := ensureNodeRecord(scope.st, scope.currentPlan, n, scope.modulePrefix)
	if !areLocalDepsSucceeded(scope.st, scope.nodeByLocal, scope.modulePrefix, n.Dependencies) {
		return nil
	}
	expanded := false
	if !rec.DynamicExpanded {
		var parked bool
		var err error
		expanded, parked, err = a.expandSerializedWorkerLocked(scope, n, canon, rec)
		if err != nil {
			return err
		}
		if parked {
			// A deferred workers list or an unresolved initial pin parks the chain: it must not
			// fall through to the zero-slice pass-through below.
			return nil
		}
	}
	if len(rec.DynamicKeys) == 0 {
		a.publishSerializedPassThrough(scope, rec, expanded)
		return nil
	}
	allDone, anyWaiting := serializedChainAggregate(scope.st, canon, rec)
	if allDone {
		// A rolling result may only be published once the last slice's pair is verified: an
		// unverified tool echo or an unconfirmed pin must never become the coordinator's pair.
		last := scope.st.Nodes[dynamicInstanceCanon(canon, rec.DynamicKeys[len(rec.DynamicKeys)-1])]
		if last == nil || !afterChainMergeCandidateReady(last) {
			return nil
		}
		// Every slice AND every slice after-chain finished: publish the rolling result.
		applySerializedFinalPair(scope.st, rec)
		if rec.Status != StatusSucceeded {
			rec.Status = StatusSucceeded
			scope.res.mutated = true
		}
		return nil
	}
	target := StatusRunning
	if anyWaiting {
		target = StatusWaitingHuman
	}
	if rec.Status != target {
		rec.Status = target
		scope.res.mutated = true
	}
	return a.dispatchReadySerializedSlice(scope, n, canon, rec)
}

// publishSerializedPassThrough publishes the pinned upstream triple of an empty rolling chain.
func (a *RunActor) publishSerializedPassThrough(scope *reconcileScope, rec *nodeStateRecord, expanded bool) {
	if !expanded && rec.Status == StatusSucceeded {
		return
	}
	rec.RepoURL = rec.InitialRepoURL
	rec.WorkBranch = rec.InitialRef
	rec.CommitSHA = rec.InitialBaseSHA
	if rec.Status != StatusSucceeded {
		rec.Status = StatusSucceeded
	}
	scope.res.mutated = true
}

// expandSerializedWorkerLocked pins the initial upstream triple and materializes the slices.
// It reports whether the chain was expanded on this pass and whether it must stay parked.
func (a *RunActor) expandSerializedWorkerLocked(scope *reconcileScope, n plan.NodeSpec, canon string, rec *nodeStateRecord) (bool, bool, error) {
	ev, err := a.runHooks().EvalSerializedWorker(scope.ctx, EvalSerializedWorkerRequest{EvalCtx: scope.evalCtx, Scope: scope.evalScope, Node: n})
	if err != nil {
		return false, false, err
	}
	// The initial triple is pinned exactly ONCE, at first readiness: a branch/tag only upstream
	// carries no commit SHA, and a moving ref must not be re-resolved on every reconcile/rerun
	// (§3.2). The pin only resets when the plan's upstream itself changed, so it is preserved by a
	// cascade reset.
	if rec.InitialRepoURL != "" && (rec.InitialRepoURL != ev.URL || rec.InitialRef != ev.Ref) {
		rec.InitialBaseSHA = ""
	}
	if ev.URL != "" {
		rec.InitialRepoURL = ev.URL
	}
	if ev.Ref != "" {
		rec.InitialRef = ev.Ref
	}
	if ev.CommitSHA != "" {
		rec.InitialBaseSHA = ev.CommitSHA
	}
	if ev.Unknown {
		// A deferred workers list is NOT an empty chain: keep the coordinator PENDING and
		// re-evaluate on the next pass, so a `for` over a not-yet-published artifact can never be
		// published as a zero-slice pass-through (§3.2).
		rec.Status = StatusPending
		return false, true, nil
	}
	proceed, err := a.pinSerializedInitialBaseLocked(scope, canon, rec)
	if err != nil {
		return false, false, err
	}
	if !proceed {
		return false, true, nil
	}
	keys := make([]string, 0, len(ev.Workers))
	for idx, item := range ev.Workers {
		k := item.Name
		keys = append(keys, k)
		instCanon := dynamicInstanceCanon(canon, k)
		if _, ok := scope.st.Nodes[instCanon]; !ok {
			// A rolling chain is a strict line: slice 0 is entered from the coordinator, every
			// later slice from its immediate predecessor.
			dependsOn := []string{canon}
			if idx > 0 {
				dependsOn = []string{dynamicInstanceCanon(canon, keys[idx-1])}
			}
			scope.st.Nodes[instCanon] = &nodeStateRecord{
				Address:           fmt.Sprintf("%s[%s]", n.Address, k),
				CanonicalAddress:  instCanon,
				Kind:              "worker",
				ModulePath:        scope.modulePrefix,
				ParentDynamicAddr: canon,
				DynamicKey:        k,
				DependsOn:         dependsOn,
				Status:            StatusPending,
				CurrentEpoch:      1,
				MergeEpoch:        1,
				Generation:        rec.ChildGenerationFloor[instCanon],
			}
			scope.res.addTopologyNode(topologyReasonSerializedWorkerExpanded, scope.st.Nodes[instCanon])
		}
		// Capture the instance `after` chain while the bound workers value is still in scope; it
		// is armed once the instance completes.
		if seedErr := a.seedExpandedInstanceChainLocked(scope.evalCtx, n, k, scope.st.Nodes[instCanon]); seedErr != nil {
			return false, false, seedErr
		}
	}
	rec.DynamicKeys = keys
	rec.DynamicExpanded = true
	if len(keys) != 0 {
		rec.Status = StatusRunning
	}
	scope.res.mutated = true
	return true, false, nil
}

// pinSerializedInitialBaseLocked resolves the first readiness pin of the chain's upstream. It
// reports false when the resolution is still pending, which keeps the chain un-expanded.
func (a *RunActor) pinSerializedInitialBaseLocked(scope *reconcileScope, canon string, rec *nodeStateRecord) (bool, error) {
	if rec.InitialBaseSHA != "" || rec.InitialRepoURL == "" || rec.InitialRef == "" {
		return true, nil
	}
	pinnedSHA, pinPending, pinErr := a.tryResolveBranchBaseSHALocked(scope.ctx, scope.st, scope.currentPlan, scope.parentPlans,
		rec.InitialRepoURL, rec.InitialRef, rec, GitOpResolveInitialRef, scope.res)
	if pinErr != nil {
		return false, fmt.Errorf("serialized_worker %s: resolve initial upstream %s@%s: %w", canon, rec.InitialRepoURL, rec.InitialRef, pinErr)
	}
	if pinPending {
		// The rolling chain stays un-expanded until the resolution lands: expanding now would
		// freeze slice 0 onto an empty baseline.
		rec.Status = StatusPending
		return false, nil
	}
	if pinnedSHA == "" {
		return false, fmt.Errorf("serialized_worker %s: initial upstream %s@%s resolved to an empty commit", canon, rec.InitialRepoURL, rec.InitialRef)
	}
	rec.InitialBaseSHA = pinnedSHA
	return true, nil
}

// serializedChainAggregate reports whether every slice finished and whether any slice is parked.
func serializedChainAggregate(st *persistedRunState, canon string, rec *nodeStateRecord) (allDone, anyWaiting bool) {
	allDone = true
	for _, k := range rec.DynamicKeys {
		inst := st.Nodes[dynamicInstanceCanon(canon, k)]
		if inst == nil || inst.Status != StatusSucceeded {
			allDone = false
		}
		if inst != nil && inst.Status == StatusWaitingHuman {
			anyWaiting = true
		}
	}
	return allDone, anyWaiting
}

// dispatchReadySerializedSlice starts at most one slice, and only the earliest ready one.
func (a *RunActor) dispatchReadySerializedSlice(scope *reconcileScope, n plan.NodeSpec, canon string, rec *nodeStateRecord) error {
	var readyConfig *WorkerConfig
	for idx, k := range rec.DynamicKeys {
		inst := scope.st.Nodes[dynamicInstanceCanon(canon, k)]
		if inst == nil {
			break
		}
		if inst.Status == StatusSucceeded {
			continue
		}
		if inst.Status != StatusPending {
			// QUEUED_SLOT/RUNNING/WAITING_HUMAN/FAILED (or a running after chain) blocks every
			// later slice: never let idx+1 overtake idx.
			break
		}
		if scope.parallelBudget != nil && scope.activeInModule >= *scope.parallelBudget {
			break
		}
		if readyConfig == nil {
			// Materialize ONLY the ready slice: a later slice's deferred element expressions must
			// never be evaluated before its predecessor published (§3.2 "materialize only the
			// ready slice").
			evaluated, unknown, evalErr := a.runHooks().EvalSerializedWorkerSlice(scope.ctx, EvalSerializedWorkerSliceRequest{
				EvalCtx: scope.evalCtx, Scope: scope.evalScope, Node: n, Name: k,
			})
			if evalErr != nil {
				return evalErr
			}
			if unknown {
				// The frozen name list outlived a workers expression that went deferred again:
				// park the chain instead of evaluating or failing it.
				break
			}
			readyConfig = &evaluated
		}
		mat := *readyConfig
		locked, baselineOK := serializedSliceBaseline(scope.st, rec, idx)
		if !baselineOK {
			if serializedPredecessorAwaitingPromotion(scope.st, rec, idx) {
				// The predecessor has published its pair but the shared work ref is not yet
				// confirmed: park the chain without failing it.
				break
			}
			// Never fall back to the original upstream: an unpublished predecessor pair means the
			// rolling chain cannot be continued correctly.
			return fmt.Errorf(
				"serialized_worker %s: slice %q cannot start: its predecessor published no complete (work_branch, commit_sha) pair",
				canon, k,
			)
		}
		// Record the locked triple before dispatch so nothing downstream can re-derive it.
		inst.RepoURL = locked.repoURL
		inst.BasedSource = locked.ref
		inst.BaseSHA = locked.sha
		ready, err := a.prepareWorkerDispatchLocked(scope.ctx, scope.st, scope.loaded, scope.currentPlan, scope.parentPlans, scope.evalCtx, scope.evalScope, n, inst, mat, &locked, scope.res)
		if err != nil {
			return err
		}
		if !ready {
			// A suspended slice parks the whole chain: slice i+1 must never start before slice i
			// published its (work_branch, commit_sha) pair.
			break
		}
		inst.Status = StatusQueuedSlot
		scope.activeInModule++
		scope.res.mutated = true
		break
	}
	return nil
}

// reconcileModuleNodeLocked plans one child module scope.
func (a *RunActor) reconcileModuleNodeLocked(scope *reconcileScope, n plan.NodeSpec, canon string) error {
	if n.Module == nil || n.Module.Plan == nil {
		return nil
	}
	rec := ensureNodeRecord(scope.st, scope.currentPlan, n, scope.modulePrefix)
	if rec.Status == StatusSucceeded {
		return nil
	}
	if !areLocalDepsSucceeded(scope.st, scope.nodeByLocal, scope.modulePrefix, n.Dependencies) {
		return nil
	}
	bound, err := a.runHooks().EvalModuleInputs(scope.ctx, EvalModuleRequest{EvalCtx: scope.evalCtx, Scope: scope.evalScope, Node: n})
	if err != nil {
		return err
	}
	if err := applyModuleBoundInputs(rec, bound.Inputs, scope.res); err != nil {
		return err
	}
	childParents := append(slices.Clone(scope.parentPlans), scope.currentPlan)
	if err := a.reconcilePlanScopeLocked(scope.ctx, scope.st, scope.loaded, bound.Plan, childParents, canon, n.Module.Parallelism, scope.res); err != nil {
		return err
	}
	if areModuleChildrenSucceeded(scope.st, bound.Plan, canon) {
		childCtx, err := a.buildScopeEvalContext(scope.st, bound.Plan, childParents, canon)
		if err != nil {
			return err
		}
		modOuts, err := a.evaluatePlanOutputsMap(bound.Plan, childCtx)
		if err != nil {
			return err
		}
		rec.ModuleOutputs = modOuts
		rec.Status = StatusSucceeded
		scope.res.mutated = true
	} else if rec.Status == StatusPending {
		rec.Status = StatusRunning
		scope.res.mutated = true
	}
	return nil
}

// applyModuleBoundInputs latches the module's evaluated inputs on first binding.
func applyModuleBoundInputs(rec *nodeStateRecord, inputs map[string]cty.Value, res *reconcilePlanResult) error {
	if len(inputs) == 0 || len(rec.BoundInputs) != 0 {
		return nil
	}
	rec.BoundInputs = make(map[string]WireValue, len(inputs))
	for _, k := range sortedMapKeys(inputs) {
		v := inputs[k]
		wv, wErr := EncodeWireValue(v)
		if wErr != nil {
			return wErr
		}
		rec.BoundInputs[k] = wv
	}
	res.mutated = true
	return nil
}

func (a *RunActor) reconcileMergeNodeLocked(
	ctx context.Context,
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	currentPlan *plan.Plan,
	parentPlans []*plan.Plan,
	modulePrefix string,
	nodeByLocal map[string]plan.NodeSpec,
	evalCtx *hcl.EvalContext,
	evalScope *EvalScope,
	n plan.NodeSpec,
	rec *nodeStateRecord,
	res *reconcilePlanResult,
) error {
	baseReady := areMergeBaseDepsSucceeded(st, currentPlan, nodeByLocal, modulePrefix, n)
	if !baseReady {
		return nil
	}

	mat, err := a.runHooks().EvalMergeBase(ctx, EvalMergeRequest{EvalCtx: evalCtx, Scope: evalScope, Node: n})
	if err != nil {
		return err
	}
	// A merge node is editable through diverge exactly like a worker: the operator overlay becomes
	// the effective merge configuration for this dispatch without touching the plan.
	if mat, err = a.applyMergeNodeOverride(st, n, rec, evalCtx, mat, res); err != nil {
		return err
	}
	repoURL := resolveMergeRepoURL(st, currentPlan, rec, mat)
	effectiveTarget, upstreamRef, pending, err := a.prepareMergeIdentityLocked(ctx, st, currentPlan, parentPlans, rec, mat, repoURL, res)
	if err != nil {
		return err
	}
	if pending {
		// The merge base is unresolved: anchoring or streaming candidates from an empty base
		// would publish a merge result nobody authorised.
		return nil
	}
	recordMergeSourcesKnown(rec, mat, res)
	syncMergeMaxReworks(rec, mat, res)
	ensureMergeEpoch(rec)

	// Anchor the pinned merge base before anything can consume it - and specifically before the
	// zero-candidate pass-through below, which publishes BaseSHA as the merge output.
	tokenRef, sshKeyRef, ready, err := a.ensureMergeAnchorLocked(ctx, st, rec, repoURL, res)
	if err != nil {
		return err
	}
	if !ready {
		return nil
	}

	// Handle 0-candidate merge (e.g., empty dynamic_worker) immediately when SourcesKnown and empty.
	if completeZeroCandidateMerge(rec, res) {
		return nil
	}

	// Identify candidate-producing upstream nodes and stream any completed ones immediately.
	candidates := prepareMergeCandidates(st, currentPlan, modulePrefix, n, rec)
	sandboxCfg, err := extractMergeSandboxConfig(mat.Sandbox, evalCtx, currentPlan, parentPlans)
	if err != nil {
		return err
	}
	envKeys, _ := actorcfg.ExtractNodeEnvRefs(loaded.Plan, rec.CanonicalAddress)

	mergeBaseSource := resolveMergeBaseSource(rec, upstreamRef)
	if err := a.registerMergeBranchLocked(st, rec, repoURL, effectiveTarget, res); err != nil {
		return err
	}

	plan := mergeDispatchPlan{
		st:           st,
		currentPlan:  currentPlan,
		modulePrefix: modulePrefix,
		n:            n,
		rec:          rec,
		mat:          mat,
		repoURL:      repoURL,
		target:       effectiveTarget,
		mergeBase:    mergeBaseSource,
		tokenRef:     tokenRef,
		sshKeyRef:    sshKeyRef,
		sandboxCfg:   sandboxCfg,
		envKeys:      envKeys,
		res:          res,
	}
	enqueueMergeCandidatesLocked(plan, candidates)
	finalizeMergeCandidateState(rec, candidates, repoURL, effectiveTarget, res)
	return nil
}

func resolveMergeBaseSource(rec *nodeStateRecord, upstreamRef string) string {
	mergeBaseSource := dispatchBaseSource(rec, rec.BasedSource)
	if strings.TrimSpace(mergeBaseSource) == "" {
		return upstreamRef
	}
	return mergeBaseSource
}

func ensureMergeEpoch(rec *nodeStateRecord) {
	if rec.MergeEpoch == 0 {
		rec.MergeEpoch = 1
	}
}

func prepareMergeCandidates(st *persistedRunState, currentPlan *plan.Plan, modulePrefix string, n plan.NodeSpec, rec *nodeStateRecord) []mergeCandidateSource {
	candidates := collectMergeCandidateSources(st, currentPlan, modulePrefix, n)
	ensureMergeCandidateTracking(rec)
	return candidates
}

// resolveMergeRepoURL chooses the repository a merge clones from.
func resolveMergeRepoURL(st *persistedRunState, currentPlan *plan.Plan, rec *nodeStateRecord, mat MergePolicy) string {
	repoURL := strings.TrimSpace(mat.SourceURL)
	if repoURL == "" {
		repoURL = inferSingleSourceURL(st, currentPlan)
	}
	// A pinned start baseline keeps the repository the diverging caller declared: the pinned commit
	// may only be reachable there, so deriving the remote from the plan would anchor and fetch from
	// the wrong place. clearBasePair releases it together with the ref and SHA.
	if rec.BasePairPinned {
		if pinned := strings.TrimSpace(rec.RepoURL); pinned != "" {
			repoURL = pinned
		}
	}
	return repoURL
}

func recordMergeSourcesKnown(rec *nodeStateRecord, mat MergePolicy, res *reconcilePlanResult) {
	if !mat.SourcesKnown || (rec.SourcesKnown && slices.Equal(rec.ExpectedSources, mat.Sources)) {
		return
	}
	rec.SourcesKnown = true
	rec.ExpectedSources = slices.Clone(mat.Sources)
	res.mutated = true
}

func syncMergeMaxReworks(rec *nodeStateRecord, mat MergePolicy, res *reconcilePlanResult) {
	if !mat.MaxReworksSet {
		mat.MaxReworks = defaultMergeMaxReworks
	}
	if rec.MergeMaxReworksSet && rec.MergeMaxReworks == mat.MaxReworks && rec.MergeMaxReworksExplicit == mat.MaxReworksSet {
		return
	}
	rec.MergeMaxReworks = mat.MaxReworks
	rec.MergeMaxReworksSet = true
	rec.MergeMaxReworksExplicit = mat.MaxReworksSet
	res.mutated = true
}

// ensureMergeAnchorLocked publishes the pinned merge base and reports whether dispatch may proceed.
func (a *RunActor) ensureMergeAnchorLocked(ctx context.Context, st *persistedRunState, rec *nodeStateRecord, repoURL string, res *reconcilePlanResult) (*string, *string, bool, error) {
	tokenRef, sshKeyRef := findSourceCredentialRefs(st, repoURL)
	if _, anchorErr := a.ensureBaseAnchorLocked(ctx, st, rec, repoURL, git.AuthConfig{TokenRef: tokenRef, SSHKeyRef: sshKeyRef}, res); anchorErr != nil {
		return nil, nil, false, anchorErr
	}
	if a.opts.TaskDispatcher != nil && !rec.BaseAnchorPublished {
		// Async anchor publication is outstanding: every consumer below - the 0-candidate
		// pass-through and the candidate stream alike - clones from `sofa/base`, so an
		// unpublished anchor would make the very fetch that defends the pinned base fail.
		return nil, nil, false, nil
	}
	return tokenRef, sshKeyRef, true, nil
}

// completeZeroCandidateMerge latches a merge whose known source list is empty.
func completeZeroCandidateMerge(rec *nodeStateRecord, res *reconcilePlanResult) bool {
	if !rec.SourcesKnown || len(rec.ExpectedSources) != 0 {
		return false
	}
	rec.CommitSHA = rec.BaseSHA
	rec.LatestTargetSHA = rec.BaseSHA
	if !hasIncompleteAfterChain(rec) {
		rec.Status = StatusSucceeded
		res.mutated = true
	}
	return true
}

// applyMergeNodeOverride layers the operator's diverge overlay onto the evaluated merge policy.
func (a *RunActor) applyMergeNodeOverride(st *persistedRunState, n plan.NodeSpec, rec *nodeStateRecord, evalCtx *hcl.EvalContext, mat MergePolicy, res *reconcilePlanResult) (MergePolicy, error) {
	override, ok := nodeOverrideForNode(st, rec)
	if !ok {
		return mat, nil
	}
	derived, err := a.applyNodeOverrideDerivation(n, rec, evalCtx, override)
	if err != nil {
		return mat, err
	}
	if err := overrideDiagnosticsError(rec.CanonicalAddress, derived.Diagnostics); err != nil {
		return mat, err
	}
	if derived.Merge == nil {
		return mat, fmt.Errorf("node override for %s did not produce a merge configuration", rec.CanonicalAddress)
	}
	persistMergedOverrideHCL(st, rec.CanonicalAddress, derived.MergedHCL, res)
	// The resolved upstream/sources stay plan-derived (diverge refuses to retarget them), so only
	// the editable merge policy is taken from the override.
	overridden, ok := derived.Merge.(MergePolicy)
	if !ok {
		return mat, fmt.Errorf("node override for %s produced an unsupported merge configuration %T", rec.CanonicalAddress, derived.Merge)
	}
	return materializeMergeConfig(mat, overridden), nil
}

// materializeMergeConfig layers the override's editable policy onto the plan-derived policy.
func materializeMergeConfig(base, override MergePolicy) MergePolicy {
	base.Strategy = override.Strategy
	base.MaxReworksSet = override.MaxReworksSet
	base.MaxReworks = defaultMergeMaxReworks
	if override.MaxReworksSet {
		base.MaxReworks = override.MaxReworks
	}
	base.Sandbox = override.Sandbox
	base.Gatekeepers = override.Gatekeepers
	base.Tolerations = slices.Clone(override.Tolerations)
	return base
}

// prepareMergeIdentityLocked normalizes the merge target/ref and resolves its base commit.
func (a *RunActor) prepareMergeIdentityLocked(
	ctx context.Context,
	st *persistedRunState,
	currentPlan *plan.Plan,
	parentPlans []*plan.Plan,
	rec *nodeStateRecord,
	mat MergePolicy,
	repoURL string,
	res *reconcilePlanResult,
) (string, string, bool, error) {
	effectiveTarget, err := mergeapi.EffectiveTargetBranch(runBranchNamespaces, st.RunID, rec.CanonicalAddress)
	if err != nil {
		return "", "", false, err
	}
	upstreamRef := mat.Upstream.Ref
	// A seeded merge start node carries a pinned (BasedSource, BaseSHA) pair that a diverged Run
	// registered itself. Normalizing the ref to the plan upstream there would tear the pair apart:
	// the pinned SHA would survive while the ref that actually serves it is replaced.
	refDrifted := rec.BasedSource != upstreamRef
	if rec.BasePairPinned && rec.BasedSource != "" {
		refDrifted = false
	}
	if rec.RepoURL != repoURL || rec.TargetBranch != effectiveTarget || refDrifted {
		rec.RepoURL = repoURL
		rec.TargetBranch = effectiveTarget
		// An empty ref can never be the "pinned" half of a pair: a latch without a ref serves
		// nothing, and leaving both unset would keep refDrifted true on every pass and spin the
		// reconcile loop, so an inconsistent record is repaired instead of honoured.
		if !rec.BasePairPinned || rec.BasedSource == "" {
			rec.BasedSource = upstreamRef
		}
		rec.WorkBranch = effectiveTarget
		res.mutated = true
	}
	if rec.BaseSHA != "" {
		return effectiveTarget, upstreamRef, false, nil
	}
	// Pin the base SHA from the upstream: a known commit SHA is used directly, otherwise the
	// upstream ref (branch or tag) is resolved through the Git adapter.
	baseSHA := strings.TrimSpace(mat.Upstream.CommitSHA)
	if baseSHA == "" {
		resolveRef := upstreamRef
		if rec.BasePairPinned && rec.BasedSource != "" {
			resolveRef = rec.BasedSource
		}
		var pending bool
		baseSHA, pending, err = a.tryResolveBranchBaseSHALocked(ctx, st, currentPlan, parentPlans,
			repoURL, resolveRef, rec, GitOpResolveRef, res)
		if err != nil {
			return "", "", false, err
		}
		if pending {
			return "", "", true, nil
		}
	}
	rec.BaseSHA = baseSHA
	res.mutated = true
	return effectiveTarget, upstreamRef, false, nil
}

// registerMergeBranchLocked pre-registers the Run-exclusive merge branch exactly once.
func (a *RunActor) registerMergeBranchLocked(st *persistedRunState, rec *nodeStateRecord, repoURL, effectiveTarget string, res *reconcilePlanResult) error {
	// Pre-register Run-exclusive KindMergeBranch directly in st.Ledger once per (branch, epoch, baseSHA)
	// so MergeActor.EnqueueCandidate never synchronously calls back into RunActor.RegisterManagedBranch
	// under Dapr's turn lock.
	if rec.BaseSHA == "" || repoURL == "" ||
		isMergeBranchRegisteredInLedger(st.Ledger, repoURL, effectiveTarget, rec.CanonicalAddress, rec.MergeEpoch, rec.BaseSHA) {
		return nil
	}
	ledger, err := restoreLedger(st.Ledger)
	if err != nil {
		return err
	}
	if err := ledger.Register(repoURL, effectiveTarget, rec.BaseSHA, gitx.KindMergeBranch, rec.CanonicalAddress, rec.MergeEpoch); err != nil {
		return err
	}
	st.Ledger = ledger.Snapshot()
	res.mutated = true
	return nil
}

// mergeDispatchPlan carries the evaluated inputs shared by the enqueue and finalize helpers.
type mergeDispatchPlan struct {
	st           *persistedRunState
	currentPlan  *plan.Plan
	modulePrefix string
	n            plan.NodeSpec
	rec          *nodeStateRecord
	mat          MergePolicy
	repoURL      string
	target       string
	mergeBase    string
	tokenRef     *string
	sshKeyRef    *string
	sandboxCfg   sandboxspec.SandboxConfig
	envKeys      []string
	res          *reconcilePlanResult
}

// enqueueMergeCandidatesLocked streams every untracked completed candidate to the MergeActor.
func enqueueMergeCandidatesLocked(p mergeDispatchPlan, candidates []mergeCandidateSource) {
	for _, cand := range candidates {
		if p.st.ManualPaused || p.st.Status == RunStatusPausing {
			break
		}
		track := mergeTrackFor(p.rec, cand.canonAddr, cand.epoch)
		if track.State != protocol.MergeTrackUntracked || cand.workBranch == "" {
			continue
		}
		transition := protocol.LookupMergeTransition(track.State, protocol.MergeEvBeginEnqueue, true)
		track.State = transition.NextState
		track.CandidateCommitSHA = cand.commitSHA
		setMergeCandidateState(p.rec, cand.canonAddr, track)
		if p.rec.Status == StatusPending {
			p.rec.Status = StatusRunning
		}
		p.res.mutated = true
		p.res.enqueues = append(p.res.enqueues, enqueueMergeAction{
			mergeCanonAddr: p.rec.CanonicalAddress,
			sourceCanon:    cand.canonAddr,
			sourceEpoch:    cand.epoch,
			mergeEpoch:     p.rec.MergeEpoch,
			repoURL:        p.repoURL,
			targetBranch:   p.target,
			req: &mergeapi.EnqueueCandidateReq{
				RunID:               p.st.RunID,
				MergeNodeAddr:       p.rec.CanonicalAddress,
				MergeEpoch:          p.rec.MergeEpoch,
				SourceNodeAddr:      cand.canonAddr,
				SourceEpoch:         cand.epoch,
				RepoURL:             p.repoURL,
				BasedSource:         p.mergeBase,
				BaseSHA:             p.rec.BaseSHA,
				BranchPreRegistered: p.rec.BaseSHA != "" && p.repoURL != "",
				CandidateBranch:     cand.candidateBranch,
				CandidateCommitSHA:  cand.commitSHA,
				Strategy:            string(git.NormalizeMergeStrategy(p.mat.Strategy)),
				Namespace:           p.st.Namespace,
				RunOverrides:        maps.Clone(p.st.RunOverrides),
				RequiredEnvKeys:     p.envKeys,
				TokenRef:            p.tokenRef,
				SSHKeyRef:           p.sshKeyRef,
				Auth:                git.AuthConfig{TokenRef: p.tokenRef, SSHKeyRef: p.sshKeyRef},
				RequiredArch:        p.st.RequiredArch,
				Sandbox:             p.sandboxCfg,
				Gatekeepers:         slices.Clone(p.mat.Gatekeepers),
				Tolerations:         slices.Clone(p.mat.Tolerations),
				PlanBlobKey:         p.st.PlanBlobKey,
				PlanSHA256:          p.st.PlanSHA256,
				BundlePath:          p.currentPlan.BundlePath(),
			},
		})
	}
}

// finalizeMergeCandidateState latches SUCCEEDED and records recovery/rework intents.
func finalizeMergeCandidateState(rec *nodeStateRecord, candidates []mergeCandidateSource, repoURL, targetBranch string, res *reconcilePlanResult) {
	if rec.SourcesKnown && len(rec.ExpectedSources) > 0 && len(candidates) >= len(rec.ExpectedSources) {
		allMerged := true
		for _, cand := range candidates {
			if rec.MergeCandidates[cand.canonAddr].State != protocol.MergeTrackMerged {
				allMerged = false
				break
			}
		}
		if allMerged && !hasIncompleteAfterChain(rec) && rec.Status != StatusSucceeded {
			if rec.CommitSHA == "" {
				rec.CommitSHA = rec.LatestTargetSHA
			}
			if mergeNeedsWorkPromotion(rec) {
				if !rec.WorkPromotionPending {
					rec.WorkPromotionPending = true
					res.mutated = true
				}
				if rec.Status != StatusRunning {
					rec.Status = StatusRunning
					res.mutated = true
				}
			} else {
				rec.Status = StatusSucceeded
				res.mutated = true
			}
		}
	}
	if mergeRecoveryNeeded(rec) {
		res.addMergeRecovery(repoURL, targetBranch, rec.CanonicalAddress)
	}
	for source, track := range rec.MergeCandidates {
		if track.State != protocol.MergeTrackReworkAdvancing || track.TargetSourceEpoch == 0 {
			continue
		}
		res.reworkAdvances = append(res.reworkAdvances, mergeReworkAdvanceAction{
			mergeCanonAddr: rec.CanonicalAddress,
			sourceCanon:    source,
			targetEpoch:    track.TargetSourceEpoch,
			baseSHA:        track.ReworkBaseSHA,
			basedSource:    track.ReworkBasedSource,
			reason:         track.ReworkReason,
		})
	}
}

// mergeRecoveryNeeded reports whether a merge node still owns an in-flight
// candidate track. A cold control-plane restart has no guarantee that any
// reminder, enqueue or worker report will ever touch that track again, so the
// RunActor proactively drives MergeActor.Recover once per reconcile pass.
func mergeRecoveryNeeded(rec *nodeStateRecord) bool {
	if rec == nil {
		return false
	}
	for _, track := range rec.MergeCandidates {
		switch track.State {
		case protocol.MergeTrackEnqueuing, protocol.MergeTrackEnqueued, protocol.MergeTrackReworkAdvancing:
			return true
		}
	}
	return false
}

func mergeEventForTicketStatus(status mergeapi.TicketStatus) protocol.MergeEvent {
	switch status {
	case mergeapi.TicketStatusCompleted:
		return protocol.MergeEvTicketCompleted
	case mergeapi.TicketStatusReworkRequired:
		return protocol.MergeEvTicketReworkRequired
	case mergeapi.TicketStatusFailed:
		return protocol.MergeEvTicketFailed
	case mergeapi.TicketStatusCancelled:
		return protocol.MergeEvTicketCancelled
	default:
		return protocol.MergeEvTicketActive
	}
}

func nonEmptyString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// firstNonBlankVerbatim returns the first value whose trimmed form is non-empty without modifying
// the returned bytes. Whitespace is only used to decide blankness: an authoritative SHA that carries
// padding is returned exactly as delivered.
func firstNonBlankVerbatim(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func mergeEventForRuntimeStatus(status string) protocol.MergeEvent {
	switch status {
	case string(runner.MergeStatusSucceeded):
		return protocol.MergeEvTicketCompleted
	case string(runner.MergeStatusReworkSource):
		return protocol.MergeEvTicketReworkRequired
	default:
		return protocol.MergeEvTicketFailed
	}
}

func applyMergeTrackTransition(
	rec *nodeStateRecord,
	source string,
	sourceEpoch uint64,
	requestID string,
	event protocol.MergeEvent,
	sameEpoch bool,
) (MergeCandidateTrack, protocol.MergeTransition) {
	track := mergeTrackFor(rec, source, sourceEpoch)
	if track.SourceEpoch == 0 {
		track.SourceEpoch = sourceEpoch
	}
	transition := protocol.LookupMergeTransition(track.State, event, sameEpoch)
	if !sameEpoch {
		return track, transition
	}
	track.State = transition.NextState
	if requestID != "" {
		track.RequestID = requestID
	}
	setMergeCandidateState(rec, source, track)
	return track, transition
}

func applyMergeCompletedLocked(
	st *persistedRunState,
	rec *nodeStateRecord,
	source string,
	sourceEpoch uint64,
	requestID string,
	latestTip string,
	mergedSHA string,
	sameEpoch bool,
) {
	_, transition := applyMergeTrackTransition(
		rec,
		source,
		sourceEpoch,
		requestID,
		protocol.MergeEvTicketCompleted,
		sameEpoch,
	)
	if sameEpoch {
		rec.ErrorMessage = ""
	}
	if !transition.AdvanceTargetTipSHA {
		return
	}
	delete(rec.LastMergeGateFailures, source)
	tip := latestTip
	if tip == "" {
		tip = mergedSHA
	}
	if tip == "" {
		tip = strings.TrimSpace(rec.LatestTargetSHA)
	}
	if tip != "" {
		rec.LatestTargetSHA = tip
		rec.CommitSHA = tip
	}
	rec.ErrorMessage = ""
}

func applyMergeFailedLocked(st *persistedRunState, rec *nodeStateRecord, source string, sourceEpoch uint64, requestID, errMsg string, sameEpoch bool) bool {
	_, transition := applyMergeTrackTransition(
		rec,
		source,
		sourceEpoch,
		requestID,
		protocol.MergeEvTicketFailed,
		sameEpoch,
	)
	if !transition.FailMergeNodeAndRun {
		return false
	}
	if strings.TrimSpace(errMsg) == "" {
		errMsg = "merge candidate failed"
	}
	rec.Status = StatusFailed
	rec.ErrorMessage = errMsg
	st.Status = RunStatusFailed
	st.ErrorMessage = fmt.Sprintf("merge %s failed: %s", rec.CanonicalAddress, errMsg)
	return true
}

func applyMergeCancelledLocked(rec *nodeStateRecord, source string, sourceEpoch uint64, requestID string, sameEpoch bool) {
	applyMergeTrackTransition(
		rec,
		source,
		sourceEpoch,
		requestID,
		protocol.MergeEvTicketCancelled,
		sameEpoch,
	)
}

func applyMergeReworkLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	rec *nodeStateRecord,
	source string,
	sourceEpoch uint64,
	requestID string,
	latestTip string,
	targetSource string,
	reason string,
	decision mergeReworkDecision,
	sameEpoch bool,
) (*mergeReworkAdvanceAction, bool) {
	if decision.terminalError != "" {
		return nil, applyMergeFailedLocked(st, rec, source, sourceEpoch, requestID, decision.terminalError, sameEpoch)
	}
	if !decision.transition.RequestSourceAdvance {
		return nil, false
	}
	track, _ := applyMergeTrackTransition(
		rec,
		source,
		sourceEpoch,
		requestID,
		protocol.MergeEvTicketReworkRequired,
		sameEpoch,
	)
	reworkBaseSHA, reworkBasedSource := mergeReworkBasePair(st, loaded, rec.CanonicalAddress, source, latestTip, targetSource)
	if decision.transition.IncrementReworkCount {
		recordMergeRework(rec, source, decision.failure)
		track.TargetSourceEpoch = sourceEpoch + 1
		track.ReworkBaseSHA = reworkBaseSHA
		track.ReworkBasedSource = reworkBasedSource
		track.ReworkReason = strings.TrimSpace(reason)
	} else {
		track = updateExistingMergeReworkTrack(st, loaded, rec, track, source, sourceEpoch, reworkBaseSHA, reworkBasedSource, reason)
	}
	setMergeCandidateState(rec, source, track)
	rec.ErrorMessage = ""
	return &mergeReworkAdvanceAction{
		mergeCanonAddr: rec.CanonicalAddress,
		sourceCanon:    source,
		targetEpoch:    track.TargetSourceEpoch,
		baseSHA:        track.ReworkBaseSHA,
		basedSource:    track.ReworkBasedSource,
		reason:         track.ReworkReason,
	}, false
}

func updateExistingMergeReworkTrack(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	rec *nodeStateRecord,
	track MergeCandidateTrack,
	source string,
	sourceEpoch uint64,
	reworkBaseSHA, reworkBasedSource, reason string,
) MergeCandidateTrack {
	if track.TargetSourceEpoch == 0 {
		track.TargetSourceEpoch = sourceEpoch + 1
	}
	if mergeReworkSourcePreservesDeclaredBase(st, loaded, rec.CanonicalAddress, source) {
		track.ReworkBaseSHA = reworkBaseSHA
		track.ReworkBasedSource = reworkBasedSource
	} else {
		if reworkBaseSHA != "" {
			track.ReworkBaseSHA = reworkBaseSHA
		} else if track.ReworkBaseSHA == "" {
			track.ReworkBaseSHA = strings.TrimSpace(rec.LatestTargetSHA)
		}
		if reworkBasedSource != "" {
			track.ReworkBasedSource = reworkBasedSource
		} else if track.ReworkBasedSource == "" {
			track.ReworkBasedSource = strings.TrimSpace(rec.TargetBranch)
		}
	}
	if track.ReworkReason == "" {
		track.ReworkReason = strings.TrimSpace(reason)
	}
	return track
}

func finalizeMergedTracksLocked(st *persistedRunState) bool {
	mutated := false
	for _, rec := range st.Nodes {
		if rec == nil || rec.Kind != "merge" || rec.Status == StatusFailed || !rec.SourcesKnown || len(rec.ExpectedSources) == 0 {
			continue
		}
		ensureMergeCandidateTracking(rec)
		merged := 0
		active := false
		for _, track := range rec.MergeCandidates {
			switch track.State {
			case protocol.MergeTrackMerged:
				merged++
			case protocol.MergeTrackEnqueuing, protocol.MergeTrackEnqueued, protocol.MergeTrackReworkAdvancing:
				active = true
			}
		}
		if merged >= len(rec.ExpectedSources) && !active && rec.Status != StatusSucceeded {
			if hasIncompleteAfterChain(rec) {
				// The chain is still running: the host must stay RUNNING so downstream nodes
				// and streaming merges cannot read it early.
				continue
			}
			if rec.CommitSHA == "" {
				rec.CommitSHA = rec.LatestTargetSHA
			}
			if mergeNeedsWorkPromotion(rec) {
				if !rec.WorkPromotionPending {
					rec.WorkPromotionPending = true
					mutated = true
				}
				if rec.Status != StatusRunning {
					rec.Status = StatusRunning
					mutated = true
				}
				continue
			}
			rec.Status = StatusSucceeded
			mutated = true
		}
	}
	return mutated
}

// mergeNeedsWorkPromotion reports whether a completed merge record's authoritative commit still
// lives on an attempt-scoped child ref and must be promoted to the shared sofa/work ref.
func mergeNeedsWorkPromotion(rec *nodeStateRecord) bool {
	if rec == nil || rec.Kind != "merge" {
		return false
	}
	candidate := canonicalBranchName(rec.CandidateBranch)
	shared := canonicalBranchName(rec.WorkBranch)
	return candidate != "" && shared != "" && candidate != shared &&
		strings.HasPrefix(shared, "sofa/work/")
}

func collectMergeReworkAdvanceLocked(st *persistedRunState) []mergeReworkAdvanceAction {
	var actions []mergeReworkAdvanceAction
	for _, rec := range st.Nodes {
		if rec == nil || rec.Kind != "merge" || rec.Status == StatusFailed {
			continue
		}
		ensureMergeCandidateTracking(rec)
		for source, track := range rec.MergeCandidates {
			if track.State != protocol.MergeTrackReworkAdvancing || track.TargetSourceEpoch == 0 {
				continue
			}
			actions = append(actions, mergeReworkAdvanceAction{
				mergeCanonAddr: rec.CanonicalAddress,
				sourceCanon:    source,
				targetEpoch:    track.TargetSourceEpoch,
				baseSHA:        track.ReworkBaseSHA,
				basedSource:    track.ReworkBasedSource,
				reason:         track.ReworkReason,
			})
		}
	}
	return actions
}

func applyMergeSourceEpochAdvancedLocked(
	st *persistedRunState,
	mergeAddr string,
	source string,
	targetEpoch uint64,
	reportedEpoch uint64,
) bool {
	if reportedEpoch < targetEpoch {
		return false
	}
	mergeRec := st.Nodes[mergeAddr]
	srcRec := st.Nodes[source]
	if mergeRec == nil || mergeRec.Status == StatusFailed || srcRec == nil {
		return false
	}
	ensureMergeCandidateTracking(mergeRec)
	track, ok := mergeRec.MergeCandidates[source]
	if !ok || track.State != protocol.MergeTrackReworkAdvancing {
		return false
	}
	transition := protocol.LookupMergeTransition(track.State, protocol.MergeEvSourceEpochAdvanced, true)
	if !transition.AllowSourceDispatch {
		return false
	}
	track.State = transition.NextState
	setMergeCandidateState(mergeRec, source, track)

	previousEpoch := srcRec.CurrentEpoch
	if reportedEpoch > srcRec.CurrentEpoch {
		srcRec.CurrentEpoch = reportedEpoch
	}
	if srcRec.CurrentEpoch < targetEpoch {
		srcRec.CurrentEpoch = targetEpoch
	}
	srcRec.Status = StatusPending
	carryWritablePathGrantsAcrossEpoch(srcRec, previousEpoch, srcRec.CurrentEpoch)
	if track.ReworkBasedSource != "" {
		srcRec.BasedSource = track.ReworkBasedSource
	}
	if track.ReworkBaseSHA != "" {
		srcRec.BaseSHA = track.ReworkBaseSHA
	}
	srcRec.Result = nil
	srcRec.Artifacts = nil
	srcRec.CommitSHA = ""
	srcRec.ErrorMessage = ""
	if srcRec.ParentDynamicAddr != "" {
		if dyn := st.Nodes[srcRec.ParentDynamicAddr]; dyn != nil {
			updateDynamicAggregateStatus(st, dyn)
		}
	}
	return true
}

// serializedMergeReworkPlan captures the publishing slice a serialized_worker merge rework must
// advance before the local chain reset. The coordinator owns no NodeActor, no epoch and no
// dispatch state, so no AdvanceForRework RPC is ever sent to it: the publishing (last) slice is the
// only instance with an epoch to advance.
type serializedMergeReworkPlan struct {
	mergeAddr string
	source    string
	sliceAddr string
	// expectedEpoch is the publishing slice's next epoch. It must be strictly greater than the
	// already published epoch, whose `sofa/ckpt/.../eN` branch is registered in the Run ledger.
	expectedEpoch uint64
	targetEpoch   uint64
	reason        string
}

// planSerializedMergeReworkLocked validates the rework track and derives the publishing slice's
// next epoch. It never mutates state: the NodeActor RPC must land before any local transition, so
// a failed advance simply retries on the next pass instead of losing the rework intent.
func planSerializedMergeReworkLocked(
	st *persistedRunState,
	mergeAddr string,
	source string,
	targetEpoch uint64,
) (serializedMergeReworkPlan, bool) {
	mergeRec := st.Nodes[mergeAddr]
	srcRec := st.Nodes[source]
	if mergeRec == nil || mergeRec.Status == StatusFailed || srcRec == nil || srcRec.Kind != "serialized_worker" || targetEpoch == 0 {
		return serializedMergeReworkPlan{}, false
	}
	ensureMergeCandidateTracking(mergeRec)
	track, ok := mergeRec.MergeCandidates[source]
	if !ok || track.State != protocol.MergeTrackReworkAdvancing {
		return serializedMergeReworkPlan{}, false
	}
	transition := protocol.LookupMergeTransition(track.State, protocol.MergeEvSourceEpochAdvanced, true)
	if !transition.AllowSourceDispatch {
		return serializedMergeReworkPlan{}, false
	}
	if len(srcRec.DynamicKeys) == 0 {
		return serializedMergeReworkPlan{}, false
	}
	sliceAddr := dynamicInstanceCanon(srcRec.CanonicalAddress, srcRec.DynamicKeys[len(srcRec.DynamicKeys)-1])
	inst := st.Nodes[sliceAddr]
	if inst == nil {
		return serializedMergeReworkPlan{}, false
	}
	// The publishing slice published its checkpoint branch under the current epoch. Re-running at
	// that same epoch would try to register `sofa/ckpt/.../eN` with a new commit and collide with
	// the ledger entry already recorded for it, so the slice must move to a fresh epoch first.
	expectedEpoch := inst.CurrentEpoch + 1
	if inst.CurrentEpoch == 0 {
		expectedEpoch = 1
	}
	return serializedMergeReworkPlan{
		mergeAddr:     mergeAddr,
		source:        source,
		sliceAddr:     sliceAddr,
		expectedEpoch: expectedEpoch,
		targetEpoch:   targetEpoch,
		reason:        track.ReworkReason,
	}, true
}

// applySerializedMergeReworkLocked folds a confirmed publishing-slice epoch advance back into the
// merge track, the coordinator epoch and the local chain. Only the publishing (last) slice is
// reset: every earlier slice stays exactly as published (§3.3).
func applySerializedMergeReworkLocked(
	st *persistedRunState,
	plan serializedMergeReworkPlan,
	reportedEpoch uint64,
) bool {
	mergeRec := st.Nodes[plan.mergeAddr]
	srcRec := st.Nodes[plan.source]
	inst := st.Nodes[plan.sliceAddr]
	if mergeRec == nil || mergeRec.Status == StatusFailed || srcRec == nil || inst == nil || srcRec.Kind != "serialized_worker" {
		return false
	}
	ensureMergeCandidateTracking(mergeRec)
	track, ok := mergeRec.MergeCandidates[plan.source]
	if !ok || track.State != protocol.MergeTrackReworkAdvancing {
		return false
	}
	transition := protocol.LookupMergeTransition(track.State, protocol.MergeEvSourceEpochAdvanced, true)
	if !transition.AllowSourceDispatch {
		return false
	}
	if reportedEpoch < plan.expectedEpoch {
		// The NodeActor did not reach the epoch the checkpoint branch needs: leave the track
		// untouched so the advance is retried instead of colliding on the published epoch.
		return false
	}
	track.State = transition.NextState
	setMergeCandidateState(mergeRec, plan.source, track)
	previousEpoch := inst.CurrentEpoch
	grants := slices.Clone(inst.GrantedWritablePaths)
	grantEpoch := inst.GrantedWritablePathsEpoch
	if reportedEpoch > inst.CurrentEpoch {
		inst.CurrentEpoch = reportedEpoch
	}
	// A positive coordinator epoch is what the re-published serialized_worker branch is enqueued
	// into MergeActor under; without it the reworked chain would look untouched.
	if plan.targetEpoch > srcRec.CurrentEpoch {
		srcRec.CurrentEpoch = plan.targetEpoch
	}
	resetWorkerRecordForCascade(inst, true)
	inst.GrantedWritablePaths = grants
	inst.GrantedWritablePathsEpoch = grantEpoch
	carryWritablePathGrantsAcrossEpoch(inst, previousEpoch, inst.CurrentEpoch)
	inst.WorkBranch = ""
	updateDynamicAggregateStatus(st, srcRec)
	return true
}

// advanceSerializedMergeRework advances the publishing slice of a serialized_worker merge source
// on its own NodeActor, then resets the local chain. Advancing the slice epoch is what makes the
// rework attempt register `sofa/ckpt/.../e(n+1)` instead of colliding with the `eN` ledger entry
// the slice already published. The RPC runs with the actor mutex released.
func (a *RunActor) advanceSerializedMergeRework(
	ctx context.Context,
	runID string,
	mergeAddr string,
	source string,
	targetEpoch uint64,
) bool {
	if a.opts.NodeController == nil {
		return false
	}
	var (
		plan serializedMergeReworkPlan
		ok   bool
	)
	func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		st, loaded, err := a.loadStateLocked(ctx)
		if err == nil && loaded {
			plan, ok = planSerializedMergeReworkLocked(&st, mergeAddr, source, targetEpoch)
		}
	}()
	if !ok {
		return false
	}

	stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	resp, rpcErr := a.opts.NodeController.AdvanceForRework(stepCtx, runID, plan.sliceAddr, &AdvanceForReworkReq{
		Reason:           plan.reason,
		ExpectedEpoch:    plan.expectedEpoch,
		ClearCheckpoints: true,
	})
	cancelStep()
	if rpcErr != nil || resp == nil {
		return false
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok {
		return false
	}
	if !applySerializedMergeReworkLocked(&st, plan, resp.Epoch) {
		return false
	}
	a.invalidateAdvancedNodeEffectsLocked(st.Nodes[plan.sliceAddr])
	a.invalidateAdvancedNodeEffectsLocked(st.Nodes[plan.source])
	if saveErr := a.saveStateLocked(ctx, st); saveErr != nil {
		return false
	}
	a.reconcileWake = true
	return true
}

// isSerializedMergeSource reports whether a merge candidate source is a serialized_worker
// coordinator rather than a dispatchable node actor.
func isSerializedMergeSource(st *persistedRunState, source string) bool {
	rec := st.Nodes[source]
	return rec != nil && rec.Kind == "serialized_worker"
}

// resolveWorkerBasePairPending is resolveWorkerBasePair with an out-of-turn resolver: the resolver
// may report that the node is now suspended on a pending Git operation instead of answering. In
// that case the pair is left unresolved and the caller must not pin, anchor or dispatch the node.
func resolveWorkerBasePairPending(
	rec *nodeStateRecord,
	mat WorkerConfig,
	resolveSHA func(basedSource string) (sha string, pending bool, err error),
) (string, string, bool, error) {
	lockedBaseSHA := strings.TrimSpace(rec.BaseSHA)
	basedSource := ""
	if lockedBaseSHA != "" {
		basedSource = strings.TrimSpace(rec.BasedSource)
	}
	if basedSource == "" {
		basedSource = strings.TrimSpace(mat.UpstreamRef)
	}
	if basedSource == "" {
		basedSource = strings.TrimSpace(mat.UpstreamSHA)
	}
	if basedSource == "" {
		return "", "", false, fmt.Errorf("%s upstream must resolve to a branch/tag ref or commit SHA", rec.CanonicalAddress)
	}

	baseSHA := lockedBaseSHA
	if baseSHA == "" {
		if pinned := strings.TrimSpace(mat.UpstreamSHA); pinned != "" {
			baseSHA = pinned
		} else {
			resolvedSHA, pending, rerr := resolveSHA(basedSource)
			if rerr != nil {
				return "", "", false, rerr
			}
			if pending {
				return "", "", true, nil
			}
			baseSHA = resolvedSHA
		}
	}
	return basedSource, baseSHA, false, nil
}

// ensureBaseAnchorLocked registers the durable `sofa/base/<run>/<node>` anti-GC anchor for the
// (BasedSource, BaseSHA) pair a node just pinned and schedules its publication. It returns the
// anchor ref the node must clone from, so dispatch never depends on the rewritable upstream ref.
//
// The anchor is registered in the Run's own gitx.Ledger before anything is published, which is what
// authorises the push: the batch anchor boundary refuses an unregistered target even when its name
// carries an allowed `sofa/` prefix.
func (a *RunActor) ensureBaseAnchorLocked(ctx context.Context, st *persistedRunState, rec *nodeStateRecord, repoURL string, auth git.AuthConfig, res *reconcilePlanResult) (string, error) {
	if st == nil || rec == nil || res == nil {
		return "", nil
	}
	baseSHA := strings.TrimSpace(rec.BaseSHA)
	repoURL = strings.TrimSpace(repoURL)
	if baseSHA == "" || repoURL == "" {
		return "", nil
	}
	// Resolve the publication credential exactly like every other RunActor Git operation. The
	// incoming AuthConfig carries configured credential keys (source/token config names), while the
	// Git CLI adapter resolves AuthConfig refs from the process environment; handing the config key
	// over verbatim would only work when that key happens to also be an exported variable, and the
	// anchor push is mandatory before dispatch. Resolution is deferred to the first publication
	// request so an already anchored node costs no config-manager round trip per reconcile.
	var (
		pubAuth      git.AuthConfig
		authResolved bool
	)
	resolvePubAuth := func() (git.AuthConfig, error) {
		if authResolved {
			return pubAuth, nil
		}
		resolved, err := a.resolveAnchorAuth(ctx, st, auth)
		if err != nil {
			return git.AuthConfig{}, err
		}
		pubAuth = resolved
		authResolved = true
		return pubAuth, nil
	}
	// In async mode the anchor push is dispatched outside the turn, so the credential is NEVER
	// resolved here: only the configured key names travel with the pending record, and the
	// dispatcher decrypts them in its own goroutine.
	async := a.opts.TaskDispatcher != nil
	anchorRef := gitx.BaseBranchName(runBranchNamespaces, st.RunID, rec.CanonicalAddress)
	if rec.BaseAnchorRef == anchorRef && rec.BaseAnchorSHA == baseSHA {
		// The same commit is already anchored for this epoch: an idempotent retry only needs the
		// publication step if the previous attempt never reached the remote.
		if !rec.BaseAnchorPublished {
			return a.publishOrQueueBaseAnchorLocked(st, rec, res, repoURL, baseSHA, anchorRef,
				rec.BaseAnchorExpectedOldSHA, auth, async, resolvePubAuth)
		}
		return anchorRef, nil
	}

	expectedOldSHA, err := a.registerBaseAnchorLocked(st, rec, repoURL, anchorRef, baseSHA, res)
	if err != nil {
		return "", err
	}
	return a.publishOrQueueBaseAnchorLocked(st, rec, res, repoURL, baseSHA, anchorRef,
		expectedOldSHA, auth, async, resolvePubAuth)
}

// registerBaseAnchorLocked moves the Run ledger to the anchor commit and latches the lease.
func (a *RunActor) registerBaseAnchorLocked(st *persistedRunState, rec *nodeStateRecord, repoURL, anchorRef, baseSHA string, res *reconcilePlanResult) (string, error) {
	epoch := rec.CurrentEpoch
	if epoch == 0 {
		epoch = 1
	}
	ledger, err := restoreLedger(st.Ledger)
	if err != nil {
		return "", err
	}
	expectedOldSHA := ""
	if existing, ok := ledger.Lookup(repoURL, anchorRef); ok && existing.BaseSHA != baseSHA {
		// The Run re-pinned a node onto a different commit (cascade reset, merge rework). Moving
		// the anchor is legitimate, but the Ledger only accepts it as an explicit epoch advance,
		// and the publication must be authorised to replace exactly the tip it recorded.
		expectedOldSHA = existing.BaseSHA
		if epoch <= existing.Epoch {
			epoch = existing.Epoch + 1
		}
	}
	if err := ledger.Register(repoURL, anchorRef, baseSHA, gitx.KindBaseBranch, rec.CanonicalAddress, epoch); err != nil {
		return "", fmt.Errorf("register base anchor %q: %w", anchorRef, err)
	}
	st.Ledger = ledger.Snapshot()
	rec.BaseAnchorRef = anchorRef
	rec.BaseAnchorSHA = baseSHA
	rec.BaseAnchorPublished = false
	// Persisted with the pending publication so a crash between the state save below and the Git
	// push cannot lose the lease: the replay rebuilds the action from the record and still moves
	// the ref as a compare-and-swap against the tip the ledger authorised.
	rec.BaseAnchorExpectedOldSHA = expectedOldSHA
	res.mutated = true
	return expectedOldSHA, nil
}

// publishOrQueueBaseAnchorLocked queues the async Git op or records the synchronous action.
func (a *RunActor) publishOrQueueBaseAnchorLocked(
	st *persistedRunState,
	rec *nodeStateRecord,
	res *reconcilePlanResult,
	repoURL, baseSHA, anchorRef, expectedOldSHA string,
	auth git.AuthConfig,
	async bool,
	resolvePubAuth func() (git.AuthConfig, error),
) (string, error) {
	if async {
		a.queueGitTaskLocked(st, rec, GitOpPublishAnchor, repoURL, anchorRef, baseSHA,
			expectedOldSHA, auth.TokenRef, auth.SSHKeyRef, res)
		return anchorRef, nil
	}
	pubAuth, err := resolvePubAuth()
	if err != nil {
		return "", err
	}
	res.anchors = append(res.anchors, baseAnchorAction{
		canonAddr:      rec.CanonicalAddress,
		repoURL:        repoURL,
		baseSHA:        baseSHA,
		anchorRef:      anchorRef,
		expectedOldSHA: expectedOldSHA,
		auth:           pubAuth,
	})
	return anchorRef, nil
}

// resolveAnchorAuth maps a configured credential key onto the run-scoped resolved value using the
// same ConfigManager path as resolveBranchBaseSHA and DeleteRun. With no key, no resolver, or an
// unresolvable key it degrades to the raw AuthConfig, matching the rest of the actor.
func (a *RunActor) resolveAnchorAuth(ctx context.Context, st *persistedRunState, auth git.AuthConfig) (git.AuthConfig, error) {
	var keys []string
	if auth.TokenRef != nil {
		keys = append(keys, *auth.TokenRef)
	}
	if auth.SSHKeyRef != nil {
		keys = append(keys, *auth.SSHKeyRef)
	}
	return a.resolveGitAuth(ctx, st.RunID, st.Namespace, st.RunOverrides, auth, keys)
}

// publishBaseAnchors pushes every pending base anchor and latches it as published. A failure is
// fatal for the run: dispatching from an unpublished anchor would let the very rewrite this slice
// defends against break the retry.
func (a *RunActor) publishBaseAnchors(ctx context.Context, actions []baseAnchorAction) error {
	if len(actions) == 0 {
		return nil
	}
	anchorer, ok := a.opts.GitAdapter.(anchorCapableGit)
	if !ok {
		return fmt.Errorf("git adapter %T cannot publish base anchors", a.opts.GitAdapter)
	}
	published := make([]baseAnchorAction, 0, len(actions))
	for _, act := range actions {
		stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		err := anchorer.AnchorBranchAtCommit(stepCtx, act.repoURL, act.baseSHA, act.anchorRef, act.expectedOldSHA, act.auth)
		cancel()
		if err != nil {
			return fmt.Errorf("anchor %s at %s: %w", act.baseSHA, act.anchorRef, err)
		}
		published = append(published, act)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	cur, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return err
	}
	if isRunDeletingOrDeleted(cur.Status) {
		return nil
	}
	changed := false
	for _, act := range published {
		rec, ok := cur.Nodes[act.canonAddr]
		if !ok || rec.BaseAnchorRef != act.anchorRef || rec.BaseAnchorSHA != act.baseSHA {
			continue
		}
		if !rec.BaseAnchorPublished {
			rec.BaseAnchorPublished = true
			// The lease is consumed by the confirmed push: the next move must be authorised afresh.
			rec.BaseAnchorExpectedOldSHA = ""
			changed = true
		}
	}
	if changed {
		return a.saveStateLocked(ctx, cur)
	}
	return nil
}

// dispatchBaseAnchorRef returns the anchor ref a node may clone from, but only while it still
// serves the pinned SHA the node is about to start from.
func dispatchBaseAnchorRef(rec *nodeStateRecord) string {
	if rec == nil || rec.BaseAnchorRef == "" || rec.BaseAnchorSHA != rec.BaseSHA {
		return ""
	}
	return rec.BaseAnchorRef
}

// dispatchBaseSource returns the ref a pinned node must clone from. A registered anchor always
// wins over the resolved upstream ref, because publishBaseAnchors pushes it (and blocks the run on
// failure) before the same Reconcile turn dispatches any pinned node.
func dispatchBaseSource(rec *nodeStateRecord, basedSource string) string {
	if rec != nil && rec.BaseAnchorRef != "" && rec.BaseAnchorSHA == rec.BaseSHA {
		return rec.BaseAnchorRef
	}
	return basedSource
}

// workerDispatchBaseline is the (repoURL, ref, sha) triple a serialized_worker slice must start
// from. It is derived and locked before dispatch so no later step can re-derive a moving ref or
// rebase the slice onto the original upstream.
type workerDispatchBaseline struct {
	repoURL string
	ref     string
	sha     string
}

func (a *RunActor) prepareWorkerDispatchLocked(
	ctx context.Context,
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	currentPlan *plan.Plan,
	parentPlans []*plan.Plan,
	evalCtx *hcl.EvalContext,
	evalScope *EvalScope,
	plannedNode plan.NodeSpec,
	rec *nodeStateRecord,
	mat WorkerConfig,
	locked *workerDispatchBaseline,
	res *reconcilePlanResult,
) (bool, error) {
	out := &res.dispatches
	// An operator node override replaces the planned declaration with an audited effective one for
	// this dispatch only. It must be applied before anything derives from mat - the resource catalog,
	// the imports and the credential set all read the effective configuration.
	originalMat, mat, nodeOverride, hasNodeOverride, err := a.applyWorkerOverride(st, plannedNode, rec, evalCtx, mat, res)
	if err != nil {
		return false, err
	}
	repoURL := resolveWorkerRepoURL(st, currentPlan, rec, mat, locked)

	basedSource, baseSHA, pending, err := a.resolveWorkerBaselineLocked(ctx, st, currentPlan, parentPlans, rec, mat, repoURL, locked, res)
	if err != nil {
		return false, err
	}
	if pending {
		// The node is suspended on an out-of-turn ref resolution: it must stay PENDING, and no
		// baseline may be pinned before the resolution lands.
		return false, nil
	}

	rec.RepoURL = repoURL
	rec.BasedSource = basedSource
	rec.BaseSHA = baseSHA
	rec.WorkBranch = gitx.WorkBranchName(runBranchNamespaces, st.RunID, rec.CanonicalAddress)

	sysPrompt, promptStr, sysSensitive, promptSensitive, err := workerPrompts(mat, rec)
	if err != nil {
		return false, err
	}
	sandboxes, harnesses, providers, mcpServers, mcpResources, toolsMap, toolEnvs, err := extractNodeResourceCatalog(loaded.Plan, currentPlan, parentPlans)
	if err != nil {
		return false, fmt.Errorf("extract resource catalog for %s: %w", rec.CanonicalAddress, err)
	}
	imports, err := resolveWorkerImports(st, mat)
	if err != nil {
		return false, fmt.Errorf("resolve imports for %s: %w", rec.CanonicalAddress, err)
	}
	envKeys, _ := actorcfg.ExtractNodeEnvRefs(loaded.Plan, rec.CanonicalAddress)
	if hasNodeOverride {
		// The credential set belongs to the effective configuration: a switched harness /
		// model_provider / tool must pull its own refs and drop the ones of the resource it replaced.
		envKeys = a.overrideEffectiveEnvKeys(loaded.Plan, rec.CanonicalAddress, &originalMat, &mat)
	}
	// Sensitive input-variable values are secrets in their own right: the worker must scrub them
	// from logs and metadata without ever putting them into the container environment.
	sensitiveVarValues := collectSensitiveVarValues(loaded.Plan)
	if hasNodeOverride {
		sensitiveVarValues = append(sensitiveVarValues,
			overrideScrubValues(evalCtx, nodeOverride.OverlayHCL)...)
	}
	tokenRef, sshKeyRef := findSourceCredentialRefs(st, repoURL)

	if rec.CurrentEpoch == 0 {
		rec.CurrentEpoch = 1
	}

	// Every node that pins a baseline anchors it before the first dispatch, including a
	// serialized_worker slice whose baseline came from a rolling chain: the worker's clone ref must
	// be a Run-owned `sofa/base/...` branch, never a source ref the host may force-rewrite.
	// Publishing it is a precondition of dispatching this node.
	if _, anchorErr := a.ensureBaseAnchorLocked(ctx, st, rec, repoURL, git.AuthConfig{TokenRef: tokenRef, SSHKeyRef: sshKeyRef}, res); anchorErr != nil {
		return false, anchorErr
	}
	matJSON, err := encodeWorkerConfig(mat)
	if err != nil {
		return false, err
	}
	rec.WorkerMaxQCRounds = workerMaxQCRoundsFromRaw(mat.Raw)
	rec.WorkerArtifacts = workerArtifactDeclarations(matJSON)
	if a.opts.TaskDispatcher != nil && !rec.BaseAnchorPublished {
		// Async anchor publication is outstanding: cloning from an unpublished `sofa/base` ref
		// would let a forced source rewrite break the very retry the anchor defends.
		return false, nil
	}

	*out = append(*out, a.newWorkerDispatchAction(st, currentPlan, rec, matJSON, sysPrompt, promptStr,
		sysSensitive, promptSensitive,
		repoURL, basedSource, baseSHA, tokenRef, sshKeyRef, envKeys, sensitiveVarValues,
		sandboxes, harnesses, providers, mcpServers, mcpResources, toolsMap, toolEnvs, imports))
	_ = evalScope
	_ = plannedNode
	return true, nil
}

func workerPrompts(mat WorkerConfig, rec *nodeStateRecord) (string, string, bool, bool, error) {
	sysSensitive := ctyValueHasSensitiveMark(mat.SystemPrompt)
	promptSensitive := ctyValueHasSensitiveMark(mat.Prompt)
	sysPrompt, err := optionalCtyString(mat.SystemPrompt, rec.CanonicalAddress+".system_prompt")
	if err != nil {
		return "", "", false, false, err
	}
	promptStr, err := optionalCtyString(mat.Prompt, rec.CanonicalAddress+".prompt")
	if err != nil {
		return "", "", false, false, err
	}
	return sysPrompt, promptStr, sysSensitive, promptSensitive, nil
}

// ctyValueHasSensitiveMark reports whether a planned prompt carries a sensitivity mark, before the
// shared JSON codec unmarks it for transport.
func ctyValueHasSensitiveMark(val cty.Value) bool {
	if val == cty.NilVal {
		return false
	}
	if val.HasMark(golden.SensitiveMark) || val.HasMark("sensitive") {
		return true
	}
	_, pathMarks := val.UnmarkDeepWithPaths()
	for _, pathMark := range pathMarks {
		if _, ok := pathMark.Marks[golden.SensitiveMark]; ok {
			return true
		}
		if _, ok := pathMark.Marks["sensitive"]; ok {
			return true
		}
	}
	return false
}

func encodeWorkerConfig(mat WorkerConfig) ([]byte, error) {
	if len(mat.Raw) > 0 {
		return mat.Raw, nil
	}
	encoded, err := json.Marshal(mat)
	if err != nil {
		return nil, fmt.Errorf("run: encode worker config: %w", err)
	}
	return encoded, nil
}

// applyWorkerOverride derives and persists the effective node override, if any.
func (a *RunActor) applyWorkerOverride(st *persistedRunState, plannedNode plan.NodeSpec, rec *nodeStateRecord, evalCtx *hcl.EvalContext, mat WorkerConfig, res *reconcilePlanResult) (WorkerConfig, WorkerConfig, PersistedNodeOverride, bool, error) {
	originalMat := mat
	override, ok := nodeOverrideForNode(st, rec)
	if !ok {
		return originalMat, mat, PersistedNodeOverride{}, false, nil
	}
	derived, err := a.applyNodeOverrideDerivation(plannedNode, rec, evalCtx, override)
	if err != nil {
		return originalMat, mat, PersistedNodeOverride{}, false, err
	}
	if err := overrideDiagnosticsError(rec.CanonicalAddress, derived.Diagnostics); err != nil {
		return originalMat, mat, PersistedNodeOverride{}, false, err
	}
	effective, err := effectiveWorkerFromOverride(derived, rec)
	if err != nil {
		return originalMat, mat, PersistedNodeOverride{}, false, err
	}
	persistMergedOverrideHCL(st, rec.CanonicalAddress, derived.MergedHCL, res)
	return originalMat, *effective, override, true, nil
}

// resolveWorkerRepoURL chooses the repository a slice clones from.
func resolveWorkerRepoURL(st *persistedRunState, currentPlan *plan.Plan, rec *nodeStateRecord, mat WorkerConfig, locked *workerDispatchBaseline) string {
	if locked != nil {
		// A rolling baseline wins over the plan attributes: the slice must clone the URL its
		// predecessor actually published on, never the original upstream.
		if repoURL := strings.TrimSpace(locked.repoURL); repoURL != "" {
			return repoURL
		}
	}
	// A pinned start baseline is a (repoURL, ref, SHA) unit: the commit may live on the repository
	// the diverging caller declared and not on the plan upstream at all, so the seeded repository
	// must survive reconcile exactly like the seeded ref and SHA. The pin latch is released with
	// the pair by clearBasePair on an intentional re-baseline.
	if rec.BasePairPinned {
		if repoURL := strings.TrimSpace(rec.RepoURL); repoURL != "" {
			return repoURL
		}
	}
	if repoURL := strings.TrimSpace(mat.SourceURL); repoURL != "" {
		return repoURL
	}
	if repoURL := strings.TrimSpace(mat.UpstreamURL); repoURL != "" {
		return repoURL
	}
	return inferSingleSourceURL(st, currentPlan)
}

// resolveWorkerBaselineLocked derives the (ref, sha) baseline of one dispatch.
func (a *RunActor) resolveWorkerBaselineLocked(
	ctx context.Context,
	st *persistedRunState,
	currentPlan *plan.Plan,
	parentPlans []*plan.Plan,
	rec *nodeStateRecord,
	mat WorkerConfig,
	repoURL string,
	locked *workerDispatchBaseline,
	res *reconcilePlanResult,
) (string, string, bool, error) {
	if locked != nil {
		basedSource := strings.TrimSpace(locked.ref)
		baseSHA := strings.TrimSpace(locked.sha)
		if basedSource == "" {
			basedSource = baseSHA
		}
		if baseSHA == "" {
			return "", "", false, fmt.Errorf("%s rolling baseline has no commit: the predecessor published no (work_branch, commit_sha) pair", rec.CanonicalAddress)
		}
		return basedSource, baseSHA, false, nil
	}
	basedSource, baseSHA, pending, err := resolveWorkerBasePairPending(rec, mat, func(source string) (string, bool, error) {
		return a.tryResolveBranchBaseSHALocked(ctx, st, currentPlan, parentPlans, repoURL, source,
			rec, GitOpResolveRef, res)
	})
	if err != nil {
		return "", "", false, err
	}
	return basedSource, baseSHA, pending, nil
}

// newWorkerDispatchAction assembles the StartOrResume request for one prepared worker.
func (a *RunActor) newWorkerDispatchAction(
	st *persistedRunState,
	currentPlan *plan.Plan,
	rec *nodeStateRecord,
	matJSON []byte,
	sysPrompt, promptStr string,
	sysSensitive, promptSensitive bool,
	repoURL, basedSource, baseSHA string,
	tokenRef, sshKeyRef *string,
	envKeys, sensitiveVarValues []string,
	sandboxes map[string]sandboxspec.SandboxConfig,
	harnesses map[string]harnessspec.HarnessConfig,
	providers map[string]provider.Config,
	mcpServers []mcppkg.Config,
	mcpResources []toolruntime.MCPResourceSpec,
	toolsMap map[string]plan.ToolSpec,
	toolEnvs map[string]runner.ExternalToolEnvConfig,
	imports []artifact.ImportRequest,
) dispatchNodeAction {
	// The node fences branch registrations locally (slice 108b), so it needs the same protected
	// source set the run ledger enforces. The set is read from the authoritative ledger snapshot.
	protectedSources := slices.Clone(st.Ledger.ProtectedSources)
	generation := nibNodeGeneration(rec)
	taskID := nibTaskID(st.RunID, rec.CanonicalAddress, NibTaskRoleWorker, generation)
	prepareNibWorkerIdentity(rec, taskID, generation, a.nibClock())
	syncInitialWritablePaths(rec, matJSON)
	action := dispatchNodeAction{
		canonAddr:      rec.CanonicalAddress,
		taskID:         taskID,
		generation:     generation,
		controlVersion: rec.ControlVersion,
		epoch:          rec.CurrentEpoch,
		reauthorize:    !rec.ReauthorizedAt.IsZero(),
		req: &StartOrResumeReq{
			RunID:                 st.RunID,
			NodeAddr:              rec.CanonicalAddress,
			Namespace:             st.Namespace,
			ProtectedSources:      nodeSourceRefs(protectedSources),
			RunOverrides:          maps.Clone(st.RunOverrides),
			RequiredEnvKeys:       envKeys,
			SensitiveVarValues:    sensitiveVarValues,
			TokenRef:              tokenRef,
			SSHKeyRef:             sshKeyRef,
			Auth:                  git.AuthConfig{TokenRef: tokenRef, SSHKeyRef: sshKeyRef},
			RepoURL:               repoURL,
			BasedSource:           basedSource,
			BaseAnchorRef:         dispatchBaseAnchorRef(rec),
			BaseSHA:               baseSHA,
			RequiredArch:          st.RequiredArch,
			Worker:                matJSON,
			GrantedWritablePaths:  rec.activeGrantedWritablePaths(),
			SystemPrompt:          sysPrompt,
			Prompt:                promptStr,
			SystemPromptSensitive: sysSensitive,
			PromptSensitive:       promptSensitive,
			QCPrompt:              "",
			Sandboxes:             sandboxes,
			Harnesses:             harnesses,
			ModelProviders:        providers,
			MCPServers:            mcpServers,
			MCPResources:          mcpResources,
			Tools:                 toolsMap,
			ToolEnvs:              toolEnvs,
			Imports:               imports,
			PlanBlobKey:           st.PlanBlobKey,
			PlanSHA256:            st.PlanSHA256,
			BundlePath:            currentPlan.BundlePath(),
			TargetPlatform:        st.TargetPlatform,
			MaxGatekeeperReworks:  st.MaxGatekeeperReworks,
			MaxArtifactReworks:    st.MaxArtifactReworks,
			StallTimeout:          st.StallTimeout,
			WatchdogCheckInterval: st.WatchdogCheckInterval,
		},
	}
	applyResumeDispatchFields(action.req, rec, generation)
	if prepareNibWorkerResume(rec, &action) {
		return action
	}
	rec.SubmitUnconfirmed = true
	return action
}

func syncInitialWritablePaths(rec *nodeStateRecord, matJSON []byte) {
	if cfg, decodeErr := decodeNibWorkerConfig(matJSON); decodeErr == nil {
		rec.InitialWritablePathsRestricted = cfg.WritablePaths != nil
		rec.InitialWritablePaths = nilPreservingCloneStrings(cfg.WritablePaths)
		rec.InitialWritablePathsResolved = true
	}
	rec.WritablePathsRefreshNeeded = false
}

// applyResumeDispatchFields copies transient checkpoint-resume context only into the generation
// that accepted it, so a full rerun or a later generation can never inherit stale overrides.
func applyResumeDispatchFields(req *StartOrResumeReq, rec *nodeStateRecord, generation uint64) {
	if req == nil || rec == nil || rec.ResumeGeneration == 0 || rec.ResumeGeneration != generation {
		return
	}
	req.ResumeCheckpointSeq = rec.ResumeCheckpointSeq
	req.ResumeCheckpointDigest = rec.ResumeCheckpointDigest
	req.ResumeCheckpointBlobKey = rec.ResumeCheckpointBlobKey
	req.ResumeCheckpointGatekeeperTree = rec.ResumeCheckpointGatekeeperTree
	req.ResetQCRounds = rec.ResumeResetQCRounds
	req.QCRoundBudget = rec.ResumeQCRoundBudget
	req.ResumeGuidance = rec.ResumeGuidance
	req.ResumeGuidanceID = rec.ResumeGuidanceID
	req.ResumeGuidanceSource = rec.ResumeGuidanceSource
	req.ResumeConversation = append([]session.ConversationEntry(nil), rec.ResumeConversation...)
	req.ResumeNextTimelineSeq = rec.ResumeNextTimelineSeq
	req.ResumeConsumedQCRound = rec.ResumeConsumedQCRound
}

// prepareNibWorkerIdentity persists the deterministic dispatch identity before the turn unlocks
// so a stop racing the SubmitTask HTTP call can fence this generation. A new generation starts at
// ControlVersion 0 and never inherits a prior decision key.
func prepareNibWorkerIdentity(rec *nodeStateRecord, taskID string, generation uint64, issuedAt time.Time) {
	if rec.TaskID == taskID {
		return
	}
	rec.TaskID = taskID
	rec.Generation = generation
	rec.ControlVersion = 0
	rec.IssuedAt = issuedAt.UTC()
	rec.ResultUnknown = false
	rec.TerminalAckPending = false
	rec.TerminalAdoptedGen = 0
	rec.TerminalFinishedAt = time.Time{}
	rec.TerminalOutcomeDigest = ""
	rec.TerminalArtifactPin = ""
	rec.ReauthorizedAt = time.Time{}
	rec.PendingDecisionID = ""
	rec.DecisionAnswered = false
	rec.NibPaused = false
	rec.WorkPromotionPending = false
	clearForceAcceptOverride(rec)
}

// clearForceAcceptOverride drops the current-execution force-accept projection when a worker
// starts a fresh generation so an ordinary QC success is never misattributed to an old override.
// Historical evidence remains in the durable event stream.
func clearForceAcceptOverride(rec *nodeStateRecord) {
	rec.ForceAcceptPending = false
	rec.ForceAcceptArtifactsSnapshot = nil
	rec.ForceAcceptPendingArtifacts = nil
	rec.ForceAcceptAwakenedDownstream = nil
	rec.ForceAccepted = false
	rec.ForceAcceptReason = ""
	rec.ForceAcceptSource = session.CallerSource{}
	rec.ForceAcceptCheckpointSeq = 0
	rec.ForceAcceptCheckpointSHA = ""
	rec.ForceAcceptGatekeeperVerified = false
	rec.ForceAcceptedAt = ""
	rec.ForceAcceptPending = false
	rec.ForceAcceptArtifactsSnapshot = nil
	rec.ForceAcceptPendingArtifacts = nil
}

func cloneBlobObjectMeta(in *blob.ObjectMeta) *blob.ObjectMeta {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

// prepareNibWorkerResume reserves the next ControlVersion for a parked nib task before the
// dispatch leaves the actor lock.
func prepareNibWorkerResume(rec *nodeStateRecord, action *dispatchNodeAction) bool {
	if !rec.NibPaused {
		return false
	}
	req, ok := nibResumeRequestForNode(rec)
	if !ok {
		return false
	}
	rec.ControlVersion = req.ControlVersion
	rec.ResumeInFlight = true
	rec.SubmitUnconfirmed = false
	action.controlVersion = req.ControlVersion
	action.resume = &req
	return true
}

// OnNodeEvent handles NodeActor lifecycle transitions and fallback rework cascades.
func (a *RunActor) OnNodeEvent(ctx context.Context, notice *NodeEventNotification) (*OnNodeEventResp, error) {
	if notice == nil {
		return &OnNodeEventResp{Accepted: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: "notification is nil"}, nil
	}
	a.settleExpiredCommittingDivergeAdmissions(ctx)

	a.mu.Lock()
	st, resp, err := a.beginNodeEventLocked(ctx, notice)
	if err != nil || resp != nil {
		return resp, err
	}
	// A committing diverge admission fence defers source callbacks so a node event can never
	// advance the source revision/status/generation before the child's durable admission decision.
	if fenceResp, fenceErr := a.divergeAdmissionEventFenceResp(ctx, st); fenceErr != nil || fenceResp != nil {
		a.mu.Unlock()
		return fenceResp, fenceErr
	}
	// An unknown node is rejected before the ledger merge, exactly as before: a stray event must
	// never mutate the authoritative branch ledger.
	_, notFoundResp := lookupNodeEventRecord(st, notice)
	if notFoundResp != nil {
		a.mu.Unlock()
		return notFoundResp, nil
	}
	// A stale event from a rerun's superseded epoch must not contribute branch registrations,
	// even after its durable reset action has already been checkpointed.
	if rerunEventFenceRejects(&st, notice.NodeAddr, notice.Epoch) {
		a.mu.Unlock()
		return &OnNodeEventResp{
			Accepted:   false,
			StaleEpoch: true,
			RunStatus:  st.Status,
		}, nil
	}
	// Branch registrations travel with the node event snapshot (slice 108b). Merging them before the
	// status reduction keeps the ledger consistent for every reduction branch below, and persisting
	// immediately makes the merge survive an early return further down.
	if mergeBranchEntriesIntoLedgerLocked(&st, notice.RegisteredBranches) {
		if saveErr := a.saveStateLocked(ctx, st); saveErr != nil {
			a.mu.Unlock()
			return nil, saveErr
		}
	}
	if _, early, handled, unlocked := a.checkNodeEventIntakeLocked(ctx, st, notice); handled {
		if !unlocked {
			a.mu.Unlock()
		}
		return early, nil
	}

	loaded, stateErr, gone, err := a.loadArchiveForNodeEventLocked(ctx, &st)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if stateErr != nil || gone {
		a.mu.Unlock()
		return &OnNodeEventResp{Accepted: false, ErrorCode: ErrCodeNotFound}, nil //nolint:nilerr // a missing run after archive reload is surfaced as NotFound
	}
	// The archive load releases a.mu. A concurrent diverge admission fence commit can land
	// while the lock is released, so re-check the fence against the reloaded state before any
	// mutation or save; otherwise a source callback could advance the fenced revision.
	if fenceResp, fenceErr := a.divergeAdmissionEventFenceResp(ctx, st); fenceErr != nil || fenceResp != nil {
		a.mu.Unlock()
		return fenceResp, fenceErr
	}
	// The archive load releases a.mu. A concurrent RerunNode may have installed a durable fence
	// before this state reload, so repeat the pre-ledger stale check against the latest state.
	if rerunEventFenceRejects(&st, notice.NodeAddr, notice.Epoch) {
		a.mu.Unlock()
		return &OnNodeEventResp{
			Accepted:   false,
			StaleEpoch: true,
			RunStatus:  st.Status,
		}, nil
	}
	rec, earlyResp, handled, unlocked := a.checkNodeEventIntakeLocked(ctx, st, notice)
	if handled {
		if !unlocked {
			a.mu.Unlock()
		}
		return earlyResp, nil
	}

	beforeEpochs := captureNodeExecutionEpochs(&st)
	effects, delta, earlyResp, err := a.reduceNodeEventLocked(&st, loaded, rec, notice)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if earlyResp != nil {
		a.mu.Unlock()
		return earlyResp, nil
	}
	if err := a.saveStateLockedPtr(ctx, &st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.cancelAdvancedNodeEffectsLocked(beforeEpochs, &st)
	a.mu.Unlock()

	return a.finishNodeEvent(ctx, st, notice, effects, delta), nil
}

// beginNodeEventLocked loads the run and rejects a missing or deleting run. It unlocks when it
// renders an early response or error.
func (a *RunActor) beginNodeEventLocked(ctx context.Context, notice *NodeEventNotification) (persistedRunState, *OnNodeEventResp, error) {
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return st, nil, err
	}
	if !exists {
		a.mu.Unlock()
		return st, &OnNodeEventResp{Accepted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if st.Status == RunStatusDeleting || st.Status == RunStatusDeleted {
		status := st.Status
		a.mu.Unlock()
		return st, &OnNodeEventResp{
			Accepted:     false,
			RunStatus:    status,
			ErrorCode:    ErrCodeConflict,
			ErrorMessage: fmt.Sprintf("run is %s; node events are no longer accepted", status),
		}, nil
	}
	return st, nil, nil
}

// nodeEventDelta snapshots the projection change of one node status reduction.
type nodeEventDelta struct {
	changed         *nodeStateRecord
	priorStatus     NodeStatus
	priorErr        string
	statusChanged   bool
	topologyTouched bool
}

// reduceNodeEventLocked applies the trap answer or status transition and snapshots the outcome.
func (a *RunActor) reduceNodeEventLocked(st *persistedRunState, loaded *plan.LoadedArchive, rec *nodeStateRecord, notice *NodeEventNotification) (nodeEventEffects, nodeEventDelta, *OnNodeEventResp, error) {
	if notice.Epoch > rec.CurrentEpoch {
		prevEpoch := rec.CurrentEpoch
		rec.CurrentEpoch = notice.Epoch
		carryWritablePathGrantsAcrossEpoch(rec, prevEpoch, rec.CurrentEpoch)
	}
	applyNodeDecisionCardLocked(rec, notice.DecisionCard)
	prevStatus := st.Status
	nodePrevStatus := rec.Status
	nodePrevErr := rec.ErrorMessage
	nodePrevProjection := nodeProjectionFingerprint(st, rec)

	var effects nodeEventEffects
	if notice.TrapAnswer != nil {
		trapEffects, earlyResp, tErr := a.applyNodeTrapAnswerLocked(st, loaded, rec, notice)
		if tErr != nil {
			return effects, nodeEventDelta{}, nil, tErr
		}
		if earlyResp != nil {
			return effects, nodeEventDelta{}, earlyResp, nil
		}
		effects = trapEffects
	} else {
		effects = a.applyNodeStatusEventLocked(st, loaded, rec, notice)
	}

	if notice.TrapAnswer == nil {
		rec.LastAckedEventEpoch = notice.Epoch
		rec.LastAckedEventStatus = notice.Status
	}
	delta := nodeEventDelta{
		priorStatus:   nodePrevStatus,
		priorErr:      nodePrevErr,
		statusChanged: st.Status != prevStatus,
	}
	if rec.Status != nodePrevStatus || strings.TrimSpace(rec.ErrorMessage) != strings.TrimSpace(nodePrevErr) ||
		nodeProjectionFingerprint(st, rec) != nodePrevProjection {
		delta.changed = snapshotNodeState(rec)
	}
	delta.topologyTouched = rec.ParentDynamicAddr != "" || len(effects.resetActs) > 0 || effects.advance != nil || len(effects.cancelMerges) > 0
	return effects, delta, nil, nil
}

// applyNodeDecisionCardLocked tracks the authoritative decision key and its answered readiness
// separately. An answered card keeps its exact CardID until an accepted nib ResumeTask consumes it.
func applyNodeDecisionCardLocked(rec *nodeStateRecord, card *DecisionCard) {
	if rec == nil || card == nil {
		return
	}
	cardID := strings.TrimSpace(card.CardID)
	if cardID == "" {
		return
	}
	switch card.Status {
	case DecisionStatusPending:
		// A late redelivery of the same pending card must not downgrade an already recorded answer.
		if rec.PendingDecisionID != cardID {
			rec.PendingDecisionID = cardID
			rec.DecisionAnswered = false
		}
	case DecisionStatusAnswered:
		if rec.PendingDecisionID == "" || rec.PendingDecisionID == cardID {
			rec.PendingDecisionID = cardID
			rec.DecisionAnswered = true
		}
	case DecisionStatusInvalidated:
		if rec.PendingDecisionID == cardID {
			rec.PendingDecisionID = ""
			rec.DecisionAnswered = false
		}
	}
}

// finishNodeEvent publishes the projection and runs the outside-the-lock RPCs.
func (a *RunActor) finishNodeEvent(ctx context.Context, st persistedRunState, notice *NodeEventNotification, effects nodeEventEffects, delta nodeEventDelta) *OnNodeEventResp {
	if a.publicationEnabled() {
		a.advancePendingPublications(ctx)
	}
	a.publishNodeEventOutcome(ctx, st, delta.changed, delta.priorStatus, delta.priorErr, delta.statusChanged, delta.topologyTouched)
	if a.isAsyncMode() {
		// Async reducers never run Node/Merge/Reconcile RPCs on this turn; the persisted guard and
		// the wake are the whole contract. A terminal delivery still wakes the follow-up turn,
		// because that turn owns the reminder teardown this tail deliberately skipped.
		if (effects.shouldReconcile || isTerminalRunStatus(st.Status)) && st.Status != RunStatusDeleted {
			a.wakeReconcileAsync(ctx, "node_event:"+string(notice.Status))
		}
		return &OnNodeEventResp{Accepted: true, RunStatus: st.Status}
	}
	a.executeNodeEventActions(ctx, st, notice, effects)
	if effects.shouldReconcile {
		_, _ = a.Reconcile(ctx, &ReconcileReq{Reason: "node_event:" + string(notice.Status)})
	}
	return &OnNodeEventResp{Accepted: true, RunStatus: st.Status}
}

// nodeEventEffects is the post-lock side-effect plan of one node status reduction.
type nodeEventEffects struct {
	advance         *nodeAdvanceAction
	resetActs       []string
	cancelMerges    []cancelMergeAction
	shouldReconcile bool
	resetReason     string
}

// lookupNodeEventRecord resolves the notified node, rendering the NotFound response when absent.
func lookupNodeEventRecord(st persistedRunState, notice *NodeEventNotification) (*nodeStateRecord, *OnNodeEventResp) {
	rec, ok := st.Nodes[notice.NodeAddr]
	if !ok {
		return nil, &OnNodeEventResp{
			Accepted:     false,
			RunStatus:    st.Status,
			ErrorCode:    ErrCodeNotFound,
			ErrorMessage: fmt.Sprintf("node %q not found", notice.NodeAddr),
		}
	}
	return rec, nil
}

// checkNodeEventIntakeLocked resolves the node record, then rejects duplicates and stale epochs.
// It reports whether the lock was already released on the handled path.
func (a *RunActor) checkNodeEventIntakeLocked(ctx context.Context, st persistedRunState, notice *NodeEventNotification) (*nodeStateRecord, *OnNodeEventResp, bool, bool) {
	rec, notFound := lookupNodeEventRecord(st, notice)
	if notFound != nil {
		return nil, notFound, true, false
	}
	if resp, handled := a.handleDuplicateNodeEventLocked(ctx, st, rec, notice); handled {
		return nil, resp, true, true
	}
	if resp, stale := nodeEventStaleResp(st, rec, notice); stale {
		return nil, resp, true, false
	}
	return rec, nil, false, false
}

// handleDuplicateNodeEventLocked absorbs a redelivered event. It unlocks on the handled path.
func (a *RunActor) handleDuplicateNodeEventLocked(ctx context.Context, st persistedRunState, rec *nodeStateRecord, notice *NodeEventNotification) (*OnNodeEventResp, bool) {
	if notice.TrapAnswer != nil || !isDuplicateAckedNodeEvent(rec, notice) {
		return nil, false
	}
	guard := cloneFallbackAdvanceGuard(rec.FallbackAdvancing)
	runStatus := st.Status
	manualPaused := st.ManualPaused
	async := a.isAsyncMode()
	a.mu.Unlock()
	if async {
		// A pure reducer must not run the advance RPC on this turn; the wake replays it.
		if notice.Status == StatusFallbackTriggered && guard != nil && !manualPaused {
			a.wakeReconcileAsync(ctx, "fallback_retry")
		}
		return &OnNodeEventResp{Accepted: true, Duplicate: true, RunStatus: runStatus}, true
	}
	if notice.Status == StatusFallbackTriggered && guard != nil {
		a.retryFallbackAdvance(ctx, guard, notice)
	}
	return &OnNodeEventResp{Accepted: true, RunStatus: runStatus}, true
}

// nodeEventStaleResp rejects a stale epoch or a superseded same-epoch progress event.
func nodeEventStaleResp(st persistedRunState, rec *nodeStateRecord, notice *NodeEventNotification) (*OnNodeEventResp, bool) {
	if rerunEventFenceRejects(&st, notice.NodeAddr, notice.Epoch) {
		return &OnNodeEventResp{Accepted: false, StaleEpoch: true, RunStatus: st.Status}, true
	}
	if notice.Epoch > 0 && rec.CurrentEpoch > notice.Epoch {
		return &OnNodeEventResp{Accepted: false, StaleEpoch: true, RunStatus: st.Status}, true
	}
	if isSupersededSameEpochProgressEvent(rec, notice) {
		return &OnNodeEventResp{Accepted: true, Duplicate: true, RunStatus: st.Status}, true
	}
	return nil, false
}

// loadArchiveForNodeEventLocked loads the plan archive, dropping a.mu for the slow path.
//
// The slow path reloads the run state after re-acquiring the lock, because another turn may have
// mutated it while the lock was released. A state reload error and a vanished run both surface as
// NotFound, matching the pre-refactor contract. Every return path leaves a.mu held, including an
// archive download error.
func (a *RunActor) loadArchiveForNodeEventLocked(ctx context.Context, st *persistedRunState) (*plan.LoadedArchive, error, bool, error) {
	loaded, err := a.ensureArchiveLoadedNoLockHint(st)
	if err == nil {
		return loaded, nil, false, nil
	}
	snapshot := *st
	a.mu.Unlock()
	loaded, err = a.ensureArchiveLoaded(ctx, snapshot)
	a.mu.Lock()
	if err != nil {
		return nil, nil, false, err
	}
	reloaded, exists, loadErr := a.loadStateLocked(ctx)
	if loadErr != nil || !exists {
		return nil, loadErr, true, nil
	}
	*st = reloaded
	return loaded, nil, false, nil
}

// applyNodeTrapAnswerLocked resolves a trap answer carried by a node event.
func (a *RunActor) applyNodeTrapAnswerLocked(st *persistedRunState, loaded *plan.LoadedArchive, rec *nodeStateRecord, notice *NodeEventNotification) (nodeEventEffects, *OnNodeEventResp, error) {
	effects := nodeEventEffects{resetReason: "upstream fallback cascade"}
	cardID := strings.TrimSpace(notice.TrapAnswer.CardID)
	if cardID != "" && rec.LastAckedTrapCardID == cardID {
		return effects, &OnNodeEventResp{Accepted: true, Duplicate: true, RunStatus: st.Status}, nil
	}
	trapAct, tErr := applyTrapAnswerLocked(st, loaded, rec, notice, a.opts.NodeController == nil)
	if tErr != nil {
		// A rejected trap answer leaves the card PENDING and the chain parked. In async mode the
		// error is absorbed as a semantic response so the redelivery does not poison the turn.
		if a.isAsyncMode() && (errors.Is(tErr, ErrInvalidInput) || errors.Is(tErr, ErrInvalidDecision)) {
			return effects, &OnNodeEventResp{
				Accepted:     false,
				RunStatus:    st.Status,
				ErrorCode:    ErrCodeInvalidInput,
				ErrorMessage: tErr.Error(),
			}, nil
		}
		return effects, nil, tErr
	}
	if cardID != "" {
		rec.LastAckedTrapCardID = cardID
	}
	effects.resetActs = trapAct.resetActs
	effects.cancelMerges = trapAct.cancelMerges
	effects.advance = trapAct.advance
	effects.shouldReconcile = trapAct.reconcile
	effects.resetReason = trapAct.resetReason
	return effects, nil, nil
}

// applyNodeStatusEventLocked reduces one non-trap node status transition.
func (a *RunActor) applyNodeStatusEventLocked(st *persistedRunState, loaded *plan.LoadedArchive, rec *nodeStateRecord, notice *NodeEventNotification) nodeEventEffects {
	effects := nodeEventEffects{resetReason: "upstream fallback cascade"}
	switch notice.Status {
	case StatusQueuedSlot, StatusRunning:
		// Keep an already-answered PendingDecisionID until ResumeTask consumes it (issue #162).
		convergeNodeLeftWaitingHumanLocked(st, rec, a.opts.Clock(), true)
		rec.Status = notice.Status
		rec.NibPaused = false
		if notice.Status == StatusRunning {
			rec.ErrorMessage = ""
		}
		switch {
		case st.Status == RunStatusWaitingHuman && !hasWaitingHuman(st):
			st.Status = RunStatusRunning
		case st.Status == RunStatusFailed && !st.ManualPaused:
			// A targeted wake re-opens ONLY the notified node. Siblings that stayed FAILED keep
			// their own status and error message; the Run just becomes schedulable again.
			st.Status = RunStatusRunning
			st.ErrorMessage = ""
			rec.ErrorMessage = ""
			effects.shouldReconcile = true
		}
	case StatusWaitingHuman:
		rec.NibPaused = false
		applyNodeWaitingHumanEventLocked(st, rec)
	case StatusPaused:
		convergeNodeLeftWaitingHumanLocked(st, rec, a.opts.Clock(), true)
		rec.Status = StatusPaused
		rec.NibPaused = true
		if (st.ManualPaused || st.Status == RunStatusPausing) && !hasInFlightExecution(st) {
			if st.Status != RunStatusPaused {
				st.Status = RunStatusPaused
				markPausedProjectionPending(st)
				clearPendingGitOps(st)
			}
		}
		// A queued resume makes the settle reactive again: the reconcile turn must observe the
		// PAUSED state and apply the resume instead of leaving the run parked.
		effects.shouldReconcile = !st.ManualPaused || (st.Status == RunStatusPaused && st.ResumeQueued)
	case StatusSucceeded:
		convergeNodeLeftWaitingHumanLocked(st, rec, a.opts.Clock(), false)
		rec.NibPaused = false
		a.applyNodeSucceededEventLocked(st, loaded, rec, notice)
		effects.shouldReconcile = true
	case StatusFailed:
		convergeNodeLeftWaitingHumanLocked(st, rec, a.opts.Clock(), false)
		rec.Status = StatusFailed
		rec.NibPaused = false
		rec.ErrorMessage = notice.ErrorMessage
		if notice.ErrorMessage == "" && notice.Outcome != nil {
			rec.ErrorMessage = notice.Outcome.FailureReason
		}
		if isDivergeCandidateRecord(rec) {
			effects.shouldReconcile = true
			return effects
		}
		st.Status = RunStatusFailed
		st.ErrorMessage = fmt.Sprintf("node %s failed: %s", notice.NodeAddr, rec.ErrorMessage)
	case StatusFallbackTriggered:
		convergeNodeLeftWaitingHumanLocked(st, rec, a.opts.Clock(), false)
		effects = a.applyNodeFallbackEventLocked(st, loaded, rec, notice)
	}
	return effects
}

func applyNodeWaitingHumanEventLocked(st *persistedRunState, rec *nodeStateRecord) {
	rec.Status = StatusWaitingHuman
	// A parked serialized_worker slice parks the whole rolling chain immediately.
	if rec.ParentDynamicAddr != "" {
		if dynRec := st.Nodes[rec.ParentDynamicAddr]; dynRec != nil && dynRec.Kind == "serialized_worker" {
			updateDynamicAggregateStatus(st, dynRec)
		}
	}
	if !st.ManualPaused && st.Status == RunStatusRunning {
		st.Status = RunStatusWaitingHuman
	}
}

func (a *RunActor) applyNodeSucceededEventLocked(st *persistedRunState, loaded *plan.LoadedArchive, rec *nodeStateRecord, notice *NodeEventNotification) {
	rec.Status = StatusSucceeded
	rec.ErrorMessage = ""
	applyNodeOutcomeFields(st, rec, notice.Outcome)
	if isDivergeCandidateRecord(rec) {
		return
	}
	hasChain, chainErr := a.resolveAfterChainLocked(st, loaded, rec)
	if chainErr != nil {
		rec.Status = StatusFailed
		rec.ErrorMessage = chainErr.Error()
		st.Status = RunStatusFailed
		st.ErrorMessage = fmt.Sprintf("node %s after chain: %s", notice.NodeAddr, chainErr.Error())
		return
	}
	if hasChain {
		// The host keeps the slot (RUNNING) until every after step succeeds. Step execution
		// itself stays gated on the work promotion barrier.
		rec.Status = StatusRunning
	}
	if rec.ParentDynamicAddr != "" {
		if dynRec := st.Nodes[rec.ParentDynamicAddr]; dynRec != nil {
			updateDynamicAggregateStatus(st, dynRec)
		}
	}
	_ = a.armPublicationForSuccess(st, rec)
}

// applyNodeOutcomeFields latches the published outcome of a successful node.
func applyNodeOutcomeFields(st *persistedRunState, rec *nodeStateRecord, outcome *runner.NodeOutcome) {
	if outcome == nil {
		return
	}
	applyNodeOutcomeBranch(st, rec, outcome)
	if outcome.CommitSHA != "" {
		rec.CommitSHA = outcome.CommitSHA
	}
	if len(outcome.ResultJSON) > 0 {
		result := string(outcome.ResultJSON)
		rec.Result = &result
	}
	if len(outcome.Artifacts) > 0 {
		rec.Artifacts = slices.Clone(outcome.Artifacts)
		for _, art := range outcome.Artifacts {
			st.PublishedArtifacts[art.ID] = art
		}
	}
}

func applyNodeOutcomeBranch(st *persistedRunState, rec *nodeStateRecord, outcome *runner.NodeOutcome) {
	if outcome.WorkBranch == "" {
		return
	}
	shared := gitx.WorkBranchName(runBranchNamespaces, st.RunID, rec.CanonicalAddress)
	if outcome.WorkBranch == shared || strings.HasPrefix(outcome.WorkBranch, "sofa/work/") {
		// Legacy/non-worker outcomes already report the shared ref; it stays the
		// downstream branch and no candidate namespace applies.
		rec.WorkBranch = outcome.WorkBranch
		return
	}
	// Workers publish an epoch-scoped candidate. Downstream HCL, `after` chains,
	// `diverge` and merges keep using the shared work ref, which is only valid
	// once the promotion barrier confirms the same commit on it.
	rec.CandidateBranch = outcome.WorkBranch
	rec.WorkBranch = shared
}

// applyNodeFallbackEventLocked plans the fallback rework cascade of a triggered node.
func (a *RunActor) applyNodeFallbackEventLocked(st *persistedRunState, loaded *plan.LoadedArchive, rec *nodeStateRecord, notice *NodeEventNotification) nodeEventEffects {
	effects := nodeEventEffects{resetReason: "upstream fallback cascade"}
	rec.Status = StatusFallbackTriggered
	rec.FallbackAdvancing = nil
	if notice.Outcome == nil {
		st.Status = RunStatusFailed
		st.ErrorMessage = fmt.Sprintf("node %s triggered fallback without outcome", notice.NodeAddr)
		return effects
	}
	fbName := notice.Outcome.FallbackName
	maxReworks, plannedTarget, fbErr := lookupFallbackSpec(loaded.Plan, notice.NodeAddr, fbName)
	if fbErr != nil {
		rec.Status = StatusFailed
		rec.ErrorMessage = fbErr.Error()
		st.Status = RunStatusFailed
		st.ErrorMessage = fbErr.Error()
		return effects
	}
	if rec.FallbackCounts == nil {
		rec.FallbackCounts = make(map[string]int)
	}
	rec.FallbackCounts[fbName]++
	if rec.FallbackCounts[fbName] > maxReworks {
		rec.Status = StatusFailed
		rec.ErrorMessage = fmt.Sprintf("fallback %q exceeded max_reworks (%d)", fbName, maxReworks)
		st.Status = RunStatusFailed
		st.ErrorMessage = fmt.Sprintf("node %s %s", notice.NodeAddr, rec.ErrorMessage)
		return effects
	}
	targetCanon := notice.Outcome.FallbackTarget
	if strings.TrimSpace(targetCanon) == "" {
		targetCanon = plannedTarget
	}
	targetCanon = resolveModuleScopedTarget(rec.ModulePath, targetCanon)
	targetRec, targetOK := st.Nodes[targetCanon]
	if !targetOK {
		rec.Status = StatusFailed
		st.Status = RunStatusFailed
		st.ErrorMessage = fmt.Sprintf("fallback target %q not found", targetCanon)
		return effects
	}
	downstream := fallbackDownstreamNodes(st, loaded, notice.NodeAddr, targetCanon)
	probe := append(slices.Clone(downstream), targetCanon)
	if msg := externalMergeRefusal(st, probe, targetRec); msg != "" {
		rec.Status = StatusFailed
		st.Status = RunStatusFailed
		st.ErrorMessage = msg
		return effects
	}
	effects.resetActs, effects.cancelMerges = resetTrapCascadeRecords(st, downstream, "fallback:"+fbName)
	armNodeFallbackAdvance(st, rec, notice, targetRec, targetCanon, fbName, &effects)
	return effects
}

// fallbackDownstreamNodes includes the ordered serialized suffixes and the foreign chain parent.
func fallbackDownstreamNodes(st *persistedRunState, loaded *plan.LoadedArchive, notifyAddr, targetCanon string) []string {
	downstream := collectDownstreamNodes(loaded.Plan, st, targetCanon)
	// A slice of a rolling chain owns no slice-to-slice DAG edge, so the failing slice drags
	// its ordered suffix along, and so does the rewind target (§3.3). When the rewind target
	// lives outside the chain the whole chain restarts from its pinned initial triple,
	// otherwise the failing slice would stay wedged in FALLBACK_TRIGGERED.
	notifyParent, _, notifySuffix := serializedSliceSuffix(st, notifyAddr)
	targetParent, _, targetSuffix := serializedSliceSuffix(st, targetCanon)
	downstream = append(downstream, notifySuffix...)
	downstream = append(downstream, targetSuffix...)
	if notifyParent != nil && targetParent != notifyParent {
		downstream = append(downstream, notifyParent.CanonicalAddress)
	}
	return downstream
}

func armNodeFallbackAdvance(st *persistedRunState, rec *nodeStateRecord, notice *NodeEventNotification, targetRec *nodeStateRecord, targetCanon, fbName string, effects *nodeEventEffects) {
	// Re-pin target BaseSHA from the upstream if needed and advance target node epoch.
	bumpNibTaskGenerationIfOwned(targetRec)
	targetRec.Status = StatusPending
	targetRec.Result = nil
	targetRec.Artifacts = nil
	targetRec.CommitSHA = ""
	targetRec.PendingFallbackReason = notice.Outcome.FallbackReason
	targetRec.PendingFallbackArtifacts = slices.Clone(notice.Outcome.FallbackArtifacts)
	if targetRec.CurrentEpoch == 0 {
		targetRec.CurrentEpoch = 1
	}
	expectedEpoch := targetRec.CurrentEpoch + 1
	rec.FallbackAdvancing = &fallbackAdvanceGuard{
		FallbackName:    fbName,
		TriggerNodeAddr: notice.NodeAddr,
		SourceEpoch:     notice.Epoch,
		TargetNodeAddr:  targetCanon,
		ExpectedEpoch:   expectedEpoch,
		Reason:          notice.Outcome.FallbackReason,
		ResetNodeAddrs:  slices.Clone(effects.resetActs),
		CancelMerges:    persistedFallbackCancels(effects.cancelMerges),
	}
	effects.advance = &nodeAdvanceAction{
		canonAddr: targetCanon,
		req: &AdvanceForReworkReq{
			BaseSHA:           targetRec.BaseSHA,
			BasedSource:       targetRec.BasedSource,
			Reason:            notice.Outcome.FallbackReason,
			ExpectedEpoch:     expectedEpoch,
			FallbackArtifacts: slices.Clone(notice.Outcome.FallbackArtifacts),
		},
	}
	effects.shouldReconcile = !st.ManualPaused
}

// publishNodeEventOutcome streams the projection/topology changes of one node event.
func (a *RunActor) publishNodeEventOutcome(ctx context.Context, st persistedRunState, nodeEventChanged *nodeStateRecord, nodePrevStatus NodeStatus, nodePrevErr string, statusChanged, topologyTouched bool) {
	if nodeEventChanged != nil && topologyTouched {
		a.publishNodeEventTopology(ctx, st.RunID, nodeEventChanged, topologyReasonNodeEvent)
	}
	if statusChanged && (st.Status != RunStatusPaused || !st.ResumeQueued) {
		a.syncOperatorAndEvents(ctx, st)
	}
	if nodeEventChanged != nil {
		a.publishNodeStateEvent(ctx, st.RunID, nodeEventChanged, nodeEventChanged.Status, nodePrevStatus, nodePrevErr, nodeEventChanged.ErrorMessage)
	}
	if !statusChanged && nodeEventChanged != nil {
		// Node-local progress: the dashboard needs the run frame, but no OperatorActor write.
		a.publishRunProjectionEvent(ctx, st)
	}
	if !a.isAsyncMode() && isTerminalRunStatus(st.Status) && a.opts.ReminderScheduler != nil && a.ID() != "" {
		_ = a.opts.ReminderScheduler.UnregisterReconcileReminder(ctx, RunActorType, a.ID(), a.opts.ReconcileReminder)
	}
}

// executeNodeEventActions runs the outside-the-lock cancel/reset/advance RPCs.
func (a *RunActor) executeNodeEventActions(ctx context.Context, st persistedRunState, notice *NodeEventNotification, effects nodeEventEffects) {
	for _, cm := range effects.cancelMerges {
		if a.opts.MergeController == nil {
			continue
		}
		stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		_, _ = a.opts.MergeController.CancelByRun(stepCtx, cm.repoURL, cm.targetBranch, cm.req)
		cancelStep()
	}
	if a.opts.NodeController == nil {
		for _, rs := range effects.resetActs {
			a.clearAfterStepsMirror(ctx, st, rs)
		}
		if effects.advance != nil {
			a.clearFallbackCascadeActions(ctx, notice.NodeAddr, notice.Epoch, effects.advance.canonAddr)
		}
		return
	}
	// Same fencing as the Reconcile replay path: checkpoint each confirmed reset, keep a failed one
	// pending and never advance the caller on a partial cascade.
	resetFailures := 0
	for _, rs := range effects.resetActs {
		stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		resp, rErr := a.opts.NodeController.ResetForRerun(stepCtx, st.RunID, rs, &ResetForRerunReq{
			ClearBaseSHA: true,
			Reason:       effects.resetReason,
		})
		cancelStep()
		if rErr != nil || resp == nil {
			resetFailures++
			continue
		}
		a.updateNodeEpochFromRPC(ctx, rs, resp.Epoch, StatusPending)
		if effects.advance != nil {
			a.confirmFallbackReset(ctx, notice.NodeAddr, notice.Epoch, effects.advance.canonAddr, rs)
		}
		if notice.TrapAnswer != nil {
			a.clearAfterStepsMirror(ctx, st, rs)
		}
	}
	if notice.TrapAnswer != nil && effects.advance != nil {
		a.clearAfterStepsMirror(ctx, st, effects.advance.canonAddr)
	}
	if resetFailures == 0 && effects.advance != nil && (len(effects.cancelMerges) > 0 || len(effects.resetActs) > 0) {
		a.clearFallbackCascadeActions(ctx, notice.NodeAddr, notice.Epoch, effects.advance.canonAddr)
	}
	if resetFailures == 0 && effects.advance != nil {
		a.runFallbackAdvanceRPC(ctx, st.RunID, notice.NodeAddr, notice.Epoch, effects.advance.canonAddr, effects.advance.req)
	}
}

func isDuplicateAckedNodeEvent(rec *nodeStateRecord, notice *NodeEventNotification) bool {
	if rec == nil || notice == nil || rec.LastAckedEventEpoch == 0 ||
		rec.LastAckedEventEpoch != notice.Epoch || rec.LastAckedEventStatus != notice.Status {
		return false
	}
	return duplicateDecisionCardTracked(rec, notice.DecisionCard)
}

// duplicateDecisionCardTracked reports whether an already acknowledged event's decision card
// carries no new decision state. An ANSWERED card on a paused node keeps the same epoch and status
// as the earlier PENDING card, so status equality alone must not swallow it.
func duplicateDecisionCardTracked(rec *nodeStateRecord, card *DecisionCard) bool {
	if card == nil {
		return true
	}
	cardID := strings.TrimSpace(card.CardID)
	switch card.Status {
	case DecisionStatusPending:
		return rec.PendingDecisionID == cardID
	case DecisionStatusAnswered:
		return rec.PendingDecisionID == cardID && rec.DecisionAnswered
	default:
		return false
	}
}

// isSupersededSameEpochProgressEvent reports whether a plain progress notification for the same
// epoch must not drag an already parked or settled node back into RUNNING. A trap pass (an answer
// carrying `TrapAnswer`) is always authoritative, mirroring the `StatusSucceeded`/`StatusFailed`
// idempotency rule of `applyTrapAnswerLocked`.
func isSupersededSameEpochProgressEvent(rec *nodeStateRecord, notice *NodeEventNotification) bool {
	if rec == nil || notice == nil || notice.TrapAnswer != nil || notice.Epoch != rec.CurrentEpoch {
		return false
	}
	if notice.Status != StatusQueuedSlot && notice.Status != StatusRunning {
		return false
	}
	switch rec.Status {
	case StatusSucceeded, StatusFailed, StatusFallbackTriggered,
		StatusWaitingHuman, StatusPaused:
		return true
	}
	// AfterChainResolved is NOT a terminality signal: applyAfterChain latches it as soon as the
	// chain is materialized (an empty chain latches it immediately), so treating it as "finished"
	// would swallow legitimate QUEUED_SLOT/SCHEDULED -> RUNNING progress for every host node.
	//
	// AfterChainArmed is the right discriminator: it is only latched once the host's own work
	// finished with a real chain, and OnNodeEvent keeps such a host RUNNING while the chain runs.
	// Both rework paths clear it together with AfterChainResolved, so a reworked host is
	// dispatchable again.
	return rec.Status == StatusRunning && rec.AfterChainArmed
}

func cloneFallbackAdvanceGuard(guard *fallbackAdvanceGuard) *fallbackAdvanceGuard {
	if guard == nil {
		return nil
	}
	cp := *guard
	return &cp
}

func persistedFallbackCancels(actions []cancelMergeAction) []fallbackCancelMerge {
	if len(actions) == 0 {
		return nil
	}
	out := make([]fallbackCancelMerge, 0, len(actions))
	for _, action := range actions {
		if action.req == nil {
			continue
		}
		out = append(out, fallbackCancelMerge{
			RepoURL:      action.repoURL,
			TargetBranch: action.targetBranch,
			Request:      *action.req,
		})
	}
	return out
}

func (a *RunActor) clearFallbackCascadeActions(
	ctx context.Context,
	triggerAddr string,
	sourceEpoch uint64,
	targetAddr string,
) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return
	}
	triggerRec := st.Nodes[triggerAddr]
	if triggerRec == nil || triggerRec.FallbackAdvancing == nil {
		return
	}
	guard := triggerRec.FallbackAdvancing
	if guard.SourceEpoch != sourceEpoch || guard.TargetNodeAddr != targetAddr {
		return
	}
	guard.ResetNodeAddrs = nil
	guard.CancelMerges = nil
	_ = a.saveStateLocked(ctx, st)
}

// confirmFallbackReset prunes one confirmed suffix reset from the persisted guard. A successful
// ResetForRerun bumps the NodeActor epoch, so re-running it is NOT idempotent: pruning it here is
// what lets the retry path re-drive only the resets that still need it.
func (a *RunActor) confirmFallbackReset(
	ctx context.Context,
	triggerAddr string,
	sourceEpoch uint64,
	targetAddr string,
	nodeAddr string,
) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return
	}
	triggerRec := st.Nodes[triggerAddr]
	if triggerRec == nil || triggerRec.FallbackAdvancing == nil {
		return
	}
	guard := triggerRec.FallbackAdvancing
	if guard.SourceEpoch != sourceEpoch || guard.TargetNodeAddr != targetAddr {
		return
	}
	if !slices.Contains(guard.ResetNodeAddrs, nodeAddr) {
		return
	}
	guard.ResetNodeAddrs = slices.DeleteFunc(guard.ResetNodeAddrs, func(addr string) bool { return addr == nodeAddr })
	_ = a.saveStateLocked(ctx, st)
}

func (a *RunActor) retryFallbackAdvance(ctx context.Context, guard *fallbackAdvanceGuard, notice *NodeEventNotification) {
	if guard == nil || notice == nil || notice.Outcome == nil || strings.TrimSpace(guard.TargetNodeAddr) == "" {
		return
	}
	if a.opts.ClientProvider != nil {
		a.ensureReconcileReminderDue(ctx, protocol.DefaultRelayWakeDelay)
		return
	}

	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		a.mu.Unlock()
		return
	}
	targetRec := st.Nodes[guard.TargetNodeAddr]
	triggerRec := st.Nodes[guard.TriggerNodeAddr]
	if targetRec == nil || triggerRec == nil || triggerRec.FallbackAdvancing == nil {
		a.mu.Unlock()
		return
	}
	current := triggerRec.FallbackAdvancing
	if current.FallbackName != guard.FallbackName ||
		current.SourceEpoch != guard.SourceEpoch ||
		current.TargetNodeAddr != guard.TargetNodeAddr ||
		current.ExpectedEpoch != guard.ExpectedEpoch {
		a.mu.Unlock()
		return
	}
	req := &AdvanceForReworkReq{
		BaseSHA:           targetRec.BaseSHA,
		BasedSource:       targetRec.BasedSource,
		Reason:            notice.Outcome.FallbackReason,
		ExpectedEpoch:     guard.ExpectedEpoch,
		FallbackArtifacts: slices.Clone(notice.Outcome.FallbackArtifacts),
	}
	runID := st.RunID
	a.mu.Unlock()

	if !a.runFallbackAdvanceRPC(ctx, runID, guard.TriggerNodeAddr, guard.SourceEpoch, guard.TargetNodeAddr, req) {
		return
	}

	_, _ = a.Reconcile(ctx, &ReconcileReq{Reason: "duplicate_fallback_advance"})
}

// fallbackAdvanceFenceKey identifies one persisted fallback advance guard.
func fallbackAdvanceFenceKey(triggerAddr string, sourceEpoch uint64, targetAddr string, expectedEpoch uint64) string {
	return fmt.Sprintf("%s|%d|%s|%d", triggerAddr, sourceEpoch, targetAddr, expectedEpoch)
}

// runFallbackAdvanceRPC performs one fenced AdvanceForRework call and completes the persisted
// guard on success. A conflicting in-flight replay of the same guard is skipped.
func (a *RunActor) runFallbackAdvanceRPC(
	ctx context.Context,
	runID, triggerAddr string,
	sourceEpoch uint64,
	targetAddr string,
	req *AdvanceForReworkReq,
) bool {
	if req == nil || a.opts.NodeController == nil {
		return false
	}
	key := fallbackAdvanceFenceKey(triggerAddr, sourceEpoch, targetAddr, req.ExpectedEpoch)
	if _, loaded := a.fallbackAdvanceInFlight.LoadOrStore(key, struct{}{}); loaded {
		return false
	}
	defer a.fallbackAdvanceInFlight.Delete(key)
	stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	resp, advanceErr := a.opts.NodeController.AdvanceForRework(stepCtx, runID, targetAddr, req)
	cancelStep()
	if advanceErr != nil || resp == nil {
		return false
	}
	a.completeFallbackAdvance(ctx, triggerAddr, sourceEpoch, targetAddr, req.ExpectedEpoch, resp.Epoch)
	return true
}

// collectReplayableFallbackAdvances drops guards whose AdvanceForRework RPC is already in flight.
func (a *RunActor) collectReplayableFallbackAdvances(st *persistedRunState) []fallbackAdvanceAction {
	actions := collectFallbackAdvanceActions(st)
	if len(actions) == 0 {
		return nil
	}
	return slices.DeleteFunc(actions, func(adv fallbackAdvanceAction) bool {
		key := fallbackAdvanceFenceKey(adv.triggerNodeAddr, adv.sourceEpoch, adv.targetNodeAddr, adv.expectedEpoch)
		_, inFlight := a.fallbackAdvanceInFlight.Load(key)
		return inFlight
	})
}

func (a *RunActor) completeFallbackAdvance(
	ctx context.Context,
	triggerAddr string,
	sourceEpoch uint64,
	targetAddr string,
	expectedEpoch uint64,
	reportedEpoch uint64,
) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return
	}
	targetRec := st.Nodes[targetAddr]
	triggerRec := st.Nodes[triggerAddr]
	if targetRec == nil || triggerRec == nil {
		return
	}
	if reportedEpoch > targetRec.CurrentEpoch {
		prevEpoch := targetRec.CurrentEpoch
		targetRec.CurrentEpoch = reportedEpoch
		carryWritablePathGrantsAcrossEpoch(targetRec, prevEpoch, targetRec.CurrentEpoch)
		a.invalidateAdvancedNodeEffectsLocked(targetRec)
	}
	targetRec.Status = StatusPending
	if guard := triggerRec.FallbackAdvancing; guard != nil &&
		guard.TriggerNodeAddr == triggerAddr &&
		guard.SourceEpoch == sourceEpoch &&
		guard.TargetNodeAddr == targetAddr &&
		reportedEpoch >= expectedEpoch {
		triggerRec.FallbackAdvancing = nil
	}
	_ = a.saveStateLocked(ctx, st)
}

func collectFallbackAdvanceActions(st *persistedRunState) []fallbackAdvanceAction {
	if st == nil {
		return nil
	}
	var actions []fallbackAdvanceAction
	for _, rec := range st.Nodes {
		if rec == nil || rec.FallbackAdvancing == nil {
			continue
		}
		guard := rec.FallbackAdvancing
		if st.Nodes[guard.TargetNodeAddr] == nil {
			continue
		}
		actions = append(actions, fallbackAdvanceAction{
			runID:           st.RunID,
			triggerNodeAddr: guard.TriggerNodeAddr,
			targetNodeAddr:  guard.TargetNodeAddr,
			sourceEpoch:     guard.SourceEpoch,
			expectedEpoch:   guard.ExpectedEpoch,
			reason:          guard.Reason,
			resetNodeAddrs:  slices.Clone(guard.ResetNodeAddrs),
			cancelMerges:    slices.Clone(guard.CancelMerges),
		})
	}
	return actions
}

func isFallbackAdvanceTarget(st *persistedRunState, targetNodeAddr string) bool {
	if st == nil {
		return false
	}
	for _, rec := range st.Nodes {
		if rec != nil && rec.FallbackAdvancing != nil && rec.FallbackAdvancing.TargetNodeAddr == targetNodeAddr {
			return true
		}
	}
	return false
}

// OnMergeCandidateResult handles MergeActor candidate outcomes, single-source MergeReworkSource,
// and max_reworks exhaustion.
func (a *RunActor) OnMergeCandidateResult(ctx context.Context, notice *mergeapi.MergeCandidateNotification) (*OnMergeCandidateResultResp, error) {
	if notice == nil {
		return &OnMergeCandidateResultResp{Accepted: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: "notification is nil"}, nil
	}
	a.settleExpiredCommittingDivergeAdmissions(ctx)

	a.mu.Lock()
	st, loaded, _, badResp, err := a.intakeMergeNoticeLocked(ctx, notice)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if badResp != nil {
		a.mu.Unlock()
		return badResp, nil
	}
	if active, fenceErr := a.divergeAdmissionFenceActiveLocked(ctx); fenceErr != nil {
		a.mu.Unlock()
		return nil, fenceErr
	} else if active {
		status := st.Status
		a.mu.Unlock()
		return &OnMergeCandidateResultResp{
			Accepted:     false,
			RunStatus:    status,
			ErrorCode:    ErrCodeConflict,
			ErrorMessage: divergeAdmissionFenceMessage,
		}, nil
	}
	a.mu.Unlock()

	// MergeActor stamps Result.LatestTargetSHA; RunActor must never call back into MergeActor here
	// (deadlock, issue #16). Only non-blank values are selected, but the selected bytes are kept
	// verbatim so a padded authoritative SHA still round-trips unchanged.
	a.mu.Lock()
	var mRec *nodeStateRecord
	st, loaded, mRec, badResp, err = a.reloadMergeNoticeLocked(ctx, notice, loaded)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if badResp != nil {
		a.mu.Unlock()
		return badResp, nil
	}

	prevStatus := st.Status
	mergePrevStatus := mRec.Status
	mergePrevErr := mRec.ErrorMessage
	mergePrevProjection := nodeProjectionFingerprint(&st, mRec)
	view := newMergeNoticeView(mRec, notice)
	advanceAction, shouldReconcile, duplicate, err := applyMergeNoticeLocked(&st, loaded, mRec, notice, view)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	finalizeMergedTracksLocked(&st)

	statusChanged := st.Status != prevStatus
	mergeRecCopy := snapshotNodeState(mRec)
	mergeChanged := mRec.Status != mergePrevStatus || strings.TrimSpace(mRec.ErrorMessage) != strings.TrimSpace(mergePrevErr) ||
		nodeProjectionFingerprint(&st, mRec) != mergePrevProjection
	if err := a.saveStateLockedPtr(ctx, &st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()

	a.publishMergeNoticeResult(ctx, st, mergeRecCopy, mergePrevStatus, mergePrevErr, statusChanged, mergeChanged, advanceAction)

	if a.isAsyncMode() {
		// A merge delivery turn must never nest Node/Merge/Reconcile calls (issue #16); the woken
		// Reconcile turn replays the persisted merge tracks, rework advances and terminal reminder
		// teardown instead.
		if st.Status != RunStatusDeleted {
			// A terminal merge delivery still wakes the turn that owns the reminder teardown.
			a.wakeReconcileAsync(ctx, "merge_candidate_result")
		}
		return &OnMergeCandidateResultResp{Accepted: true, Duplicate: duplicate, RunStatus: st.Status}, nil
	}

	st = a.runMergeAdvanceAction(ctx, st, advanceAction)

	if shouldReconcile {
		// Reconcile enqueues merge candidates and may read merge state, so it must run on its own
		// actor invocation. Running it here would nest MergeActor calls inside a merge delivery
		// turn and reintroduce the issue #16 deadlock (FR-001) in every configuration, including
		// direct/embedded mode.
		a.scheduleReconcileReminder(ctx)
	}
	return &OnMergeCandidateResultResp{Accepted: true, Duplicate: duplicate, RunStatus: st.Status}, nil
}

// intakeMergeNoticeLocked loads state and the plan archive for a fresh merge delivery.
func (a *RunActor) intakeMergeNoticeLocked(ctx context.Context, notice *mergeapi.MergeCandidateNotification) (persistedRunState, *plan.LoadedArchive, *nodeStateRecord, *OnMergeCandidateResultResp, error) {
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return persistedRunState{}, nil, nil, nil, err
	}
	if !exists {
		return persistedRunState{}, nil, nil, &OnMergeCandidateResultResp{Accepted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if st.Status == RunStatusDeleted {
		return st, nil, nil, &OnMergeCandidateResultResp{Accepted: false, IgnoredStale: true, RunStatus: st.Status}, nil
	}
	loaded, err := a.ensureArchiveLoadedNoLockHint(&st)
	if err != nil {
		a.mu.Unlock()
		loaded, err = a.ensureArchiveLoaded(ctx, st)
		a.mu.Lock()
		if err != nil {
			return persistedRunState{}, nil, nil, nil, err
		}
		st, exists, err = a.loadStateLocked(ctx)
		if err != nil || !exists {
			return persistedRunState{}, nil, nil, &OnMergeCandidateResultResp{Accepted: false, ErrorCode: ErrCodeNotFound}, nil //nolint:nilerr // a missing run after archive reload is surfaced as NotFound
		}
	}
	mRec, _, badResp := validateMergeNoticeLocked(st, notice)
	return st, loaded, mRec, badResp, nil
}

// reloadMergeNoticeLocked revalidates the state after the notification SHAs were normalized.
func (a *RunActor) reloadMergeNoticeLocked(ctx context.Context, notice *mergeapi.MergeCandidateNotification, loaded *plan.LoadedArchive) (persistedRunState, *plan.LoadedArchive, *nodeStateRecord, *OnMergeCandidateResultResp, error) {
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return persistedRunState{}, nil, nil, nil, err
	}
	if !exists {
		return persistedRunState{}, nil, nil, &OnMergeCandidateResultResp{Accepted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if loaded == nil {
		loaded, err = a.ensureArchiveLoadedNoLockHint(&st)
		if err != nil {
			return persistedRunState{}, nil, nil, nil, err
		}
	}
	mRec, _, badResp := validateMergeNoticeLocked(st, notice)
	return st, loaded, mRec, badResp, nil
}

// validateMergeNoticeLocked fences a merge delivery on run state and both epochs.
func validateMergeNoticeLocked(st persistedRunState, notice *mergeapi.MergeCandidateNotification) (*nodeStateRecord, *nodeStateRecord, *OnMergeCandidateResultResp) {
	if st.Status == RunStatusDeleted {
		return nil, nil, &OnMergeCandidateResultResp{Accepted: false, IgnoredStale: true, RunStatus: st.Status}
	}
	mRec := st.Nodes[notice.MergeNodeAddr]
	if mRec == nil {
		return nil, nil, &OnMergeCandidateResultResp{Accepted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: "merge node not found"}
	}
	if notice.MergeEpoch > 0 && mRec.MergeEpoch > notice.MergeEpoch {
		return nil, nil, &OnMergeCandidateResultResp{Accepted: false, IgnoredStale: true, RunStatus: st.Status}
	}
	srcRec := st.Nodes[notice.SourceNodeAddr]
	if notice.SourceEpoch > 0 && srcRec != nil && mergeCandidateEpoch(srcRec) > notice.SourceEpoch {
		accepted := notice.Result.Status == runner.MergeStatusReworkSource
		return nil, nil, &OnMergeCandidateResultResp{Accepted: accepted, IgnoredStale: true, RunStatus: st.Status}
	}
	if mRec.Status == StatusFailed {
		return nil, nil, &OnMergeCandidateResultResp{Accepted: true, Duplicate: true, RunStatus: st.Status}
	}
	return mRec, srcRec, nil
}

// mergeNoticeView is the normalized per-notification data shared by the reducers.
type mergeNoticeView struct {
	track         MergeCandidateTrack
	sameEpoch     bool
	rawBranch     string
	rawLatest     string
	trimmedBranch string
}

func newMergeNoticeView(mRec *nodeStateRecord, notice *mergeapi.MergeCandidateNotification) mergeNoticeView {
	track := lookupMergeTrack(mRec, notice.SourceNodeAddr, notice.SourceEpoch)
	view := mergeNoticeView{
		track:     track,
		sameEpoch: track.SourceEpoch == 0 || notice.SourceEpoch >= track.SourceEpoch,
		rawBranch: notice.Result.TargetBranch,
		rawLatest: notice.Result.LatestTargetSHA,
	}
	if view.rawBranch == "" {
		view.rawBranch = notice.TargetBranch
	}
	view.trimmedBranch = strings.TrimSpace(notice.Result.TargetBranch)
	if view.trimmedBranch == "" {
		view.trimmedBranch = strings.TrimSpace(notice.TargetBranch)
	}
	return view
}

// applyMergeNoticeLocked dispatches one candidate notification to its state reducer.
func applyMergeNoticeLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	mRec *nodeStateRecord,
	notice *mergeapi.MergeCandidateNotification,
	view mergeNoticeView,
) (*mergeReworkAdvanceAction, bool, bool, error) {
	switch mergeEventForRuntimeStatus(string(notice.Result.Status)) {
	case protocol.MergeEvTicketCompleted:
		duplicate, shouldReconcile := applyMergeCompletedNotice(st, mRec, notice, view)
		return nil, shouldReconcile, duplicate, nil
	case protocol.MergeEvTicketReworkRequired:
		return applyMergeReworkNotice(st, loaded, mRec, notice, view)
	default:
		return nil, false, applyMergeFailedNotice(st, mRec, notice, view), nil
	}
}

func applyMergeCompletedNotice(st *persistedRunState, mRec *nodeStateRecord, notice *mergeapi.MergeCandidateNotification, view mergeNoticeView) (bool, bool) {
	if !view.sameEpoch {
		return false, false
	}
	duplicate := protocol.LookupMergeTransition(view.track.State, protocol.MergeEvTicketCompleted, true).Verdict == protocol.AckDuplicateNoOp
	if view.rawBranch != "" {
		mRec.TargetBranch = view.rawBranch
		shared := gitx.WorkBranchName(runBranchNamespaces, st.RunID, mRec.CanonicalAddress)
		if mergeBranchNeedsPromotionToShared(view.rawBranch, shared, st.RunID, mRec.CanonicalAddress) {
			mRec.CandidateBranch = view.rawBranch
			mRec.WorkBranch = shared
		} else {
			mRec.CandidateBranch = ""
			mRec.WorkBranch = view.rawBranch
			mRec.WorkPromotionPending = false
		}
	}
	// Both notification SHAs were blank: pass no tip so applyMergeCompletedLocked keeps
	// the tip already persisted on the merge record instead of writing blank bytes.
	applyMergeCompletedLocked(
		st,
		mRec,
		notice.SourceNodeAddr,
		notice.SourceEpoch,
		notice.RequestID,
		firstNonBlankVerbatim(notice.Result.LatestTargetSHA, notice.Result.MergedCommitSHA),
		firstNonBlankVerbatim(notice.Result.MergedCommitSHA),
		view.sameEpoch,
	)
	return duplicate, true
}

// isScopedWorkDescendant reports whether rawBranch is an attempt-scoped child of the shared
// managed work ref, e.g. sofa/work/<run>/<node>/g2-a1.
func isScopedWorkDescendant(rawBranch, shared string) bool {
	raw := canonicalBranchName(rawBranch)
	shared = canonicalBranchName(shared)
	return shared != "" && strings.HasPrefix(raw, shared+"/")
}

// mergeBranchNeedsPromotionToShared reports whether a merge task's attempt-scoped target
// branch must be promoted to the shared sofa/work/<run>/<merge> ref. Attempt-scoped merge
// targets live in the candidate namespace to avoid colliding with the shared ref.
func mergeBranchNeedsPromotionToShared(rawBranch, shared, runID, nodeAddr string) bool {
	raw := canonicalBranchName(rawBranch)
	if isScopedWorkDescendant(raw, shared) {
		return true
	}
	candidateRoot := strings.TrimSuffix(
		canonicalBranchName(gitx.CandidateBranchName(runBranchNamespaces, runID, nodeAddr, 0)),
		"/e0",
	)
	if !strings.HasPrefix(raw, candidateRoot+"/") {
		return false
	}
	segment, _, _ := strings.Cut(strings.TrimPrefix(raw, candidateRoot+"/"), "/")
	return isAttemptScopeBranchSegment(segment)
}

func isAttemptScopeBranchSegment(segment string) bool {
	if !strings.HasPrefix(segment, "g") {
		return false
	}
	generation, attempt, ok := strings.Cut(strings.TrimPrefix(segment, "g"), "-a")
	if !ok || generation == "" || attempt == "" {
		return false
	}
	return allASCIIDigits(generation) && allASCIIDigits(attempt)
}

func allASCIIDigits(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] < '0' || value[index] > '9' {
			return false
		}
	}
	return true
}

func applyMergeReworkNotice(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	mRec *nodeStateRecord,
	notice *mergeapi.MergeCandidateNotification,
	view mergeNoticeView,
) (*mergeReworkAdvanceAction, bool, bool, error) {
	newBaseSHA := strings.TrimSpace(view.rawLatest)
	if newBaseSHA == "" {
		newBaseSHA = strings.TrimSpace(mRec.LatestTargetSHA)
	}
	if newBaseSHA == "" {
		newBaseSHA = strings.TrimSpace(mRec.BaseSHA)
	}
	targetSource := view.trimmedBranch
	if targetSource == "" {
		targetSource = strings.TrimSpace(mRec.TargetBranch)
	}
	report := nonEmptyString(notice.Result.FailureReport, notice.ErrorMessage)
	candidate := mergeNoticeCandidateSHA(st, view.track, notice.SourceNodeAddr, notice.SourceEpoch)
	failure := mergeGateFailureFor(candidate, view.rawLatest, report, notice.Result)
	decision := decideMergeRework(mRec, notice.SourceNodeAddr, view.track, view.sameEpoch,
		effectiveMergeMaxReworks(loaded.Plan, notice.MergeNodeAddr, mRec), failure)
	duplicate := decision.transition.Verdict == protocol.AckDuplicateNoOp
	if decision.terminalError == "" && targetSource == "" && newBaseSHA != "" {
		derived, err := mergeapi.EffectiveTargetBranch(runBranchNamespaces, st.RunID, notice.MergeNodeAddr)
		if err != nil {
			return nil, false, false, err
		}
		targetSource = derived
	}
	if targetSource != "" {
		mRec.TargetBranch = targetSource
		mRec.WorkBranch = targetSource
	}
	reason := nonEmptyString(report, "merge source requires rework")
	advanceAction, terminal := applyMergeReworkLocked(
		st,
		loaded,
		mRec,
		notice.SourceNodeAddr,
		notice.SourceEpoch,
		notice.RequestID,
		newBaseSHA,
		targetSource,
		reason,
		decision,
		view.sameEpoch,
	)
	if terminal {
		if view.rawBranch != "" {
			mRec.TargetBranch = view.rawBranch
			mRec.WorkBranch = view.rawBranch
		}
		if tip := firstNonBlankVerbatim(view.rawLatest); tip != "" {
			mRec.LatestTargetSHA = tip
		}
	} else if trimmed := strings.TrimSpace(view.rawLatest); trimmed != "" {
		mRec.LatestTargetSHA = trimmed
	}
	if !duplicate {
		mRec.WorkPromotionPending = false
		mRec.CandidateBranch = ""
	}
	return advanceAction, !terminal && !st.ManualPaused, duplicate, nil
}

func applyMergeFailedNotice(st *persistedRunState, mRec *nodeStateRecord, notice *mergeapi.MergeCandidateNotification, view mergeNoticeView) bool {
	duplicate := protocol.LookupMergeTransition(view.track.State, protocol.MergeEvTicketFailed, view.sameEpoch).Verdict == protocol.AckDuplicateNoOp
	if !duplicate {
		mRec.WorkPromotionPending = false
		mRec.CandidateBranch = ""
	}
	if view.rawBranch != "" {
		mRec.TargetBranch = view.rawBranch
		mRec.WorkBranch = view.rawBranch
	}
	if tip := firstNonBlankVerbatim(view.rawLatest); tip != "" {
		mRec.LatestTargetSHA = tip
	}
	errMsg := nonEmptyString(notice.ErrorMessage, notice.Result.FailureReport, "merge candidate failed")
	_ = applyMergeFailedLocked(st, mRec, notice.SourceNodeAddr, notice.SourceEpoch, notice.RequestID, errMsg, view.sameEpoch)
	return duplicate
}

// publishMergeNoticeResult streams the projection/topology changes of one merge delivery.
func (a *RunActor) publishMergeNoticeResult(
	ctx context.Context,
	st persistedRunState,
	mergeRecCopy *nodeStateRecord,
	mergePrevStatus NodeStatus,
	mergePrevErr string,
	statusChanged, mergeChanged bool,
	advanceAction *mergeReworkAdvanceAction,
) {
	if statusChanged {
		a.syncOperatorAndEvents(ctx, st)
	}
	if mergeChanged {
		a.publishNodeStateEvent(ctx, st.RunID, mergeRecCopy, mergeRecCopy.Status, mergePrevStatus, mergePrevErr, mergeRecCopy.ErrorMessage)
		a.publishNodeTopologyFor(ctx, st.RunID, topologyReasonMergeCandidateResult, mergeRecCopy)
	}
	if !statusChanged && (mergeChanged || advanceAction != nil) {
		a.publishRunProjectionEvent(ctx, st)
	}
	if !a.isAsyncMode() && isTerminalRunStatus(st.Status) && a.opts.ReminderScheduler != nil && a.ID() != "" {
		_ = a.opts.ReminderScheduler.UnregisterReconcileReminder(ctx, RunActorType, a.ID(), a.opts.ReconcileReminder)
	}
}

// runMergeAdvanceAction executes one rework advance outside the actor lock.
func (a *RunActor) runMergeAdvanceAction(ctx context.Context, st persistedRunState, advanceAction *mergeReworkAdvanceAction) persistedRunState {
	if advanceAction == nil {
		return st
	}
	if a.opts.NodeController == nil {
		if a.applyNibReworkAdvanceAndInvalidate(ctx, *advanceAction) {
			a.mu.Lock()
			if cur, ok, loadErr := a.loadStateLocked(ctx); loadErr == nil && ok {
				st = cur
			}
			a.mu.Unlock()
		}
		return st
	}
	if isSerializedMergeSource(&st, advanceAction.sourceCanon) {
		// The coordinator owns no NodeActor, so the rework advance targets its publishing slice
		// (handled inside advanceSerializedMergeRework) instead of the coordinator address.
		a.advanceSerializedMergeRework(ctx, st.RunID, advanceAction.mergeCanonAddr, advanceAction.sourceCanon, advanceAction.targetEpoch)
		a.mu.Lock()
		if cur, ok, loadErr := a.loadStateLocked(ctx); loadErr == nil && ok {
			st = cur
		}
		a.mu.Unlock()
		return st
	}
	stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	resp, aErr := a.opts.NodeController.AdvanceForRework(stepCtx, st.RunID, advanceAction.sourceCanon, &AdvanceForReworkReq{
		BaseSHA:       advanceAction.baseSHA,
		BasedSource:   advanceAction.basedSource,
		Reason:        advanceAction.reason,
		ExpectedEpoch: advanceAction.targetEpoch,
	})
	cancelStep()
	if aErr != nil || resp == nil {
		return st
	}
	a.mu.Lock()
	cur, ok, loadErr := a.loadStateLocked(ctx)
	if loadErr == nil && ok && applyMergeSourceEpochAdvancedLocked(&cur, advanceAction.mergeCanonAddr, advanceAction.sourceCanon, advanceAction.targetEpoch, resp.Epoch) {
		a.invalidateAdvancedNodeEffectsLocked(cur.Nodes[advanceAction.sourceCanon])
		_ = a.saveStateLocked(ctx, cur)
		st = cur
	}
	a.mu.Unlock()
	return st
}

// scheduleReconcileReminder defers the post-notification reconcile to a later actor invocation
// (Dapr reminder in distributed mode, driven explicitly by the embedder in direct mode).
func (a *RunActor) scheduleReconcileReminder(ctx context.Context) {
	a.ensureReconcileReminderDue(ctx, protocol.DefaultRelayWakeDelay)
}

// PauseRun transitions the Run into PAUSING (running sessions are asked to hand in their work) or
// straight into PAUSED when nothing is in flight. Immediate skips the cooperative hand-in and
// force-terminates every in-flight worker, reproducing the former `immediate` pause.
func (a *RunActor) PauseRun(ctx context.Context, req *PauseRunReq) (*PauseRunResp, error) {
	if req == nil {
		req = &PauseRunReq{}
	}
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	if resp := validatePauseRequest(req); resp != nil {
		return resp, nil
	}
	source := normalizePauseSource(req.PauseSource)
	force := req.Immediate || source == PauseSourceEstop

	a.mu.Lock()
	st, badResp, err := a.loadPauseStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if badResp != nil {
		a.mu.Unlock()
		return badResp, nil
	}
	if req.ExpectedRevision != 0 && req.ExpectedRevision != st.Revision {
		expected, actual := req.ExpectedRevision, st.Revision
		a.mu.Unlock()
		return &PauseRunResp{
			RunID:        st.RunID,
			Status:       st.Status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeStaleGeneration,
			ErrorMessage: fmt.Sprintf("stale run revision: expected %d, actual %d", expected, actual),
			ErrorMeta: &ErrorMeta{
				RunID:            st.RunID,
				ExpectedRevision: &expected,
				ActualRevision:   &actual,
				ActualStatus:     string(st.Status),
			},
		}, nil
	}
	if source != PauseSourceGlobal && source != PauseSourceEstop {
		if meta, fenceErr := a.divergeAdmissionFenceMetaLocked(ctx, st); fenceErr != nil {
			a.mu.Unlock()
			return nil, fenceErr
		} else if meta != nil {
			a.mu.Unlock()
			return &PauseRunResp{
				Paused:       false,
				RunID:        st.RunID,
				Status:       st.Status,
				Revision:     st.Revision,
				ErrorCode:    ErrCodeConflict,
				StableCode:   ErrCodeInvalidState,
				ErrorMessage: divergeAdmissionFenceMessage,
				ErrorMeta:    meta,
			}, nil
		}
	}
	skipResp, freshGen, prepErr := a.prepareGlobalPauseLocked(ctx, &st, source, req.Generation)
	if prepErr != nil {
		a.mu.Unlock()
		return nil, prepErr
	}
	if skipResp != nil {
		a.mu.Unlock()
		return skipResp, nil
	}
	toPause, toCancel := a.applyPauseIntentLocked(&st, req, force, source, freshGen)
	estopGen := uint64(0)
	if source == PauseSourceEstop {
		estopGen = st.AppliedSystemGeneration
		if estopGen == 0 {
			estopGen = 1
		}
	}
	if err := a.saveStateLockedPtr(ctx, &st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()

	pauseErr := a.pauseWorkers(ctx, st.RunID, toPause, force, estopGen, req.Reason)
	if force {
		a.forcePauseMerges(ctx, toCancel)
	}
	if pauseErr != nil && force {
		if cur, ok, _ := a.loadStateLocked(ctx); ok {
			st = cur
		}
		a.syncOperatorAndEvents(ctx, st)
		return nil, pauseErr
	}

	st, err = a.convergePauseSettle(ctx, st)
	if err != nil {
		return nil, err
	}
	return &PauseRunResp{
		Paused:      st.Status == RunStatusPaused || st.Status == RunStatusPausing,
		RunID:       st.RunID,
		Status:      st.Status,
		PauseSource: effectivePauseSource(st),
		Revision:    st.Revision,
	}, nil
}

// convergePauseSettle re-reads the authoritative state after pausing workers: NodeActor.PauseNode
// settles QUEUED_SLOT/PENDING nodes without emitting an event, so a pause whose only in-flight work
// was queued must converge here instead of waiting for the next reconcile tick.
func (a *RunActor) convergePauseSettle(ctx context.Context, st persistedRunState) (persistedRunState, error) {
	var needWake bool
	a.mu.Lock()
	cur, ok, _ := a.loadStateLocked(ctx)
	var settleErr error
	if ok {
		settled := cur.Status == RunStatusPausing && pauseSettled(&cur)
		needWake = a.settlePausedRunLocked(&cur)
		if settled {
			settleErr = a.saveStateLockedPtr(ctx, &cur)
		}
		st = cur
	}
	a.mu.Unlock()
	if settleErr != nil {
		return st, settleErr
	}
	if needWake {
		// The settle this call performed must be consumed by the reconciler: it never runs on the
		// caller's stack, so the PAUSING -> PAUSED -> RUNNING sequence stays inside reconcile turns.
		if a.isAsyncMode() {
			a.wakeReconcileAsync(ctx, "pause_settle")
		} else {
			_, _ = a.Reconcile(ctx, &ReconcileReq{Reason: "pause_settle"})
		}
	} else {
		a.syncOperatorAndEvents(ctx, st)
		// Delivering the projection can clear the pending marker in a follow-up write, so reload
		// the authoritative revision before reporting it back to the caller.
		a.mu.Lock()
		if latest, latestOK, latestErr := a.loadStateLocked(ctx); latestErr == nil && latestOK {
			st = latest
		}
		a.mu.Unlock()
	}
	return st, nil
}

// prepareGlobalPauseLocked fences a global pause intent by generation and skips Runs a global
// pause must not touch. Caller holds a.mu; a non-nil response is the skipped result.
func (a *RunActor) prepareGlobalPauseLocked(
	ctx context.Context,
	st *persistedRunState,
	source string,
	gen uint64,
) (*PauseRunResp, bool, error) {
	if source != PauseSourceGlobal && source != PauseSourceEstop {
		return nil, true, nil
	}
	advanced := false
	if gen > 0 {
		if gen < st.AppliedSystemGeneration {
			return skippedPauseResp(*st), false, nil
		}
		if gen > st.AppliedSystemGeneration {
			st.AppliedSystemGeneration = gen
			advanced = true
		}
	}
	if canGlobalPause(*st) {
		return nil, gen == 0 || advanced, nil
	}
	if advanced {
		if err := a.saveStateLocked(ctx, *st); err != nil {
			return nil, false, err
		}
	}
	return skippedPauseResp(*st), false, nil
}

func skippedPauseResp(st persistedRunState) *PauseRunResp {
	return &PauseRunResp{
		RunID:       st.RunID,
		Status:      st.Status,
		PauseSource: effectivePauseSource(st),
		Skipped:     true,
		Revision:    st.Revision,
	}
}

// systemPauseGate reads the durable global pause lock when the configured OperatorIndex exposes it.
func (a *RunActor) systemPauseGate(ctx context.Context) (*SystemPauseResp, error) {
	if a.opts.OperatorIndex == nil {
		return nil, nil
	}
	gate, ok := a.opts.OperatorIndex.(SystemPauseGate)
	if !ok {
		return nil, nil
	}
	return gate.GetSystemPauseStatus(ctx)
}

// normalizePauseSource maps an empty or unknown source to a manual pause.
func normalizePauseSource(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case PauseSourceGlobal:
		return PauseSourceGlobal
	case PauseSourceEstop:
		return PauseSourceEstop
	default:
		return PauseSourceManual
	}
}

// effectivePauseSource returns the persisted provenance, deriving manual for legacy paused runs
// that predate the PauseSource field.
func effectivePauseSource(st persistedRunState) string {
	if st.PauseSource != "" {
		return st.PauseSource
	}
	if st.ManualPaused {
		return PauseSourceManual
	}
	return ""
}

// canGlobalPause reports whether a global pause may touch the Run. A Run the operator paused
// manually stays manual, and terminal Runs are never revived or touched.
func canGlobalPause(st persistedRunState) bool {
	if isTerminalRunStatus(st.Status) || st.Status == RunStatusDeleting {
		return false
	}
	if st.ManualPaused && st.PauseSource != PauseSourceGlobal && st.PauseSource != PauseSourceEstop {
		return false
	}
	if st.PauseSource == PauseSourceManual {
		return false
	}
	return true
}

func validatePauseRequest(req *PauseRunReq) *PauseRunResp {
	if req.Immediate && req.GraceSeconds != nil {
		return &PauseRunResp{
			ErrorCode:    ErrCodeInvalidInput,
			StableCode:   ErrCodeInvalidInput,
			ErrorMessage: "immediate and grace_seconds are mutually exclusive",
		}
	}
	if req.GraceSeconds != nil && *req.GraceSeconds <= 0 {
		return &PauseRunResp{
			ErrorCode:    ErrCodeInvalidInput,
			StableCode:   ErrCodeInvalidInput,
			ErrorMessage: fmt.Sprintf("invalid grace_seconds %d (must be > 0)", *req.GraceSeconds),
		}
	}
	return nil
}

// loadPauseStateLocked loads the Run and rejects states that can never be paused. Caller holds a.mu.
func (a *RunActor) loadPauseStateLocked(ctx context.Context) (persistedRunState, *PauseRunResp, error) {
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return persistedRunState{}, nil, err
	}
	if !exists {
		return persistedRunState{}, &PauseRunResp{ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if st.Status == RunStatusDeleting {
		return st, &PauseRunResp{
			RunID:        st.RunID,
			Status:       st.Status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: "cannot pause a run that is being deleted",
			ErrorMeta:    &ErrorMeta{RunID: st.RunID, ActualStatus: string(st.Status)},
		}, nil
	}
	if isTerminalRunStatus(st.Status) {
		return st, &PauseRunResp{
			RunID:        st.RunID,
			Status:       st.Status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: fmt.Sprintf("cannot pause run in terminal state %s", st.Status),
			ErrorMeta:    &ErrorMeta{RunID: st.RunID, ActualStatus: string(st.Status)},
		}, nil
	}
	return st, nil, nil
}

// applyPauseIntentLocked records the pause intent and returns the worker/merge RPC targets.
func (a *RunActor) applyPauseIntentLocked(st *persistedRunState, req *PauseRunReq, force bool, source string, freshGen bool) ([]string, []cancelMergeAction) {
	prev := st.Status
	st.ManualPaused = true
	st.PauseSource = source
	// An operator pause cancels a resume that was still queued: the last intent wins, so a stop
	// that races a resume must leave the run parked instead of resurrecting it.
	st.ResumeQueued = false
	st.ResumeQueuedSource = ""
	st.ResumeQueuedGeneration = 0
	if prev == RunStatusPaused {
		// A newer operator pause supersedes an outstanding grant-owned refresh resume parked on
		// this run; replaying the original grant must not resurrect it.
		st.PendingWritablePathsRefreshResume = false
	}
	// The grace deadline belongs to ONE pause session (design D14): a fresh session clears any stale
	// deadline, a re-entrant pause keeps it unless the caller supplies a new value, and the forced
	// path never leaves a deadline behind.
	applyPauseGraceDeadline(a, st, req, force, prev, freshGen)
	estop := source == PauseSourceEstop
	if force && !estop {
		st.ForcePause = true
	}
	if prev != RunStatusPausing && prev != RunStatusPaused {
		st.PausedAt = a.opts.Clock()
	}

	// An emergency stop is noncooperative: it never waits for a graceful hand-in and never
	// cancels attempts (which would make them terminal and unrecoverable). It fences the active
	// attempt through PauseTask with EstopGeneration, letting the normal PendingRelease path
	// retire the registry lease and a later SystemResume recover from the last checkpoint.
	var toPause []string
	var toCancel []cancelMergeAction
	for canon, rec := range st.Nodes {
		// A host whose own work already finished is only projected as RUNNING because its `after`
		// chain is outstanding; it holds no worker execution, so pausing it is meaningless.
		if nibWorkerNeedsStop(rec) {
			toPause = append(toPause, canon)
		}
		if force && rec.Kind == "merge" && rec.RepoURL != "" && rec.TargetBranch != "" {
			toCancel = append(toCancel, cancelMergeAction{
				repoURL:      rec.RepoURL,
				targetBranch: rec.TargetBranch,
				req: &mergeapi.CancelByRunReq{
					RunID:         st.RunID,
					MergeNodeAddr: canon,
					Reason:        "pause:force",
				},
			})
		}
	}
	sort.Strings(toPause)

	needsPausing := hasInFlightExecution(st)
	if force {
		// A forced pause only waits for workers that still need cancellation. Merge tickets and
		// Git suspensions are canceled/fenced in this same turn, so they must not park the run
		// in PAUSING with zero running workers.
		needsPausing = len(toPause) > 0
	}
	if force || !needsPausing {
		// A forced pause and a pause that parks immediately fence every outstanding Git
		// suspension: the callback becomes stale and the planner re-queues the operation with a
		// fresh token after an explicit resume. A cooperative pause that still waits for running
		// workers leaves in-flight Git work alone until it settles.
		clearPendingGitOps(st)
	}
	if needsPausing {
		st.Status = RunStatusPausing
		return toPause, toCancel
	}
	st.Status = RunStatusPaused
	if force && !estop {
		st.ForcePause = false
	}
	if prev != RunStatusPaused {
		markPausedProjectionPending(st)
	}
	return toPause, toCancel
}

func applyPauseGraceDeadline(a *RunActor, st *persistedRunState, req *PauseRunReq, force bool, prev RunStatus, freshGen bool) {
	switch {
	case force:
		st.PauseGraceDeadline = time.Time{}
	case req.GraceSeconds != nil:
		// A same-generation replay (restart recovery) preserves the durable deadline instead of
		// restarting the grace timer; only a fresh generation computes a new deadline.
		if freshGen {
			st.PauseGraceDeadline = a.opts.Clock().Add(time.Duration(*req.GraceSeconds) * time.Second)
		}
	case prev != RunStatusPausing:
		st.PauseGraceDeadline = time.Time{}
	}
}

// settlePausedRunLocked converges PAUSING to PAUSED after the node RPCs and reports a queued resume.
// It only mutates memory: callers persist the settled state in the same state transaction that
// applied their own change, so a committed PAUSED transition never depends on a second write.
func (a *RunActor) settlePausedRunLocked(st *persistedRunState) bool {
	if st.Status == RunStatusPausing && pauseSettled(st) {
		st.Status = RunStatusPaused
		st.PauseGraceDeadline = time.Time{}
		st.ForcePause = false
		clearPendingGitOps(st)
		markPausedProjectionPending(st)
		if st.ResumeQueued {
			a.reconcileWake = true
		}
	}
	return st.Status == RunStatusPaused && st.ResumeQueued
}

// markPausedProjectionPending records the projection obligation inside the same state
// transaction that commits PAUSED, so a replacement actor can replay delivery after a crash.
func markPausedProjectionPending(st *persistedRunState) {
	st.PendingRunProjection = &pendingRunProjection{
		Status:  RunStatusPaused,
		Upsert:  true,
		Publish: true,
	}
}

// clearPendingGitOps fences every outstanding Git suspension so a callback for a paused or
// parked run is acknowledged as stale. The planner re-queues the durable intent on resume.
func clearPendingGitOps(st *persistedRunState) {
	if st == nil {
		return
	}
	for _, rec := range st.Nodes {
		if rec != nil {
			rec.PendingGitOp = nil
		}
	}
}

// pauseFencesGitWork reports whether the run is in a pause state that must not plan or dispatch
// promotion Git work. In-flight work is fenced by the pause transition itself; new promotion
// planning and dispatch resume only after an explicit resume.
func pauseFencesGitWork(st *persistedRunState) bool {
	return st != nil && (st.ManualPaused || st.Status == RunStatusPausing || st.Status == RunStatusPaused)
}

// pauseSettled reports whether a pause can converge without leaving runnable nib work behind.
// A forced pause only waits for active worker tasks that still need cancellation; running
// after-chain steps are not pausable and must not keep the run in PAUSING forever.
func pauseSettled(st *persistedRunState) bool {
	if st == nil {
		return true
	}
	if st.ForcePause {
		for _, rec := range st.Nodes {
			if nibWorkerNeedsStop(rec) {
				return false
			}
		}
		return true
	}
	return !hasInFlightExecution(st)
}

// pausingTickActionsLocked computes the PAUSING tick intents. It is a pure calculation that issues
// no RPC and is called with a.mu held: the resend covers daemon restarts, lost packets and a failed
// initial PauseNode RPC, while an expired PauseGraceDeadline forces the stragglers and converges the
// run in the same save (design D9).
func (a *RunActor) pausingTickActionsLocked(st *persistedRunState) pausingTickActions {
	var tick pausingTickActions
	if st == nil || st.Status != RunStatusPausing {
		return tick
	}
	var active []string
	for canon, rec := range st.Nodes {
		// A host whose own work already finished and is only projected as RUNNING because its
		// `after` chain is outstanding holds no worker execution: never re-ask or kill it.
		if nibWorkerNeedsStop(rec) {
			active = append(active, canon)
		}
	}
	sort.Strings(active)
	if st.ForcePause {
		tick.force = true
		tick.forceNodes = active
		tick.forceMerges = pauseForceMergeActions(st, "pause:force")
		return tick
	}

	expired := !st.PauseGraceDeadline.IsZero() && !a.opts.Clock().Before(st.PauseGraceDeadline)
	if !expired {
		tick.resendNodes = active
		return tick
	}

	tick.force = true
	tick.forceNodes = active
	tick.forceMerges = pauseForceMergeActions(st, "pause:grace_expired")
	st.ForcePause = true
	st.PauseGraceDeadline = time.Time{}
	// Fence callbacks in the same save as ForcePause, even if cancel cannot finish.
	clearPendingGitOps(st)
	return tick
}

// pauseForceMergeActions returns the queued merge tickets a forced pause must cancel.
func pauseForceMergeActions(st *persistedRunState, reason string) []cancelMergeAction {
	var actions []cancelMergeAction
	for canon, rec := range st.Nodes {
		if rec.Kind != "merge" || rec.RepoURL == "" || rec.TargetBranch == "" {
			continue
		}
		actions = append(actions, cancelMergeAction{
			repoURL:      rec.RepoURL,
			targetBranch: rec.TargetBranch,
			req: &mergeapi.CancelByRunReq{
				RunID:         st.RunID,
				MergeNodeAddr: canon,
				Reason:        reason,
			},
		})
	}
	return actions
}

// executePausingTickActions runs the tick outside a.mu. A forced tick reloads the state it just
// mutated: updateNodeEpochFromRPC writes storage only, so the planner snapshot would otherwise
// publish a PAUSED run whose node records still look alive.
func (a *RunActor) executePausingTickActions(ctx context.Context, st persistedRunState, tick pausingTickActions) (persistedRunState, error) {
	if tick.force {
		pauseErr := a.pauseWorkers(ctx, st.RunID, tick.forceNodes, true, 0, "pause_grace_expired")
		if len(tick.forceMerges) > 0 && a.opts.MergeController != nil {
			a.forcePauseMerges(ctx, tick.forceMerges)
		}
		a.mu.Lock()
		cur, ok, loadErr := a.loadStateLocked(ctx)
		var settleErr error
		if loadErr == nil && ok {
			settled := cur.Status == RunStatusPausing && pauseSettled(&cur)
			a.settlePausedRunLocked(&cur)
			if settled {
				settleErr = a.saveStateLocked(ctx, cur)
			}
		}
		a.mu.Unlock()
		if loadErr != nil {
			return st, loadErr
		}
		if !ok {
			return st, pauseErr
		}
		if settleErr != nil {
			// saveStateLocked discarded the rejected staged value, so reload the durable state:
			// only a transition that actually committed PAUSED may drive projection.
			a.mu.Lock()
			reloaded, reOK, reErr := a.loadStateLocked(ctx)
			a.mu.Unlock()
			joined := settleErr
			if pauseErr != nil {
				joined = errors.Join(pauseErr, settleErr)
			}
			if reErr == nil && reOK {
				return reloaded, joined
			}
			return st, joined
		}
		return cur, pauseErr
	}
	estopGen := uint64(0)
	if st.PauseSource == PauseSourceEstop {
		estopGen = st.AppliedSystemGeneration
		if estopGen == 0 {
			estopGen = 1
		}
	}
	pauseErr := a.pauseWorkers(ctx, st.RunID, tick.resendNodes, false, estopGen, "pause_resend")
	// The resend RPC folds nib's accepted-pause outcome into storage; when that settles the run
	// to PAUSED, the planner snapshot is stale and would hide the transition from
	// publishReconcileProjections (leaving OperatorActor and WS at PAUSING forever).
	a.mu.Lock()
	cur, ok, err := a.loadStateLocked(ctx)
	a.mu.Unlock()
	if err != nil {
		return st, err
	}
	if !ok {
		return st, pauseErr
	}
	return cur, pauseErr
}

// pauseWorkers asks every collected worker host to hand in its work. The RPC is idempotent, so a
// repeated pause re-sends it, and a forced pause aborts the container instead. A non-zero
// estopGen issues a fenced E-Stop pause (never a cancel) so the attempt stays recoverable.
func (a *RunActor) pauseWorkers(ctx context.Context, runID string, toPause []string, force bool, estopGen uint64, reason string) error {
	_ = runID
	bridge := a.nibBridge()
	if bridge == nil {
		if len(toPause) > 0 {
			return ErrNibTaskClientMissing
		}
		return nil
	}
	return a.pauseNibTasks(ctx, bridge, toPause, force, estopGen, reason)
}

// pauseNibTasks advances each task's ControlVersion and issues PauseTask/CancelTask through nib,
// folding every accepted outcome into the matching node record.
func (a *RunActor) pauseNibTasks(ctx context.Context, bridge *NibTaskBridge, toPause []string, force bool, estopGen uint64, reason string) error {
	targets, err := a.advanceNibControlTargets(ctx, toPause)
	if err != nil {
		return err
	}
	var firstErr error
	for _, target := range targets {
		stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultFastActorRPCTimeout)
		var status model.TaskStatus
		var accepted bool
		var callErr error
		switch {
		case estopGen > 0:
			resp, pErr := bridge.PauseForEstop(stepCtx, target.taskID, target.generation, target.controlVersion, estopGen, reason)
			callErr = pErr
			if resp != nil {
				status, accepted = resp.Status, resp.Accepted
			}
		case force:
			resp, cErr := bridge.Cancel(stepCtx, target.taskID, target.generation, target.controlVersion, reason)
			callErr = cErr
			if resp != nil {
				status, accepted = resp.Status, resp.Accepted
			}
		default:
			resp, pErr := bridge.Pause(stepCtx, target.taskID, target.generation, target.controlVersion, reason)
			callErr = pErr
			if resp != nil {
				status, accepted = resp.Status, resp.Accepted
			}
		}
		cancelStep()
		if callErr != nil {
			if firstErr == nil {
				firstErr = callErr
			}
			continue
		}
		if !accepted {
			continue
		}
		if fErr := a.foldNibPauseOutcome(ctx, target, status, force && estopGen == 0); fErr != nil && firstErr == nil {
			firstErr = fErr
		}
	}
	return firstErr
}

// pauseSupersededResume fences an accepted resume that raced a newer pause. The stop reuses the
// run's current force intent and bumps ControlVersion past the accepted resume so nib cannot stay
// queued behind a locally settled PAUSED run.
func (a *RunActor) pauseSupersededResume(ctx context.Context, canon string) error {
	bridge := a.nibBridge()
	if bridge == nil {
		return ErrNibTaskClientMissing
	}
	a.mu.Lock()
	cur, ok, loadErr := a.loadStateLocked(ctx)
	rec := cur.Nodes[canon]
	manualPaused := ok && cur.ManualPaused
	force := cur.ForcePause
	var taskID string
	var generation uint64
	if rec != nil {
		taskID = strings.TrimSpace(rec.TaskID)
		generation = nibNodeGeneration(rec)
	}
	a.mu.Unlock()
	if loadErr != nil || !manualPaused || taskID == "" {
		return loadErr
	}
	stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultFastActorRPCTimeout)
	snapshot, getErr := bridge.GetTask(stepCtx, taskID, generation)
	cancelStep()
	if getErr != nil && !isNibTaskNotFound(getErr) {
		return getErr
	}
	if getErr == nil && snapshot != nil && snapshot.Found && snapshot.Status == model.TaskStatusPausing {
		return a.markSupersededResumePausing(ctx, canon, taskID, generation)
	}
	if getErr == nil && snapshot != nil && snapshot.Found &&
		snapshot.Status != model.TaskStatusPaused && !snapshot.Status.IsTerminal() {
		return a.pauseNibTasks(ctx, bridge, []string{canon}, force, 0, "superseded_resume")
	}
	return a.foldSupersededResumePaused(ctx, canon, taskID, generation)
}

// markSupersededResumePausing keeps the node active when nib is already converging a lease release.
func (a *RunActor) markSupersededResumePausing(ctx context.Context, canon, taskID string, generation uint64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok || !cur.ManualPaused {
		return err
	}
	rec := cur.Nodes[canon]
	if rec == nil || rec.TaskID != taskID || nibNodeGeneration(rec) != generation {
		return nil
	}
	rec.Status = StatusRunning
	rec.ResumeInFlight = false
	rec.SubmitUnconfirmed = false
	cur.Status = RunStatusPausing
	a.reconcileWake = true
	return a.saveStateLocked(ctx, cur)
}

// foldSupersededResumePaused restores the locally parked state after nib confirms the delayed
// resume did not leave runnable work behind.
func (a *RunActor) foldSupersededResumePaused(ctx context.Context, canon, taskID string, generation uint64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok {
		return err
	}
	rec := cur.Nodes[canon]
	if rec == nil || rec.TaskID != taskID || nibNodeGeneration(rec) != generation {
		return nil
	}
	convergeNodeLeftWaitingHumanLocked(&cur, rec, a.opts.Clock(), true)
	rec.Status = StatusPaused
	rec.ResumeInFlight = false
	rec.SubmitUnconfirmed = false
	rec.NibPaused = true
	rec.ErrorMessage = ""
	if cur.ManualPaused {
		a.settlePausedRunLocked(&cur)
	}
	return a.saveStateLocked(ctx, cur)
}

// foldNibPauseOutcome CAS-applies an accepted pause/cancel verdict to the matching generation.
func (a *RunActor) foldNibPauseOutcome(ctx context.Context, target nibControlTarget, status model.TaskStatus, force bool) error {
	if !force && status != model.TaskStatusPaused && status != model.TaskStatusPausing {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	rec := cur.Nodes[target.canon]
	if rec == nil || strings.TrimSpace(rec.TaskID) != target.taskID ||
		nibNodeGeneration(rec) != target.generation || rec.ControlVersion > target.controlVersion {
		return nil
	}
	switch {
	case status == model.TaskStatusPausing:
		// Nib has accepted the stop but still holds an execution lease. Keep the node active
		// even when the pre-pause status was PENDING (an unconfirmed submit or resume), so the
		// run stays PAUSING and reconcile continues until nib confirms PAUSED.
		convergeNodeLeftWaitingHumanLocked(&cur, rec, a.opts.Clock(), true)
		rec.Status = StatusRunning
		if cur.ManualPaused && cur.Status == RunStatusPaused {
			cur.Status = RunStatusPausing
		}
		rec.NibPaused = false
		rec.ControlVersion = target.controlVersion
	case status == model.TaskStatusPaused && !force:
		convergeNodeLeftWaitingHumanLocked(&cur, rec, a.opts.Clock(), true)
		rec.Status = StatusPaused
		rec.ErrorMessage = ""
		rec.SubmitUnconfirmed = false
		rec.ResumeInFlight = false
		rec.NibPaused = true
		rec.ControlVersion = target.controlVersion
		if cur.ManualPaused {
			a.settlePausedRunLocked(&cur)
		}
	case status == model.TaskStatusCanceled && force:
		// CANCELED is terminal in nib: the next resume must submit a fresh generation.
		convergeNodeLeftWaitingHumanLocked(&cur, rec, a.opts.Clock(), false)
		rec.Status = StatusPaused
		advanceNibTaskGenerationForRework(rec)
		prevEpoch := rec.CurrentEpoch
		rec.CurrentEpoch++
		carryWritablePathGrantsAcrossEpoch(rec, prevEpoch, rec.CurrentEpoch)
		a.invalidateAdvancedNodeEffectsLocked(rec)
		rec.ErrorMessage = ""
		if cur.ManualPaused {
			a.settlePausedRunLocked(&cur)
		}
	default:
		return nil
	}
	return a.saveStateLocked(ctx, cur)
}

// cancelNibTasksForDelete cancels every owned nib task generation and reports failure before cleanup.
func (a *RunActor) cancelNibTasksForDelete(ctx context.Context, bridge *NibTaskBridge, toCancel []string) error {
	targets, err := a.advanceNibControlTargets(ctx, toCancel)
	if err != nil {
		return err
	}
	for _, target := range targets {
		stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultFastActorRPCTimeout)
		resp, cErr := bridge.Cancel(stepCtx, target.taskID, target.generation, target.controlVersion, "delete_run")
		cancelStep()
		if cErr != nil {
			return fmt.Errorf("run: cancel nib task %s: %w", target.taskID, cErr)
		}
		if resp == nil || !resp.Accepted {
			return fmt.Errorf("run: cancel nib task %s was not accepted", target.taskID)
		}
	}
	return nil
}

// forcePauseMerges reproduces the forced-termination half of a pause for merge hosts: it cancels
// every ticket the MergeActor still holds for the run and drops the candidates that never merged.
// It is shared with the grace-expiry path of slice 165.
func (a *RunActor) forcePauseMerges(ctx context.Context, toCancel []cancelMergeAction) {
	for _, cm := range toCancel {
		_, _ = a.opts.MergeController.CancelByRun(ctx, cm.repoURL, cm.targetBranch, cm.req)
		if cm.req.MergeNodeAddr == "" {
			continue
		}
		a.mu.Lock()
		cur, ok, lErr := a.loadStateLocked(ctx)
		if lErr == nil && ok {
			if mRec := cur.Nodes[cm.req.MergeNodeAddr]; mRec != nil {
				ensureMergeCandidateTracking(mRec)
				for src, status := range mRec.EnqueuedSources {
					// REWORK_ADVANCING records an already-accepted rework result whose source
					// advancement has not retired yet. Dropping it here would erase the durable
					// dedup identity, so a replayed outbox head would charge the rework budget a
					// second time and could advance the source twice. Keep the track until the
					// pending advancement retires it.
					if status == string(protocol.MergeTrackMerged) ||
						status == string(protocol.MergeTrackReworkAdvancing) {
						continue
					}
					delete(mRec.EnqueuedSources, src)
					delete(mRec.MergeCandidates, src)
				}
				_ = a.saveStateLocked(ctx, cur)
			}
		}
		a.mu.Unlock()
	}
}

func (a *RunActor) resolveResumeRefreshTargetsLocked(
	ctx context.Context,
	st *persistedRunState,
	refreshTargets []writablePathsRefreshTarget,
	source string,
	reqGen uint64,
	globalGen bool,
) (earlyResp *ResumeRunResp, err error) {
	// Persist the resume intent before the fallible checkpoint lookup so a transient nib/blob
	// failure cannot strand the grant-triggered mount refresh: reconcile retries it, and an
	// identical grant replay converges. A newer operator pause clears the queued intent.
	ownedRefreshResume := st.Status == RunStatusPaused
	ownedRefreshSource := ""
	ownedRefreshGeneration := uint64(0)
	if ownedRefreshResume {
		if err := a.persistOwnedRefreshResumeLocked(ctx, st, source, reqGen, globalGen); err != nil {
			a.mu.Unlock()
			return nil, err
		}
		ownedRefreshSource = st.ResumeQueuedSource
		ownedRefreshGeneration = st.ResumeQueuedGeneration
	}
	a.mu.Unlock()
	resolved, rErr := a.resolveWritablePathsRefreshCheckpoints(ctx, refreshTargets)
	if rErr != nil {
		a.ensureReconcileReminder(ctx)
		return nil, rErr
	}
	// Re-check the durable manual gate after the lookup: an operator can commit a system pause
	// while this turn is outside a.mu.
	if blocked, gateErr := a.rejectManualResumeWhilePaused(ctx, source); gateErr != nil || blocked != nil {
		return blocked, gateErr
	}
	a.mu.Lock()
	reloaded, badResp, err := a.loadResumeStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if badResp != nil {
		a.mu.Unlock()
		return badResp, nil
	}
	// The checkpoint lookup releases a.mu, so a concurrent diverge admission fence commit can
	// land before this reload. Re-check the fence before mutating the source state.
	if source != PauseSourceGlobal && source != PauseSourceEstop {
		if meta, fenceErr := a.divergeAdmissionFenceMetaLocked(ctx, reloaded); fenceErr != nil {
			a.mu.Unlock()
			return nil, fenceErr
		} else if meta != nil {
			a.mu.Unlock()
			return &ResumeRunResp{
				Resumed:      false,
				RunID:        reloaded.RunID,
				Status:       reloaded.Status,
				Revision:     reloaded.Revision,
				ErrorCode:    ErrCodeConflict,
				StableCode:   ErrCodeInvalidState,
				ErrorMessage: divergeAdmissionFenceMessage,
				ErrorMeta:    meta,
			}, nil
		}
	}
	// Revalidate the resume intent against the reloaded state and reapply global preparation
	// so AppliedSystemGeneration advances on the state that will actually be saved.
	skipResp, nextGlobalGen, prepErr := a.prepareGlobalResumeLocked(ctx, &reloaded, source, reqGen)
	if prepErr != nil {
		a.mu.Unlock()
		return nil, prepErr
	}
	if skipResp != nil {
		a.mu.Unlock()
		return skipResp, nil
	}
	if ownedRefreshResume && reloaded.Status != RunStatusRunning &&
		(!reloaded.PendingWritablePathsRefreshResume || !reloaded.ResumeQueued ||
			reloaded.ResumeQueuedSource != ownedRefreshSource ||
			reloaded.ResumeQueuedGeneration != ownedRefreshGeneration) {
		a.mu.Unlock()
		return skippedResumeResp(reloaded), nil
	}
	if reloaded.Status == RunStatusPausing {
		queuedResp, qErr := a.queueResumeWhilePausing(ctx, &reloaded, source, reqGen, nextGlobalGen)
		if qErr != nil {
			a.mu.Unlock()
			return nil, qErr
		}
		a.mu.Unlock()
		a.syncOperatorAndEvents(ctx, reloaded)
		return queuedResp, nil
	}
	applyWritablePathsRefreshTargetsLocked(&reloaded, resolved)
	*st = reloaded
	return nil, nil
}

// ResumeRun clears manual pause, resets paused/failed workers back to PENDING (leaving checkpoints intact),
// and triggers reconciliation. A run that is still PAUSING cannot be resumed on this turn: the queued
// intent is persisted instead and applied by the reconcile pass that observes the settle into PAUSED.
func (a *RunActor) ResumeRun(ctx context.Context, req *ResumeRunReq) (*ResumeRunResp, error) {
	if req == nil {
		req = &ResumeRunReq{}
	}
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	source := normalizePauseSource(req.Source)
	if blocked, gateErr := a.rejectManualResumeWhilePaused(ctx, source); gateErr != nil || blocked != nil {
		return blocked, gateErr
	}
	a.mu.Lock()
	st, badResp, err := a.loadResumeStateForReqLocked(ctx, req)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if badResp != nil {
		a.mu.Unlock()
		return badResp, nil
	}
	skipResp, globalGen, prepErr := a.prepareGlobalResumeLocked(ctx, &st, source, req.Generation)
	if prepErr != nil {
		a.mu.Unlock()
		return nil, prepErr
	}
	if skipResp != nil {
		a.mu.Unlock()
		return skipResp, nil
	}
	if st.Status == RunStatusPausing {
		queuedResp, qErr := a.queueResumeWhilePausing(ctx, &st, source, req.Generation, globalGen)
		if qErr != nil {
			a.mu.Unlock()
			return nil, qErr
		}
		a.mu.Unlock()
		a.syncOperatorAndEvents(ctx, st)
		return queuedResp, nil
	}

	if refreshTargets := collectWritablePathsRefreshTargetsLocked(st); len(refreshTargets) > 0 {
		earlyResp, rErr := a.resolveResumeRefreshTargetsLocked(ctx, &st, refreshTargets, source, req.Generation, globalGen)
		if rErr != nil || earlyResp != nil {
			return earlyResp, rErr
		}
	}

	waitingWorkers := a.applyResumeReducerLockedWithMode(&st, source == PauseSourceGlobal || source == PauseSourceEstop)
	if !runHasPendingWritablePathsRefresh(st) {
		st.PendingWritablePathsRefreshResume = false
	}
	if err := a.saveStateLockedPtr(ctx, &st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()

	return a.finalizeResumePostUnlock(ctx, st, waitingWorkers)
}

func (a *RunActor) finalizeResumePostUnlock(ctx context.Context, st persistedRunState, waitingWorkers []string) (*ResumeRunResp, error) {
	// In production async mode a reminder scheduler is always present (ClientProvider
	// auto-installs one), so ResumeRun commits RUNNING and defers every fallible
	// downstream resume/reconcile RPC to the next owned turn. The cachedArchive guard
	// keeps legacy relay-only fixtures that preload a plan and assert synchronous
	// convergence deterministic.
	if a.isAsyncMode() && (a.opts.ReminderScheduler != nil || a.cachedArchive == nil) {
		a.mu.Lock()
		if cur, ok, lErr := a.loadStateLocked(ctx); lErr == nil && ok {
			st = cur
		}
		a.mu.Unlock()

		a.syncOperatorAndEvents(ctx, st)
		a.ensureReconcileReminder(ctx)
		a.wakeReconcileAsync(context.WithoutCancel(ctx), "resume")
		return &ResumeRunResp{
			Resumed:  true,
			RunID:    st.RunID,
			Status:   st.Status,
			Revision: st.Revision,
		}, nil
	}

	wakeErr := a.wakeAnsweredWaitingWorkers(ctx, st.RunID, waitingWorkers)
	a.mu.Lock()
	if cur, ok, lErr := a.loadStateLocked(ctx); lErr == nil && ok {
		st = cur
	}
	a.mu.Unlock()

	a.syncOperatorAndEvents(ctx, st)
	a.ensureReconcileReminder(ctx)
	// Bare in-memory states without a plan archive have nothing to reconcile; avoid
	// latching the run FAILED on a missing archive in sync-mode unit fixtures.
	if a.cachedArchive == nil && strings.TrimSpace(st.PlanBlobKey) == "" && a.opts.BlobStore == nil {
		return &ResumeRunResp{
			Resumed:  true,
			RunID:    st.RunID,
			Status:   st.Status,
			Revision: st.Revision,
		}, nil
	}
	// Reconcile is the idempotent convergence point: it re-attempts any parked resume and
	// dispatches freshly bumped FAILED workers, so a transient wake RPC failure does not
	// strand a FAILED worker. The wake error is still surfaced for the existing lost-reply
	// contract; retrying resume is idempotent and converges.
	recResp, recErr := a.Reconcile(ctx, &ReconcileReq{Reason: "resume"})
	if recErr != nil {
		if wakeErr != nil {
			return nil, errors.Join(wakeErr, recErr)
		}
		return nil, recErr
	}
	if wakeErr != nil {
		return nil, wakeErr
	}
	a.mu.Lock()
	if cur, ok, lErr := a.loadStateLocked(ctx); lErr == nil && ok {
		st = cur
	}
	a.mu.Unlock()
	return &ResumeRunResp{
		Resumed:  true,
		RunID:    st.RunID,
		Status:   recResp.Status,
		Revision: st.Revision,
	}, nil
}

// rejectManualResumeWhilePaused returns a system-paused response when a manual resume runs while
// the durable global pause lock is active. Global resumes bypass the gate.
func (a *RunActor) rejectManualResumeWhilePaused(ctx context.Context, source string) (*ResumeRunResp, error) {
	if source == PauseSourceGlobal || source == PauseSourceEstop {
		return nil, nil
	}
	gateResp, gateErr := a.systemPauseGate(ctx)
	if gateErr != nil {
		return nil, gateErr
	}
	if gateResp != nil && gateResp.Paused {
		return &ResumeRunResp{
			RunID:        a.ID(),
			ErrorCode:    ErrCodeSystemPaused,
			ErrorMessage: "system is globally paused; resume the system before resuming runs",
		}, nil
	}
	return nil, nil
}

// prepareGlobalResumeLocked fences a global resume intent by generation and skips Runs a global
// resume must not touch. Caller holds a.mu; a non-nil response is the skipped result.
func (a *RunActor) prepareGlobalResumeLocked(
	ctx context.Context,
	st *persistedRunState,
	source string,
	gen uint64,
) (*ResumeRunResp, bool, error) {
	if source != PauseSourceGlobal && source != PauseSourceEstop {
		return nil, false, nil
	}
	globalGen := gen > 0
	advanced := false
	if globalGen {
		if gen < st.AppliedSystemGeneration {
			return skippedResumeResp(*st), globalGen, nil
		}
		if gen > st.AppliedSystemGeneration {
			st.AppliedSystemGeneration = gen
			advanced = true
		}
	}
	if canGlobalResume(*st) {
		return nil, globalGen, nil
	}
	if advanced {
		if err := a.saveStateLocked(ctx, *st); err != nil {
			return nil, globalGen, err
		}
	}
	return skippedResumeResp(*st), globalGen, nil
}

func skippedResumeResp(st persistedRunState) *ResumeRunResp {
	return &ResumeRunResp{
		RunID:       st.RunID,
		Status:      st.Status,
		PauseSource: effectivePauseSource(st),
		Skipped:     true,
		Revision:    st.Revision,
	}
}

// queueResumeWhilePausing records a resume that must wait for a PAUSING Run to settle. Caller
// holds a.mu and is responsible for unlocking and syncing operator/event state.
func (a *RunActor) queueResumeWhilePausing(
	ctx context.Context,
	st *persistedRunState,
	source string,
	gen uint64,
	globalGen bool,
) (*ResumeRunResp, error) {
	// The grace deadline stays armed: a straggler that never hands in must still be terminated
	// by the deadline pass, and only then does the queued resume become applicable.
	st.ResumeQueued = true
	st.ResumeQueuedSource = source
	if globalGen {
		st.ResumeQueuedGeneration = gen
	} else {
		st.ResumeQueuedGeneration = 0
	}
	if err := a.saveStateLocked(ctx, *st); err != nil {
		return nil, err
	}
	st.Revision++
	return &ResumeRunResp{
		Queued:      true,
		RunID:       st.RunID,
		Status:      st.Status,
		PauseSource: effectivePauseSource(*st),
		Revision:    st.Revision,
	}, nil
}

// canGlobalResume reports whether a global resume may touch the Run: only globally paused Runs,
// never a manually paused Run and never a FAILED Run.
func canGlobalResume(st persistedRunState) bool {
	if st.Status == RunStatusFailed || isTerminalRunStatus(st.Status) || st.Status == RunStatusDeleting {
		return false
	}
	if !st.ManualPaused {
		return false
	}
	return st.PauseSource == PauseSourceGlobal || st.PauseSource == PauseSourceEstop
}

// loadResumeStateLocked loads the Run and rejects states that can never be resumed.
func (a *RunActor) loadResumeStateLocked(ctx context.Context) (persistedRunState, *ResumeRunResp, error) {
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return persistedRunState{}, nil, err
	}
	if !exists {
		return persistedRunState{}, &ResumeRunResp{ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if st.Status == RunStatusDeleted || st.Status == RunStatusDeleting || st.Status == RunStatusSucceeded {
		return st, &ResumeRunResp{
			RunID:        st.RunID,
			Status:       st.Status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: fmt.Sprintf("cannot resume run in state %s", st.Status),
			ErrorMeta:    &ErrorMeta{RunID: st.RunID, ActualStatus: string(st.Status)},
		}, nil
	}
	return st, nil, nil
}

// loadResumeStateForReqLocked validates the caller's optimistic preconditions against the durable
// state under the actor lock before applying the terminal-state resume guard. Precondition checks
// therefore cannot race a concurrent control operation that advances the revision or status.
func (a *RunActor) loadResumeStateForReqLocked(ctx context.Context, req *ResumeRunReq) (persistedRunState, *ResumeRunResp, error) {
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return persistedRunState{}, nil, err
	}
	if !exists {
		return persistedRunState{}, &ResumeRunResp{ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if badResp := resumeRunPreconditionResp(st, req); badResp != nil {
		return st, badResp, nil
	}
	source := normalizePauseSource(req.Source)
	if source != PauseSourceGlobal && source != PauseSourceEstop {
		if meta, fenceErr := a.divergeAdmissionFenceMetaLocked(ctx, st); fenceErr != nil {
			return st, nil, fenceErr
		} else if meta != nil {
			return st, &ResumeRunResp{
				Resumed:      false,
				RunID:        st.RunID,
				Status:       st.Status,
				Revision:     st.Revision,
				ErrorCode:    ErrCodeConflict,
				StableCode:   ErrCodeInvalidState,
				ErrorMessage: divergeAdmissionFenceMessage,
				ErrorMeta:    meta,
			}, nil
		}
	}
	if st.Status == RunStatusDeleted || st.Status == RunStatusDeleting || st.Status == RunStatusSucceeded {
		return st, &ResumeRunResp{
			RunID:        st.RunID,
			Status:       st.Status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: fmt.Sprintf("cannot resume run in state %s", st.Status),
			ErrorMeta:    &ErrorMeta{RunID: st.RunID, ActualStatus: string(st.Status), Retryable: retryablePtr(false)},
		}, nil
	}
	return st, nil, nil
}

// resumeRunPreconditionResp evaluates the optional resume preconditions against the durable state.
// A nil result means every supplied precondition matched (or none were supplied).
func resumeRunPreconditionResp(st persistedRunState, req *ResumeRunReq) *ResumeRunResp {
	if req == nil {
		return nil
	}
	if req.ExpectedRevision != 0 && req.ExpectedRevision != st.Revision {
		expected, actual := req.ExpectedRevision, st.Revision
		return &ResumeRunResp{
			RunID:        st.RunID,
			Status:       st.Status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeStaleGeneration,
			ErrorMessage: fmt.Sprintf("stale run revision: expected %d, actual %d", expected, actual),
			ErrorMeta: &ErrorMeta{
				RunID:            st.RunID,
				ExpectedRevision: &expected,
				ActualRevision:   &actual,
				ActualStatus:     string(st.Status),
				Retryable:        retryablePtr(false),
			},
		}
	}
	expectedStatus := normalizeExpectedStatus(req.ExpectedStatus)
	if expectedStatus != "" && !strings.EqualFold(expectedStatus, string(st.Status)) {
		return &ResumeRunResp{
			RunID:        st.RunID,
			Status:       st.Status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: fmt.Sprintf("unexpected run status: expected %s, actual %s", expectedStatus, st.Status),
			ErrorMeta: &ErrorMeta{
				RunID:          st.RunID,
				ExpectedStatus: expectedStatus,
				ActualStatus:   string(st.Status),
				Retryable:      retryablePtr(false),
			},
		}
	}
	return nil
}

// applyResumeReducerLockedWithMode is the pure state transition of a resume: it clears the pause intent and
// rewinds everything the pause stopped, without any Actor RPC. The caller holds a.mu, saves the
// returned state and then dispatches outside the lock. preserveFailed protects FAILED nodes during
// a global resume.
//
// It returns the WAITING_HUMAN workers whose decision cards were already answered while the run was
// paused; those have no pending human input left and must be handed back to the scheduler.
func (a *RunActor) applyResumeReducerLockedWithMode(st *persistedRunState, preserveFailed bool) []string {
	now := a.opts.Clock()
	st.ManualPaused = false
	st.PauseSource = ""
	st.Status = RunStatusRunning
	st.ErrorMessage = ""
	st.ResumeQueued = false
	st.ResumeQueuedSource = ""
	st.ResumeQueuedGeneration = 0
	st.PauseGraceDeadline = time.Time{}
	st.ForcePause = false

	var waitingWorkers []string
	for canon, rec := range st.Nodes {
		if rec == nil {
			continue
		}
		for i := range rec.AfterSteps {
			a.rewindAfterStepForResume(st, canon, &rec.AfterSteps[i], now)
		}
		if resumeNodeRecordWithMode(st, canon, rec, preserveFailed) {
			waitingWorkers = append(waitingWorkers, canon)
		}
	}
	sort.Strings(waitingWorkers)
	st.PausedAt = time.Time{}
	return waitingWorkers
}

// rewindAfterStepForResume clears the dispatch/queue/poll markers a pause left on one after step.
func (a *RunActor) rewindAfterStepForResume(st *persistedRunState, canon string, step *AfterStepRecord, now time.Time) {
	switch step.Status {
	case StatusQueuedSlot:
		// A legacy queued step never dispatched, so a resume starts a fresh attempt with no
		// lingering attempt token.
		step.Status = StatusPending
		step.DispatchInFlight = false
		step.DispatchStartedAt = time.Time{}
	case StatusRunning:
		if !a.afterDispatchStillInFlight(*step, now) {
			step.Status = StatusPending
		}
	}
	if step.Status != StatusArmed || !isTrapPollStep(*step) {
		return
	}
	// A paused run must not poll: drop the cadence marker and arm the very next
	// reconcile pass with a due poll instead of one full interval later.
	step.PollLastAt = time.Time{}
	delete(st.TrapPollReminders, canon)
	if st.PausedAt.IsZero() {
		return
	}
	shift := now.Sub(st.PausedAt)
	if shift <= 0 {
		return
	}
	// The trap timeout is wall-clock based, so the parked window must be shifted
	// out of both ends: otherwise a resume would either cancel the trap (negative
	// remaining) or silently extend its deadline.
	if !step.ArmedAt.IsZero() {
		step.ArmedAt = step.ArmedAt.Add(shift)
	}
	if step.DeadlineAt != nil {
		shifted := step.DeadlineAt.Add(shift)
		step.DeadlineAt = &shifted
	}
}

func resumeNodeRecordWithMode(st *persistedRunState, canon string, rec *nodeStateRecord, preserveFailed bool) bool {
	switch {
	case rec.Status == StatusFailed:
		// A FAILED node's nib task is terminal and cannot be resumed in place. Bump the
		// deterministic generation so Reconcile submits a fresh attempt while preserving
		// the node's checkpoints and work-branch state. A global resume never revives
		// failed work. An accepted checkpoint still being promoted owns this generation.
		if !preserveFailed && !rec.ForceAcceptPending {
			convergeNodeLeftWaitingHumanLocked(st, rec, time.Now().UTC(), false)
			bumpNibTaskGenerationIfOwned(rec)
			rec.Status = StatusPending
			rec.ErrorMessage = ""
		}
	case rec.Status == StatusPaused:
		convergeNodeLeftWaitingHumanLocked(st, rec, time.Now().UTC(), true)
		rec.Status = StatusPending
		rec.ErrorMessage = ""
	case rec.Kind == "worker" && rec.Status == StatusWaitingHuman:
		return true
	}
	if (rec.Kind == "dynamic_worker" || rec.Kind == "serialized_worker") && rec.DynamicExpanded && rec.Status != StatusSucceeded {
		updateDynamicAggregateStatus(st, rec)
	}
	return rec.Kind == "worker" && rec.Status == StatusWaitingHuman
}

// wakeAnsweredWaitingWorkers hands the WAITING_HUMAN workers of a resume whose cards were already
// answered back to the scheduler. Clearing the pause flag alone would strand them forever, because
// nothing else re-drives a parked worker that has no pending human input left.
func (a *RunActor) wakeAnsweredWaitingWorkers(ctx context.Context, runID string, waitingWorkers []string) error {
	_ = runID
	bridge := a.nibBridge()
	if bridge == nil {
		if len(waitingWorkers) > 0 {
			return ErrNibTaskClientMissing
		}
		return nil
	}
	return a.resumeNibTasks(ctx, bridge)
}

// nibResumeTarget pairs one canonical node address with its validated resume fence.
type nibResumeTarget struct {
	canon string
	req   NibResumeRequest
}

// resumeNibTasks resumes every nib task that a run resume parked or an answered human decision
// released, enforcing the two-key fence before any HTTP call so a stale ControlVersion or
// mismatched DecisionID never reaches nib.
func (a *RunActor) resumeNibTasks(ctx context.Context, bridge *NibTaskBridge) error {
	targets, err := a.reserveNibResumeTargets(ctx)
	if err != nil {
		return err
	}
	var firstErr error
	for _, target := range targets {
		if err := a.resumeOneNibTask(ctx, bridge, target); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// resumeOneNibTask issues one reserved ResumeTask and folds its outcome into the exact target.
func (a *RunActor) resumeOneNibTask(ctx context.Context, bridge *NibTaskBridge, target nibResumeTarget) error {
	stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultFastActorRPCTimeout)
	resp, rErr := bridge.Resume(stepCtx, target.req)
	cancelStep()
	switch {
	case errors.Is(rErr, ErrNibResumeFenceInvalid):
		return a.releaseNibResumeReservation(ctx, target.canon, target.req)
	case isNibTaskNotFound(rErr):
		return a.invalidateMissingNibTask(ctx, target.canon, target.req)
	case isNibResumeNotResumable(rErr):
		return a.resolveNibResumeRejectedWake(ctx, bridge, target)
	case isNibControlVersionStale(rErr):
		return a.releaseSupersededNibResume(ctx, target.canon, target.req, rErr)
	case rErr != nil:
		if pErr := a.reconcileSupersededResumeAfterError(ctx, target.canon, target.req); pErr != nil {
			return errors.Join(rErr, pErr)
		}
		return rErr
	case resp == nil || !resp.Accepted:
		return a.releaseNibResumeReservation(ctx, target.canon, target.req)
	default:
		superseded, err := a.recordNibTaskResumedOutcome(ctx, target.canon, target.req, resp.Status)
		if err != nil || !superseded {
			return err
		}
		return a.pauseSupersededResume(ctx, target.canon)
	}
}

// reconcileSupersededResumeAfterError handles an ambiguous resume RPC failure: nib may have
// accepted the resume before the reply was lost while a newer manual pause already parked the
// run. Querying and re-stopping the matching task prevents queued work from surviving the stop.
func (a *RunActor) reconcileSupersededResumeAfterError(ctx context.Context, canon string, req NibResumeRequest) error {
	a.mu.Lock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok {
		a.mu.Unlock()
		return err
	}
	rec := cur.Nodes[canon]
	manualPaused := cur.ManualPaused
	matches := rec != nil && rec.TaskID == req.TaskID && nibNodeGeneration(rec) == req.Generation
	a.mu.Unlock()
	if !manualPaused || !matches {
		return nil
	}
	return a.pauseSupersededResume(ctx, canon)
}

// reserveNibResumeTargets snapshots every node eligible for a nib ResumeTask and durably
// reserves its next ControlVersion before any HTTP call. A pause or cancel that arrives while
// the resume RPC is in flight therefore advances past the reserved version and fences nib.
func (a *RunActor) reserveNibResumeTargets(ctx context.Context) ([]nibResumeTarget, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, lErr := a.loadStateLocked(ctx)
	if lErr != nil {
		return nil, lErr
	}
	if !ok || cur.ManualPaused {
		return nil, nil
	}
	canons := make([]string, 0, len(cur.Nodes))
	for canon := range cur.Nodes {
		canons = append(canons, canon)
	}
	sort.Strings(canons)
	dynActive := dynamicSiblingActiveCounts(cur.Nodes)
	targets := make([]nibResumeTarget, 0, len(canons))
	for _, canon := range canons {
		rec := cur.Nodes[canon]
		req, eligible := nibResumeRequestForNode(rec)
		if !eligible {
			continue
		}
		if !dynamicResumeSlotAvailable(cur.Nodes, rec, dynActive) {
			continue
		}
		if fErr := validateNibResumeFence(req); fErr != nil {
			continue
		}
		cur.Nodes[canon].ControlVersion = req.ControlVersion
		cur.Nodes[canon].ResumeInFlight = true
		targets = append(targets, nibResumeTarget{canon: canon, req: req})
	}
	if len(targets) > 0 {
		if sErr := a.saveStateLocked(ctx, cur); sErr != nil {
			return nil, sErr
		}
	}
	return targets, nil
}

// dynamicSiblingActiveCounts returns the active instance count per dynamic_worker parent.
func dynamicSiblingActiveCounts(nodes map[string]*nodeStateRecord) map[string]int {
	active := make(map[string]int)
	for _, rec := range nodes {
		if rec == nil || rec.ParentDynamicAddr == "" || !isDynamicSiblingActive(rec.Status) {
			continue
		}
		active[rec.ParentDynamicAddr]++
	}
	return active
}

// dynamicResumeSlotAvailable defers a parked PENDING dynamic instance when both parallelism slots
// are occupied. A WAITING_HUMAN sibling already owns its slot, so resuming its answer never
// increases the active count.
func dynamicResumeSlotAvailable(nodes map[string]*nodeStateRecord, rec *nodeStateRecord, active map[string]int) bool {
	if rec == nil || rec.ParentDynamicAddr == "" {
		return true
	}
	parent := nodes[rec.ParentDynamicAddr]
	if parent == nil || parent.Parallelism == nil || *parent.Parallelism < 1 {
		return true
	}
	if rec.Status == StatusWaitingHuman {
		return true
	}
	if active[rec.ParentDynamicAddr] >= *parent.Parallelism {
		return false
	}
	active[rec.ParentDynamicAddr]++
	return true
}

// nibResumeRequestForNode builds the two-key resume fence for one node. A WAITING_HUMAN node is
// only resumable once its authoritative card was answered; an unanswered pending key is never
// copied onto both sides of the comparison.
func nibResumeRequestForNode(rec *nodeStateRecord) (NibResumeRequest, bool) {
	if rec == nil || strings.TrimSpace(rec.TaskID) == "" || rec.ControlVersion == ^uint64(0) {
		return NibResumeRequest{}, false
	}
	requireDecision := false
	switch rec.Status {
	case StatusPending:
		// A paused node that already had its card answered stays PENDING after the resume
		// rewind; its exact key must still fence the ResumeTask that leaves PAUSED/DECISION_ANSWERED.
		// An unanswered stale PendingDecisionID on a PENDING node (e.g. from pausing WAITING_HUMAN
		// before Issue #162) must not deadlock resume.
		if rec.DecisionAnswered {
			if strings.TrimSpace(rec.PendingDecisionID) == "" {
				return NibResumeRequest{}, false
			}
			requireDecision = true
		}
	case StatusWaitingHuman:
		if !rec.DecisionAnswered || strings.TrimSpace(rec.PendingDecisionID) == "" {
			return NibResumeRequest{}, false
		}
		requireDecision = true
	default:
		return NibResumeRequest{}, false
	}
	decisionID := ""
	if requireDecision {
		decisionID = strings.TrimSpace(rec.PendingDecisionID)
	}
	return NibResumeRequest{
		TaskID:                rec.TaskID,
		Generation:            nibNodeGeneration(rec),
		AppliedControlVersion: rec.ControlVersion,
		ControlVersion:        rec.ControlVersion + 1,
		RequireDecision:       requireDecision,
		PendingDecisionID:     decisionID,
		DecisionID:            decisionID,
	}, true
}

func (a *RunActor) recordNibTaskResumedOutcome(ctx context.Context, canon string, req NibResumeRequest, status model.TaskStatus) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, lErr := a.loadStateLocked(ctx)
	if lErr != nil {
		return false, lErr
	}
	if !ok {
		return false, nil
	}
	rec := cur.Nodes[canon]
	if rec == nil || rec.TaskID != req.TaskID || nibNodeGeneration(rec) != req.Generation {
		return false, nil
	}
	if cur.ManualPaused {
		rec.Status = StatusRunning
		rec.SubmitUnconfirmed = false
		rec.ResumeInFlight = false
		rec.NibPaused = false
		cur.Status = RunStatusPausing
		return true, a.saveStateLocked(ctx, cur)
	}
	if !nibResumeReplyStillApplies(rec, req) {
		return false, nil
	}
	rec.ResumeInFlight = false
	rec.NibPaused = false
	rec.ControlVersion = req.ControlVersion
	rec.PendingDecisionID = ""
	rec.DecisionAnswered = false
	rec.Status = StatusQueuedSlot
	if mapped := nibTaskStatusToNodeStatus(status); mapped == StatusQueuedSlot || mapped == StatusRunning {
		rec.Status = mapped
	}
	rec.ErrorMessage = ""
	return false, a.saveStateLocked(ctx, cur)
}

// nibResumeReplyStillApplies validates task identity, generation, prior control version, the
// decision key and the node's current intent under the lock before a reply may be written back.
func nibResumeReplyStillApplies(rec *nodeStateRecord, req NibResumeRequest) bool {
	if rec == nil || !rec.ResumeInFlight || rec.TaskID != req.TaskID ||
		nibNodeGeneration(rec) != req.Generation || rec.ControlVersion != req.ControlVersion {
		return false
	}
	if req.RequireDecision {
		if !rec.DecisionAnswered ||
			strings.TrimSpace(rec.PendingDecisionID) != strings.TrimSpace(req.PendingDecisionID) {
			return false
		}
		return rec.Status == StatusWaitingHuman || rec.Status == StatusPending
	}
	return rec.Status == StatusPending && !rec.DecisionAnswered
}

// releaseNibResumeReservation clears the in-flight marker after nib rejects a resume, without
// rolling back the reserved ControlVersion that a replayed attempt must advance past.
func (a *RunActor) releaseNibResumeReservation(ctx context.Context, canon string, req NibResumeRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, lErr := a.loadStateLocked(ctx)
	if lErr != nil {
		return lErr
	}
	if !ok || cur.ManualPaused {
		return nil
	}
	rec := cur.Nodes[canon]
	if rec == nil || !rec.ResumeInFlight || rec.TaskID != req.TaskID ||
		nibNodeGeneration(rec) != req.Generation || rec.ControlVersion != req.ControlVersion {
		return nil
	}
	rec.ResumeInFlight = false
	return a.saveStateLocked(ctx, cur)
}

// resolveNibResumeRejectedWake classifies a 409 RESUME_REJECTED against nib's authoritative
// snapshot. Only a confirmed missing task or a terminal failure abandons the identity: active
// tasks are idempotent no-ops, settled success adopts the receipt, and a new human wait keeps
// the decision on the same task. A transient lookup failure leaves the reservation intact so a
// later pass can observe the live task instead of resubmitting it under a new generation.
func (a *RunActor) resolveNibResumeRejectedWake(ctx context.Context, bridge *NibTaskBridge, target nibResumeTarget) error {
	stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultFastActorRPCTimeout)
	defer cancelStep()
	live, err := bridge.GetTask(stepCtx, target.req.TaskID, target.req.Generation)
	if err != nil {
		if isNibTaskNotFound(err) {
			return a.invalidateMissingNibTask(ctx, target.canon, target.req)
		}
		return err
	}
	if live == nil || !live.Found {
		return a.invalidateMissingNibTask(ctx, target.canon, target.req)
	}
	switch {
	case live.Status == model.TaskStatusSucceeded:
		return a.adoptNibResumeRejectedSuccess(ctx, bridge, target, live)
	case live.Status == model.TaskStatusWaitingHuman || live.Status == model.TaskStatusDecisionAnswered:
		return a.recordNibResumeRejectedHumanWait(ctx, target.canon, target.req, live)
	case nibTaskStatusActive(live.Status):
		superseded, err := a.recordNibTaskResumedOutcome(ctx, target.canon, target.req, live.Status)
		if err != nil || !superseded {
			return err
		}
		return a.pauseSupersededResume(ctx, target.canon)
	default:
		// FAILED/CANCELED keep the Issue #131 self-healing path that abandons the unusable
		// identity so the next reconcile submits a fresh generation.
		return a.invalidateMissingNibTask(ctx, target.canon, target.req)
	}
}

// adoptNibResumeRejectedSuccess routes a task that completed during an ambiguous resume through
// the normal terminal receipt adoption pipeline (pin artifacts, persist result, then ACK).
func (a *RunActor) adoptNibResumeRejectedSuccess(
	ctx context.Context, bridge *NibTaskBridge, target nibResumeTarget, live *task.GetTaskResp,
) error {
	if live.Terminal == nil {
		// A terminal status without a receipt cannot be adopted yet; keep the identity and
		// reservation intact so a later pass observes the receipt instead of resubmitting.
		return nil
	}
	check := nibTerminalCheck{
		canonAddr: target.canon, taskID: target.req.TaskID, generation: target.req.Generation,
	}
	changed, err := a.adoptNibTerminalReceipt(ctx, bridge, check, live)
	if err != nil {
		return err
	}
	if changed {
		a.mu.Lock()
		a.reconcileWake = true
		a.mu.Unlock()
	}
	return nil
}

// recordNibResumeRejectedHumanWait keeps a task that parked on a new human decision on its
// original identity. The local node mirrors nib's wait and decision key so the card stays
// answerable and a later resume targets the same task instead of a fresh generation.
func (a *RunActor) recordNibResumeRejectedHumanWait(
	ctx context.Context, canon string, req NibResumeRequest, live *task.GetTaskResp,
) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok {
		return err
	}
	rec := cur.Nodes[canon]
	if rec == nil || rec.TaskID != req.TaskID || nibNodeGeneration(rec) != req.Generation ||
		!rec.ResumeInFlight || rec.ControlVersion != req.ControlVersion {
		return nil
	}
	rec.ResumeInFlight = false
	rec.SubmitUnconfirmed = false
	rec.ControlVersion = req.ControlVersion
	rec.ErrorMessage = ""
	rec.PendingDecisionID = strings.TrimSpace(live.PendingDecisionID)
	rec.DecisionAnswered = live.Status == model.TaskStatusDecisionAnswered
	if cur.ManualPaused {
		rec.NibPaused = true
		return a.saveStateLocked(ctx, cur)
	}
	rec.NibPaused = false
	applyNodeWaitingHumanEventLocked(&cur, rec)
	return a.saveStateLocked(ctx, cur)
}

// invalidateMissingNibTask clears a parked identity that nib confirms never existed (for example
// a pre-submit pause tombstone intercepted the submission). The next reconcile submits a fresh
// generation instead of retrying ResumeTask against the tombstoned identity.
func (a *RunActor) invalidateMissingNibTask(ctx context.Context, canon string, req NibResumeRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, lErr := a.loadStateLocked(ctx)
	if lErr != nil {
		return lErr
	}
	if !ok || cur.ManualPaused {
		return nil
	}
	rec := cur.Nodes[canon]
	if rec == nil || !rec.ResumeInFlight || rec.TaskID != req.TaskID ||
		nibNodeGeneration(rec) != req.Generation || rec.ControlVersion != req.ControlVersion {
		return nil
	}
	rec.Status = StatusPending
	advanceNibTaskGenerationForRework(rec)
	rec.ErrorMessage = ""
	return a.saveStateLocked(ctx, cur)
}

// ResumeFailedNode resumes one FAILED worker node from its latest persisted checkpoint without
// rewriting its epoch lineage back to upstream. It allocates a new nib task generation, resets
// the QC round budget, and optionally carries an operator guidance message to the first turn.
func (a *RunActor) ResumeFailedNode(ctx context.Context, req *ResumeFailedNodeReq) (*ResumeFailedNodeResp, error) {
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	addr, resetQCRounds, badResp := parseResumeFailedNodeReq(req)
	if badResp != nil {
		return badResp, nil
	}
	prior, badResp, err := a.loadResumeFailedNodePrior(ctx, addr, req)
	if err != nil || badResp != nil {
		return badResp, err
	}
	if prior.acceptedResp != nil {
		return prior.acceptedResp, nil
	}
	guidance := buildResumeGuidanceInput(req)
	checkpoint, badResp, err := a.validateResumeCheckpoint(ctx, prior, addr)
	if err != nil || badResp != nil {
		return badResp, err
	}
	cur, rec, badResp, err := a.prepareResumeFailedNode(ctx, addr, prior, req, checkpoint, resetQCRounds, req.ExtraQCRounds, guidance)
	if err != nil || badResp != nil {
		return badResp, err
	}
	a.syncOperatorAndEvents(ctx, cur)
	a.publishNodeStateEvent(ctx, cur.RunID, rec, StatusQueuedSlot, prior.status, prior.errMessage, "")
	return a.finishResumeFailedNode(ctx, cur, addr, checkpoint, nibNodeGeneration(rec), rec.ResumeQCRoundBudget, rec.ResumeGuidanceID)
}

// CheckControlPreconditions validates optional optimistic preconditions against the authoritative
// RunActor state under the actor lock. It is used by control operations whose state transition is
// orchestrated outside the source RunActor (for example diverge), so the HTTP layer never validates
// a possibly stale GetRunState projection.
func (a *RunActor) CheckControlPreconditions(ctx context.Context, req *ControlPreconditionReq) (*ControlPreconditionResp, error) {
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	if req == nil {
		req = &ControlPreconditionReq{}
	}
	addr := strings.TrimSpace(req.NodeAddr)
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &ControlPreconditionResp{
			Accepted:     false,
			NodeAddr:     addr,
			ErrorCode:    ErrCodeNotFound,
			ErrorMessage: "run not found",
		}, nil
	}
	return checkControlPreconditionsLocked(st, addr, req), nil
}

// controlPreconditionNodeResp evaluates node-level preconditions for CheckControlPreconditions.
func controlPreconditionNodeResp(addr string, rec *nodeStateRecord, st persistedRunState, req *ControlPreconditionReq, resp *ControlPreconditionResp) *ControlPreconditionResp {
	if req.ExpectedRevision != 0 && req.ExpectedRevision != st.Revision {
		expected, actual := req.ExpectedRevision, st.Revision
		resp.ErrorCode = ErrCodeConflict
		resp.StableCode = ErrCodeStaleGeneration
		resp.ErrorMessage = fmt.Sprintf("stale run revision: expected %d, actual %d", expected, actual)
		resp.ErrorMeta = &ErrorMeta{
			RunID:            st.RunID,
			NodeAddr:         addr,
			ExpectedRevision: &expected,
			ActualRevision:   &actual,
			ActualStatus:     string(rec.Status),
			Retryable:        retryablePtr(false),
		}
		return resp
	}
	actualGeneration := nibNodeGeneration(rec)
	if req.ExpectedGeneration != 0 && req.ExpectedGeneration != actualGeneration {
		expected := req.ExpectedGeneration
		resp.ErrorCode = ErrCodeConflict
		resp.StableCode = ErrCodeStaleGeneration
		resp.ErrorMessage = fmt.Sprintf("stale node generation: expected %d, actual %d", expected, actualGeneration)
		resp.ErrorMeta = &ErrorMeta{
			RunID:              st.RunID,
			NodeAddr:           addr,
			ExpectedGeneration: &expected,
			ActualGeneration:   &actualGeneration,
			ActualStatus:       string(rec.Status),
			Retryable:          retryablePtr(false),
		}
		return resp
	}
	if req.ExpectedControlVersion != 0 && req.ExpectedControlVersion != rec.ControlVersion {
		expected, actual := req.ExpectedControlVersion, rec.ControlVersion
		resp.ErrorCode = ErrCodeConflict
		resp.StableCode = ErrCodeStaleGeneration
		resp.ErrorMessage = fmt.Sprintf("stale node control version: expected %d, actual %d", expected, actual)
		resp.ErrorMeta = &ErrorMeta{
			RunID:                  st.RunID,
			NodeAddr:               addr,
			ExpectedControlVersion: &expected,
			ActualControlVersion:   &actual,
			ActualStatus:           string(rec.Status),
			Retryable:              retryablePtr(false),
		}
		return resp
	}
	expectedStatus := normalizeExpectedStatus(req.ExpectedStatus)
	if expectedStatus != "" && !strings.EqualFold(expectedStatus, string(rec.Status)) {
		resp.ErrorCode = ErrCodeConflict
		resp.StableCode = ErrCodeInvalidState
		resp.ErrorMessage = fmt.Sprintf("unexpected node status: expected %s, actual %s", expectedStatus, rec.Status)
		resp.ErrorMeta = &ErrorMeta{
			RunID:          st.RunID,
			NodeAddr:       addr,
			ExpectedStatus: expectedStatus,
			ActualStatus:   string(rec.Status),
			Retryable:      retryablePtr(false),
		}
		return resp
	}
	return nil
}

type resumeGuidanceInput struct {
	id              string
	source          session.CallerSource
	message         string
	conversation    []session.ConversationEntry
	nextTimelineSeq uint64
}

func buildResumeGuidanceInput(req *ResumeFailedNodeReq) resumeGuidanceInput {
	message := strings.TrimSpace(req.Message)
	id := strings.TrimSpace(req.GuidanceID)
	if message != "" && id == "" {
		id = uuid.NewString()
	}
	source := req.Source.Normalize()
	if source.Kind == "" {
		source = session.CallerSource{Kind: session.CallerKindHuman}
	}
	return resumeGuidanceInput{
		id:              id,
		source:          source,
		message:         message,
		conversation:    append([]session.ConversationEntry(nil), req.BoardConversation...),
		nextTimelineSeq: req.BoardNextTimelineSeq,
	}
}

type resumeFailedNodePrior struct {
	taskID            string
	generation        uint64
	status            NodeStatus
	errMessage        string
	workerMaxQCRounds int
	inheritedSeq      uint64
	inheritedDigest   string
	inheritedBlobKey  string
	acceptedResp      *ResumeFailedNodeResp
}

func parseResumeFailedNodeReq(req *ResumeFailedNodeReq) (string, bool, *ResumeFailedNodeResp) {
	if req == nil || strings.TrimSpace(req.NodeAddr) == "" {
		return "", false, &ResumeFailedNodeResp{Accepted: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: "node_addr is required"}
	}
	if req.ExtraQCRounds < 0 {
		return "", false, &ResumeFailedNodeResp{Accepted: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: "extra_qc_rounds must be >= 0"}
	}
	resetQCRounds := true
	if req.ResetQCRounds != nil {
		resetQCRounds = *req.ResetQCRounds
	}
	return strings.TrimSpace(req.NodeAddr), resetQCRounds, nil
}

func (a *RunActor) loadResumeFailedNodePrior(ctx context.Context, addr string, req *ResumeFailedNodeReq) (resumeFailedNodePrior, *ResumeFailedNodeResp, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return resumeFailedNodePrior{}, nil, err
	}
	if !exists {
		return resumeFailedNodePrior{}, &ResumeFailedNodeResp{Accepted: false, RunStatus: RunStatusFailed, ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if badResp := resumeFailedStateConflictResp(st.Status); badResp != nil {
		return resumeFailedNodePrior{}, badResp, nil
	}
	rec, ok := st.Nodes[addr]
	if !ok {
		return resumeFailedNodePrior{}, &ResumeFailedNodeResp{Accepted: false, RunStatus: st.Status, ErrorCode: ErrCodeNotFound, ErrorMessage: fmt.Sprintf("node %q not found", addr)}, nil
	}
	if accepted := acceptedResumeRetryResp(addr, rec, st, req); accepted != nil {
		return resumeFailedNodePrior{acceptedResp: accepted}, nil, nil
	}
	if badResp := resumeFailedNodePreconditionResp(addr, rec, st, req); badResp != nil {
		return resumeFailedNodePrior{}, badResp, nil
	}
	if badResp := resumeFailedNodeGuardResp(addr, rec, st.Status, st.ManualPaused); badResp != nil {
		return resumeFailedNodePrior{}, badResp, nil
	}
	return resumeFailedNodePrior{
		taskID:            rec.TaskID,
		generation:        nibNodeGeneration(rec),
		status:            rec.Status,
		errMessage:        rec.ErrorMessage,
		workerMaxQCRounds: rec.WorkerMaxQCRounds,
		inheritedSeq:      rec.inheritedCheckpointSourceSeq(),
		inheritedDigest:   rec.InheritedCheckpointDigest,
		inheritedBlobKey:  rec.InheritedCheckpointBlobKey,
	}, nil, nil
}

func acceptedResumeRetryResp(addr string, rec *nodeStateRecord, st persistedRunState, req *ResumeFailedNodeReq) *ResumeFailedNodeResp {
	if rec == nil || rec.Status == StatusFailed || st.ManualPaused {
		return nil
	}
	if rec.LastResumeGeneration == 0 || rec.LastResumeGeneration != nibNodeGeneration(rec) {
		return nil
	}
	guidanceID := strings.TrimSpace(req.GuidanceID)
	message := strings.TrimSpace(req.Message)
	matched := false
	switch {
	case guidanceID != "":
		matched = rec.LastResumeGuidanceID != "" && guidanceID == rec.LastResumeGuidanceID
	case message != "":
		matched = rec.LastResumeGuidanceID != "" && message == strings.TrimSpace(rec.LastResumeGuidanceMessage)
	case req.ExpectedGeneration != 0:
		// A preconditioned retry with no guidance still carries the pre-resume generation as its
		// operation identity: an accepted resume advanced the node by exactly one generation.
		matched = nibNodeGeneration(rec) == req.ExpectedGeneration+1
	}
	if !matched {
		return nil
	}
	return &ResumeFailedNodeResp{
		Accepted:      true,
		RunID:         st.RunID,
		NodeAddr:      addr,
		Status:        StatusQueuedSlot,
		Generation:    nibNodeGeneration(rec),
		QCRoundBudget: rec.LastResumeQCRoundBudget,
		GuidanceID:    rec.LastResumeGuidanceID,
		CheckpointRef: rec.LastResumeCheckpointRef,
		RunStatus:     st.Status,
	}
}

// resumeFailedNodePreconditionResp validates the optional node-resume preconditions against the
// authoritative state under the actor lock. A nil result means all supplied preconditions matched.
func resumeFailedNodePreconditionResp(addr string, rec *nodeStateRecord, st persistedRunState, req *ResumeFailedNodeReq) *ResumeFailedNodeResp {
	if rec == nil || req == nil {
		return nil
	}
	actualGeneration := nibNodeGeneration(rec)
	if req.ExpectedRevision != 0 && req.ExpectedRevision != st.Revision {
		expected, actual := req.ExpectedRevision, st.Revision
		return &ResumeFailedNodeResp{
			Accepted:   false,
			RunID:      st.RunID,
			NodeAddr:   addr,
			RunStatus:  st.Status,
			Status:     rec.Status,
			Generation: actualGeneration,
			ErrorCode:  ErrCodeConflict,
			StableCode: ErrCodeStaleGeneration,
			ErrorMeta: &ErrorMeta{
				RunID:            st.RunID,
				NodeAddr:         addr,
				ExpectedRevision: &expected,
				ActualRevision:   &actual,
				ActualStatus:     string(rec.Status),
				Retryable:        retryablePtr(false),
			},
			ErrorMessage: fmt.Sprintf("stale run revision: expected %d, actual %d", expected, actual),
		}
	}
	if req.ExpectedGeneration != 0 && req.ExpectedGeneration != actualGeneration {
		expected := req.ExpectedGeneration
		return &ResumeFailedNodeResp{
			Accepted:   false,
			RunID:      st.RunID,
			NodeAddr:   addr,
			RunStatus:  st.Status,
			Status:     rec.Status,
			Generation: actualGeneration,
			ErrorCode:  ErrCodeConflict,
			StableCode: ErrCodeStaleGeneration,
			ErrorMeta: &ErrorMeta{
				RunID:              st.RunID,
				NodeAddr:           addr,
				ExpectedGeneration: &expected,
				ActualGeneration:   &actualGeneration,
				ActualStatus:       string(rec.Status),
				Retryable:          retryablePtr(false),
			},
			ErrorMessage: fmt.Sprintf("stale node generation: expected %d, actual %d", expected, actualGeneration),
		}
	}
	if req.ExpectedControlVersion != 0 && req.ExpectedControlVersion != rec.ControlVersion {
		expected, actual := req.ExpectedControlVersion, rec.ControlVersion
		return &ResumeFailedNodeResp{
			Accepted:   false,
			RunID:      st.RunID,
			NodeAddr:   addr,
			RunStatus:  st.Status,
			Status:     rec.Status,
			Generation: actualGeneration,
			ErrorCode:  ErrCodeConflict,
			StableCode: ErrCodeStaleGeneration,
			ErrorMeta: &ErrorMeta{
				RunID:                  st.RunID,
				NodeAddr:               addr,
				ExpectedControlVersion: &expected,
				ActualControlVersion:   &actual,
				ActualStatus:           string(rec.Status),
				Retryable:              retryablePtr(false),
			},
			ErrorMessage: fmt.Sprintf("stale node control version: expected %d, actual %d", expected, actual),
		}
	}
	expectedStatus := normalizeExpectedStatus(req.ExpectedStatus)
	if expectedStatus != "" && !strings.EqualFold(expectedStatus, string(rec.Status)) {
		return &ResumeFailedNodeResp{
			Accepted:   false,
			RunID:      st.RunID,
			NodeAddr:   addr,
			RunStatus:  st.Status,
			Status:     rec.Status,
			Generation: actualGeneration,
			ErrorCode:  ErrCodeConflict,
			StableCode: ErrCodeInvalidState,
			ErrorMeta: &ErrorMeta{
				RunID:          st.RunID,
				NodeAddr:       addr,
				ExpectedStatus: expectedStatus,
				ActualStatus:   string(rec.Status),
				Retryable:      retryablePtr(false),
			},
			ErrorMessage: fmt.Sprintf("unexpected node status: expected %s, actual %s", expectedStatus, rec.Status),
		}
	}
	return nil
}

func (a *RunActor) prepareResumeFailedNode(ctx context.Context, addr string, prior resumeFailedNodePrior, req *ResumeFailedNodeReq, checkpoint resumeCheckpointRef, resetQCRounds bool, extraQCRounds int, guidance resumeGuidanceInput) (persistedRunState, *nodeStateRecord, *ResumeFailedNodeResp, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return persistedRunState{}, nil, nil, err
	}
	if !exists {
		return persistedRunState{}, nil, &ResumeFailedNodeResp{Accepted: false, RunStatus: RunStatusFailed, ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if badResp := resumeFailedStateConflictResp(cur.Status); badResp != nil {
		return persistedRunState{}, nil, badResp, nil
	}
	rec, ok := cur.Nodes[addr]
	if !ok {
		return persistedRunState{}, nil, &ResumeFailedNodeResp{Accepted: false, RunStatus: cur.Status, ErrorCode: ErrCodeNotFound, ErrorMessage: fmt.Sprintf("node %q not found", addr)}, nil
	}
	// A concurrent duplicate retry can observe the state produced by the first request after the
	// prior snapshot was taken; recognize it before re-validating stale preconditions so it stays
	// idempotent and never double-increments the QC budget or re-injects guidance.
	if accepted := acceptedResumeRetryResp(addr, rec, cur, req); accepted != nil {
		return persistedRunState{}, nil, accepted, nil
	}
	if fenceMeta, err := a.divergeAdmissionFenceMetaLocked(ctx, cur); err != nil {
		return persistedRunState{}, nil, nil, err
	} else if fenceMeta != nil {
		return persistedRunState{}, nil, &ResumeFailedNodeResp{
			Accepted:     false,
			RunID:        cur.RunID,
			NodeAddr:     addr,
			RunStatus:    cur.Status,
			Status:       rec.Status,
			Generation:   nibNodeGeneration(rec),
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: divergeAdmissionFenceMessage,
			ErrorMeta:    fenceMeta,
		}, nil
	}
	if badResp := resumeFailedNodePreconditionResp(addr, rec, cur, req); badResp != nil {
		return persistedRunState{}, nil, badResp, nil
	}
	if badResp := resumeFailedNodeGuardResp(addr, rec, cur.Status, cur.ManualPaused); badResp != nil {
		return persistedRunState{}, nil, badResp, nil
	}
	if rec.TaskID != prior.taskID || nibNodeGeneration(rec) != prior.generation {
		expected, actualGeneration := prior.generation, nibNodeGeneration(rec)
		return persistedRunState{}, nil, &ResumeFailedNodeResp{
			Accepted:   false,
			RunID:      cur.RunID,
			NodeAddr:   addr,
			RunStatus:  cur.Status,
			Status:     rec.Status,
			ErrorCode:  ErrCodeConflict,
			StableCode: ErrCodeStaleGeneration,
			ErrorMeta: &ErrorMeta{
				RunID:              cur.RunID,
				NodeAddr:           addr,
				ExpectedGeneration: &expected,
				ActualGeneration:   &actualGeneration,
				ActualStatus:       string(rec.Status),
				Retryable:          retryablePtr(false),
			},
			ErrorMessage: "node state changed while preparing resume",
		}, nil
	}
	baseBudget := checkpoint.BaseQCRoundBudget
	if baseBudget <= 0 {
		baseBudget = rec.WorkerMaxQCRounds
	}
	if baseBudget <= 0 {
		baseBudget = workerMaxQCRoundsFromRaw(nil)
	}
	qcRoundBudget := 0
	if resetQCRounds || extraQCRounds > 0 {
		qcRoundBudget = baseBudget + extraQCRounds
	}
	consumedRound := 0
	if !resetQCRounds {
		consumedRound = checkpoint.ConsumedQCRound
	}
	convergeNodeLeftWaitingHumanLocked(&cur, rec, a.opts.Clock(), false)
	bumpNibTaskGenerationIfOwned(rec)
	// Reconcile only dispatches PENDING workers; it transitions this node to QUEUED_SLOT when
	// the fresh generation is submitted. The run event below still announces QUEUED_SLOT so the
	// dashboard updates immediately.
	rec.Status = StatusPending
	prevEpoch := rec.CurrentEpoch
	rec.CurrentEpoch++
	carryWritablePathGrantsAcrossEpoch(rec, prevEpoch, rec.CurrentEpoch)
	a.invalidateAdvancedNodeEffectsLocked(rec)
	rec.ErrorMessage = ""
	rec.ResumeGeneration = nibNodeGeneration(rec)
	rec.ResumeCheckpointSeq = checkpoint.Seq
	rec.ResumeCheckpointDigest = checkpoint.Digest
	rec.ResumeCheckpointBlobKey = checkpoint.BlobKey
	rec.ResumeCheckpointGatekeeperTree = checkpoint.gatekeeperTree
	rec.ResumeResetQCRounds = resetQCRounds
	rec.ResumeQCRoundBudget = qcRoundBudget
	rec.ResumeGuidance = guidance.message
	rec.ResumeGuidanceID = guidance.id
	rec.ResumeGuidanceSource = guidance.source
	for _, entry := range guidance.conversation {
		if entry.TimelineSeq >= rec.BoardTimelineHighWater {
			rec.BoardTimelineHighWater = entry.TimelineSeq + 1
		}
	}
	if guidance.nextTimelineSeq > rec.BoardTimelineHighWater {
		rec.BoardTimelineHighWater = guidance.nextTimelineSeq
	}
	rec.ResumeConversation = append([]session.ConversationEntry(nil), guidance.conversation...)
	rec.ResumeNextTimelineSeq = guidance.nextTimelineSeq
	rec.ResumeConsumedQCRound = consumedRound
	rec.InheritedCheckpointSeq = checkpoint.Seq
	rec.InheritedCheckpointActorSeq = checkpoint.actorSeq
	rec.InheritedCheckpointDigest = checkpoint.Digest
	rec.InheritedCheckpointBlobKey = checkpoint.BlobKey
	rec.LastResumeGeneration = nibNodeGeneration(rec)
	rec.LastResumeQCRoundBudget = qcRoundBudget
	rec.LastResumeCheckpointRef = checkpoint.BlobKey
	rec.LastResumeGuidanceID = guidance.id
	rec.LastResumeGuidanceSource = guidance.source
	rec.LastResumeGuidanceMessage = guidance.message
	cur.Status = RunStatusRunning
	cur.ErrorMessage = ""
	if err := a.saveStateLockedPtr(ctx, &cur); err != nil {
		return persistedRunState{}, nil, nil, err
	}
	return cur, rec, nil, nil
}

func resumeFailedStateConflictResp(status RunStatus) *ResumeFailedNodeResp {
	if status != RunStatusDeleting && status != RunStatusDeleted {
		return nil
	}
	return &ResumeFailedNodeResp{
		Accepted:     false,
		RunStatus:    status,
		ErrorCode:    ErrCodeConflict,
		StableCode:   ErrCodeInvalidState,
		ErrorMessage: fmt.Sprintf("cannot resume a node of a run in state %s", status),
		ErrorMeta:    &ErrorMeta{ActualStatus: string(status)},
	}
}

func resumeFailedNodeGuardResp(addr string, rec *nodeStateRecord, runStatus RunStatus, manualPaused bool) *ResumeFailedNodeResp {
	if rec == nil {
		return &ResumeFailedNodeResp{Accepted: false, RunStatus: runStatus, ErrorCode: ErrCodeNotFound, ErrorMessage: fmt.Sprintf("node %q not found", addr)}
	}
	if manualPaused {
		return &ResumeFailedNodeResp{
			Accepted:     false,
			RunStatus:    runStatus,
			Status:       rec.Status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: "run is manually paused; resume it before resuming a failed node",
			ErrorMeta:    &ErrorMeta{NodeAddr: addr, ActualStatus: string(rec.Status)},
		}
	}
	if rec.Status != StatusFailed {
		return &ResumeFailedNodeResp{
			Accepted:     false,
			RunStatus:    runStatus,
			Status:       rec.Status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: fmt.Sprintf("node %s is %s, only FAILED nodes can be resumed", addr, rec.Status),
			ErrorMeta:    &ErrorMeta{NodeAddr: addr, ActualStatus: string(rec.Status), ExpectedStatus: string(StatusFailed)},
		}
	}
	if !isResumableWorkerKind(rec.Kind) {
		return &ResumeFailedNodeResp{
			Accepted:     false,
			RunStatus:    runStatus,
			Status:       rec.Status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: fmt.Sprintf("node %s of kind %s is not a worker node", addr, rec.Kind),
			ErrorMeta:    &ErrorMeta{NodeAddr: addr, ActualStatus: string(rec.Status)},
		}
	}
	return nil
}

func isResumableWorkerKind(kind string) bool {
	switch strings.TrimSpace(kind) {
	case "", "worker", "dynamic_worker", "serialized_worker":
		return true
	default:
		return false
	}
}

type resumeCheckpointRef struct {
	gatekeeperTree    string
	actorSeq          uint64 // Original task watermark; Seq is the diary ordinal.
	Seq               uint64
	Digest            string
	BlobKey           string
	Generation        uint64
	Attempt           uint64
	ConsumedQCRound   int
	BaseQCRoundBudget int
}

type resumeCheckpointCandidate struct {
	Seq        uint64
	Digest     string
	BlobKey    string
	Generation uint64
	Attempt    uint64
}

const maxResumeCheckpointBlobBytes = 4 << 20

func (a *RunActor) validateResumeCheckpoint(ctx context.Context, prior resumeFailedNodePrior, addr string) (resumeCheckpointRef, *ResumeFailedNodeResp, error) {
	noCheckpoint := func(cause string) *ResumeFailedNodeResp {
		msg := fmt.Sprintf("node %s has no valid checkpoint to resume from; use full rerun instead", addr)
		if cause != "" {
			msg = msg + ": " + cause
		}
		return &ResumeFailedNodeResp{
			Accepted:     false,
			RunStatus:    RunStatusFailed,
			Status:       prior.status,
			ErrorCode:    ErrCodeNoCheckpoint,
			StableCode:   ErrCodeCheckpointUnavailable,
			ErrorMessage: msg,
			ErrorMeta:    &ErrorMeta{NodeAddr: addr, ActualStatus: string(prior.status)},
		}
	}
	bridge := a.nibBridge()
	if bridge == nil || strings.TrimSpace(prior.taskID) == "" {
		return resumeCheckpointRef{}, noCheckpoint("node has no persisted nib task"), nil
	}
	snapshot, err := bridge.GetTask(ctx, prior.taskID, prior.generation)
	if err != nil {
		return resumeCheckpointRef{}, nil, fmt.Errorf("%w: task lookup failed: %w", ErrResumeLookupTransient, err)
	}
	if snapshot == nil || !snapshot.Found {
		return resumeCheckpointRef{}, noCheckpoint("node has no persisted nib task"), nil
	}
	candidates := resumeCheckpointCandidates(snapshot, prior)
	if len(candidates) == 0 {
		return resumeCheckpointRef{}, noCheckpoint("no checkpoint reference recorded"), nil
	}
	lastCause := ""
	for i, candidate := range candidates {
		ref, record, valid, cause, readErr := decodeResumeCheckpointCandidate(ctx, a.opts.BlobStore, candidate)
		if readErr != nil {
			return resumeCheckpointRef{}, nil, readErr
		}
		if valid {
			if err := a.resolveResumeGatekeeperProof(ctx, &ref, record, candidates[i+1:]); err != nil {
				return resumeCheckpointRef{}, nil, err
			}
			ref.BaseQCRoundBudget = resumeConfiguredQCRoundBudget(prior.workerMaxQCRounds, snapshot)
			return ref, nil, nil
		}
		lastCause = cause
	}
	return resumeCheckpointRef{}, noCheckpoint(lastCause), nil
}

func resumeCheckpointCandidates(snapshot *task.GetTaskResp, prior resumeFailedNodePrior) []resumeCheckpointCandidate {
	watermark := nibcheckpoint.Candidate{
		Seq: snapshot.CheckpointSeq, Digest: snapshot.CheckpointDigest, BlobKey: snapshot.CheckpointBlobKey,
	}
	history := make([]nibcheckpoint.Candidate, 0, len(snapshot.CheckpointHistory))
	for _, ref := range snapshot.CheckpointHistory {
		history = append(history, nibcheckpoint.Candidate{Seq: ref.Seq, Digest: ref.OutcomeDigest, BlobKey: ref.BlobKey})
	}
	ordered := nibcheckpoint.OrderedCandidates(watermark, history, nibcheckpoint.Candidate{
		Seq: prior.inheritedSeq, Digest: prior.inheritedDigest, BlobKey: prior.inheritedBlobKey,
	})
	scopes := make(map[string]artifactAttemptScope, len(snapshot.CheckpointHistory))
	for _, ref := range snapshot.CheckpointHistory {
		key := strings.TrimSpace(ref.BlobKey) + "|" + strings.TrimSpace(ref.OutcomeDigest)
		scopes[key] = artifactAttemptScope{generation: ref.Generation, attempt: ref.Attempt}
	}
	out := make([]resumeCheckpointCandidate, 0, len(ordered))
	for _, c := range ordered {
		scope := scopes[strings.TrimSpace(c.BlobKey)+"|"+strings.TrimSpace(c.Digest)]
		out = append(out, resumeCheckpointCandidate{
			Seq: c.Seq, Digest: c.Digest, BlobKey: c.BlobKey,
			Generation: scope.generation, Attempt: scope.attempt,
		})
	}
	return out
}

func (rec *nodeStateRecord) inheritedCheckpointSourceSeq() uint64 {
	if rec.InheritedCheckpointActorSeq != 0 {
		return rec.InheritedCheckpointActorSeq
	}
	return rec.InheritedCheckpointSeq // Older persisted state has only the diary ordinal.
}

// A scoped worker may not be able to read legacy sidecars. The actor validates
// proof while it still has the source watermark and dispatches it with the
// digest-bound checkpoint it belongs to.
func (a *RunActor) resolveResumeGatekeeperProof(ctx context.Context, ref *resumeCheckpointRef, record checkpoint.CheckpointRecord, older []resumeCheckpointCandidate) error {
	sha, _, ok := checkpoint.ValidatePromotableRecord(record)
	if !ok || ref.gatekeeperTree != "" {
		return nil
	}
	tree, err := a.findCheckpointGatekeeperProof(ctx, *ref, older, sha)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrResumeLookupTransient, err)
	}
	ref.gatekeeperTree = tree
	return nil
}

func decodeResumeCheckpointCandidate(ctx context.Context, store blob.Store, candidate resumeCheckpointCandidate) (resumeCheckpointRef, checkpoint.CheckpointRecord, bool, string, error) {
	key := strings.TrimSpace(candidate.BlobKey)
	digest := strings.TrimSpace(candidate.Digest)
	if key == "" || digest == "" {
		return resumeCheckpointRef{}, checkpoint.CheckpointRecord{}, false, "checkpoint blob reference is incomplete", nil
	}
	ref := resumeCheckpointRef{
		Seq: candidate.Seq, actorSeq: candidate.Seq, Digest: digest, BlobKey: key,
		Generation: candidate.Generation, Attempt: candidate.Attempt,
	}
	if store == nil {
		return ref, checkpoint.CheckpointRecord{}, true, "", nil
	}
	reader, _, err := store.Get(ctx, key, digest)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) || errors.Is(err, blob.ErrDigestMismatch) {
			return resumeCheckpointRef{}, checkpoint.CheckpointRecord{}, false, "checkpoint blob is missing or corrupt", nil
		}
		return resumeCheckpointRef{}, checkpoint.CheckpointRecord{}, false, "", fmt.Errorf("%w: checkpoint blob lookup failed: %w", ErrResumeLookupTransient, err)
	}
	data, readErr := io.ReadAll(io.LimitReader(reader, maxResumeCheckpointBlobBytes+1))
	_ = reader.Close()
	if readErr != nil {
		if errors.Is(readErr, blob.ErrNotFound) || errors.Is(readErr, blob.ErrDigestMismatch) {
			return resumeCheckpointRef{}, checkpoint.CheckpointRecord{}, false, "checkpoint blob is missing or corrupt", nil
		}
		return resumeCheckpointRef{}, checkpoint.CheckpointRecord{}, false, "", fmt.Errorf("%w: checkpoint blob read failed: %w", ErrResumeLookupTransient, readErr)
	}
	if len(data) > maxResumeCheckpointBlobBytes {
		return resumeCheckpointRef{}, checkpoint.CheckpointRecord{}, false, "checkpoint blob exceeds size limit", nil
	}
	if nibcheckpoint.IsLifecycleMarker(data) {
		return resumeCheckpointRef{}, checkpoint.CheckpointRecord{}, false, "latest checkpoint reference is a worker lifecycle marker", nil
	}
	var record checkpoint.CheckpointRecord
	if parseErr := json.Unmarshal(data, &record); parseErr == nil {
		if record.Seq == 0 || record.Status != checkpoint.StatusComplete {
			return resumeCheckpointRef{}, checkpoint.CheckpointRecord{}, false, "checkpoint record is not a completed checkpoint", nil
		}
		// The task watermark is the worker's per-generation nib checkpoint sequence, which resets
		// when a new generation starts. The decoded record's ordinal is authoritative across resumes.
		ref.Seq = record.Seq
		ref.gatekeeperTree = runner.GatekeeperTreeFromMirror(data, record)
		if consumed, ok := coresession.QCLedgerSnapshotCurrentRound(record.QCLedgerSnapshot); ok {
			ref.ConsumedQCRound = consumed
		}
		return ref, record, true, "", nil
	}
	return resumeCheckpointRef{}, checkpoint.CheckpointRecord{}, false, "checkpoint blob is unreadable", nil
}

func resumeConfiguredQCRoundBudget(cached int, snapshot *task.GetTaskResp) int {
	if cached > 0 {
		return cached
	}
	if snapshot != nil {
		if payload, err := runner.DecodeSofaWorkerTaskPayload(snapshot.Spec.Payload); err == nil &&
			payload.Worker.QC != nil && payload.Worker.QC.MaxQCRounds > 0 {
			return payload.Worker.QC.MaxQCRounds
		}
	}
	return workerMaxQCRoundsFromRaw(nil)
}

func (a *RunActor) finishResumeFailedNode(
	ctx context.Context,
	st persistedRunState,
	addr string,
	checkpoint resumeCheckpointRef,
	generation uint64,
	qcRoundBudget int,
	guidanceID string,
) (*ResumeFailedNodeResp, error) {
	if a.isAsyncMode() {
		a.scheduleAsyncResume(ctx, addr)
		return &ResumeFailedNodeResp{
			Accepted:      true,
			RunID:         st.RunID,
			NodeAddr:      addr,
			Status:        StatusQueuedSlot,
			Generation:    generation,
			QCRoundBudget: qcRoundBudget,
			GuidanceID:    guidanceID,
			CheckpointRef: checkpoint.BlobKey,
			RunStatus:     st.Status,
		}, nil
	}
	a.ensureReconcileReminder(ctx)
	recResp, err := a.Reconcile(ctx, &ReconcileReq{Reason: "resume-failed:" + addr})
	if err != nil {
		return nil, err
	}
	runStatus := st.Status
	if recResp != nil {
		runStatus = recResp.Status
	}
	return &ResumeFailedNodeResp{
		Accepted:      true,
		RunID:         st.RunID,
		NodeAddr:      addr,
		Status:        StatusQueuedSlot,
		Generation:    generation,
		QCRoundBudget: qcRoundBudget,
		GuidanceID:    guidanceID,
		CheckpointRef: checkpoint.BlobKey,
		RunStatus:     runStatus,
	}, nil
}

func (a *RunActor) scheduleAsyncResume(ctx context.Context, addr string) {
	if a.opts.ReminderScheduler != nil && a.ID() != "" {
		reminderCtx, cancelReminder := protocol.NewStepContext(
			context.WithoutCancel(ctx),
			protocol.DefaultFastActorRPCTimeout,
		)
		_ = a.opts.ReminderScheduler.EnsureReconcileReminder(
			reminderCtx,
			RunActorType,
			a.ID(),
			a.opts.ReconcileReminder,
			protocol.DefaultRelayWakeDelay,
			a.opts.ReconcileInterval,
		)
		cancelReminder()
	}
	a.wakeReconcileAsync(context.WithoutCancel(ctx), "resume-failed:"+addr)
}

// systemPausedRerunResp returns a structured refusal when the durable global pause lock is active.
func (a *RunActor) systemPausedRerunResp(ctx context.Context) (*RerunNodeResp, error) {
	gateResp, gateErr := a.systemPauseGate(ctx)
	if gateErr != nil {
		return nil, gateErr
	}
	if gateResp == nil || !gateResp.Paused {
		return nil, nil
	}
	status := RunStatus("")
	a.mu.Lock()
	if cur, ok, err := a.loadStateLocked(ctx); err == nil && ok {
		status = cur.Status
	}
	a.mu.Unlock()
	return &RerunNodeResp{
		Accepted:     false,
		RunStatus:    status,
		ErrorCode:    ErrCodeSystemPaused,
		ErrorMessage: "system is globally paused; resume the system before rerunning nodes",
	}, nil
}

// RerunNode cascades epoch++ resets across NodeAddr and its transitive downstream subgraph.
// A rerun is refused with ErrCodeConflict (ErrRunConflict, HTTP 409) only when the target or one
// of its transitive downstream nodes was CONFIRMED merged into an external branch (a `github_pr`
// trap observing a human-merged pull request): that commit is already published outside the Run,
// so diverging from it would silently overwrite released work and is irreversible.
// Merges into the Run-exclusive managed branch are always rerunnable — downstream merge nodes are
// cancelled via CancelByRun and reset through resetMergeRecordForCascade (MergeEpoch++) so a rerun
// under the same SourceEpoch or a new epoch is never swallowed by stale-ticket idempotency.
func (a *RunActor) RerunNode(ctx context.Context, req *RerunNodeReq) (*RerunNodeResp, error) {
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	if req == nil || strings.TrimSpace(req.NodeAddr) == "" {
		return &RerunNodeResp{Accepted: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: "node_addr is required"}, nil
	}
	if pausedResp, err := a.systemPausedRerunResp(ctx); err != nil || pausedResp != nil {
		return pausedResp, err
	}

	a.mu.Lock()
	st, loaded, badResp, err := a.prepareRerunNodeLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if badResp != nil {
		a.mu.Unlock()
		return badResp, nil
	}
	priorRunStatus := st.Status

	targetAddr := strings.TrimSpace(req.NodeAddr)
	if _, ok := st.Nodes[targetAddr]; !ok {
		status := st.Status
		a.mu.Unlock()
		return &RerunNodeResp{
			Accepted:     false,
			RunStatus:    status,
			ErrorCode:    ErrCodeNotFound,
			ErrorMessage: fmt.Sprintf("node %q not found", targetAddr),
		}, nil
	}

	beforeEpochs := captureNodeExecutionEpochs(&st)
	cancelMerges, resetNodes, forceClearBase, badResp := a.planRerunCascadeLocked(&st, loaded, targetAddr)
	if badResp != nil {
		a.mu.Unlock()
		return badResp, nil
	}
	a.prepareRerunStateLocked(&st, targetAddr, req, forceClearBase, resetNodes, cancelMerges)

	if err := a.saveStateLockedPtr(ctx, &st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	trapsNeedDrain := a.cancelSupersededRerunEffectsLocked(beforeEpochs, &st, resetNodes, a.isAsyncMode())
	a.mu.Unlock()
	if trapsNeedDrain {
		a.drainTrapCardEffects()
	}

	return a.finishRerunNode(ctx, st, targetAddr, req, forceClearBase, resetNodes, cancelMerges, priorRunStatus)
}

type nodeExecutionEpochs struct {
	current uint64
	merge   uint64
}

func captureNodeExecutionEpochs(st *persistedRunState) map[string]nodeExecutionEpochs {
	epochs := make(map[string]nodeExecutionEpochs, len(st.Nodes))
	for addr, rec := range st.Nodes {
		if rec == nil {
			continue
		}
		epochs[addr] = nodeExecutionEpochs{current: rec.CurrentEpoch, merge: rec.MergeEpoch}
	}
	return epochs
}

// cancelSupersededRerunEffectsLocked invalidates projections and trap-card leases for every node
// whose worker or merge generation advanced, plus the target reset nodes whose generation commits
// on the post-reset RPC. Caller holds a.mu.
func (a *RunActor) cancelSupersededRerunEffectsLocked(
	before map[string]nodeExecutionEpochs,
	st *persistedRunState,
	resetNodes []rerunResetTarget,
	async bool,
) bool {
	resetAddrs := make(map[string]struct{}, len(resetNodes))
	for _, target := range resetNodes {
		resetAddrs[target.Addr] = struct{}{}
	}
	needDrain := false
	for addr, rec := range st.Nodes {
		if rec == nil {
			continue
		}
		prev, existed := before[addr]
		advanced := existed && (rec.CurrentEpoch > prev.current || rec.MergeEpoch > prev.merge)
		_, isReset := resetAddrs[addr]
		if !advanced && !isReset {
			continue
		}
		a.cancelNodeProjectionAliases(rec, projectionCancelEpoch(rec))
		if (advanced && !isReset) || (isReset && async) {
			a.cancelAllTrapCardEffectsForNodeLocked(rec)
			needDrain = true
		}
	}
	return needDrain
}

// prepareRerunNodeLocked validates and loads the run state needed to plan a rerun. The caller
// holds a.mu on entry and still holds it on success; loadArchiveForRerunLocked may briefly drop it.
func (a *RunActor) prepareRerunNodeLocked(ctx context.Context) (persistedRunState, *plan.LoadedArchive, *RerunNodeResp, error) {
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return st, nil, nil, err
	}
	if !exists {
		return st, nil, rerunRunNotFoundResp(), nil
	}
	if badResp := rerunStateConflictResp(st.Status); badResp != nil {
		return st, nil, badResp, nil
	}
	if badResp := a.pendingRerunConflictResp(st); badResp != nil {
		return st, nil, badResp, nil
	}
	if badResp, err := a.rerunDivergeFenceConflictLocked(ctx, st); err != nil || badResp != nil {
		return st, nil, badResp, err
	}
	loaded, reloaded, err := a.loadArchiveForRerunLocked(ctx, &st)
	if err != nil {
		return st, nil, nil, err
	}
	if !reloaded {
		return st, loaded, nil, nil
	}
	// loadArchiveForRerunLocked returns with a.mu held after the slow path.
	st, exists, err = a.loadStateLocked(ctx)
	if err != nil {
		return st, nil, nil, err
	}
	if !exists {
		return st, nil, rerunRunNotFoundResp(), nil
	}
	if badResp := rerunStateConflictResp(st.Status); badResp != nil {
		return st, nil, badResp, nil
	}
	if badResp := a.pendingRerunConflictResp(st); badResp != nil {
		return st, nil, badResp, nil
	}
	if badResp, err := a.rerunDivergeFenceConflictLocked(ctx, st); err != nil || badResp != nil {
		return st, nil, badResp, err
	}
	return st, loaded, nil, nil
}

func (a *RunActor) rerunDivergeFenceConflictLocked(ctx context.Context, st persistedRunState) (*RerunNodeResp, error) {
	meta, err := a.divergeAdmissionFenceMetaLocked(ctx, st)
	if err != nil || meta == nil {
		return nil, err
	}
	return &RerunNodeResp{
		Accepted:     false,
		RunStatus:    st.Status,
		ErrorCode:    ErrCodeConflict,
		StableCode:   ErrCodeInvalidState,
		ErrorMessage: divergeAdmissionFenceMessage,
		ErrorMeta:    meta,
	}, nil
}

func rerunRunNotFoundResp() *RerunNodeResp {
	return &RerunNodeResp{Accepted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}
}

func rerunStateConflictResp(status RunStatus) *RerunNodeResp {
	if status != RunStatusDeleting && status != RunStatusDeleted {
		return nil
	}
	return &RerunNodeResp{
		Accepted:     false,
		RunStatus:    status,
		ErrorCode:    ErrCodeConflict,
		StableCode:   ErrCodeInvalidState,
		ErrorMessage: fmt.Sprintf("cannot rerun a node of a run in state %s", status),
		ErrorMeta:    &ErrorMeta{ActualStatus: string(status)},
	}
}

func (a *RunActor) pendingRerunConflictResp(st persistedRunState) *RerunNodeResp {
	if st.PendingRerun == nil || !a.isAsyncMode() {
		return nil
	}
	return &RerunNodeResp{
		Accepted:     false,
		RunStatus:    st.Status,
		ErrorCode:    ErrCodeConflict,
		StableCode:   ErrCodeInvalidState,
		ErrorMessage: "a previous node rerun is still being recovered",
		ErrorMeta:    &ErrorMeta{ActualStatus: string(st.Status)},
	}
}

// prepareRerunStateLocked re-opens the run and, in async mode, records the durable cascade.
func (a *RunActor) prepareRerunStateLocked(
	st *persistedRunState,
	targetAddr string,
	req *RerunNodeReq,
	forceClearBase map[string]bool,
	resetNodes []rerunResetTarget,
	cancelMerges []cancelMergeAction,
) {
	st.Status = RunStatusRunning
	st.ManualPaused = false
	st.PauseSource = ""
	st.ResumeQueued = false
	st.ResumeQueuedSource = ""
	st.ResumeQueuedGeneration = 0
	st.PauseGraceDeadline = time.Time{}
	st.ForcePause = false
	st.PausedAt = time.Time{}
	st.ErrorMessage = ""
	st.Outputs = make(map[string]EvaluatedOutput)
	if !a.isAsyncMode() {
		return
	}
	st.RerunSequence++
	st.PendingRerun = buildPendingRerunCascade(
		st.RerunSequence,
		targetAddr,
		req,
		forceClearBase,
		resetNodes,
		cancelMerges,
	)
	advancePendingRerunEpochsLocked(st, st.PendingRerun)
}

func (a *RunActor) finishRerunNode(
	ctx context.Context,
	st persistedRunState,
	targetAddr string,
	req *RerunNodeReq,
	forceClearBase map[string]bool,
	resetNodes []rerunResetTarget,
	cancelMerges []cancelMergeAction,
	priorRunStatus RunStatus,
) (*RerunNodeResp, error) {
	if a.isAsyncMode() {
		a.scheduleAsyncRerun(ctx, targetAddr)
		return &RerunNodeResp{
			Accepted:  true,
			RunStatus: RunStatusRunning,
		}, nil
	}

	a.applyRerunNodeResets(ctx, st, targetAddr, req, forceClearBase, resetNodes, cancelMerges)
	a.mu.Lock()
	if latest, ok, loadErr := a.loadStateLocked(ctx); loadErr == nil && ok {
		st = latest
	}
	a.mu.Unlock()
	if priorRunStatus != st.Status {
		a.syncOperatorAndEvents(ctx, st)
	} else if a.opts.OperatorIndex != nil {
		_ = a.upsertOperatorRunChecked(ctx, st)
	}

	a.ensureReconcileReminder(ctx)
	recResp, err := a.Reconcile(ctx, &ReconcileReq{Reason: "rerun:" + targetAddr})
	if err != nil {
		return nil, err
	}
	return &RerunNodeResp{
		Accepted:  true,
		RunStatus: recResp.Status,
	}, nil
}

func (a *RunActor) scheduleAsyncRerun(ctx context.Context, targetAddr string) {
	if a.opts.ReminderScheduler != nil && a.ID() != "" {
		reminderCtx, cancelReminder := protocol.NewStepContext(
			context.WithoutCancel(ctx),
			protocol.DefaultFastActorRPCTimeout,
		)
		_ = a.opts.ReminderScheduler.EnsureReconcileReminder(
			reminderCtx,
			RunActorType,
			a.ID(),
			a.opts.ReconcileReminder,
			protocol.DefaultRelayWakeDelay,
			a.opts.ReconcileInterval,
		)
		cancelReminder()
	}
	a.wakeReconcileAsync(context.WithoutCancel(ctx), "rerun:"+targetAddr)
}

func buildPendingRerunCascade(
	sequence uint64,
	targetAddr string,
	req *RerunNodeReq,
	forceClearBase map[string]bool,
	resetNodes []rerunResetTarget,
	cancelMerges []cancelMergeAction,
) *pendingRerunCascade {
	pending := &pendingRerunCascade{
		Sequence:   sequence,
		TargetAddr: targetAddr,
	}
	for _, cm := range cancelMerges {
		if cm.req == nil {
			continue
		}
		pending.CancelMerges = append(pending.CancelMerges, pendingRerunCancel{
			RepoURL:      cm.repoURL,
			TargetBranch: cm.targetBranch,
			Request:      *cm.req,
		})
	}
	for _, target := range resetNodes {
		addr := target.Addr
		reason := ""
		clearConversation := false
		if addr == targetAddr {
			reason = req.Reason
			clearConversation = req.ClearConversation
		}
		pending.ResetNodes = append(pending.ResetNodes, pendingRerunReset{
			NodeAddr:          addr,
			NibTaskID:         target.NibTaskID,
			NibGeneration:     target.NibGeneration,
			NibControlVersion: target.NibControlVersion,
			Request: ResetForRerunReq{
				ClearBaseSHA:       addr != targetAddr || forceClearBase[addr],
				ClearInterjections: true,
				ClearConversation:  clearConversation,
				Reason:             reason,
				RerunSequence:      sequence,
			},
		})
	}
	return pending
}

func advancePendingRerunEpochsLocked(st *persistedRunState, pending *pendingRerunCascade) {
	if st == nil || pending == nil {
		return
	}
	for _, action := range pending.ResetNodes {
		if rec := st.Nodes[action.NodeAddr]; rec != nil {
			prevEpoch := rec.CurrentEpoch
			rec.CurrentEpoch++
			rec.RerunEventFloor = rec.CurrentEpoch
			carryWritablePathGrantsAcrossEpoch(rec, prevEpoch, rec.CurrentEpoch)
		}
	}
}

func rerunEventFenceRejects(st *persistedRunState, nodeAddr string, epoch uint64) bool {
	if st == nil || epoch == 0 {
		return false
	}
	rec := st.Nodes[nodeAddr]
	if rec == nil || rec.RerunEventFloor == 0 {
		return false
	}
	if st.PendingRerun != nil && slices.ContainsFunc(st.PendingRerun.ResetNodes, func(action pendingRerunReset) bool {
		return action.NodeAddr == nodeAddr
	}) {
		return true
	}
	return epoch < rec.RerunEventFloor
}

// loadArchiveForRerunLocked attempts the no-RPC archive cache first and falls back to the loaded
// archive outside the lock. A non-nil error accompanied by a non-nil loaded archive means the
// caller must reload state; a nil loaded means the archive itself is unavailable.
func (a *RunActor) loadArchiveForRerunLocked(ctx context.Context, st *persistedRunState) (*plan.LoadedArchive, bool, error) {
	loaded, err := a.ensureArchiveLoadedNoLockHint(st)
	if err == nil {
		return loaded, false, nil
	}
	snapshot := *st
	// The slow archive load must run outside the actor lock so it cannot stall a state read.
	a.mu.Unlock()
	loaded, err = a.ensureArchiveLoaded(ctx, snapshot)
	a.mu.Lock()
	return loaded, true, err
}

// planRerunCascadeLocked rewinds the target, its downstream nodes and a serialized slice suffix.
func (a *RunActor) planRerunCascadeLocked(st *persistedRunState, loaded *plan.LoadedArchive, targetAddr string) ([]cancelMergeAction, []rerunResetTarget, map[string]bool, *RerunNodeResp) {
	// A serialized_worker slice rerun keeps every earlier slice EXACTLY as published and resets
	// every later slice, so the strict rolling chain re-serializes from the new output.
	sliceParent, _, isSlice := serializedSliceTarget(st, targetAddr)
	forceClearBase := map[string]bool{}
	affected := append([]string{targetAddr}, collectDownstreamNodes(loaded.Plan, st, targetAddr)...)
	if isSlice {
		forceClearBase[targetAddr] = true
		if parent, _, suffix := serializedSliceSuffix(st, targetAddr); parent != nil {
			sliceParent = parent
			affected = append(affected, suffix...)
		}
	}
	if !forceClearBase[targetAddr] && loaded != nil && rerunTargetHasStaleMergeReworkBase(st, loaded.Plan, targetAddr) {
		forceClearBase[targetAddr] = true
	}
	if msg := externalMergeRefusal(st, affected, nil); msg != "" {
		return nil, nil, nil, &RerunNodeResp{
			Accepted:     false,
			RunStatus:    st.Status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: msg,
			ErrorMeta:    &ErrorMeta{ActualStatus: string(st.Status)},
		}
	}

	var cancelMerges []cancelMergeAction
	var resetNodes []rerunResetTarget
	for _, addr := range affected {
		cancel, reset := a.resetRerunCascadeRecordLocked(st, addr, targetAddr, forceClearBase)
		cancelMerges = append(cancelMerges, cancel...)
		resetNodes = append(resetNodes, reset...)
	}
	invalidateRerunPendingTrapCardsLocked(st, affected, resetNodes, a.opts.Clock())
	if isSlice && sliceParent != nil {
		updateDynamicAggregateStatus(st, sliceParent)
	}
	return cancelMerges, resetNodes, forceClearBase, nil
}

// invalidateRerunPendingTrapCardsLocked durably supersedes trap cards owned by every worker and
// merge host reset by the rerun cascade, inside the same locked save transaction that bumps their
// epochs. Without this, an old closed-PR or human-trap card could survive the reset and bind to a
// later epoch's step at the same address.
func invalidateRerunPendingTrapCardsLocked(st *persistedRunState, affected []string, resetNodes []rerunResetTarget, now time.Time) {
	if st == nil {
		return
	}
	resetAddrs := make([]string, 0, len(resetNodes))
	for _, target := range resetNodes {
		resetAddrs = append(resetAddrs, target.Addr)
	}
	seen := make(map[string]struct{}, len(affected)+len(resetAddrs))
	for _, addr := range slices.Concat(affected, resetAddrs) {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			continue
		}
		if _, ok := seen[addr]; ok {
			continue
		}
		seen[addr] = struct{}{}
		target := addr
		if rec := findNodeRecord(st, addr); rec != nil && strings.TrimSpace(rec.CanonicalAddress) != "" {
			target = strings.TrimSpace(rec.CanonicalAddress)
		}
		invalidatePendingTrapCardsForNodeLocked(st, target, decisionSupersededNodeLeftWaitingHuman, now)
	}
}

func (a *RunActor) resetRerunCascadeRecordLocked(st *persistedRunState, addr, targetAddr string, forceClearBase map[string]bool) ([]cancelMergeAction, []rerunResetTarget) {
	if strings.HasSuffix(addr, "::outputs") {
		modAddr := strings.TrimSuffix(addr, "::outputs")
		if modRec := st.Nodes[modAddr]; modRec != nil && modRec.Kind == "module" {
			modRec.Status = StatusPending
			modRec.ModuleOutputs = nil
			modRec.ErrorMessage = ""
		}
		return nil, nil
	}
	rec := st.Nodes[addr]
	if rec == nil {
		return nil, nil
	}
	switch rec.Kind {
	case "merge":
		return cancelMergeForRerun(st, rec, addr, targetAddr), nil
	case "dynamic_worker":
		var reset []rerunResetTarget
		resetDynamicParentForRerunCascade(st, rec, &reset)
		return nil, reset
	case "serialized_worker":
		var reset []rerunResetTarget
		resetSerializedParentForRerunCascade(st, rec, &reset)
		return nil, reset
	case "module":
		resetModuleRecordForCascade(rec)
	case "worker":
		reset := resetWorkerForRerun(st, rec, addr, targetAddr, forceClearBase)
		if a.opts.NodeController == nil && !a.isAsyncMode() && rec.Generation > rec.CurrentEpoch {
			prevEpoch := rec.CurrentEpoch
			rec.CurrentEpoch = rec.Generation
			rec.RerunEventFloor = rec.CurrentEpoch
			carryWritablePathGrantsAcrossEpoch(rec, prevEpoch, rec.CurrentEpoch)
		}
		return nil, reset
	}
	return nil, nil
}

func cancelMergeForRerun(st *persistedRunState, rec *nodeStateRecord, addr, targetAddr string) []cancelMergeAction {
	var out []cancelMergeAction
	if rec.RepoURL != "" && rec.TargetBranch != "" {
		out = append(out, cancelMergeAction{
			repoURL:      rec.RepoURL,
			targetBranch: rec.TargetBranch,
			req: &mergeapi.CancelByRunReq{
				RunID:         st.RunID,
				MergeNodeAddr: addr,
				Reason:        "rerun:" + targetAddr,
			},
		})
	}
	resetMergeRecordForCascade(rec)
	return out
}

func resetWorkerForRerun(st *persistedRunState, rec *nodeStateRecord, addr, targetAddr string, forceClearBase map[string]bool) []rerunResetTarget {
	target := captureNibRerunResetTarget(st.RunID, addr, rec)
	clearBase := addr != targetAddr || forceClearBase[addr]
	grants, grantEpoch := captureActiveWritablePathGrants(rec)
	resetWorkerRecordForCascade(rec, clearBase)
	restoreWritablePathGrants(rec, grants, grantEpoch)
	if addr != targetAddr {
		// Later slices must forget their published pair: reconcile re-dispatches them
		// serially from the predecessor's NEW output.
		rec.WorkBranch = ""
	}
	if rec.ParentDynamicAddr != "" {
		if dyn := st.Nodes[rec.ParentDynamicAddr]; dyn != nil {
			updateDynamicAggregateStatus(st, dyn)
		}
	}
	return []rerunResetTarget{target}
}

func resetDynamicParentForRerunCascade(st *persistedRunState, dynRec *nodeStateRecord, resetTargets *[]rerunResetTarget) {
	recordParentChildGenerationFloors(st, dynRec)
	*resetTargets = append(*resetTargets, captureCascadeNibResetTargets(st, dynRec)...)
	var addresses []string
	resetDynamicParentForCascade(st, dynRec, &addresses)
}

func resetSerializedParentForRerunCascade(st *persistedRunState, rec *nodeStateRecord, resetTargets *[]rerunResetTarget) {
	recordParentChildGenerationFloors(st, rec)
	*resetTargets = append(*resetTargets, captureCascadeNibResetTargets(st, rec)...)
	var addresses []string
	resetSerializedParentForCascade(st, rec, &addresses)
}

// recordParentChildGenerationFloors persists the generation floor for every nib-owned child
// removed by a parent rerun cascade, so re-expansion advances past the canceled identity.
func recordParentChildGenerationFloors(st *persistedRunState, rec *nodeStateRecord) {
	for _, k := range rec.DynamicKeys {
		instAddr := dynamicInstanceCanon(rec.CanonicalAddress, k)
		inst := st.Nodes[instAddr]
		if inst == nil || (inst.TaskID == "" && inst.Generation == 0 && inst.IssuedAt.IsZero()) {
			continue
		}
		nextGeneration := nibNodeGeneration(inst) + 1
		if rec.ChildGenerationFloor == nil {
			rec.ChildGenerationFloor = make(map[string]uint64)
		}
		if nextGeneration > rec.ChildGenerationFloor[instAddr] {
			rec.ChildGenerationFloor[instAddr] = nextGeneration
		}
	}
}

func captureCascadeNibResetTargets(st *persistedRunState, rec *nodeStateRecord) []rerunResetTarget {
	targets := make([]rerunResetTarget, 0, len(rec.DynamicKeys))
	for _, k := range rec.DynamicKeys {
		instAddr := dynamicInstanceCanon(rec.CanonicalAddress, k)
		if inst := st.Nodes[instAddr]; inst != nil {
			targets = append(targets, captureNibRerunResetTarget(st.RunID, instAddr, inst))
		}
	}
	return targets
}

// captureNibRerunResetTarget snapshots the superseded nib task identity before a rerun reset
// advances the worker generation and clears its current task fields.
func captureNibRerunResetTarget(runID, addr string, rec *nodeStateRecord) rerunResetTarget {
	target := rerunResetTarget{Addr: addr}
	if rec == nil {
		return target
	}
	if rec.TaskID == "" && rec.Generation == 0 && rec.IssuedAt.IsZero() {
		return target
	}
	generation := nibNodeGeneration(rec)
	taskID := strings.TrimSpace(rec.TaskID)
	if taskID == "" {
		canon := strings.TrimSpace(rec.CanonicalAddress)
		if canon == "" {
			canon = addr
		}
		taskID = nibTaskID(runID, canon, NibTaskRoleWorker, generation)
	}
	target.NibTaskID = taskID
	target.NibGeneration = generation
	target.NibControlVersion = rec.ControlVersion + 1
	return target
}

// applyRerunNodeResets runs the outside-the-lock cancel/reset RPCs and mirror cleanup.
func (a *RunActor) applyRerunNodeResets(
	ctx context.Context,
	st persistedRunState,
	targetAddr string,
	req *RerunNodeReq,
	forceClearBase map[string]bool,
	resetNodes []rerunResetTarget,
	cancelMerges []cancelMergeAction,
) {
	for _, cm := range cancelMerges {
		_, _ = a.opts.MergeController.CancelByRun(ctx, cm.repoURL, cm.targetBranch, cm.req)
	}
	for _, target := range resetNodes {
		addr := target.Addr
		// Reason and ClearConversation are operator intents aimed at the requested node only; a
		// cascaded sibling must never inherit them or the same divider would be recorded N times.
		reason := ""
		clearConversation := false
		if addr == targetAddr {
			reason = req.Reason
			clearConversation = req.ClearConversation
		}
		if a.opts.NodeController != nil {
			resp, rErr := a.opts.NodeController.ResetForRerun(ctx, st.RunID, addr, &ResetForRerunReq{
				ClearBaseSHA:       addr != targetAddr || forceClearBase[addr],
				ClearInterjections: true,
				ClearConversation:  clearConversation,
				Reason:             reason,
			})
			if rErr == nil && resp != nil {
				a.updateNodeEpochFromRPC(ctx, addr, resp.Epoch, StatusPending)
			}
		} else if strings.TrimSpace(target.NibTaskID) != "" {
			_ = a.cancelSupersededNibTask(ctx, targetAddr, pendingRerunReset{
				NodeAddr:          addr,
				NibTaskID:         target.NibTaskID,
				NibGeneration:     target.NibGeneration,
				NibControlVersion: target.NibControlVersion,
			})
		}
		a.supersedeTrapCardEffectsForNode(ctx, st.RunID, addr)
		a.clearAfterStepsMirror(ctx, st, addr)
	}
}

// WakeFailedNode re-opens one FAILED node without touching its failed siblings. The wake is
// non-destructive and epoch-fenced: the node keeps its checkpoint history and QC ledger, opens a
// fresh epoch through the same human-wake path as a board message, and the Run only returns to
// RUNNING once that node-side wake has been accepted. A manually paused Run stays paused, because
// the pause is the operator's strongest statement and a node event must never override it.
func (a *RunActor) WakeFailedNode(ctx context.Context, req *WakeFailedNodeReq) (*WakeFailedNodeResp, error) {
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	if req == nil {
		return &WakeFailedNodeResp{Accepted: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: "wake request is nil"}, nil
	}
	addr := strings.TrimSpace(req.NodeAddr)
	if req.ClearConversation {
		// Clearing the board is a destructive rerun, not a failed-node recovery: routing it here would
		// silently discard the conversation that explains why the node failed.
		return &WakeFailedNodeResp{
			Accepted:     false,
			ErrorCode:    ErrCodeInvalidInput,
			ErrorMessage: "a failed-node wake never clears the conversation; use RerunNode with clear_conversation to start over",
		}, nil
	}

	a.mu.Lock()
	st, rec, badResp, err := a.loadWakeFailedStateLocked(ctx, req, addr)
	if err != nil || badResp != nil {
		a.mu.Unlock()
		return badResp, err
	}
	runID := st.RunID
	priorStatus := st.Status
	a.mu.Unlock()

	// The node-side wake comes first and is the only mutation until it is accepted: EnqueueInterjection
	// records the operator reason on the board and lets the node open a fresh epoch without clearing
	// checkpoints or the QC ledger. RunPaused carries an operator pause the Run cannot see (a node-level
	// pause), so the actor records the message instead of dispatching it.
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = fmt.Sprintf("Operator woke failed node %s for a fresh attempt.", addr)
	}
	wokenEpoch, badResp, err := wakeFailedNodeInterjection(ctx, a.opts.NodeController, runID, addr, reason, rec, priorStatus)
	if err != nil || badResp != nil {
		return badResp, err
	}

	// EnqueueInterjection delivers the node's queued notifications and dispatches synchronously, so an
	// authoritative RUNNING — or a fresh FAILED from a turn that failed immediately — can already have
	// reached the Run for this epoch. The synthetic QUEUED_SLOT below only covers a wake that produced
	// no notification of its own; publishing it over an authoritative status would regress the read
	// model to QUEUED_SLOT or silently re-open a node that just failed again.
	if !a.nodeMirrorMovedSince(ctx, addr, rec.CurrentEpoch, rec.Status) {
		if err := a.advanceNibGenerationOnWake(ctx, addr, rec.CurrentEpoch, rec.Status); err != nil {
			return nil, err
		}
		badResp, err := a.publishSyntheticWake(ctx, runID, addr, rec, wokenEpoch, priorStatus)
		if err != nil || badResp != nil {
			return badResp, err
		}
	}

	a.mu.Lock()
	runStatus := st.Status
	nodeStatus := StatusQueuedSlot
	if latestState, ok, loadErr := a.loadStateLocked(ctx); loadErr == nil && ok {
		runStatus = latestState.Status
		if latest, ok := latestState.Nodes[addr]; ok {
			nodeStatus = latest.Status
		}
	}
	a.mu.Unlock()

	return &WakeFailedNodeResp{
		Accepted:   true,
		RunStatus:  runStatus,
		NodeStatus: nodeStatus,
		Epoch:      wokenEpoch,
	}, nil
}

// advanceNibGenerationOnWake gives a woken failed node a fresh nib generation so the next
// dispatch never re-adopts the failed attempt's terminal receipt.
func (a *RunActor) advanceNibGenerationOnWake(ctx context.Context, addr string, epoch uint64, status NodeStatus) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok {
		return err
	}
	rec := cur.Nodes[addr]
	if rec == nil || rec.CurrentEpoch != epoch || rec.Status != status {
		return nil
	}
	if rec.TaskID == "" && rec.Generation == 0 && rec.IssuedAt.IsZero() {
		return nil
	}
	bumpNibTaskGenerationIfOwned(rec)
	return a.saveStateLocked(ctx, cur)
}

// loadWakeFailedStateLocked validates that addr may be woken. Caller holds a.mu.
func (a *RunActor) loadWakeFailedStateLocked(ctx context.Context, req *WakeFailedNodeReq, addr string) (persistedRunState, *nodeStateRecord, *WakeFailedNodeResp, error) {
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return persistedRunState{}, nil, nil, err
	}
	if !exists {
		return persistedRunState{}, nil, &WakeFailedNodeResp{Accepted: false, RunStatus: RunStatusFailed, ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if st.Status == RunStatusDeleting || st.Status == RunStatusDeleted {
		status := st.Status
		return st, nil, &WakeFailedNodeResp{
			Accepted:     false,
			RunStatus:    status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: fmt.Sprintf("cannot wake a node of a run in state %s", status),
			ErrorMeta:    &ErrorMeta{ActualStatus: string(status)},
		}, nil
	}
	rec, ok := st.Nodes[addr]
	if !ok {
		return st, nil, &WakeFailedNodeResp{Accepted: false, RunStatus: st.Status, ErrorCode: ErrCodeNotFound, ErrorMessage: "node not found"}, nil
	}
	if fenceMeta, fenceErr := a.divergeAdmissionFenceMetaLocked(ctx, st); fenceErr != nil {
		return persistedRunState{}, nil, nil, fenceErr
	} else if fenceMeta != nil {
		return st, rec, &WakeFailedNodeResp{
			Accepted:     false,
			RunStatus:    st.Status,
			NodeStatus:   rec.Status,
			Epoch:        rec.CurrentEpoch,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: divergeAdmissionFenceMessage,
			ErrorMeta:    fenceMeta,
		}, nil
	}
	if req.Epoch != 0 && req.Epoch != rec.CurrentEpoch {
		expected, actual := req.Epoch, rec.CurrentEpoch
		return st, rec, &WakeFailedNodeResp{
			Accepted:     false,
			StaleEpoch:   true,
			RunStatus:    st.Status,
			NodeStatus:   rec.Status,
			Epoch:        rec.CurrentEpoch,
			ErrorCode:    ErrCodeStaleEpoch,
			StableCode:   ErrCodeStaleGeneration,
			ErrorMessage: "stale node epoch",
			ErrorMeta: &ErrorMeta{
				ExpectedGeneration: &expected,
				ActualGeneration:   &actual,
				ActualStatus:       string(rec.Status),
			},
		}, nil
	}
	if st.ManualPaused {
		return st, rec, &WakeFailedNodeResp{
			Accepted:     false,
			RunStatus:    st.Status,
			NodeStatus:   rec.Status,
			Epoch:        rec.CurrentEpoch,
			ErrorCode:    ErrCodeInvalidState,
			ErrorMessage: "run is manually paused; resume it before waking a failed node",
		}, nil
	}
	if rec.Status != StatusFailed {
		return st, rec, &WakeFailedNodeResp{
			Accepted:     false,
			RunStatus:    st.Status,
			NodeStatus:   rec.Status,
			Epoch:        rec.CurrentEpoch,
			ErrorCode:    ErrCodeInvalidState,
			ErrorMessage: fmt.Sprintf("node %s is %s, only FAILED nodes can be woken", addr, rec.Status),
		}, nil
	}
	return st, rec, nil, nil
}

// wakeFailedNodeInterjection asks the NodeActor for a fresh epoch and validates that it moved.
func wakeFailedNodeInterjection(
	ctx context.Context,
	controller NodeController,
	runID, addr, reason string,
	rec *nodeStateRecord,
	priorStatus RunStatus,
) (uint64, *WakeFailedNodeResp, error) {
	enq, enqErr := controller.EnqueueInterjection(ctx, runID, addr, &EnqueueInterjectionReq{
		Message:   reason,
		RunPaused: false,
	})
	if enqErr != nil {
		return 0, &WakeFailedNodeResp{ //nolint:nilerr // node interjection failures are surfaced in the RPC response
			Accepted:     false,
			RunStatus:    priorStatus,
			NodeStatus:   rec.Status,
			Epoch:        rec.CurrentEpoch,
			ErrorCode:    ErrCodeInvalidState,
			ErrorMessage: enqErr.Error(),
		}, nil
	}
	// A rejected or record-only wake leaves the node in its old epoch. Publishing RUNNING anyway would
	// claim a recovery that never happened, so the transition is refused unless the node moved.
	if enq == nil || enq.Epoch <= rec.CurrentEpoch {
		return 0, &WakeFailedNodeResp{
			Accepted:   false,
			RunStatus:  priorStatus,
			NodeStatus: rec.Status,
			Epoch:      rec.CurrentEpoch,
			ErrorCode:  ErrCodeInvalidState,
			ErrorMessage: fmt.Sprintf(
				"node %s stayed in epoch %d; the wake was recorded but the node was not resumed", addr, rec.CurrentEpoch),
		}, nil
	}
	return enq.Epoch, nil, nil
}

// publishSyntheticWake routes the wake through the one node-event implementation.
func (a *RunActor) publishSyntheticWake(ctx context.Context, runID, addr string, rec *nodeStateRecord, wokenEpoch uint64, priorStatus RunStatus) (*WakeFailedNodeResp, error) {
	// The Run transition runs through the one node-event implementation, so the wake can never
	// drift from the worker-driven path (manual pause, targeted revival, reconcile scheduling).
	evt, evtErr := a.OnNodeEvent(ctx, &NodeEventNotification{
		RunID:      runID,
		NodeAddr:   addr,
		Epoch:      wokenEpoch,
		Status:     StatusQueuedSlot,
		OccurredAt: time.Now().UTC(),
	})
	if evtErr != nil {
		return nil, evtErr
	}
	if evt == nil || !evt.Accepted {
		code := ErrCodeInvalidState
		if evt != nil && evt.ErrorCode != "" {
			code = evt.ErrorCode
		}
		return &WakeFailedNodeResp{
			Accepted:     false,
			StaleEpoch:   evt != nil && evt.StaleEpoch,
			RunStatus:    priorStatus,
			NodeStatus:   rec.Status,
			Epoch:        wokenEpoch,
			ErrorCode:    code,
			ErrorMessage: "the node-event transition rejected the wake",
		}, nil
	}

	// An already-RUNNING Run keeps its status, so the shared transition does not schedule the
	// recovered node on its own; the retry still has to be dispatched.
	if evt.RunStatus == priorStatus {
		a.ensureReconcileReminder(ctx)
		if _, recErr := a.Reconcile(ctx, &ReconcileReq{Reason: "wake_failed:" + addr}); recErr != nil {
			return nil, recErr
		}
	}
	return nil, nil
}

// nodeMirrorMovedSince reports whether the Run already mirrors a state other than the pre-wake
// (epoch, status) pair for the node, i.e. an authoritative node notification superseded the wake.
func (a *RunActor) nodeMirrorMovedSince(ctx context.Context, addr string, epoch uint64, status NodeStatus) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	latestState, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok {
		return false
	}
	latest, ok := latestState.Nodes[addr]
	if !ok {
		return true
	}
	return latest.CurrentEpoch != epoch || latest.Status != status
}

// NotifyNodeEvent applies one NodeEventNotification through the same targeted state machine as
// OnNodeEvent, so an explicit wake can never diverge from the worker-driven event path.
func (a *RunActor) NotifyNodeEvent(ctx context.Context, req *NotifyNodeEventReq) (*OnNodeEventResp, error) {
	if req == nil || req.Notification == nil {
		return &OnNodeEventResp{Accepted: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: "notification is nil"}, nil
	}
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	return a.OnNodeEvent(ctx, req.Notification)
}

// DeleteRun fences active execution and destroys all non-preserved managed branches,
// Run BlobStore objects, Run-scoped ConfigActor entries, and the OperatorActor index entry.
//
// With NoWait the Run is durably marked DELETING, a deterministic delete reminder is armed and the
// destructive cleanup runs on a detached goroutine, so a slow delete never blocks (or gets aborted
// by) the caller. Without NoWait the cleanup runs synchronously and the caller sees the outcome; once
// DELETING is durable the same reminder is armed so an interrupted cleanup still retries.
func (a *RunActor) DeleteRun(ctx context.Context, req *DeleteRunReq) (*DeleteRunResp, error) {
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	noWait := req != nil && req.NoWait
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if !exists {
		a.mu.Unlock()
		return &DeleteRunResp{Deleted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if st.Status == RunStatusDeleted {
		// Deletion is already complete: report it idempotently and make sure no reminder survives.
		a.mu.Unlock()
		a.unregisterDeleteReminder(ctx)
		return &DeleteRunResp{Deleted: true, Status: RunStatusDeleted}, nil
	}
	if meta, fenceErr := a.divergeAdmissionFenceMetaLocked(ctx, st); fenceErr != nil {
		a.mu.Unlock()
		return nil, fenceErr
	} else if meta != nil {
		a.mu.Unlock()
		return &DeleteRunResp{
			Deleted:      false,
			Status:       st.Status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: divergeAdmissionFenceMessage,
			ErrorMeta:    meta,
		}, nil
	}
	if !noWait {
		a.mu.Unlock()
		return a.finishDelete(ctx)
	}

	st.Status = RunStatusDeleting
	st.PendingRerun = nil
	if err := a.saveStateLockedPtr(ctx, &st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.beginGitDeletionLocked(st.RunID)
	a.mu.Unlock()

	// Announce DELETING before the cleanup can announce DELETED so observers always see the
	// intermediate state, then arm the retry reminder before acknowledging the request. The
	// reminder must be armed before the cleanup starts, otherwise the cleanup could unregister it
	// and leave a zombie reminder behind.
	a.syncOperatorAndEvents(ctx, st)
	resp := &DeleteRunResp{Deleted: false, Status: RunStatusDeleting}
	if err := a.ensureDeleteReminder(ctx); err != nil {
		// The cleanup continues; only the durable retry is missing, so degrade the acknowledgement.
		resp.Warning = err.Error()
	}
	a.launchDeleteCleanup(ctx, st.RunID)
	return resp, nil
}

// launchDeleteCleanup runs the destructive cleanup detached from the caller or reminder turn.
func (a *RunActor) launchDeleteCleanup(ctx context.Context, runID string) {
	go func() {
		resp, err := a.finishDelete(context.WithoutCancel(ctx))
		if err != nil {
			slog.Warn("run: async delete failed", "run_id", runID, "error", err)
			return
		}
		if resp != nil && !resp.Deleted && strings.TrimSpace(resp.ErrorMessage) != "" {
			slog.Warn("run: async delete incomplete",
				"run_id", runID,
				"status", resp.Status,
				"error_code", resp.ErrorCode,
				"error", resp.ErrorMessage,
			)
		}
	}()
}

// loadCurrentRunStatus reads the latest persisted status without mutating state.
func (a *RunActor) loadCurrentRunStatus(ctx context.Context) RunStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return RunStatusDeleted
	}
	return st.Status
}

// finishDelete performs the destructive cleanup. It is entered by the synchronous caller, the
// detached async goroutine and the delete reminder, and the in-flight fence guarantees only one of
// them actually deletes branches, blobs and index entries at a time.
type deleteCleanupPlan struct {
	inputs  *deleteCleanupInputs
	targets []gitx.BranchTarget
	status  RunStatus
}

// prepareDeleteCleanup runs the archive load and the three planning phases outside the actor
// lock where cross-actor RPCs are required, returning the authoritative cleanup inputs.
func (a *RunActor) prepareDeleteCleanup(
	ctx context.Context, st persistedRunState, loaded *plan.LoadedArchive,
) (*deleteCleanupPlan, *DeleteRunResp, error) {
	if loaded == nil && st.PlanBlobKey != "" && a.opts.BlobStore != nil {
		loaded, _ = a.ensureArchiveLoaded(ctx, st)
	}
	a.mu.Lock()
	reloaded, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		a.mu.Unlock()
		//nolint:nilerr // DeleteRun reports an unreadable or missing run as a not-found response
		return nil, &DeleteRunResp{Deleted: false, ErrorCode: ErrCodeNotFound}, nil
	}
	// Phase 1 (locked): classify the nodes whose locally registered branches have not necessarily
	// reached this ledger yet, and build the cleanup inputs. No cross-actor RPC happens here.
	inputs := a.collectDeletePhaseInputs(&reloaded, loaded)
	a.mu.Unlock()

	// Phase 2 (unlocked): collect the branches the nodes registered locally but never delivered.
	// Pausing a RUNNING node returns its snapshot directly; a finished node is read through
	// GetNodeState. Both happen outside the lock so no node turn can deadlock on this run turn.
	collected, collectErr := a.collectDeleteRegisteredBranches(ctx, inputs)
	if collectErr != nil {
		return nil, nil, collectErr
	}

	// Phase 3 (re-locked): fold the collected branches into the authoritative ledger BEFORE cleanup
	// is planned, so no branch a node created can be orphaned by the deletion.
	a.mu.Lock()
	reloaded, exists, err = a.loadStateLocked(ctx)
	if err != nil || !exists {
		a.mu.Unlock()
		//nolint:nilerr // DeleteRun reports an unreadable or missing run as a not-found response
		return nil, &DeleteRunResp{Deleted: false, ErrorCode: ErrCodeNotFound}, nil
	}
	status, cleanupTargets, foldErr := a.foldDeleteBranchesLocked(ctx, &reloaded, inputs, collected)
	if foldErr != nil {
		a.mu.Unlock()
		return nil, nil, foldErr
	}
	a.mu.Unlock()
	return &deleteCleanupPlan{inputs: inputs, targets: cleanupTargets, status: status}, nil, nil
}

func (a *RunActor) finishDelete(ctx context.Context) (*DeleteRunResp, error) {
	if !a.deleteInFlight.CompareAndSwap(false, true) {
		return &DeleteRunResp{Deleted: false, Status: a.loadCurrentRunStatus(ctx)}, nil
	}
	defer a.deleteInFlight.Store(false)

	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if !exists {
		a.mu.Unlock()
		a.unregisterDeleteReminder(ctx)
		return &DeleteRunResp{Deleted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if st.Status == RunStatusDeleted {
		runID := st.RunID
		a.mu.Unlock()
		a.unregisterDeleteReminder(ctx)
		a.clearGitDeletionFence(runID)
		return &DeleteRunResp{Deleted: true, Status: RunStatusDeleted}, nil
	}
	if meta, fenceErr := a.divergeAdmissionFenceMetaLocked(ctx, st); fenceErr != nil {
		a.mu.Unlock()
		return nil, fenceErr
	} else if meta != nil {
		status := st.Status
		a.mu.Unlock()
		return &DeleteRunResp{
			Deleted:      false,
			Status:       status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: divergeAdmissionFenceMessage,
			ErrorMeta:    meta,
		}, nil
	}
	a.beginGitDeletionLocked(st.RunID)
	runID := st.RunID
	completed := false
	defer func() {
		if !completed {
			a.rollbackGitDeletionFenceIfRunning(context.WithoutCancel(ctx), runID)
		}
	}()
	loaded, _ := a.ensureArchiveLoadedNoLockHint(&st)
	a.mu.Unlock()
	plan, badResp, err := a.prepareDeleteCleanup(ctx, st, loaded)
	if err != nil || badResp != nil {
		return badResp, err
	}
	if err := a.waitGitDispatchesSettled(ctx, plan.inputs.runID); err != nil {
		return nil, err
	}
	deletedBranches, badResp, err := a.deleteCleanupBranches(ctx, plan.inputs, plan.targets, plan.status)
	if err != nil || badResp != nil {
		return badResp, err
	}
	a.projectionMu.Lock()
	// Mark the deletion durable before removing the OperatorIndex entry or the read-model
	// resources. If the final tombstone save fails, the durable DELETING state continues to fence
	// stale RUNNING projections and a retry can finish the remaining idempotent cleanup.
	if err := a.markRunDeleting(ctx, plan.inputs.runID); err != nil {
		a.projectionMu.Unlock()
		return nil, err
	}
	// DELETING is durable now; arm the deterministic retry reminder before any resource teardown
	// so a transient cleanup or tombstone failure cannot strand the run without a retry wake.
	_ = a.ensureDeleteReminder(ctx)
	// DELETING rejects all new after-steps mirror attempts. Waiting on mirrorMu drains any write
	// that already passed its authoritative read, so no admitted snapshot can commit after DELETED.
	drainMutex(&a.mirrorMu)
	// markRunDeleting cancelled every in-flight trap-card sink call; drain the same admission
	// fence so no admitted card can first commit after the DELETED tombstone.
	a.drainTrapCardEffects()
	if err := a.deleteRunResources(ctx, plan.inputs); err != nil {
		a.projectionMu.Unlock()
		// The run is durably DELETING; keep a retry path alive instead of stranding it.
		_ = a.ensureDeleteReminder(ctx)
		return nil, err
	}
	if err := a.markRunDeleted(ctx, plan.inputs.runID); err != nil {
		a.projectionMu.Unlock()
		// The run is durably DELETING; keep a retry path alive instead of stranding it.
		_ = a.ensureDeleteReminder(ctx)
		return nil, err
	}
	// Publish the terminal projection before tearing down reminders so observers that wait for
	// reminder cleanup cannot race ahead of the DELETED event.
	a.publishRunDeletedEvent(ctx, plan.inputs.runID)
	a.finalizeDeletedRun(ctx)
	a.clearGitDeletionFence(plan.inputs.runID)
	completed = true

	a.projectionMu.Unlock()
	return &DeleteRunResp{
		Deleted:         true,
		DeletedBranches: deletedBranches,
		Status:          RunStatusDeleted,
	}, nil
}

func (a *RunActor) publishRunDeletedEvent(ctx context.Context, runID string) {
	if a.opts.EventPublisher == nil {
		return
	}
	pubCtx, cancel := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultRelayPublishTimeout)
	defer cancel()
	err := a.opts.EventPublisher.PublishEvent(pubCtx, a.opts.PubSubName, a.opts.EventsTopic, map[string]any{
		"run_id":     runID,
		"status":     RunStatusDeleted,
		"updated_at": a.opts.Clock(),
	})
	logRunEventPublishFailure("run_deleted", runID, err)
}

type deleteCleanupInputs struct {
	toPause          []string
	toSyncState      []string
	toCancelNib      []string
	toCancel         []cancelMergeAction
	sources          []gitx.SourceRef
	protectedSources []gitx.SourceRef
	preserves        []gitx.PreserveRef
	sourceAuthByRepo map[string]git.AuthConfig
	artifactScopes   []artifactAttemptScope
	runID            string
	namespace        string
	runOverrides     map[string]string
	extractDir       string
}

// collectDeletePhaseInputs classifies nodes and builds the cleanup inputs. Caller holds a.mu.
func (a *RunActor) collectDeletePhaseInputs(st *persistedRunState, loaded *plan.LoadedArchive) *deleteCleanupInputs {
	inputs := &deleteCleanupInputs{
		sourceAuthByRepo: buildSourceAuthMap(st),
		artifactScopes:   collectRunArtifactScopes(st),
		runID:            st.RunID,
		namespace:        st.Namespace,
		runOverrides:     maps.Clone(st.RunOverrides),
		extractDir:       st.BundleExtractDir,
	}
	for canon, rec := range st.Nodes {
		if nibTaskCancelableOnDelete(rec) {
			inputs.toCancelNib = append(inputs.toCancelNib, canon)
		}
		if rec.Kind == "worker" && isNodeSlotActive(rec.Status) {
			inputs.toPause = append(inputs.toPause, canon)
			continue
		}
		if rec.Kind == "worker" && !isNodeSlotActive(rec.Status) && rec.CurrentEpoch > 0 {
			inputs.toSyncState = append(inputs.toSyncState, canon)
			continue
		}
		if rec.Kind == "merge" && rec.RepoURL != "" && rec.TargetBranch != "" {
			inputs.toCancel = append(inputs.toCancel, cancelMergeAction{
				repoURL:      rec.RepoURL,
				targetBranch: rec.TargetBranch,
				req: &mergeapi.CancelByRunReq{
					RunID:         st.RunID,
					MergeNodeAddr: canon,
					Reason:        "delete_run",
				},
			})
		}
	}
	sort.Strings(inputs.toPause)
	sort.Strings(inputs.toSyncState)
	sort.Strings(inputs.toCancelNib)

	if loaded != nil && loaded.Plan != nil {
		if evalCtx, eErr := a.buildScopeEvalContext(st, loaded.Plan, nil, ""); eErr == nil {
			_ = a.evaluatePreservesRecursive(st, loaded.Plan, nil, "", evalCtx)
		}
	}
	inputs.sources = make([]gitx.SourceRef, 0, len(st.Sources))
	for _, s := range st.Sources {
		inputs.sources = append(inputs.sources, gitx.SourceRef{URL: s.URL, Branch: s.Branch})
	}
	inputs.protectedSources = append([]gitx.SourceRef(nil), st.Ledger.ProtectedSources...)
	inputs.preserves = make([]gitx.PreserveRef, 0, len(st.EvaluatedPreserves))
	for _, p := range st.EvaluatedPreserves {
		inputs.preserves = append(inputs.preserves, p)
	}
	return inputs
}

// nibTaskCancelableOnDelete selects every owned nonterminal nib task independently of legacy slot
// activity, so parked PAUSED and WAITING_HUMAN tasks are canceled before the run disappears.
func nibTaskCancelableOnDelete(rec *nodeStateRecord) bool {
	if rec == nil || rec.Kind != "worker" ||
		rec.Status == StatusSucceeded || rec.Status == StatusFailed {
		return false
	}
	return strings.TrimSpace(rec.TaskID) != "" || nibNodeHasOutstandingDispatch(rec)
}

// drainPendingSupersededNibCancelsForDelete retires every paused nib identity superseded by a
// writable_paths refresh before the run is marked DELETED. Failures keep the durable obligation
// so the delete reminder retries rather than leaving a nonterminal task behind.
func (a *RunActor) drainPendingSupersededNibCancelsForDelete(ctx context.Context) error {
	bridge := a.nibBridge()
	for {
		a.mu.Lock()
		st, exists, err := a.loadStateLocked(ctx)
		if err != nil {
			a.mu.Unlock()
			return err
		}
		if !exists || len(st.PendingSupersededNibCancels) == 0 {
			a.mu.Unlock()
			return nil
		}
		action := st.PendingSupersededNibCancels[0]
		a.mu.Unlock()
		if bridge == nil {
			return ErrNibTaskClientMissing
		}
		if err := a.cancelSupersededNibTaskWithReason(ctx, action, "delete_run"); err != nil {
			return err
		}
		if err := a.consumePendingSupersededNibCancel(ctx, action); err != nil {
			return err
		}
	}
}

// collectDeleteRegisteredBranches gathers the branches nodes registered locally but never
// delivered, outside the actor lock.
func (a *RunActor) collectDeleteRegisteredBranches(ctx context.Context, inputs *deleteCleanupInputs) ([]RefEntry, error) {
	collected := make([]RefEntry, 0)
	if err := a.drainPendingSupersededNibCancelsForDelete(ctx); err != nil {
		return nil, err
	}
	bridge := a.nibBridge()
	if bridge != nil {
		if err := a.cancelNibTasksForDelete(ctx, bridge, inputs.toCancelNib); err != nil {
			return nil, err
		}
	} else if len(inputs.toCancelNib) > 0 {
		return nil, ErrNibTaskClientMissing
	}
	if a.opts.NodeController != nil {
		for _, canon := range inputs.toPause {
			nsResp, nsErr := a.opts.NodeController.GetNodeState(ctx, inputs.runID, canon)
			if nsErr == nil && nsResp != nil {
				collected = append(collected, nsResp.RegisteredBranches...)
			}
		}
		for _, canon := range inputs.toSyncState {
			nsResp, nsErr := a.opts.NodeController.GetNodeState(ctx, inputs.runID, canon)
			if nsErr == nil && nsResp != nil {
				collected = append(collected, nsResp.RegisteredBranches...)
			}
		}
	}
	for _, cm := range inputs.toCancel {
		_, _ = a.opts.MergeController.CancelByRun(ctx, cm.repoURL, cm.targetBranch, cm.req)
	}
	return collected, nil
}

// foldDeleteBranchesLocked records the collected branches and computes the cleanup targets.
// Cleanup uses the phase-1 snapshots of sources/preserves so the preserve evaluation performed
// before the lock was dropped is honoured.
func (a *RunActor) foldDeleteBranchesLocked(ctx context.Context, st *persistedRunState, inputs *deleteCleanupInputs, collected []RefEntry) (RunStatus, []gitx.BranchTarget, error) {
	if mergeBranchEntriesIntoLedgerLocked(st, collected) {
		if saveErr := a.saveStateLocked(ctx, *st); saveErr != nil {
			return "", nil, saveErr
		}
	}
	status := st.Status
	ledger, lErr := restoreLedger(st.Ledger)
	var cleanupTargets []gitx.BranchTarget
	if lErr == nil {
		cleanupTargets = ledger.PlanCleanup(inputs.sources, inputs.preserves)
	}
	return status, cleanupTargets, nil
}

// deleteCleanupBranches deletes every planned remote branch and sweeps leftover per-attempt
// checkpoint/candidate branches for the run prefix when the GitAdapter supports prefix listing.
func (a *RunActor) deleteCleanupBranches(ctx context.Context, inputs *deleteCleanupInputs, cleanupTargets []gitx.BranchTarget, status RunStatus) ([]gitx.BranchTarget, *DeleteRunResp, error) {
	groups := groupDeleteBranchTargetsForRun(cleanupTargets, inputs)
	deletedBranches := make([]gitx.BranchTarget, 0, len(cleanupTargets))
	var lister remoteBranchPrefixLister
	canSweep := false
	sweepRunID, sweepOK := remotePrefixSweepRunID(inputs.runID)
	if a.opts.GitAdapter != nil && sweepOK {
		lister, canSweep = a.opts.GitAdapter.(remoteBranchPrefixLister)
	}
	for _, group := range groups {
		needsDelete := len(group.targets) > 0
		if !needsDelete && !canSweep {
			continue
		}
		auth, keys := authRefsForRepo(inputs.sourceAuthByRepo, group.repoURL)
		resolvedAuth, err := a.resolveGitAuth(ctx, inputs.runID, inputs.namespace, inputs.runOverrides, auth, keys)
		if err != nil {
			return deletedBranches, &DeleteRunResp{ //nolint:nilerr // Git auth failures are surfaced as an RPC response conflict
				Deleted:         false,
				Status:          status,
				ErrorCode:       ErrCodeConflict,
				StableCode:      ErrCodeInvalidState,
				ErrorMessage:    err.Error(),
				DeletedBranches: deletedBranches,
			}, nil
		}
		mergedTargets := group.targets
		if canSweep {
			prefixes := remotePrefixSweepPrefixes(sweepRunID)
			sweepCtx, cancel := context.WithTimeout(ctx, a.deleteBatchTimeout())
			listed, listErr := lister.ListRemoteBranchesWithPrefix(sweepCtx, group.repoURL, prefixes, resolvedAuth)
			cancel()
			if listErr != nil {
				return deletedBranches, &DeleteRunResp{
					Deleted:         false,
					Status:          status,
					ErrorCode:       ErrCodeConflict,
					StableCode:      ErrCodeInvalidState,
					ErrorMessage:    fmt.Sprintf("list remote branches in %s: %v", group.repoURL, listErr),
					DeletedBranches: deletedBranches,
				}, nil
			}
			mergedTargets = mergeDeleteGroupTargets(group, listed, inputs)
		}
		if len(mergedTargets) == 0 {
			continue
		}
		deletedNames, deleteErr := a.deleteRemoteBranchGroup(ctx, group.repoURL, branchNamesFromTargets(mergedTargets), resolvedAuth)
		pruneErr := a.pruneDeletedLedgerBranches(ctx, group.repoURL, deletedNames)
		deletedBranches = append(deletedBranches, branchTargetsForNames(mergedTargets, deletedNames)...)
		if pruneErr != nil {
			return deletedBranches, &DeleteRunResp{
				Deleted:         false,
				Status:          status,
				ErrorCode:       ErrCodeConflict,
				StableCode:      ErrCodeInvalidState,
				ErrorMessage:    fmt.Sprintf("prune deleted branches in %s: %v", group.repoURL, pruneErr),
				DeletedBranches: deletedBranches,
			}, nil
		}
		if deleteErr != nil {
			return deletedBranches, &DeleteRunResp{
				Deleted:         false,
				Status:          status,
				ErrorCode:       ErrCodeConflict,
				StableCode:      ErrCodeInvalidState,
				ErrorMessage:    fmt.Sprintf("delete remote branches in %s: %v", group.repoURL, deleteErr),
				DeletedBranches: deletedBranches,
			}, nil
		}
	}
	return deletedBranches, nil, nil
}

// deleteRunResources removes every non-branch artifact of the deleted Run.
func (a *RunActor) deleteRunResources(ctx context.Context, inputs *deleteCleanupInputs) error {
	if a.opts.BlobStore != nil {
		if err := deleteRunBlobs(ctx, a.opts.BlobStore, inputs.runID, inputs.artifactScopes); err != nil {
			return err
		}
	}
	if a.opts.ConfigManager != nil {
		if _, err := a.opts.ConfigManager.DeleteRunScope(ctx, &actorcfg.DeleteRunScopeReq{RunID: inputs.runID}); err != nil {
			return fmt.Errorf("delete run config scope: %w", err)
		}
	}
	if a.opts.OperatorIndex != nil {
		if _, err := a.opts.OperatorIndex.RemoveRun(ctx, &RemoveRunReq{RunID: inputs.runID}); err != nil {
			return fmt.Errorf("remove run from operator index: %w", err)
		}
	}
	if inputs.extractDir != "" {
		_ = os.RemoveAll(inputs.extractDir)
	}
	a.cleanupWorkerBundles(ctx, inputs.runID)
	return nil
}

// finalizeDeletedRun tears down the reminders only after the DELETED tombstone is durable. A
// failed tombstone save leaves the delete reminder armed so the cleanup can be retried.
func (a *RunActor) finalizeDeletedRun(ctx context.Context) {
	if a.opts.ReminderScheduler != nil && a.ID() != "" {
		_ = a.opts.ReminderScheduler.UnregisterReconcileReminder(ctx, RunActorType, a.ID(), a.opts.ReconcileReminder)
	}
	a.unregisterDeleteReminder(ctx)
	a.sweepTrapPollReminders(ctx)
}

// markRunDeleting persists the intermediate DELETING state before resources are torn down. It is
// a no-op when the run is already DELETING or DELETED.
func (a *RunActor) markRunDeleting(ctx context.Context, runID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return err
	}
	if !exists || st.Status == RunStatusDeleting || st.Status == RunStatusDeleted {
		return nil
	}
	st.Status = RunStatusDeleting
	st.PendingRerun = nil
	if err := a.saveStateLockedPtr(ctx, &st); err != nil {
		return fmt.Errorf("run: persist deleting state: %w", err)
	}
	a.cancelTrapCardEffectsForRunLocked(runID)
	return nil
}

// markRunDeleted commits the terminal DELETED tombstone. The caller must not publish or
// acknowledge DELETED when this save fails; the durable DELETING state remains retryable.
func (a *RunActor) markRunDeleted(ctx context.Context, runID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("run: persist deleted state: run %q not found", runID)
	}
	st.Status = RunStatusDeleted
	if err := a.saveStateLockedPtr(ctx, &st); err != nil {
		return fmt.Errorf("run: persist deleted state: %w", err)
	}
	a.cachedArchive = nil
	return nil
}

func (a *RunActor) cleanupWorkerBundles(ctx context.Context, runID string) {
	if a.opts.ProcessLister == nil || a.opts.WorkerCleaner == nil || strings.TrimSpace(runID) == "" {
		return
	}
	timeout := a.opts.WorkerCleanupTimeout
	if timeout <= 0 {
		timeout = DefaultWorkerCleanupTimeout
	}
	cleanCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		listResp, err := a.opts.ProcessLister.ListProcesses(cleanCtx, &registry.ListProcessesReq{})
		if err != nil || listResp == nil || len(listResp.Processes) == 0 {
			return
		}
		seen := make(map[string]struct{}, len(listResp.Processes))
		var appIDs []string
		for _, proc := range listResp.Processes {
			if proc.Status != registry.StatusHealthy && proc.Status != registry.StatusSuspect {
				continue
			}
			appID := strings.TrimSpace(proc.AppID)
			if appID == "" {
				continue
			}
			if _, dup := seen[appID]; dup {
				continue
			}
			seen[appID] = struct{}{}
			appIDs = append(appIDs, appID)
		}
		if len(appIDs) == 0 {
			return
		}
		sort.Strings(appIDs)

		var wg sync.WaitGroup
		for _, appID := range appIDs {
			wg.Add(1)
			go func(targetAppID string) {
				defer wg.Done()
				_, _ = a.opts.WorkerCleaner.CleanupRun(cleanCtx, targetAppID, runner.CleanupRunRequest{
					RunID: runID,
				})
			}(appID)
		}
		wg.Wait()
	}()

	select {
	case <-done:
	case <-cleanCtx.Done():
	}
}

// GetRunState returns the authoritative state snapshot of the RunActor.
func (a *RunActor) GetRunState(ctx context.Context, _ *GetRunStateReq) (*GetRunStateResp, error) {
	// Fast path: serve the last published projection without taking the actor mutex, so a
	// reconcile that is parked on a git or Dapr call can never stall a state read. The snapshot
	// is always handed out as a deep copy, so a caller can never corrupt it.
	if snap := a.lastSnapshot.Load(); snap != nil {
		return cloneGetRunStateResp(snap), nil
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &GetRunStateResp{ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	resp := buildRunStateRespLocked(&st)
	a.lastSnapshot.Store(resp)
	return cloneGetRunStateResp(resp), nil
}

// buildRunStateRespLocked projects the persisted state into a fresh, fully detached
// GetRunStateResp. Every exported map and slice is copied, so the published snapshot never aliases
// the actor state and no caller can observe (or cause) a mutation of it.
func buildRunStateRespLocked(st *persistedRunState) *GetRunStateResp {
	nodes := buildNodeRunSummaries(st)

	sources, preserves := buildRunStateAuxiliary(st)

	return &GetRunStateResp{
		RunID:         st.RunID,
		Namespace:     st.Namespace,
		Status:        st.Status,
		Revision:      st.Revision,
		ManualPaused:  st.ManualPaused,
		PauseSource:   effectivePauseSource(*st),
		PlanBlobKey:   st.PlanBlobKey,
		PlanSHA256:    st.PlanSHA256,
		ErrorMessage:  st.ErrorMessage,
		Nodes:         nodes,
		Outputs:       cloneEvaluatedOutputs(st.Outputs),
		Sources:       sources,
		Preserves:     preserves,
		Ledger:        cloneLedgerSnapshot(st.Ledger),
		CreatedAt:     st.CreatedAt,
		UpdatedAt:     st.UpdatedAt,
		TrapDecisions: cloneDecisionCards(st.TrapDecisions),

		PublishedArtifacts: clonePublishedArtifacts(st.PublishedArtifacts),
		Lineage:            cloneDivergeLineage(st.Lineage),
		DivergeOperation:   cloneDivergeOperationOwnership(st.DivergeOperation),
		NodeOverrides:      cloneNodeOverrides(st.NodeOverrides),
		CreatedBy:          st.CreatedBy,
		MCPLineageDepth:    st.MCPLineageDepth,
	}
}

func buildRunStateAuxiliary(st *persistedRunState) ([]SourceRuntimeState, []gitx.PreserveRef) {
	sources := make([]SourceRuntimeState, 0, len(st.Sources))
	for _, s := range st.Sources {
		sources = append(sources, SourceRuntimeState{
			Address:   s.Address,
			Name:      s.Name,
			URL:       s.URL,
			Branch:    s.Branch,
			CommitSHA: s.CommitSHA,
		})
	}
	sort.Slice(sources, func(i, j int) bool {
		return sources[i].Address < sources[j].Address
	})

	preserves := make([]gitx.PreserveRef, 0, len(st.EvaluatedPreserves))
	for _, p := range st.EvaluatedPreserves {
		preserves = append(preserves, p)
	}
	sort.Slice(preserves, func(i, j int) bool {
		if preserves[i].URL != preserves[j].URL {
			return preserves[i].URL < preserves[j].URL
		}
		return preserves[i].Branch < preserves[j].Branch
	})
	return sources, preserves
}

func buildNodeRunSummaries(st *persistedRunState) []NodeRunSummary {
	nodes := make([]NodeRunSummary, 0, len(st.Nodes))
	for _, rec := range st.Nodes {
		nodes = append(nodes, NodeRunSummary{
			Address:                       rec.Address,
			CanonicalAddress:              rec.CanonicalAddress,
			Kind:                          rec.Kind,
			ModulePath:                    rec.ModulePath,
			Status:                        rec.Status,
			CurrentEpoch:                  rec.CurrentEpoch,
			TaskID:                        rec.TaskID,
			Generation:                    rec.Generation,
			ControlVersion:                rec.ControlVersion,
			PendingDecisionID:             rec.PendingDecisionID,
			WorkBranch:                    rec.WorkBranch,
			CommitSHA:                     rec.CommitSHA,
			Artifacts:                     slices.Clone(rec.Artifacts),
			DynamicKeys:                   slices.Clone(rec.DynamicKeys),
			AfterSteps:                    slices.Clone(rec.AfterSteps),
			ErrorMessage:                  rec.ErrorMessage,
			InitialRepoURL:                rec.InitialRepoURL,
			InitialRef:                    rec.InitialRef,
			InitialBaseSHA:                rec.InitialBaseSHA,
			RepoURL:                       rec.RepoURL,
			BaseSHA:                       rec.BaseSHA,
			DependsOn:                     slices.Clone(rec.DependsOn),
			ParentDynamicAddr:             rec.ParentDynamicAddr,
			ResumeGuidanceID:              rec.LastResumeGuidanceID,
			ResumeGuidanceSource:          rec.LastResumeGuidanceSource,
			ResumeGuidanceMessage:         rec.LastResumeGuidanceMessage,
			ResumeGuidanceGeneration:      rec.LastResumeGeneration,
			InheritedCheckpointSeq:        rec.InheritedCheckpointSeq,
			InheritedCheckpointDigest:     rec.InheritedCheckpointDigest,
			InheritedCheckpointBlobKey:    rec.InheritedCheckpointBlobKey,
			LineageCheckpoints:            slices.Clone(rec.LineageCheckpoints),
			ForceAccepted:                 rec.ForceAccepted,
			ForceAcceptReason:             rec.ForceAcceptReason,
			ForceAcceptSource:             rec.ForceAcceptSource,
			ForceAcceptCheckpointSeq:      rec.ForceAcceptCheckpointSeq,
			ForceAcceptCheckpointSHA:      rec.ForceAcceptCheckpointSHA,
			ForceAcceptGatekeeperVerified: rec.ForceAcceptGatekeeperVerified,
			ForceAcceptedAt:               rec.ForceAcceptedAt,
			ForceAcceptPending:            rec.ForceAcceptPending,
			InitialWritablePaths:          rec.projectedInitialWritablePaths(),
			GrantedWritablePaths:          rec.activeGrantedWritablePaths(),
			Conversation:                  slices.Clone(rec.Conversation),
		})
	}
	attachSerializedSlices(st, nodes)
	sort.Slice(nodes, func(i, j int) bool {
		return nodes[i].CanonicalAddress < nodes[j].CanonicalAddress
	})
	return nodes
}

// cloneNodeOverrides deep-copies the persisted node override map so a published projection never
// aliases the actor state.
func cloneNodeOverrides(in map[string]PersistedNodeOverride) map[string]PersistedNodeOverride {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]PersistedNodeOverride, len(in))
	for addr, override := range in {
		out[addr] = override.Clone()
	}
	return out
}

// cloneGetRunStateResp deep-copies a published projection before handing it to a caller.
func cloneGetRunStateResp(in *GetRunStateResp) *GetRunStateResp {
	if in == nil {
		return nil
	}
	out := *in
	out.Nodes = make([]NodeRunSummary, len(in.Nodes))
	for i, n := range in.Nodes {
		n.Artifacts = slices.Clone(n.Artifacts)
		n.DynamicKeys = slices.Clone(n.DynamicKeys)
		n.AfterSteps = slices.Clone(n.AfterSteps)
		n.DependsOn = slices.Clone(n.DependsOn)
		n.WorkBranches = slices.Clone(n.WorkBranches)
		n.Slices = slices.Clone(n.Slices)
		n.InitialWritablePaths = slices.Clone(n.InitialWritablePaths)
		n.GrantedWritablePaths = slices.Clone(n.GrantedWritablePaths)
		n.Conversation = slices.Clone(n.Conversation)
		out.Nodes[i] = n
	}
	out.Outputs = cloneEvaluatedOutputs(in.Outputs)
	out.Sources = slices.Clone(in.Sources)
	out.Preserves = slices.Clone(in.Preserves)
	out.Ledger = cloneLedgerSnapshot(in.Ledger)
	out.TrapDecisions = cloneDecisionCards(in.TrapDecisions)
	out.PublishedArtifacts = clonePublishedArtifacts(in.PublishedArtifacts)
	out.Lineage = cloneDivergeLineage(in.Lineage)
	out.DivergeOperation = cloneDivergeOperationOwnership(in.DivergeOperation)
	out.NodeOverrides = cloneNodeOverrides(in.NodeOverrides)
	return &out
}

func clonePublishedArtifacts(in map[string]artifact.PublishedArtifact) map[string]artifact.PublishedArtifact {
	if in == nil {
		return nil
	}
	out := make(map[string]artifact.PublishedArtifact, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneReusedNodeOrigin(in *ReusedNodeOrigin) *ReusedNodeOrigin {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func cloneDivergeLineage(in *DivergeLineage) *DivergeLineage {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func cloneDivergeOperationOwnership(in *DivergeOperationOwnership) *DivergeOperationOwnership {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func cloneEvaluatedOutputs(in map[string]EvaluatedOutput) map[string]EvaluatedOutput {
	if in == nil {
		return nil
	}
	out := make(map[string]EvaluatedOutput, len(in))
	for k, v := range in {
		v.TypeJSON = slices.Clone(v.TypeJSON)
		v.ValueJSON = slices.Clone(v.ValueJSON)
		v.SensitivePaths = cloneWirePathSteps(v.SensitivePaths)
		out[k] = v
	}
	return out
}

func cloneWirePathSteps(in [][]WirePathStep) [][]WirePathStep {
	if in == nil {
		return nil
	}
	out := make([][]WirePathStep, len(in))
	for i, steps := range in {
		cloned := make([]WirePathStep, len(steps))
		for j, step := range steps {
			if step.Attribute != nil {
				attr := *step.Attribute
				cloned[j].Attribute = &attr
			}
			if step.Index != nil {
				cloned[j].Index = &WireIndex{
					Type:  slices.Clone(step.Index.Type),
					Value: slices.Clone(step.Index.Value),
				}
			}
		}
		out[i] = cloned
	}
	return out
}

func cloneLedgerSnapshot(in gitx.LedgerSnapshot) gitx.LedgerSnapshot {
	out := gitx.LedgerSnapshot{
		ProtectedSources: slices.Clone(in.ProtectedSources),
		Entries:          slices.Clone(in.Entries),
	}
	if out.ProtectedSources == nil {
		out.ProtectedSources = []gitx.SourceRef{}
	}
	if out.Entries == nil {
		out.Entries = []gitx.BranchEntry{}
	}
	return out
}

// cloneDecisionCards deep-copies decision cards so neither the snapshot nor the persisted state
// behind it can be mutated through a listing result.
func cloneDecisionCards(in []DecisionCard) []DecisionCard {
	if in == nil {
		return nil
	}
	out := make([]DecisionCard, len(in))
	for i, c := range in {
		c.Options = slices.Clone(c.Options)
		c.TrapOptions = slices.Clone(c.TrapOptions)
		c.ArtifactIDs = slices.Clone(c.ArtifactIDs)
		c.Artifacts = slices.Clone(c.Artifacts)
		out[i] = c
	}
	return out
}

// ListDecisions collects DecisionCards across all Run worker nodes. A request scoped to one
// NodeAddr returns only the RunActor-owned trap cards parked for that host and skips the worker
// fan-out entirely: the caller already holds that node's inline cards.
func (a *RunActor) ListDecisions(ctx context.Context, req *ListDecisionsReq) (*ListDecisionsResp, error) {
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if !exists {
		return &ListDecisionsResp{ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}

	runID := st.RunID
	prunePending := req != nil && req.Status == DecisionStatusPending
	// Merge hosts own no NodeActor, so their trap human cards live in the Run state. Clone them
	// before releasing the lock: the fan-out below must never touch actor state.
	trapCards := cloneDecisionCards(st.TrapDecisions)
	nibCards, err := a.listNibHumanTrapDecisionCards(ctx, runID, st.NibTrapDecisions)
	if err != nil {
		return nil, err
	}
	trapCards = append(trapCards, nibCards...)
	trapCards = normalizeTrapDecisionCards(trapCards, &st, prunePending)
	if prunePending {
		trapCards = filterCurrentTrapHumanCards(trapCards, &st)
	}

	if req != nil && req.NodeAddr != "" {
		return &ListDecisionsResp{RunID: runID, Decisions: scopedDecisionCards(trapCards, req.NodeAddr)}, nil
	}

	// A PENDING listing only cares about the hosts that can still own an undecided card, so the
	// fan-out is bounded by the number of parked gates instead of the number of run nodes.
	workerAddrs := a.decisionWorkerAddrs(&st, prunePending)

	// Read every candidate NodeActor state with a bounded fan-out into an index-addressed slice,
	// so the result order never depends on completion order. Per contracts/list-decisions.md the
	// first RPC failure aborts the listing: a partial fan-out would silently drop an arbitrary
	// subset of cards and look like a successful, complete answer. A nil response is not a failure
	// (Dapr materializes a never-dispatched virtual actor as empty state), so it contributes no
	// cards rather than an error.
	perNode, err := a.fanOutNodeDecisions(ctx, runID, workerAddrs)
	if err != nil {
		return nil, err
	}

	cards := make([]DecisionCard, 0, len(trapCards))
	for i, nodeCards := range perNode {
		rec := st.Nodes[workerAddrs[i]]
		cards = append(cards, normalizeDecisionCardsForNode(nodeCards, rec, prunePending)...)
	}
	cards = append(cards, trapCards...)
	sortDecisionCards(cards)
	return &ListDecisionsResp{
		RunID:     runID,
		Decisions: cards,
	}, nil
}

// normalizeTrapDecisionCards reconciles RunActor-owned trap cards with their host node status so
// a card left PENDING after its host stopped waiting is never reported as answerable.
func normalizeTrapDecisionCards(cards []DecisionCard, st *persistedRunState, onlyPending bool) []DecisionCard {
	out := make([]DecisionCard, 0, len(cards))
	byNode := make(map[string][]DecisionCard)
	order := make([]string, 0, len(cards))
	for _, card := range cards {
		if _, seen := byNode[card.NodeAddr]; !seen {
			order = append(order, card.NodeAddr)
		}
		byNode[card.NodeAddr] = append(byNode[card.NodeAddr], card)
	}
	for _, nodeAddr := range order {
		rec := findNodeRecord(st, nodeAddr)
		out = append(out, normalizeDecisionCardsForNode(byNode[nodeAddr], rec, onlyPending)...)
	}
	return out
}

// filterCurrentTrapHumanCards drops pending trap-human cards that no longer match the host's
// current execution epoch and waiting step so a delayed epoch-1 rotation can never resurrect.
func filterCurrentTrapHumanCards(cards []DecisionCard, st *persistedRunState) []DecisionCard {
	out := make([]DecisionCard, 0, len(cards))
	for _, card := range cards {
		if card.Kind != DecisionKindTrapHuman {
			out = append(out, card)
			continue
		}
		rec := findNodeRecord(st, card.NodeAddr)
		if rec == nil {
			continue
		}
		if card.Epoch != 0 && card.Epoch != trapExecutionEpoch(rec) {
			continue
		}
		current := false
		for _, step := range rec.AfterSteps {
			if step.TrapCardID == card.CardID && step.Status == StatusWaitingHuman {
				current = true
				break
			}
		}
		if current {
			out = append(out, card)
		}
	}
	return out
}

func scopedDecisionCards(cards []DecisionCard, nodeAddr string) []DecisionCard {
	scoped := make([]DecisionCard, 0, len(cards))
	for _, card := range cards {
		if card.NodeAddr == nodeAddr {
			scoped = append(scoped, card)
		}
	}
	return scoped
}

func (a *RunActor) decisionWorkerAddrs(st *persistedRunState, prunePending bool) []string {
	if a.opts.NodeController == nil || st == nil {
		return nil
	}
	workerAddrs := make([]string, 0, len(st.Nodes))
	for canon, rec := range st.Nodes {
		if !decisionHostKind(rec.Kind) {
			continue
		}
		if prunePending && !workerCanOwnPendingDecision(rec.Status) {
			continue
		}
		workerAddrs = append(workerAddrs, canon)
	}
	sort.Strings(workerAddrs)
	return workerAddrs
}

func sortDecisionCards(cards []DecisionCard) {
	sort.Slice(cards, func(i, j int) bool {
		if cards[i].NodeAddr != cards[j].NodeAddr {
			return cards[i].NodeAddr < cards[j].NodeAddr
		}
		return cards[i].CardID < cards[j].CardID
	})
}

func (a *RunActor) fanOutNodeDecisions(
	ctx context.Context,
	runID string,
	workerAddrs []string,
) ([][]DecisionCard, error) {
	if a.opts.NodeController == nil || len(workerAddrs) == 0 {
		return nil, nil
	}
	perNode := make([][]DecisionCard, len(workerAddrs))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(decisionsFanOutLimit)
	for i, addr := range workerAddrs {
		g.Go(func() error {
			ns, gErr := a.opts.NodeController.GetNodeState(gctx, runID, addr)
			if gErr != nil {
				return fmt.Errorf("run: list decisions: node state %s: %w", addr, gErr)
			}
			if ns != nil {
				perNode[i] = ns.DecisionCards
			}
			return nil
		})
	}
	return perNode, g.Wait()
}

// decisionsFanOutLimit caps how many NodeActor decision reads are in flight at once.
const decisionsFanOutLimit = 8

// decisionHostKind reports whether a node record of this kind can own decision cards that are not
// part of the run state. Expanded dynamic/serialized instances are recorded as `worker` with a
// ParentDynamicAddr, and both coordinator kinds park their own gate when a slice is waiting
// (dynamic_worker mirrors any waiting instance; a parked serialized_worker slice parks the chain),
// so all three kinds are candidate hosts per contracts/list-decisions.md.
func decisionHostKind(kind string) bool {
	return kind == "worker" || kind == "dynamic_worker" || kind == "serialized_worker"
}

// workerCanOwnPendingDecision reports whether a worker in this status can still own an undecided
// card. Only WAITING_HUMAN can: PAUSED, RUNNING and terminal states have nothing to answer.
func workerCanOwnPendingDecision(status NodeStatus) bool {
	return status == StatusWaitingHuman
}

func (a *RunActor) ensureArchiveLoadedNoLockHint(_ *persistedRunState) (*plan.LoadedArchive, error) {
	if a.cachedArchive != nil && a.cachedArchive.Plan != nil {
		return a.cachedArchive, nil
	}
	return nil, errors.New("archive not cached")
}

func (a *RunActor) updateNodeEpochFromRPC(ctx context.Context, canonAddr string, epoch uint64, status NodeStatus) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok {
		return
	}
	if rec := cur.Nodes[canonAddr]; rec != nil {
		if epoch > rec.CurrentEpoch {
			prevEpoch := rec.CurrentEpoch
			rec.CurrentEpoch = epoch
			carryWritablePathGrantsAcrossEpoch(rec, prevEpoch, rec.CurrentEpoch)
			a.invalidateAdvancedNodeEffectsLocked(rec)
		}
		if status != "" {
			if status != StatusWaitingHuman {
				convergeNodeLeftWaitingHumanLocked(&cur, rec, a.opts.Clock(), false)
			}
			// The RunActor owns host completion: a NodeActor echo must never promote a host
			// whose `after` chain still has outstanding steps.
			if status != StatusSucceeded || !hasIncompleteAfterChain(rec) {
				rec.Status = status
			}
		}
		_ = a.saveStateLocked(ctx, cur)
	}
}

func (a *RunActor) resolveGitAuth(
	ctx context.Context,
	runID, namespace string,
	runOverrides map[string]string,
	rawAuth git.AuthConfig,
	keys []string,
) (git.AuthConfig, error) {
	if len(keys) == 0 || a.opts.ConfigManager == nil {
		return rawAuth, nil
	}
	resp, err := a.opts.ConfigManager.ResolveForNode(ctx, &actorcfg.ResolveForNodeReq{
		RunID:        runID,
		Namespace:    namespace,
		RunOverrides: runOverrides,
		Keys:         keys,
	})
	if err != nil {
		return git.AuthConfig{}, err
	}
	out := git.AuthConfig{}
	if rawAuth.TokenRef != nil {
		if v, ok := resp.Values[*rawAuth.TokenRef]; ok {
			out.TokenRef = &v
		}
	}
	if rawAuth.SSHKeyRef != nil {
		if v, ok := resp.Values[*rawAuth.SSHKeyRef]; ok {
			out.SSHKeyRef = &v
		}
	}
	return out, nil
}

// tryResolveBranchBaseSHALocked resolves the base SHA of a node whose dispatch needs `branch`.
//
// The two in-memory paths of resolveBranchBaseSHA (a pinned source branch, a completed upstream
// node publishing the same work branch) are always answered inside the turn. Only the external
// `git ls-remote` path may be moved out of the turn: in async mode the node is suspended on a
// pending Git op and `pending` reports that the caller must not pin, anchor or dispatch it.
func (a *RunActor) tryResolveBranchBaseSHALocked(
	ctx context.Context,
	st *persistedRunState,
	currentPlan *plan.Plan,
	parentPlans []*plan.Plan,
	repoURL, branch string,
	rec *nodeStateRecord,
	kind GitOpKind,
	res *reconcilePlanResult,
) (string, bool, error) {
	if st == nil || rec == nil {
		return "", false, nil
	}
	// 1. Pinned source branches.
	for _, key := range sortedMapKeys(st.Sources) {
		s := st.Sources[key]
		if s.Branch == branch && (repoURL == "" || gitx.NormalizeRepoURL(s.URL) == gitx.NormalizeRepoURL(repoURL)) {
			return s.CommitSHA, false, nil
		}
	}
	// 2. Completed upstream worker or merge nodes producing work_branch == branch.
	for _, key := range sortedMapKeys(st.Nodes) {
		other := st.Nodes[key]
		if other.WorkBranch == branch && other.CommitSHA != "" &&
			(repoURL == "" || other.RepoURL == "" || gitx.NormalizeRepoURL(other.RepoURL) == gitx.NormalizeRepoURL(repoURL)) {
			return other.CommitSHA, false, nil
		}
	}
	// 3. Explicit external branch: the only path that leaves the process.
	if a.opts.TaskDispatcher == nil || res == nil {
		sha, err := a.resolveBranchBaseSHA(ctx, st, currentPlan, parentPlans, repoURL, branch)
		return sha, false, err
	}
	tokenRef, sshKeyRef := findSourceCredentialRefs(st, repoURL)
	if a.queueGitTaskLocked(st, rec, kind, repoURL, branch, "", "", tokenRef, sshKeyRef, res) {
		return "", true, nil
	}
	return "", false, nil
}

func (a *RunActor) resolveBranchBaseSHA(
	ctx context.Context,
	st *persistedRunState,
	currentPlan *plan.Plan,
	parentPlans []*plan.Plan,
	repoURL, branch string,
) (string, error) {
	// 1. Pinned source branches.
	for _, key := range sortedMapKeys(st.Sources) {
		s := st.Sources[key]
		if s.Branch == branch && (repoURL == "" || gitx.NormalizeRepoURL(s.URL) == gitx.NormalizeRepoURL(repoURL)) {
			return s.CommitSHA, nil
		}
	}
	// 2. Completed upstream worker or merge nodes producing work_branch == branch.
	for _, key := range sortedMapKeys(st.Nodes) {
		rec := st.Nodes[key]
		if rec.WorkBranch == branch && rec.CommitSHA != "" &&
			(repoURL == "" || rec.RepoURL == "" || gitx.NormalizeRepoURL(rec.RepoURL) == gitx.NormalizeRepoURL(repoURL)) {
			return rec.CommitSHA, nil
		}
	}
	// 3. Explicit external branch via GitAdapter.
	authMap := buildSourceAuthMap(st)
	auth, keys := authRefsForRepo(authMap, repoURL)
	resolvedAuth, err := a.resolveGitAuth(ctx, st.RunID, st.Namespace, st.RunOverrides, auth, keys)
	if err != nil {
		return "", err
	}
	_ = currentPlan
	_ = parentPlans
	return a.opts.GitAdapter.ResolveBranchSHA(ctx, repoURL, branch, resolvedAuth)
}

func (a *RunActor) evaluatePreservesRecursive(
	st *persistedRunState,
	p *plan.Plan,
	parentPlans []*plan.Plan,
	modulePrefix string,
	evalCtx *hcl.EvalContext,
) bool {
	if p == nil || evalCtx == nil {
		return false
	}
	mutated := false
	for _, n := range p.Nodes() {
		canon := canonicalForNode(n, modulePrefix)
		switch n.Kind {
		case "preserve":
			if a.evaluatePreserveNode(st, p, canon, n, evalCtx) {
				mutated = true
			}
		case "module":
			if a.evaluateModulePreserves(st, n, canon, parentPlans, p, evalCtx) {
				mutated = true
			}
		}
	}
	return mutated
}

// evaluatePreserveNode resolves one `preserve` node's branch and latches the published pair.
func (a *RunActor) evaluatePreserveNode(st *persistedRunState, p *plan.Plan, canon string, n plan.NodeSpec, evalCtx *hcl.EvalContext) bool {
	urlStr := readCtyStringAttr(n.Config, "url")
	if urlStr == "" {
		urlStr = inferSingleSourceURL(st, p)
	}
	branchVal := evaluatePreserveBranch(n, canon, evalCtx)
	if branchVal == cty.NilVal {
		return false
	}
	unmarked, _ := branchVal.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsWhollyKnown() || !unmarked.Type().Equals(cty.String) {
		return false
	}
	branch := strings.TrimSpace(unmarked.AsString())
	if branch == "" {
		return false
	}
	ref := gitx.PreserveRef{URL: urlStr, Branch: branch}
	if prev, ok := st.EvaluatedPreserves[canon]; ok && prev == ref {
		return false
	}
	st.EvaluatedPreserves[canon] = ref
	if rec := st.Nodes[canon]; rec != nil {
		rec.WorkBranch = branch
		rec.Status = StatusSucceeded
	}
	return true
}

func evaluatePreserveBranch(n plan.NodeSpec, canon string, evalCtx *hcl.EvalContext) cty.Value {
	branchExpr := strings.TrimSpace(readCtyStringAttr(n.Config, "branch_expr"))
	if branchExpr != "" {
		if expr, diags := hclsyntax.ParseExpression([]byte(branchExpr), canon+".branch", hcl.InitialPos); !diags.HasErrors() {
			if v, vDiags := expr.Value(evalCtx); !vDiags.HasErrors() {
				return v
			}
		}
		return cty.NilVal
	}
	if n.Config != cty.NilVal && n.Config.Type().IsObjectType() && n.Config.Type().HasAttribute("branch") {
		return n.Config.GetAttr("branch")
	}
	return cty.NilVal
}

func (a *RunActor) evaluateModulePreserves(st *persistedRunState, n plan.NodeSpec, canon string, parentPlans []*plan.Plan, p *plan.Plan, _ *hcl.EvalContext) bool {
	if n.Module == nil || n.Module.Plan == nil {
		return false
	}
	childParents := append(slices.Clone(parentPlans), p)
	childCtx, err := a.buildScopeEvalContext(st, n.Module.Plan, childParents, canon)
	if err != nil {
		return false
	}
	return a.evaluatePreservesRecursive(st, n.Module.Plan, childParents, canon, childCtx)
}

func (a *RunActor) buildScopeEvalContext(
	st *persistedRunState,
	p *plan.Plan,
	parentPlans []*plan.Plan,
	modulePrefix string,
) (*hcl.EvalContext, error) {
	effPlan, err := a.scopedPlanForEval(st, p, modulePrefix)
	if err != nil {
		return nil, err
	}
	rt, err := buildEvalRuntimeState(st, effPlan, modulePrefix)
	if err != nil {
		return nil, err
	}
	return a.runHooks().BuildEvalContext(context.Background(), BuildEvalContextRequest{
		Plan:    effPlan,
		Parents: parentPlans,
		State:   rt,
	})
}

// scopedPlanForEval overlays a module's bound inputs as `var` values and rebuilds the plan.
func (a *RunActor) scopedPlanForEval(st *persistedRunState, p *plan.Plan, modulePrefix string) (*plan.Plan, error) {
	if modulePrefix == "" {
		return p, nil
	}
	modRec := st.Nodes[modulePrefix]
	if modRec == nil || len(modRec.BoundInputs) == 0 {
		return p, nil
	}
	varMap := make(map[string]cty.Value)
	if existingVar, ok := p.Context()["var"]; ok && existingVar != cty.NilVal {
		unmarked, _ := existingVar.UnmarkDeep()
		if !unmarked.IsNull() && unmarked.IsKnown() && (unmarked.Type().IsObjectType() || unmarked.Type().IsMapType()) {
			varMap = existingVar.AsValueMap()
		}
	}
	for _, k := range sortedMapKeys(modRec.BoundInputs) {
		wv := modRec.BoundInputs[k]
		v, err := wv.DecodeWireValue()
		if err != nil {
			return nil, err
		}
		varMap[k] = v
	}
	updatedCtx := p.Context()
	if updatedCtx == nil {
		updatedCtx = make(map[string]cty.Value, 1)
	}
	if len(varMap) > 0 {
		updatedCtx["var"] = cty.ObjectVal(varMap)
	}
	return plan.New(plan.Args{
		Directory:           p.Directory(),
		BundlePath:          p.BundlePath(),
		Nodes:               p.Nodes(),
		Outputs:             p.Outputs(),
		Context:             updatedCtx,
		LocalExpressions:    p.LocalExpressions(),
		DeferredValidations: p.DeferredValidations(),
		Tools:               p.Tools(),
		PluginLock:          p.PluginLock(),
	})
}

func buildEvalRuntimeState(st *persistedRunState, effPlan *plan.Plan, modulePrefix string) (RuntimeState, error) {
	rt := RuntimeState{
		Sources:           make(map[string]SourceRuntimeState),
		Workers:           make(map[string]WorkerRuntimeResult),
		DynamicWorkers:    make(map[string]DynamicWorkerRuntimeResult),
		SerializedWorkers: make(map[string]SerializedWorkerRuntimeResult),
		Merges:            make(map[string]MergeRuntimeResult),
		Modules:           make(map[string]ModuleRuntimeResult),
	}
	for _, n := range effPlan.Nodes() {
		canon := canonicalForNode(n, modulePrefix)
		if err := addEvalRuntimeNode(&rt, st, n, canon); err != nil {
			return RuntimeState{}, err
		}
	}
	return rt, nil
}

func addEvalRuntimeNode(rt *RuntimeState, st *persistedRunState, n plan.NodeSpec, canon string) error {
	switch n.Kind {
	case "source":
		if sRec, ok := st.Sources[canon]; ok {
			rt.Sources[n.Address] = SourceRuntimeState{
				Address:   n.Address,
				Name:      sRec.Name,
				URL:       sRec.URL,
				Branch:    sRec.Branch,
				CommitSHA: sRec.CommitSHA,
			}
		}
	case "worker":
		if rec := st.Nodes[canon]; rec != nil && rec.Status == StatusSucceeded {
			rt.Workers[n.Address] = toWorkerRuntimeResult(n.Address, nodeSimpleName(n), rec)
		}
	case "dynamic_worker":
		addDynamicRuntimeResult(rt, st, n, canon)
	case "serialized_worker":
		if rec := st.Nodes[canon]; rec != nil {
			rt.SerializedWorkers[n.Address] = toSerializedWorkerRuntimeResult(n, rec, st, canon)
		}
	case "merge":
		if rec := st.Nodes[canon]; rec != nil && rec.Status == StatusSucceeded {
			rt.Merges[n.Address] = MergeRuntimeResult{
				Address:    n.Address,
				Name:       nodeSimpleName(n),
				WorkBranch: rec.WorkBranch,
				CommitSHA:  rec.CommitSHA,
			}
		}
	case "module":
		return addModuleRuntimeResult(rt, st, n, canon)
	}
	return nil
}

func addDynamicRuntimeResult(rt *RuntimeState, st *persistedRunState, n plan.NodeSpec, canon string) {
	rec := st.Nodes[canon]
	if rec == nil {
		return
	}
	partial := rec.Status != StatusSucceeded
	if partial && (!rec.DynamicExpanded || len(rec.DynamicKeys) == 0) {
		return
	}
	instances := make(map[string]WorkerRuntimeResult, len(rec.DynamicKeys))
	for _, k := range rec.DynamicKeys {
		inst := st.Nodes[dynamicInstanceCanon(canon, k)]
		if inst != nil {
			instances[k] = toWorkerRuntimeResult(fmt.Sprintf("%s[%s]", n.Address, k), k, inst)
		}
	}
	rt.DynamicWorkers[n.Address] = DynamicWorkerRuntimeResult{
		Address:   n.Address,
		Name:      nodeSimpleName(n),
		Keys:      slices.Clone(rec.DynamicKeys),
		Instances: instances,
		Partial:   partial,
	}
}

func addModuleRuntimeResult(rt *RuntimeState, st *persistedRunState, n plan.NodeSpec, canon string) error {
	rec := st.Nodes[canon]
	if rec == nil || rec.Status != StatusSucceeded {
		return nil
	}
	outs := make(map[string]cty.Value, len(rec.ModuleOutputs))
	for _, k := range sortedMapKeys(rec.ModuleOutputs) {
		eo := rec.ModuleOutputs[k]
		v, err := eo.DecodeValue()
		if err != nil {
			return err
		}
		outs[k] = v
	}
	rt.Modules[n.Address] = ModuleRuntimeResult{
		Address: n.Address,
		Outputs: outs,
	}
	return nil
}

// toSerializedWorkerRuntimeResult projects a serialized_worker coordinator plus every slice that
// already published a pair into the applyeval runtime state.
func toSerializedWorkerRuntimeResult(
	n plan.NodeSpec,
	rec *nodeStateRecord,
	st *persistedRunState,
	canon string,
) SerializedWorkerRuntimeResult {
	workers := make(map[string]WorkerRuntimeResult, len(rec.DynamicKeys))
	branches := make([]string, 0, len(rec.DynamicKeys))
	known := make([]bool, 0, len(rec.DynamicKeys))
	// Positions always follow the frozen declaration order, so a deferred consumer can tell a
	// published slice from one that has not been dispatched yet (FR-04).
	for _, k := range rec.DynamicKeys {
		inst := st.Nodes[dynamicInstanceCanon(canon, k)]
		if inst == nil {
			branches = append(branches, "")
			known = append(known, false)
			continue
		}
		published := inst.Status == StatusSucceeded && inst.WorkBranch != "" && publicationReleasedForDownstream(st, inst)
		if published {
			workers[k] = toWorkerRuntimeResult(fmt.Sprintf("%s[%s]", n.Address, k), k, inst)
		}
		branches = append(branches, inst.WorkBranch)
		known = append(known, published)
	}
	return SerializedWorkerRuntimeResult{
		Address:         n.Address,
		Name:            nodeSimpleName(n),
		URL:             rec.InitialRepoURL,
		InitialURL:      rec.InitialRepoURL,
		WorkBranch:      rec.WorkBranch,
		CommitSHA:       rec.CommitSHA,
		WorkBranches:    branches,
		WorkBranchKnown: known,
		Workers:         workers,
		Completed:       rec.Status == StatusSucceeded,
	}
}

func toWorkerRuntimeResult(addr, name string, rec *nodeStateRecord) WorkerRuntimeResult {
	arts := make(map[string]ArtifactRuntimeState, len(rec.Artifacts))
	for _, a := range rec.Artifacts {
		arts[a.Name] = ArtifactRuntimeState{
			ID:            a.ID,
			Name:          a.Name,
			Type:          a.Type,
			RelPath:       a.RelPath,
			ContainerPath: a.ContainerPath,
		}
	}
	return WorkerRuntimeResult{
		Address:    addr,
		Name:       name,
		WorkBranch: rec.WorkBranch,
		CommitSHA:  rec.CommitSHA,
		Result:     rec.Result,
		Artifacts:  arts,
	}
}

func (a *RunActor) evaluatePlanOutputsMap(p *plan.Plan, evalCtx *hcl.EvalContext) (map[string]EvaluatedOutput, error) {
	vals, err := a.runHooks().EvalPlanOutputs(context.Background(), EvalPlanOutputsRequest{Plan: p, EvalCtx: evalCtx})
	if err != nil {
		return nil, err
	}
	specs := p.Outputs()
	out := make(map[string]EvaluatedOutput, len(vals))
	for _, name := range sortedMapKeys(vals) {
		val := vals[name]
		spec := specs[name]
		wv, err := EncodeWireValue(val)
		if err != nil {
			return nil, fmt.Errorf("encode output %q: %w", name, err)
		}
		desc := ""
		if spec.Description != nil {
			desc = *spec.Description
		}
		out[name] = EvaluatedOutput{
			Name:           name,
			Description:    desc,
			Sensitive:      spec.Sensitive || wv.Sensitive,
			HasMarks:       wv.HasMarks || spec.Sensitive,
			Unknown:        wv.Unknown,
			TypeJSON:       wv.TypeJSON,
			ValueJSON:      wv.ValueJSON,
			SensitivePaths: wv.SensitivePaths,
		}
	}
	return out, nil
}

// areMergeBaseDepsSucceeded distinguishes dependencies referenced by merge.upstream
// from candidate-producing sources so streaming merge starts as soon as the upstream is known.
func areMergeBaseDepsSucceeded(
	st *persistedRunState,
	currentPlan *plan.Plan,
	nodeByLocal map[string]plan.NodeSpec,
	modulePrefix string,
	mergeNode plan.NodeSpec,
) bool {
	// Collect variable references used ONLY inside upstream_expr (through locals),
	// falling back to excluding worker/dynamic_worker refs that appear in sources_expr.
	basedExpr := readCtyStringAttr(mergeNode.Config, "upstream_expr")
	sourcesExpr := readCtyStringAttr(mergeNode.Config, "sources_expr")
	// Slice 146: a dynamically evaluated tolerations_expr may read an upstream candidate's output,
	// so its blocks must settle before EvalMergeBase runs or the evaluation fails on an unknown value
	// and the merge dispatches onto an untolerated worker.
	tolDeps := collectExprBlockRefs(currentPlan, readCtyStringAttr(mergeNode.Config, "tolerations_expr"))
	if strings.TrimSpace(basedExpr) != "" && strings.TrimSpace(sourcesExpr) != "" {
		basedDeps := collectExprBlockRefs(currentPlan, basedExpr)
		sourceDeps := collectExprBlockRefs(currentPlan, sourcesExpr)
		for _, dep := range mergeNode.Dependencies {
			depNode, ok := nodeByLocal[dep]
			if !ok {
				continue
			}
			// Must wait for merge.upstream dependencies and non-candidate dependencies (explicit depends_on),
			// while NOT blocking on pure candidate-producing sources referenced in sources_expr!
			_, inBased := basedDeps[dep]
			_, inSources := sourceDeps[dep]
			_, inTol := tolDeps[dep]
			if inSources && !inBased && !inTol && isMergeCandidateKind(depNode.Kind) {
				continue
			}
			if !isLocalDepSucceeded(st, depNode, modulePrefix) {
				return false
			}
		}
		return true
	}

	// If no sources_expr metadata exists, only non-candidate nodes block EvalMergeBase;
	// Wait for explicit source/merge/module/non-candidate deps.
	for _, dep := range mergeNode.Dependencies {
		depNode, ok := nodeByLocal[dep]
		if !ok {
			continue
		}
		if _, inTol := tolDeps[dep]; !inTol && isMergeCandidateKind(depNode.Kind) {
			continue
		}
		if !isLocalDepSucceeded(st, depNode, modulePrefix) {
			return false
		}
	}
	return true
}

func collectExprBlockRefs(p *plan.Plan, rawExpr string) map[string]struct{} {
	refs := collectExprBlockRefsOrdered(p, rawExpr)
	out := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		out[ref] = struct{}{}
	}
	return out
}

// collectExprBlockRefsOrdered returns block references in first-appearance (declaration) order,
// expanding local.* references in place so merge candidate streaming preserves the sources order.
func collectExprBlockRefsOrdered(p *plan.Plan, rawExpr string) []string {
	if p == nil || strings.TrimSpace(rawExpr) == "" {
		return nil
	}
	w := &exprRefWalker{
		localExprs:    p.LocalExpressions(),
		visitedLocals: make(map[string]bool),
		seen:          make(map[string]bool),
	}
	if parsed, diags := hclsyntax.ParseExpression([]byte(rawExpr), "expr", hcl.InitialPos); !diags.HasErrors() {
		w.inspect(parsed)
	}
	return w.out
}

// exprRefWalker accumulates block references while expanding local.* references in place.
type exprRefWalker struct {
	localExprs    map[string]string
	visitedLocals map[string]bool
	seen          map[string]bool
	out           []string
}

func (w *exprRefWalker) inspect(expr hcl.Expression) {
	if expr == nil {
		return
	}
	for _, tr := range expr.Variables() {
		w.inspectTraversal(tr)
	}
}

func (w *exprRefWalker) inspectTraversal(tr hcl.Traversal) {
	if tr.RootName() == "local" {
		w.expandLocal(tr)
		return
	}
	if len(tr) >= 2 {
		if ref, ok := exprBlockAddr(tr); ok && !w.seen[ref] {
			w.seen[ref] = true
			w.out = append(w.out, ref)
		}
	}
}

func (w *exprRefWalker) expandLocal(tr hcl.Traversal) {
	if len(tr) < 2 {
		return
	}
	attr, ok := tr[1].(hcl.TraverseAttr)
	if !ok || w.visitedLocals[attr.Name] {
		return
	}
	w.visitedLocals[attr.Name] = true
	raw, ok := w.localExprs[attr.Name]
	if !ok {
		return
	}
	if parsed, diags := hclsyntax.ParseExpression([]byte(raw), "local."+attr.Name, hcl.InitialPos); !diags.HasErrors() {
		w.inspect(parsed)
	}
}

// exprBlockAddr returns the block address a static traversal references. Roots that address
// two-label blocks (action, trap) join both label segments; every other root keeps
// the historical single attribute segment. Steps after the block address (indices or output
// attributes) are ignored.
func exprBlockAddr(tr hcl.Traversal) (string, bool) {
	if len(tr) < 2 {
		return "", false
	}
	root := tr.RootName()
	attr, ok := tr[1].(hcl.TraverseAttr)
	if !ok {
		return "", false
	}
	switch root {
	case "action", "trap":
		if len(tr) < 3 {
			return "", false
		}
		name, ok := tr[2].(hcl.TraverseAttr)
		if !ok {
			return "", false
		}
		return root + "." + attr.Name + "." + name.Name, true
	}
	return root + "." + attr.Name, true
}

type mergeCandidateSource struct {
	canonAddr       string
	epoch           uint64
	workBranch      string
	candidateBranch string
	commitSHA       string
}

// candidateBranchForSource returns the ref MergeActor must fetch for one candidate. A worker owns
// an epoch-scoped candidate; a merge source already publishes directly to its shared work ref.
func candidateBranchForSource(st *persistedRunState, rec *nodeStateRecord) string {
	if rec == nil {
		return ""
	}
	if rec.AfterChainCandidateConfirmed && strings.TrimSpace(rec.AfterChainCandidateRef) != "" {
		return rec.AfterChainCandidateRef
	}
	if strings.TrimSpace(rec.CandidateBranch) != "" {
		return rec.CandidateBranch
	}
	if rec.Kind == "worker" {
		epoch := rec.CurrentEpoch
		if epoch == 0 {
			epoch = 1
		}
		return gitx.CandidateBranchName(runBranchNamespaces, st.RunID, rec.CanonicalAddress, epoch)
	}
	return rec.WorkBranch
}

func collectMergeCandidateSources(
	st *persistedRunState,
	currentPlan *plan.Plan,
	modulePrefix string,
	mergeNode plan.NodeSpec,
) []mergeCandidateSource {
	nodeByLocal, candidateAddrs := mergeCandidateLocalAddrs(currentPlan, mergeNode)

	var out []mergeCandidateSource
	for _, localAddr := range candidateAddrs {
		canon := canonicalForNode(nodeByLocal[localAddr], modulePrefix)
		rec := st.Nodes[canon]
		if rec == nil {
			continue
		}
		out = append(out, candidateSourcesForNode(st, canon, rec)...)
	}
	return out
}

// mergeCandidateLocalAddrs resolves the local plan addresses of a merge's candidate sources,
// preferring the declared sources expression and falling back to plan dependencies.
func mergeCandidateLocalAddrs(currentPlan *plan.Plan, mergeNode plan.NodeSpec) (map[string]plan.NodeSpec, []string) {
	refs := collectExprBlockRefsOrdered(currentPlan, readCtyStringAttr(mergeNode.Config, "sources_expr"))
	nodeByLocal := make(map[string]plan.NodeSpec, len(currentPlan.Nodes()))
	for _, n := range currentPlan.Nodes() {
		nodeByLocal[n.Address] = n
	}
	var candidateAddrs []string
	if len(refs) > 0 {
		for _, ref := range refs {
			if n, ok := nodeByLocal[ref]; ok && isMergeCandidateKind(n.Kind) {
				candidateAddrs = append(candidateAddrs, ref)
			}
		}
	} else {
		for _, dep := range mergeNode.Dependencies {
			if n, ok := nodeByLocal[dep]; ok && isMergeCandidateKind(n.Kind) {
				candidateAddrs = append(candidateAddrs, dep)
			}
		}
	}
	return nodeByLocal, candidateAddrs
}

// candidateSourcesForNode projects one plan record into its published merge sources.
func candidateSourcesForNode(st *persistedRunState, canon string, rec *nodeStateRecord) []mergeCandidateSource {
	switch rec.Kind {
	case "worker":
		if rec.Status == StatusSucceeded && rec.WorkBranch != "" && publicationReleasedForMerge(st, rec) &&
			workPromotionPublished(st, rec) && afterChainMergeCandidateReady(rec) {
			return []mergeCandidateSource{newWorkerCandidateSource(st, rec)}
		}
	case "merge":
		if rec.Status == StatusSucceeded && rec.WorkBranch != "" {
			return []mergeCandidateSource{{
				canonAddr:       rec.CanonicalAddress,
				epoch:           mergeCandidateEpoch(rec),
				workBranch:      rec.WorkBranch,
				candidateBranch: rec.WorkBranch,
				commitSHA:       rec.CommitSHA,
			}}
		}
	case "dynamic_worker":
		return dynamicWorkerCandidateSources(st, canon, rec)
	case "serialized_worker":
		if rec.Status == StatusSucceeded &&
			rec.WorkBranch != "" && rec.CommitSHA != "" && publicationReleasedForMerge(st, rec) &&
			workPromotionPublished(st, rec) && afterChainMergeCandidateReady(rec) {
			candBranch := rec.CandidateBranch
			if candBranch == "" && len(rec.DynamicKeys) > 0 {
				last := st.Nodes[dynamicInstanceCanon(rec.CanonicalAddress, rec.DynamicKeys[len(rec.DynamicKeys)-1])]
				candBranch = candidateBranchForSource(st, last)
			}
			// FR-16: only a complete published pair can feed a merge. An empty-chain pass-through
			// has no commit at all, so it is never a merge source.
			// A serialized_worker chain owns exactly ONE published branch: the last slice's.
			// Its instances are never enumerated as separate merge sources.
			return []mergeCandidateSource{{
				canonAddr:       rec.CanonicalAddress,
				epoch:           mergeCandidateEpoch(rec),
				workBranch:      rec.WorkBranch,
				candidateBranch: candBranch,
				commitSHA:       publicationCandidateSHA(rec),
			}}
		}
	}
	return nil
}

func newWorkerCandidateSource(st *persistedRunState, rec *nodeStateRecord) mergeCandidateSource {
	return mergeCandidateSource{
		canonAddr:       rec.CanonicalAddress,
		epoch:           rec.CurrentEpoch,
		workBranch:      rec.WorkBranch,
		candidateBranch: candidateBranchForSource(st, rec),
		commitSHA:       publicationCandidateSHA(rec),
	}
}

func dynamicWorkerCandidateSources(st *persistedRunState, canon string, rec *nodeStateRecord) []mergeCandidateSource {
	if !rec.DynamicExpanded {
		return nil
	}
	var out []mergeCandidateSource
	for _, k := range rec.DynamicKeys {
		inst := st.Nodes[dynamicInstanceCanon(canon, k)]
		if inst != nil && inst.Status == StatusSucceeded && inst.WorkBranch != "" &&
			publicationReleasedForMerge(st, inst) && workPromotionPublished(st, inst) &&
			afterChainMergeCandidateReady(inst) {
			out = append(out, newWorkerCandidateSource(st, inst))
		}
	}
	return out
}

// mergeCandidateEpoch returns the authoritative positive epoch of a merge source node.
// Merge nodes advance MergeEpoch rather than CurrentEpoch, and serialized_worker coordinators
// keep CurrentEpoch == 0 until reworked, so both must report a positive epoch (>= 1).
func mergeCandidateEpoch(rec *nodeStateRecord) uint64 {
	if rec == nil {
		return 0
	}
	if rec.Kind == "merge" {
		if rec.MergeEpoch > 0 {
			return rec.MergeEpoch
		}
		return 1
	}
	if rec.Kind == "serialized_worker" {
		if rec.CurrentEpoch > 0 {
			return rec.CurrentEpoch
		}
		return 1
	}
	return rec.CurrentEpoch
}

// trapExecutionEpoch returns the authoritative positive epoch for trap cards, owner references,
// poll reminders and webhook fencing. Merge hosts advance MergeEpoch; nib-only worker reruns
// advance Generation without a legacy NodeController epoch bump, so worker traps follow the
// higher of CurrentEpoch and Generation.
func trapExecutionEpoch(rec *nodeStateRecord) uint64 {
	if rec == nil {
		return 0
	}
	if rec.Kind == "merge" {
		if rec.MergeEpoch > 0 {
			return rec.MergeEpoch
		}
		return 1
	}
	epoch := rec.CurrentEpoch
	if rec.Kind == "worker" || rec.Kind == "dynamic_worker" || rec.Kind == "serialized_worker" {
		if rec.Generation > epoch {
			epoch = rec.Generation
		}
	}
	return epoch
}

func areLocalDepsSucceeded(
	st *persistedRunState,
	nodeByLocal map[string]plan.NodeSpec,
	modulePrefix string,
	deps []string,
) bool {
	for _, dep := range deps {
		depNode, ok := nodeByLocal[dep]
		if !ok {
			continue
		}
		if !isLocalDepSucceeded(st, depNode, modulePrefix) {
			return false
		}
	}
	return true
}

func isLocalDepSucceeded(st *persistedRunState, depNode plan.NodeSpec, modulePrefix string) bool {
	switch depNode.Kind {
	// `action` and `trap` blocks are pure declarative resources: they never own a node record, so a
	// dependency on one is always satisfied (Stage 5 slices 050 §3.1 and 051 §3.2). A trap after
	// step gates its own host through the host's `after` chain instead.
	case "source", "sandbox", "harness", "model_provider", "mcp_server", "go_tool", "external_tool", "preserve", "action", "trap":
		return true
	default:
		rec := st.Nodes[canonicalForNode(depNode, modulePrefix)]
		return rec != nil && rec.Status == StatusSucceeded && publicationReleasedForDownstream(st, rec) && workPromotionPublished(st, rec)
	}
}

func areModuleChildrenSucceeded(st *persistedRunState, childPlan *plan.Plan, moduleCanon string) bool {
	if childPlan == nil {
		return true
	}
	for _, n := range childPlan.Nodes() {
		canon := canonicalForNode(n, moduleCanon)
		switch n.Kind {
		case "worker", "dynamic_worker", "serialized_worker", "merge", "module":
			rec := st.Nodes[canon]
			if rec == nil || rec.Status != StatusSucceeded || !workPromotionPublished(st, rec) {
				return false
			}
			if !publicationReleasedForDownstream(st, rec) {
				return false
			}
		}
	}
	return true
}

func allDAGNodesSucceeded(st *persistedRunState) bool {
	for _, rec := range st.Nodes {
		switch rec.Kind {
		// `action` and `trap` are deliberately absent: a declarative action/trap block cannot
		// block a Run from reaching RunStatusSucceeded (Stage 5 slices 050 §3.1 and 051 §3.2).
		// Trap after steps gate their host instead, through the host's after chain.
		case "worker", "dynamic_worker", "serialized_worker", "merge", "module":
			if rec.Status != StatusSucceeded {
				return false
			}
			if !publicationReleasedForDownstream(st, rec) || !workPromotionPublished(st, rec) {
				return false
			}
		}
	}
	return true
}

func hasInFlightExecution(st *persistedRunState) bool {
	for _, key := range sortedMapKeys(st.Nodes) {
		rec := st.Nodes[key]
		if hasActiveAfterStep(rec) {
			return true
		}
		switch rec.Kind {
		case "worker":
			// A host whose worker execution finished and is only RUNNING because its after
			// chain is incomplete is not executing worker work any more; the chain steps
			// themselves are covered by hasActiveAfterStep above.
			if nibWorkerNeedsStop(rec) {
				return true
			}
		case "serialized_worker":
			// The coordinator is a pure record that never executes, so its aggregate RUNNING
			// status must not be read as execution: measure the slices with the same worker
			// predicate as ordinary nodes. A terminal-adopted slice awaiting Git promotion
			// holds no running task and must not delay a pause.
			for _, k := range rec.DynamicKeys {
				inst := st.Nodes[dynamicInstanceCanon(rec.CanonicalAddress, k)]
				if inst != nil && nibWorkerNeedsStop(inst) {
					return true
				}
			}
		case "merge":
			ensureMergeCandidateTracking(rec)
			for _, track := range rec.MergeCandidates {
				switch track.State {
				case protocol.MergeTrackEnqueuing, protocol.MergeTrackEnqueued, protocol.MergeTrackReworkAdvancing:
					return true
				}
			}
		}
	}
	return false
}

func hasWaitingHuman(st *persistedRunState) bool {
	for _, rec := range st.Nodes {
		if (rec.Kind == "worker" || rec.Kind == "serialized_worker") && rec.Status == StatusWaitingHuman {
			return true
		}
	}
	// RunActor-owned cards (closed PR without merge) park the run even though no worker node is
	// in WAITING_HUMAN: derive the run status from the pending card so a later reconcile cannot
	// reset the run to RUNNING while a human answer is still required.
	for _, card := range st.TrapDecisions {
		if card.Kind != DecisionKindTrapPRClosed {
			continue
		}
		if card.Status == DecisionStatusPending {
			return true
		}
	}
	return false
}

// isMergeCandidateKind reports whether a node kind can contribute a branch to a merge block.
// A serialized_worker parent contributes at most its single rolling result branch.
func isMergeCandidateKind(kind string) bool {
	return kind == "worker" || kind == "dynamic_worker" || kind == "serialized_worker" || kind == "merge"
}

func isNodeSlotActive(s NodeStatus) bool {
	return s == StatusQueuedSlot || s == StatusRunning
}

// nibWorkerNeedsStop reports whether a worker host has execution or an outstanding task
// intent that a pause/cancel must still fence. A worker whose own work finished and is only
// projected as RUNNING for its after chain holds no task and is skipped.
func nibWorkerNeedsStop(rec *nodeStateRecord) bool {
	if rec == nil || rec.Kind != "worker" || hasIncompleteAfterChain(rec) {
		return false
	}
	if nibWorkerAwaitingGitPromotion(rec) {
		return false
	}
	return isNodeSlotActive(rec.Status) || rec.SubmitUnconfirmed || rec.ResumeInFlight
}

// nibWorkerAwaitingGitPromotion reports whether the worker's terminal outcome is already adopted
// for its current generation and the node is only projected RUNNING while its Git promotion
// resolves. Such a node holds no running task and must not delay a pause.
func nibWorkerAwaitingGitPromotion(rec *nodeStateRecord) bool {
	if rec == nil || rec.Kind != "worker" || !rec.WorkPromotionPending ||
		rec.SubmitUnconfirmed || rec.ResumeInFlight || rec.ResultUnknown {
		return false
	}
	gen := nibNodeGeneration(rec)
	return gen != 0 && rec.TerminalAdoptedGen == gen
}

// isDynamicSiblingActive counts expanded dynamic_worker instances occupying a
// parallelism slot, including siblings parked in WAITING_HUMAN.
func isDynamicSiblingActive(s NodeStatus) bool {
	return isNodeSlotActive(s) || s == StatusWaitingHuman
}

// serializedSliceBaseline derives the locked dispatch baseline of slice idx: slice 0 starts from
// the pinned initial triple, every later slice from its predecessor's published pair.
//
// A missing or incomplete predecessor is NEVER substituted with the original upstream (Stage 5
// §3.2): returning ok=false forces the caller to refuse the dispatch instead of silently
// rebasing the slice onto a commit that does not contain its predecessor's work.
func serializedSliceBaseline(st *persistedRunState, parent *nodeStateRecord, idx int) (workerDispatchBaseline, bool) {
	if idx <= 0 {
		initial := workerDispatchBaseline{
			repoURL: parent.InitialRepoURL,
			ref:     nonEmptyString(parent.InitialRef, parent.InitialBaseSHA),
			sha:     parent.InitialBaseSHA,
		}
		return initial, initial.sha != ""
	}
	if idx >= len(parent.DynamicKeys) {
		return workerDispatchBaseline{}, false
	}
	prev := st.Nodes[dynamicInstanceCanon(parent.CanonicalAddress, parent.DynamicKeys[idx-1])]
	if prev == nil || prev.CommitSHA == "" || prev.WorkBranch == "" || prev.RepoURL == "" {
		return workerDispatchBaseline{}, false
	}
	// A predecessor whose after-chain pair was never verified must not hand that pair to its
	// successor: the successor would be dispatched onto a commit that may not exist remotely.
	if prev.AfterChainUnverified {
		return workerDispatchBaseline{}, false
	}
	if !workPromotionPublished(st, prev) {
		return workerDispatchBaseline{}, false
	}
	return workerDispatchBaseline{repoURL: prev.RepoURL, ref: prev.WorkBranch, sha: prev.CommitSHA}, true
}

// applySerializedFinalPair publishes the rolling chain result on the coordinator: the last
// slice's pair, which equals the initial triple for an empty workers list.
// serializedPredecessorAwaitingPromotion distinguishes "the shared work ref is not promoted yet"
// from "the predecessor never published a pair". Only the former may park the chain.
func serializedPredecessorAwaitingPromotion(st *persistedRunState, parent *nodeStateRecord, idx int) bool {
	if st == nil || parent == nil || idx <= 0 || idx >= len(parent.DynamicKeys) {
		return false
	}
	prev := st.Nodes[dynamicInstanceCanon(parent.CanonicalAddress, parent.DynamicKeys[idx-1])]
	if prev == nil || prev.CommitSHA == "" || prev.WorkBranch == "" || prev.RepoURL == "" {
		return false
	}
	if prev.AfterChainUnverified {
		// An unverified pair is a terminal failure for the chain, not a promotion still in flight.
		return false
	}
	return !workPromotionPublished(st, prev)
}

func applySerializedFinalPair(st *persistedRunState, rec *nodeStateRecord) {
	if len(rec.DynamicKeys) == 0 {
		rec.RepoURL = rec.InitialRepoURL
		rec.WorkBranch = rec.InitialRef
		rec.CommitSHA = rec.InitialBaseSHA
		return
	}
	last := st.Nodes[dynamicInstanceCanon(rec.CanonicalAddress, rec.DynamicKeys[len(rec.DynamicKeys)-1])]
	if last == nil {
		return
	}
	if last.RepoURL != "" {
		rec.RepoURL = last.RepoURL
	}
	rec.WorkBranch = last.WorkBranch
	rec.CandidateBranch = last.CandidateBranch
	rec.CommitSHA = last.CommitSHA
}

func updateDynamicAggregateStatus(st *persistedRunState, dynRec *nodeStateRecord) {
	if !dynRec.DynamicExpanded {
		dynRec.Status = StatusPending
		return
	}
	if len(dynRec.DynamicKeys) == 0 {
		dynRec.Status = StatusSucceeded
		if dynRec.Kind == "serialized_worker" {
			applySerializedFinalPair(st, dynRec)
		}
		return
	}
	allSucceeded := true
	anyWaiting := false
	for _, k := range dynRec.DynamicKeys {
		inst := st.Nodes[dynamicInstanceCanon(dynRec.CanonicalAddress, k)]
		if inst == nil || inst.Status != StatusSucceeded {
			allSucceeded = false
		}
		if inst != nil && inst.Status == StatusWaitingHuman {
			anyWaiting = true
		}
	}
	switch {
	case allSucceeded:
		dynRec.Status = StatusSucceeded
		if dynRec.Kind == "serialized_worker" {
			applySerializedFinalPair(st, dynRec)
		}
	case anyWaiting:
		dynRec.Status = StatusWaitingHuman
	default:
		// A rolling chain parked at a slice boundary has no active slice: while the run is paused
		// it is quiescent, so reporting RUNNING here would keep the run stuck in PAUSING.
		if dynRec.Kind == "serialized_worker" && serializedChainQuiescent(st, dynRec) &&
			(st.ManualPaused || st.Status == RunStatusPausing || st.Status == RunStatusPaused) {
			dynRec.Status = StatusPending
			break
		}
		dynRec.Status = StatusRunning
	}
}

// serializedChainQuiescent reports whether no slice of a rolling chain is actually executing.
func serializedChainQuiescent(st *persistedRunState, rec *nodeStateRecord) bool {
	for _, k := range rec.DynamicKeys {
		if inst := st.Nodes[dynamicInstanceCanon(rec.CanonicalAddress, k)]; inst != nil &&
			(nibWorkerNeedsStop(inst) || hasActiveAfterStep(inst)) {
			return false
		}
	}
	return true
}

func ensureNodeRecord(st *persistedRunState, p *plan.Plan, n plan.NodeSpec, modulePrefix string) *nodeStateRecord {
	canon := canonicalForNode(n, modulePrefix)
	if rec, ok := st.Nodes[canon]; ok {
		return rec
	}
	epoch := uint64(0)
	if n.Kind == "worker" {
		epoch = 1
	}
	rec := &nodeStateRecord{
		Address:          n.Address,
		CanonicalAddress: canon,
		Kind:             n.Kind,
		ModulePath:       modulePrefix,
		DependsOn:        dependsOnForPlanNode(p, n, modulePrefix),
		Status:           StatusPending,
		CurrentEpoch:     epoch,
		MergeEpoch:       1,
	}
	st.Nodes[canon] = rec
	return rec
}

// attachSerializedSlices fills the rolling-chain view of every serialized_worker coordinator.
func attachSerializedSlices(st *persistedRunState, nodes []NodeRunSummary) {
	for i := range nodes {
		rec := st.Nodes[nodes[i].CanonicalAddress]
		if rec == nil || rec.Kind != "serialized_worker" || len(rec.DynamicKeys) == 0 {
			continue
		}
		summaries := make([]SerializedSliceSummary, 0, len(rec.DynamicKeys))
		branches := make([]string, 0, len(rec.DynamicKeys))
		for _, k := range rec.DynamicKeys {
			inst := st.Nodes[dynamicInstanceCanon(rec.CanonicalAddress, k)]
			summary := SerializedSliceSummary{Key: k, Address: fmt.Sprintf("%s[%s]", rec.Address, k)}
			if inst != nil {
				summary.Address = inst.Address
				summary.Status = inst.Status
				summary.WorkBranch = inst.WorkBranch
				summary.CommitSHA = inst.CommitSHA
				summary.BasedSource = inst.BasedSource
				summary.BaseSHA = inst.BaseSHA
			}
			branches = append(branches, summary.WorkBranch)
			summaries = append(summaries, summary)
		}
		nodes[i].WorkBranches = branches
		nodes[i].Slices = summaries
	}
}

// serializedSliceTarget reports whether addr is one slice of a serialized_worker chain and returns
// that chain's coordinator plus the slice's declaration index.
func serializedSliceTarget(st *persistedRunState, addr string) (*nodeStateRecord, int, bool) {
	rec := st.Nodes[addr]
	if rec == nil || rec.Kind != "worker" || rec.ParentDynamicAddr == "" {
		return nil, 0, false
	}
	parent := st.Nodes[rec.ParentDynamicAddr]
	if parent == nil || parent.Kind != "serialized_worker" {
		return nil, 0, false
	}
	for i, k := range parent.DynamicKeys {
		if k == rec.DynamicKey {
			return parent, i, true
		}
	}
	return nil, 0, false
}

// serializedSliceSuffix returns the parent chain, the slice index and every LATER slice of a
// rolling chain in declaration order. A manual rerun and a trap rework share this computation so
// the chain always re-serializes from the reworked slice's new output and no successor keeps a
// baseline that predates the rework (§3.3).
func serializedSliceSuffix(st *persistedRunState, sliceCanon string) (*nodeStateRecord, int, []string) {
	parent, idx, ok := serializedSliceTarget(st, sliceCanon)
	if !ok || parent == nil {
		return nil, -1, nil
	}
	suffix := make([]string, 0, len(parent.DynamicKeys))
	for _, k := range parent.DynamicKeys[idx+1:] {
		suffix = append(suffix, dynamicInstanceCanon(parent.CanonicalAddress, k))
	}
	return parent, idx, suffix
}

// externallyMerged reports whether one record's published commit was CONFIRMED merged into an
// external branch (a `github_pr` trap / after_step observing the human-merged pull request).
// Such a commit is already published outside the Run, so any rerun/fallback/rework that would
// diverge from it is irreversible and must be refused. Merges into the Run-exclusive managed
// branch are NOT irreversible: MergeEpoch++ safely rebuilds them.
func externallyMerged(rec *nodeStateRecord) bool {
	if rec == nil {
		return false
	}
	return rec.ExternalMergedBranch != "" || rec.ExternalMergedSHA != ""
}

func collectDownstreamNodes(root *plan.Plan, st *persistedRunState, startCanon string) []string {
	g := downstreamEdges{}
	walkDownstreamPlan(g, root, "", st)

	visited := map[string]bool{startCanon: true}
	queue := []string{startCanon}
	var out []string
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range g[cur] {
			if visited[next] {
				continue
			}
			visited[next] = true
			out = append(out, next)
			queue = append(queue, next)
		}
	}
	return out
}

type downstreamEdges map[string][]string

func (g downstreamEdges) add(from, to string) {
	g[from] = append(g[from], to)
}

func walkDownstreamPlan(g downstreamEdges, p *plan.Plan, prefix string, st *persistedRunState) {
	if p == nil {
		return
	}
	localByAddr := make(map[string]plan.NodeSpec, len(p.Nodes()))
	for _, n := range p.Nodes() {
		localByAddr[n.Address] = n
	}
	for _, n := range p.Nodes() {
		canon := canonicalForNode(n, prefix)
		for _, dep := range n.Dependencies {
			addDownstreamDependencyEdges(g, st, localByAddr, prefix, canon, dep)
		}
		if n.Kind == "dynamic_worker" || n.Kind == "serialized_worker" {
			addParentInstanceEdges(g, st, canon)
		}
		if n.Kind == "module" && n.Module != nil && n.Module.Plan != nil {
			addModuleDownstreamEdges(g, st, n, canon)
		}
	}
}

func addDownstreamDependencyEdges(g downstreamEdges, st *persistedRunState, localByAddr map[string]plan.NodeSpec, prefix, canon, dep string) {
	depNode, ok := localByAddr[dep]
	if !ok {
		return
	}
	depCanon := canonicalForNode(depNode, prefix)
	g.add(depCanon, canon)
	if depNode.Kind == "module" {
		g.add(depCanon+"::outputs", canon)
	}
	if depNode.Kind == "dynamic_worker" || depNode.Kind == "serialized_worker" {
		addDynamicInstanceEdges(g, st, depCanon, canon)
	}
}

// addParentInstanceEdges links an aggregate to each of its own instances, so the aggregate is
// upstream of every slice it expands (the inverse of the dependency edge direction below).
func addParentInstanceEdges(g downstreamEdges, st *persistedRunState, canon string) {
	if dyn := st.Nodes[canon]; dyn != nil {
		for _, k := range dyn.DynamicKeys {
			g.add(canon, dynamicInstanceCanon(canon, k))
		}
	}
}

func addDynamicInstanceEdges(g downstreamEdges, st *persistedRunState, dynCanon, targetCanon string) {
	if dyn := st.Nodes[dynCanon]; dyn != nil {
		for _, k := range dyn.DynamicKeys {
			g.add(dynamicInstanceCanon(dynCanon, k), targetCanon)
		}
	}
}

func addModuleDownstreamEdges(g downstreamEdges, st *persistedRunState, n plan.NodeSpec, canon string) {
	g.add(canon, canon+"::outputs")
	walkDownstreamPlan(g, n.Module.Plan, canon, st)
	for _, cn := range n.Module.Plan.Nodes() {
		cnCanon := canonicalForNode(cn, canon)
		g.add(canon, cnCanon)
		g.add(cnCanon, canon+"::outputs")
		if cn.Kind == "dynamic_worker" || cn.Kind == "serialized_worker" {
			addDynamicInstanceEdges(g, st, cnCanon, canon+"::outputs")
		}
	}
}

// externalMergeRefusal returns the human-readable refusal message when one of addrs (or extra) was
// already merged into an external branch, or "" when the cascade is safe to apply.
func externalMergeRefusal(st *persistedRunState, addrs []string, extra *nodeStateRecord) string {
	merged := firstExternallyMerged(st, addrs)
	if merged == nil && externallyMerged(extra) {
		merged = extra
	}
	if merged == nil {
		return ""
	}
	return fmt.Sprintf("node %s was merged externally into %s @ %s and is irreversible",
		merged.CanonicalAddress, merged.ExternalMergedBranch, merged.ExternalMergedSHA)
}

// firstExternallyMerged returns the first externally merged record among the given nodes and their
// dynamic children, or nil when none is externally merged.
func firstExternallyMerged(st *persistedRunState, addrs []string) *nodeStateRecord {
	for _, addr := range addrs {
		rec := st.Nodes[addr]
		if rec == nil {
			continue
		}
		if externallyMerged(rec) {
			return rec
		}
		if (rec.Kind == "dynamic_worker" || rec.Kind == "serialized_worker") && rec.DynamicExpanded {
			for _, k := range rec.DynamicKeys {
				if child := st.Nodes[dynamicInstanceCanon(addr, k)]; externallyMerged(child) {
					return child
				}
			}
		}
	}
	return nil
}

// clearBasePair clears the pinned (BasedSource, BaseSHA) pair atomically. The two fields are only
// meaningful together, so a cascade reset must never leave a stale ref behind for the next dispatch.
// clearBasePair drops a node's pinned (BasedSource, BaseSHA) baseline together with the repository
// it was pinned on: the three fields are one unit, so releasing only some of them would leave the
// next reconcile deriving a remote that does not serve the pinned commit. The pin latch exists to
// protect that triple from being re-derived, so it goes with it: leaving it set would let the next
// reconcile write a BaseSHA from the plan against an absent ref and persist a torn baseline that
// only the enqueue-time anchor masks.
func clearBasePair(rec *nodeStateRecord) {
	rec.BasedSource = ""
	rec.BaseSHA = ""
	rec.BasePairPinned = false
	rec.RepoURL = ""
}

// clearAfterChainPublicationState forgets the after-chain publication/pin state of an
// invalidated chain. Prior refs stay in the Run cleanup ledger; a rerun or rework must publish
// and enqueue its own verified result instead of inheriting the previous attempt's state.
func clearAfterChainPublicationState(rec *nodeStateRecord) {
	if rec == nil {
		return
	}
	rec.AfterChainCandidateRef = ""
	rec.AfterChainCandidateSHA = ""
	rec.AfterChainCandidatePending = false
	rec.AfterChainCandidateConfirmed = false
	rec.AfterChainUnverified = false
	rec.AfterChainUnverifiedBranch = ""
	rec.AfterChainUnverifiedSHA = ""
	rec.ExternalMergedBranch = ""
	rec.ExternalMergedSHA = ""
}

func resetMergeRecordForCascade(rec *nodeStateRecord) {
	resetWritablePathState(rec)
	rec.MergeEpoch++
	rec.Status = StatusPending
	rec.AfterSteps = nil
	rec.AfterChainResolved = false
	rec.AfterChainArmed = false
	clearAfterChainPublicationState(rec)
	clearBasePair(rec)
	rec.CommitSHA = ""
	rec.CandidateBranch = ""
	rec.WorkPromotionPending = false
	rec.LatestTargetSHA = ""
	rec.ExpectedSources = nil
	rec.SourcesKnown = false
	rec.EnqueuedSources = make(map[string]string)
	rec.MergeCandidates = make(map[string]MergeCandidateTrack)
	rec.ReworkCounts = nil
	rec.LastMergeGateFailures = nil
	rec.FallbackAdvancing = nil
	// A cascade invalidates the epoch and the baseline, so it also invalidates the Git operation
	// that was answering for them: the late reply is fenced out by the token it no longer owns.
	rec.PendingGitOp = nil
	rec.ErrorMessage = ""
}

func resetDynamicParentForCascade(st *persistedRunState, dynRec *nodeStateRecord, resetWorkerAddrs *[]string) {
	resetWritablePathState(dynRec)
	for _, k := range dynRec.DynamicKeys {
		instAddr := dynamicInstanceCanon(dynRec.CanonicalAddress, k)
		if inst := st.Nodes[instAddr]; inst != nil {
			*resetWorkerAddrs = append(*resetWorkerAddrs, instAddr)
			delete(st.Nodes, instAddr)
		}
	}
	dynRec.Status = StatusPending
	dynRec.DynamicExpanded = false
	dynRec.DynamicKeys = nil
	dynRec.DynamicElements = nil
	dynRec.AfterSteps = nil
	dynRec.AfterChainResolved = false
	dynRec.AfterChainArmed = false
	clearAfterChainPublicationState(dynRec)
	dynRec.ErrorMessage = ""
}

// resetSerializedParentForCascade restarts a serialized_worker chain from scratch: every slice is
// dropped and the coordinator forgets its rolling result. The pinned initial upstream triple is
// kept so slice 0 re-derives the same baseline after the cold start.
func resetSerializedParentForCascade(st *persistedRunState, rec *nodeStateRecord, resetWorkerAddrs *[]string) {
	resetWritablePathState(rec)
	for _, k := range rec.DynamicKeys {
		instAddr := dynamicInstanceCanon(rec.CanonicalAddress, k)
		if inst := st.Nodes[instAddr]; inst != nil {
			*resetWorkerAddrs = append(*resetWorkerAddrs, instAddr)
			delete(st.Nodes, instAddr)
		}
	}
	rec.Status = StatusPending
	rec.DynamicExpanded = false
	rec.DynamicKeys = nil
	rec.DynamicElements = nil
	rec.AfterSteps = nil
	rec.AfterChainResolved = false
	rec.AfterChainArmed = false
	clearAfterChainPublicationState(rec)
	rec.RepoURL = ""
	rec.WorkBranch = ""
	rec.CandidateBranch = ""
	rec.WorkPromotionPending = false
	rec.CommitSHA = ""
	rec.PendingGitOp = nil
	rec.ErrorMessage = ""
}

func resetModuleRecordForCascade(rec *nodeStateRecord) {
	rec.Status = StatusPending
	rec.BoundInputs = nil
	rec.ModuleOutputs = nil
	rec.ErrorMessage = ""
}

func resetWorkerRecordForCascade(rec *nodeStateRecord, clearBase bool) {
	resetWritablePathState(rec)
	bumpNibTaskGenerationIfOwned(rec)
	clearResumeLineageFields(rec)
	clearForceAcceptOverride(rec)
	rec.Status = StatusPending
	rec.AfterSteps = nil
	rec.AfterChainResolved = false
	rec.AfterChainArmed = false
	// The invalidated chain's after-chain publication state belongs to the previous epoch: a
	// rerun must publish and enqueue its own verified result, never inherit a stale unverified
	// flag or pinned candidate from the earlier attempt. Prior refs stay in the cleanup ledger.
	clearAfterChainPublicationState(rec)
	if clearBase {
		clearBasePair(rec)
	}
	rec.CommitSHA = ""
	rec.CandidateBranch = ""
	rec.WorkPromotionPending = false
	rec.Result = nil
	rec.Artifacts = nil
	rec.FallbackAdvancing = nil
	rec.PendingGitOp = nil
	rec.ErrorMessage = ""
}

// instanceKeyFromAddr returns the bracket key of an expanded instance address
// ("serialized_worker.impl[slice-0]" -> "slice-0").
func instanceKeyFromAddr(addr string) (string, bool) {
	open := strings.LastIndex(addr, "[")
	if open < 0 || !strings.HasSuffix(addr, "]") || open+1 >= len(addr) {
		return "", false
	}
	return addr[open+1 : len(addr)-1], true
}

// serializedWorkerElementByName returns the planned workers element declared under name.
func serializedWorkerElementByName(workers cty.Value, name string) (cty.Value, bool) {
	if workers == cty.NilVal {
		return cty.NilVal, false
	}
	unmarked, _ := workers.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() {
		return cty.NilVal, false
	}
	for it := unmarked.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		if elem == cty.NilVal || !elem.Type().IsObjectType() || !elem.Type().HasAttribute("name") {
			continue
		}
		nv := elem.GetAttr("name")
		if nv == cty.NilVal || nv.IsNull() || !nv.IsKnown() || !nv.Type().Equals(cty.String) {
			continue
		}
		if nv.AsString() == name {
			return elem, true
		}
	}
	return cty.NilVal, false
}

// dynamicWorkerElementWithFallback returns the first workers element whose fallbacks list
// declares fbName.
func dynamicWorkerElementWithFallback(workers cty.Value, fbName string) (cty.Value, bool) {
	if workers == cty.NilVal {
		return cty.NilVal, false
	}
	unmarked, _ := workers.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() {
		return cty.NilVal, false
	}
	for it := unmarked.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		if elem == cty.NilVal || !elem.Type().IsObjectType() || !elem.Type().HasAttribute("fallbacks") {
			continue
		}
		fbs := elem.GetAttr("fallbacks")
		fbsUnmarked, _ := fbs.UnmarkDeep()
		if fbsUnmarked == cty.NilVal || fbsUnmarked.IsNull() || !fbsUnmarked.IsKnown() || !fbsUnmarked.CanIterateElements() {
			continue
		}
		for fbIt := fbsUnmarked.ElementIterator(); fbIt.Next(); {
			_, fbElem := fbIt.Element()
			if readCtyStringAttr(fbElem, "name") == fbName {
				return elem, true
			}
		}
	}
	return cty.NilVal, false
}

func lookupFallbackSpec(root *plan.Plan, nodeCanon, fbName string) (int, string, error) {
	found := findPlanNodeCanon(root, nodeCanon, true)
	if found == nil {
		return 0, "", fmt.Errorf("worker node %q not found in plan", nodeCanon)
	}
	cfgVal, err := fallbackConfigValue(*found, nodeCanon, fbName)
	if err != nil {
		return 0, "", err
	}
	return lookupFallbackEntry(cfgVal, nodeCanon, fbName)
}

// findPlanNodeCanon walks the plan tree for the node whose canonical address matches target.
// Dynamic/serialized instances may match their coordinator's `[key]` prefix when expanded is set.
func findPlanNodeCanon(root *plan.Plan, target string, expanded bool) *plan.NodeSpec {
	var found *plan.NodeSpec
	var search func(p *plan.Plan, prefix string)
	search = func(p *plan.Plan, prefix string) {
		if p == nil || found != nil {
			return
		}
		for _, n := range p.Nodes() {
			canon := canonicalForNode(n, prefix)
			isExpanded := expanded && (n.Kind == "dynamic_worker" || n.Kind == "serialized_worker") && strings.HasPrefix(target, canon+"[")
			if canon == target || isExpanded {
				cp := n
				found = &cp
				return
			}
			if n.Kind == "module" && n.Module != nil && n.Module.Plan != nil {
				search(n.Module.Plan, canon)
			}
		}
	}
	search(root, "")
	return found
}

// fallbackConfigValue resolves the config object whose fallbacks list applies to the node.
func fallbackConfigValue(found plan.NodeSpec, nodeCanon, fbName string) (cty.Value, error) {
	cfgVal := found.Config
	if found.Kind == "dynamic_worker" && cfgVal.Type().IsObjectType() && cfgVal.Type().HasAttribute("workers") {
		// Fallbacks live inside each workers element, so search the element objects; the
		// first element that declares the requested fallback wins.
		elem, ok := dynamicWorkerElementWithFallback(cfgVal.GetAttr("workers"), fbName)
		if !ok {
			return cty.NilVal, fmt.Errorf("node %q has no fallback %q", nodeCanon, fbName)
		}
		return elem, nil
	}
	if found.Kind == "serialized_worker" && cfgVal.Type().IsObjectType() && cfgVal.Type().HasAttribute("workers") {
		// A serialized slice's fallbacks live on its OWN workers element, so resolve the element
		// by the slice key and only then read its fallbacks list.
		workers := cfgVal.GetAttr("workers")
		elem, ok := cty.NilVal, false
		if key, hasKey := instanceKeyFromAddr(nodeCanon); hasKey {
			elem, ok = serializedWorkerElementByName(workers, key)
		}
		if !ok {
			// A deferred element name is unknowable from the archived plan, so fall back to the
			// element that actually declares the requested fallback.
			elem, ok = dynamicWorkerElementWithFallback(workers, fbName)
		}
		if !ok {
			return cty.NilVal, fmt.Errorf("node %q has no fallback %q", nodeCanon, fbName)
		}
		return elem, nil
	}
	return cfgVal, nil
}

// lookupFallbackEntry reads max_reworks and target for fbName from the resolved config.
func lookupFallbackEntry(cfgVal cty.Value, nodeCanon, fbName string) (int, string, error) {
	if cfgVal == cty.NilVal || !cfgVal.Type().IsObjectType() || !cfgVal.Type().HasAttribute("fallbacks") {
		return 0, "", fmt.Errorf("node %q has no fallback %q", nodeCanon, fbName)
	}
	fbs := cfgVal.GetAttr("fallbacks")
	if fbs.IsNull() || !fbs.IsKnown() || !fbs.CanIterateElements() {
		return 0, "", fmt.Errorf("node %q fallback %q list invalid", nodeCanon, fbName)
	}
	for it := fbs.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		if readCtyStringAttr(elem, "name") == fbName {
			return fallbackMaxReworks(elem), readCtyStringAttr(elem, "target"), nil
		}
	}
	return 0, "", fmt.Errorf("fallback %q not found on %q", fbName, nodeCanon)
}

func fallbackMaxReworks(elem cty.Value) int {
	maxReworks := 2
	if maxVal := getCtyAttr(elem, "max_reworks"); maxVal != cty.NilVal && !maxVal.IsNull() && maxVal.IsKnown() && maxVal.Type().Equals(cty.Number) {
		i64, _ := maxVal.AsBigFloat().Int64()
		if i64 > 0 {
			maxReworks = int(i64)
		}
	}
	return maxReworks
}

func lookupMergeMaxReworks(root *plan.Plan, mergeCanon string) int {
	found := findPlanNodeCanon(root, mergeCanon, false)
	if found == nil || !mergeMaxReworksExplicit(found) {
		return defaultMergeMaxReworks
	}
	maxVal := getCtyAttr(found.Config, "max_reworks")
	if maxVal == cty.NilVal || maxVal.IsNull() || !maxVal.IsKnown() || !maxVal.Type().Equals(cty.Number) {
		return defaultMergeMaxReworks
	}
	i64, accuracy := maxVal.AsBigFloat().Int64()
	if accuracy != big.Exact || i64 < 0 || i64 > math.MaxInt {
		return defaultMergeMaxReworks
	}
	return int(i64)
}

func effectiveMergeMaxReworks(root *plan.Plan, mergeCanon string, rec *nodeStateRecord) int {
	if rec != nil && rec.MergeMaxReworksSet {
		if rec.MergeMaxReworksExplicit && rec.MergeMaxReworks >= 0 {
			return rec.MergeMaxReworks
		}
		// An evaluated null override and an omitted HCL value both clear the explicit limit.
		return defaultMergeMaxReworks
	}
	return lookupMergeMaxReworks(root, mergeCanon)
}

func mergeMaxReworksExplicit(found *plan.NodeSpec) bool {
	setVal := getCtyAttr(found.Config, "max_reworks_set")
	if setVal != cty.NilVal && !setVal.IsNull() && setVal.IsKnown() && setVal.Type().Equals(cty.Bool) {
		return setVal.True()
	}
	// Archives predating the marker encode an explicit limit as a bare number.
	maxVal := getCtyAttr(found.Config, "max_reworks")
	return maxVal != cty.NilVal && !maxVal.IsNull() && maxVal.IsKnown() && maxVal.Type().Equals(cty.Number)
}

func resolveModuleScopedTarget(modulePath, target string) string {
	trimmed := strings.TrimSpace(target)
	if modulePath == "" || strings.HasPrefix(trimmed, modulePath+".") {
		return trimmed
	}
	return modulePath + "." + trimmed
}

func extractNodeResourceCatalog(
	rootPlan *plan.Plan,
	currentPlan *plan.Plan,
	parentPlans []*plan.Plan,
) (
	map[string]sandboxspec.SandboxConfig,
	map[string]harnessspec.HarnessConfig,
	map[string]provider.Config,
	[]mcppkg.Config,
	[]toolruntime.MCPResourceSpec,
	map[string]plan.ToolSpec,
	map[string]runner.ExternalToolEnvConfig,
	error,
) {
	sandboxes := make(map[string]sandboxspec.SandboxConfig)
	harnesses := make(map[string]harnessspec.HarnessConfig)
	providers := make(map[string]provider.Config)
	var mcpServers []mcppkg.Config
	var mcpResources []toolruntime.MCPResourceSpec
	toolEnvs := make(map[string]runner.ExternalToolEnvConfig)

	toolsMap := make(map[string]plan.ToolSpec)
	if rootPlan != nil {
		maps.Copy(toolsMap, rootPlan.Tools())
	}
	if currentPlan != nil {
		maps.Copy(toolsMap, currentPlan.Tools())
	}

	for _, p := range resourceCatalogPlans(rootPlan, parentPlans, currentPlan) {
		for _, n := range p.Nodes() {
			if err := addNodeResourceCatalog(n, sandboxes, harnesses, providers, &mcpServers, &mcpResources); err != nil {
				return nil, nil, nil, nil, nil, nil, nil, err
			}
		}
	}
	return sandboxes, harnesses, providers, mcpServers, mcpResources, toolsMap, toolEnvs, nil
}

func resourceCatalogPlans(rootPlan *plan.Plan, parentPlans []*plan.Plan, currentPlan *plan.Plan) []*plan.Plan {
	plans := make([]*plan.Plan, 0, len(parentPlans)+2)
	if rootPlan != nil {
		plans = append(plans, rootPlan)
	}
	for _, pp := range parentPlans {
		if pp != nil && pp != rootPlan {
			plans = append(plans, pp)
		}
	}
	if currentPlan != nil && currentPlan != rootPlan {
		plans = append(plans, currentPlan)
	}
	return plans
}

func addNodeResourceCatalog(
	n plan.NodeSpec,
	sandboxes map[string]sandboxspec.SandboxConfig,
	harnesses map[string]harnessspec.HarnessConfig,
	providers map[string]provider.Config,
	mcpServers *[]mcppkg.Config,
	mcpResources *[]toolruntime.MCPResourceSpec,
) error {
	canon := canonicalForNode(n, "")
	switch n.Kind {
	case "sandbox":
		sb, err := decodeSandboxFromPlanConfig(n.Config)
		if err != nil {
			return err
		}
		sandboxes[canon] = sb
		if n.Address != canon {
			sandboxes[n.Address] = sb
		}
		sandboxes[nodeSimpleName(n)] = sb
	case "harness":
		h := decodeHarnessFromPlanConfig(n.Config, nodeSimpleName(n))
		harnesses[canon] = h
		if n.Address != canon {
			harnesses[n.Address] = h
		}
		harnesses[h.Name] = h
	case "model_provider":
		prov := decodeProviderFromPlanConfig(n.Config)
		providers[canon] = prov
		if n.Address != canon {
			providers[n.Address] = prov
		}
		providers[nodeSimpleName(n)] = prov
	case "mcp_server":
		srv, specs := decodeMCPFromPlanConfig(n, canon)
		*mcpServers = append(*mcpServers, srv)
		*mcpResources = append(*mcpResources, specs...)
	}
	return nil
}

func extractMergeSandboxConfig(
	sandboxRef cty.Value,
	evalCtx *hcl.EvalContext,
	currentPlan *plan.Plan,
	parentPlans []*plan.Plan,
) (sandboxspec.SandboxConfig, error) {
	plans := append(slices.Clone(parentPlans), currentPlan)
	if sandboxRef != cty.NilVal && !sandboxRef.IsNull() && sandboxRef.IsWhollyKnown() && sandboxRef.Type().IsObjectType() {
		if addr := readCtyStringAttr(sandboxRef, "address"); addr != "" {
			if cfg, ok, err := lookupSandboxByAddr(plans, addr); ok {
				return cfg, err
			}
		}
	}
	if evalCtx == nil || evalCtx.Variables == nil {
		return sandboxspec.SandboxConfig{}, nil
	}
	sbObj, ok := evalCtx.Variables["sandbox"]
	if !ok || sbObj == cty.NilVal || sbObj.IsNull() || !sbObj.IsKnown() || !sbObj.Type().IsObjectType() {
		return sandboxspec.SandboxConfig{}, nil
	}
	sbMap := sbObj.AsValueMap()
	for _, key := range sortedMapKeys(sbMap) {
		v := sbMap[key]
		if addr := readCtyStringAttr(v, "address"); addr != "" {
			if cfg, ok, err := lookupSandboxByAddr(plans, addr); ok {
				return cfg, err
			}
		}
	}
	return sandboxspec.SandboxConfig{}, nil
}

func lookupSandboxByAddr(plans []*plan.Plan, addr string) (sandboxspec.SandboxConfig, bool, error) {
	for _, p := range plans {
		if p == nil {
			continue
		}
		for _, n := range p.Nodes() {
			if n.Kind == "sandbox" && (canonicalForNode(n, "") == addr || n.Address == addr) {
				cfg, err := decodeSandboxFromPlanConfig(n.Config)
				if err != nil {
					return sandboxspec.SandboxConfig{}, true, err
				}
				return cfg, true, nil
			}
		}
	}
	return sandboxspec.SandboxConfig{}, false, nil
}

func decodeSandboxFromPlanConfig(val cty.Value) (sandboxspec.SandboxConfig, error) {
	cfg := sandboxspec.SandboxConfig{
		Runtime: readCtyStringAttr(val, "runtime"),
		Image:   readCtyStringAttr(val, "image"),
		Network: readCtyStringAttr(val, "network"),
		Driver:  readCtyStringAttr(val, "driver"),
	}
	if cfg.Network == "" {
		cfg.Network = "none"
	}
	if mountsVal := getCtyAttr(val, "mounts"); mountsVal != cty.NilVal && !mountsVal.IsNull() && mountsVal.IsKnown() && mountsVal.CanIterateElements() {
		for it := mountsVal.ElementIterator(); it.Next(); {
			_, m := it.Element()
			cfg.Mounts = append(cfg.Mounts, sandboxspec.MountSpec{
				Source:   readCtyStringAttr(m, "source"),
				Target:   readCtyStringAttr(m, "target"),
				ReadOnly: readCtyBoolAttr(m, "read_only"),
				Overlay:  readCtyBoolAttr(m, "overlay"),
			})
		}
	}
	if resVal := getCtyAttr(val, "resources"); resVal != cty.NilVal && !resVal.IsNull() && resVal.IsKnown() && resVal.Type().IsObjectType() {
		cfg.Resources = decodeResourcesFromPlanConfig(resVal)
	}
	if constraintsVal := getCtyAttr(val, "constraints"); constraintsVal != cty.NilVal {
		cfg.Constraints = decodeConstraintSpecsFromPlanConfig(constraintsVal)
	}
	if affinitiesVal := getCtyAttr(val, "affinities"); affinitiesVal != cty.NilVal {
		cfg.Affinities = decodeAffinitySpecsFromPlanConfig(affinitiesVal)
	}
	if nestingVal := getCtyAttr(val, "container_nesting"); nestingVal != cty.NilVal && !nestingVal.IsNull() && nestingVal.IsKnown() && nestingVal.Type().IsObjectType() {
		nesting := &sandboxspec.ContainerNestingSpec{
			Runtime:        readCtyStringAttr(nestingVal, "runtime"),
			Image:          readCtyStringAttr(nestingVal, "image"),
			StartupTimeout: readCtyStringAttr(nestingVal, "startup_timeout"),
			RegistryMirror: readCtyStringAttr(nestingVal, "registry_mirror"),
			Env:            readCtyStringMapAttr(nestingVal, "env"),
			EnvRefs:        readCtyStringMapAttr(nestingVal, "env_refs"),
		}
		if priv := getCtyAttr(nestingVal, "privileged"); priv != cty.NilVal && !priv.IsNull() && priv.IsKnown() && priv.Type().Equals(cty.Bool) {
			nesting.Privileged = priv.True()
		}
		if resVal := getCtyAttr(nestingVal, "resources"); resVal != cty.NilVal && !resVal.IsNull() && resVal.IsKnown() && resVal.Type().IsObjectType() {
			nesting.Resources = decodeResourcesFromPlanConfig(resVal)
		}
		cfg.ContainerNesting = nesting
	}
	return cfg, nil
}

func decodeResourcesFromPlanConfig(val cty.Value) *sandboxspec.ResourcesSpec {
	return &sandboxspec.ResourcesSpec{
		CPUs:    readCtyStringAttr(val, "cpus"),
		Memory:  readCtyStringAttr(val, "memory"),
		Devices: decodeDeviceSpecsFromPlanConfig(getCtyAttr(val, "devices")),
	}
}

// decodeConstraintSpecsFromPlanConfig restores sandbox/node scheduling
// constraints. Plans written before slice 060 lack these attributes entirely or
// store an empty list; both decode to a nil slice.
func decodeConstraintSpecsFromPlanConfig(val cty.Value) []sandboxspec.ConstraintSpec {
	if val == cty.NilVal {
		return nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() {
		return nil
	}
	var specs []sandboxspec.ConstraintSpec
	for it := unmarked.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		specs = append(specs, sandboxspec.ConstraintSpec{
			Attribute: readCtyStringAttr(elem, "attribute"),
			Operator:  defaultPlanOperator(readCtyStringAttr(elem, "operator")),
			Value:     readCtyStringAttr(elem, "value"),
		})
	}
	return specs
}

// decodeAffinitySpecsFromPlanConfig restores weighted affinities while keeping
// plans produced before slice 060 loadable.
func decodeAffinitySpecsFromPlanConfig(val cty.Value) []sandboxspec.AffinitySpec {
	if val == cty.NilVal {
		return nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() {
		return nil
	}
	var specs []sandboxspec.AffinitySpec
	for it := unmarked.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		weight, _ := readCtyIntAttr(elem, "weight")
		specs = append(specs, sandboxspec.AffinitySpec{
			Attribute: readCtyStringAttr(elem, "attribute"),
			Operator:  defaultPlanOperator(readCtyStringAttr(elem, "operator")),
			Value:     readCtyStringAttr(elem, "value"),
			Weight:    weight,
		})
	}
	return specs
}

// decodeDeviceSpecsFromPlanConfig restores outer resources.device declarations.
// A device without an explicit count defaults to one device, matching the HCL
// default that the planner applies before exporting.
func decodeDeviceSpecsFromPlanConfig(val cty.Value) []sandboxspec.DeviceSpec {
	if val == cty.NilVal {
		return nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() {
		return nil
	}
	var specs []sandboxspec.DeviceSpec
	for it := unmarked.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		count, ok := readCtyIntAttr(elem, "count")
		if !ok {
			count = 1
		}
		specs = append(specs, sandboxspec.DeviceSpec{
			Name:        readCtyStringAttr(elem, "name"),
			Count:       count,
			Constraints: decodeConstraintSpecsFromPlanConfig(getCtyAttr(elem, "constraints")),
			Affinities:  decodeAffinitySpecsFromPlanConfig(getCtyAttr(elem, "affinities")),
		})
	}
	return specs
}

// defaultPlanOperator mirrors the HCL default when a plan omits the operator.
func defaultPlanOperator(operator string) string {
	if operator == "" {
		return "="
	}
	return operator
}

// readCtyIntAttr reads an integral cty number attribute, reporting whether it
// was present and known.
func readCtyIntAttr(val cty.Value, attr string) (int, bool) {
	v := getCtyAttr(val, attr)
	if v == cty.NilVal {
		return 0, false
	}
	unmarked, _ := v.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.Number) {
		return 0, false
	}
	i64, accuracy := unmarked.AsBigFloat().Int64()
	if accuracy != big.Exact {
		return 0, false
	}
	return int(i64), true
}

func decodeHarnessFromPlanConfig(val cty.Value, fallbackName string) harnessspec.HarnessConfig {
	name := readCtyStringAttr(val, "name")
	if name == "" {
		name = fallbackName
	}
	sig := harnessspec.SignatureMode(readCtyStringAttr(val, "signature"))
	if sig == "" {
		sig = harnessspec.SignatureModeAuto
	}
	optsVal := getCtyAttr(val, "options")
	if optsVal == cty.NilVal {
		optsVal = cty.NullVal(cty.EmptyObject)
	}
	return harnessspec.HarnessConfig{
		Name:        name,
		Source:      readCtyStringAttr(val, "source"),
		SourceHost:  readCtyStringAttr(val, "source_host"),
		SourceOwner: readCtyStringAttr(val, "source_owner"),
		SourceRepo:  readCtyStringAttr(val, "source_repo"),
		Version:     readCtyStringAttr(val, "version"),
		Signature:   sig,
		SigningKey:  readCtyStringAttr(val, "signing_key"),
		EnvRefs:     readCtyStringMapAttr(val, "env_refs"),
		Options:     optsVal,
	}
}

func decodeProviderFromPlanConfig(val cty.Value) provider.Config {
	cfg := provider.Config{
		Type:           provider.Type(readCtyStringAttr(val, "type")),
		Endpoint:       readCtyStringAttr(val, "endpoint"),
		Headers:        getCtyAttr(val, "headers"),
		APIKey:         readOptionalCtyStringPtr(val, "api_key"),
		APIKeyRef:      readOptionalCtyStringPtr(val, "api_key_ref"),
		BearerToken:    readOptionalCtyStringPtr(val, "bearer_token"),
		BearerTokenRef: readOptionalCtyStringPtr(val, "bearer_token_ref"),
	}
	if w := readOptionalCtyStringPtr(val, "wire_api"); w != nil {
		wt := provider.WireAPI(*w)
		cfg.WireAPI = &wt
	}
	if tr := readOptionalCtyStringPtr(val, "transport"); tr != nil {
		tt := provider.Transport(*tr)
		cfg.Transport = &tt
	}
	if rVal := getCtyAttr(val, "retry"); rVal != cty.NilVal && !rVal.IsNull() && rVal.IsKnown() && rVal.Type().IsObjectType() {
		if n := readOptionalCtyIntPtr(rVal, "lifecycle_retries"); n != nil {
			cfg.Retry.LifecycleRetries = n
		}
		if n := readOptionalCtyIntPtr(rVal, "model_call_retries"); n != nil {
			cfg.Retry.ModelCallRetries = n
		}
		if n := readOptionalCtyIntPtr(rVal, "interval_seconds"); n != nil {
			d := time.Duration(*n) * time.Second
			cfg.Retry.Interval = &d
		}
		if n := readOptionalCtyIntPtr(rVal, "max_interval_seconds"); n != nil {
			d := time.Duration(*n) * time.Second
			cfg.Retry.MaxInterval = &d
		}
		if regex := readCtyStringSlice(rVal, "error_message_regex"); regex != nil {
			cfg.Retry.ErrorMessageRegex = regex
		}
	}
	return cfg
}

func decodeMCPFromPlanConfig(n plan.NodeSpec, canon string) (mcppkg.Config, []toolruntime.MCPResourceSpec) {
	cfg := n.Config
	name := readCtyStringAttr(cfg, "name")
	if name == "" {
		name = nodeSimpleName(n)
	}
	runtimeName := readCtyStringAttr(cfg, "runtime_name")
	if runtimeName == "" {
		runtimeName = canon
	}
	var timeout time.Duration
	if ns := readOptionalCtyIntPtr(cfg, "timeout_nanoseconds"); ns != nil && *ns > 0 {
		timeout = time.Duration(*ns)
	}
	if timeout == 0 {
		timeout = mcppkg.DefaultTimeout
	}
	srv := mcppkg.Config{
		Name:        name,
		RuntimeName: runtimeName,
		Transport:   mcppkg.Transport(readCtyStringAttr(cfg, "transport")),
		Tools:       readCtyStringSlice(cfg, "tools"),
		Resources:   readCtyStringSlice(cfg, "resources"),
		Timeout:     timeout,
	}
	if hVal := getCtyAttr(cfg, "http"); hVal != cty.NilVal && !hVal.IsNull() && hVal.IsKnown() && hVal.Type().IsObjectType() {
		srv.HTTP = &mcppkg.HTTPConfig{
			URL:            readCtyStringAttr(hVal, "url"),
			Headers:        readCtyStringMapAttr(hVal, "headers"),
			BearerToken:    readOptionalCtyStringPtr(hVal, "bearer_token"),
			BearerTokenRef: readOptionalCtyStringPtr(hVal, "bearer_token_ref"),
		}
	}
	if sVal := getCtyAttr(cfg, "stdio"); sVal != cty.NilVal && !sVal.IsNull() && sVal.IsKnown() && sVal.Type().IsObjectType() {
		srv.Stdio = &mcppkg.StdioConfig{
			Command:          readCtyStringAttr(sVal, "command"),
			Args:             readCtyStringSlice(sVal, "args"),
			Env:              readCtyStringMapAttr(sVal, "env"),
			EnvRefs:          readCtyStringMapAttr(sVal, "env_refs"),
			WorkingDirectory: readCtyStringAttr(sVal, "working_directory"),
		}
	}
	specs := make([]toolruntime.MCPResourceSpec, 0, len(srv.Resources))
	for _, uri := range srv.Resources {
		specs = append(specs, toolruntime.MCPResourceSpec{
			ID:         mcpResourceIDFor(runtimeName, name, uri),
			ServerName: name,
			URI:        uri,
		})
	}
	return srv, specs
}

func mcpResourceIDFor(canonical, name, resource string) string {
	digest := sha256.Sum256([]byte("sofa/mcp-resource-id/v1\x00" + canonical + "\x00" + resource))
	return "mcp_resource_" + mcpIDPart(name) + "__" + mcpIDPart(resource) + "_" + mcpUUIDFromDigest(digest)
}

func mcpUUIDFromDigest(digest [sha256.Size]byte) string {
	digest[6] = (digest[6] & 0x0f) | 0x80
	digest[8] = (digest[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", digest[0:4], digest[4:6], digest[6:8], digest[8:10], digest[10:16])
}

func mcpIDPart(value string) string {
	var result strings.Builder
	for _, ch := range value {
		switch {
		case ch >= 'a' && ch <= 'z',
			ch >= 'A' && ch <= 'Z',
			ch >= '0' && ch <= '9',
			ch == '_', ch == '-':
			result.WriteRune(ch)
		default:
			result.WriteByte('_')
		}
	}
	if result.Len() == 0 {
		return "tool"
	}
	return result.String()
}

func resolveWorkerImports(st *persistedRunState, mat WorkerConfig) ([]artifact.ImportRequest, error) {
	if len(mat.Imports) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(mat.Imports))
	for name := range mat.Imports {
		names = append(names, name)
	}
	sort.Strings(names)

	reqs := make([]artifact.ImportRequest, 0, len(names))
	for _, name := range names {
		imp := mat.Imports[name]
		var srcs []artifact.ImportSource
		if imp.Sources != cty.NilVal && !imp.Sources.IsNull() && imp.Sources.IsKnown() && imp.Sources.CanIterateElements() {
			for it := imp.Sources.ElementIterator(); it.Next(); {
				_, elem := it.Element()
				id := readCtyStringAttr(elem, "id")
				if id == "" {
					continue
				}
				pub, ok := st.PublishedArtifacts[id]
				if !ok {
					return nil, fmt.Errorf("import_artifact %q references unpublished artifact id %q", name, id)
				}
				srcs = append(srcs, artifact.ImportSource{Artifact: pub})
			}
		}
		reqs = append(reqs, artifact.ImportRequest{
			Name:    name,
			RelPath: imp.Path,
			Sources: srcs,
		})
	}
	return reqs, nil
}

func buildSourceAuthMap(st *persistedRunState) map[string]git.AuthConfig {
	out := make(map[string]git.AuthConfig, len(st.Sources))
	for _, s := range st.Sources {
		norm := gitx.NormalizeRepoURL(s.URL)
		out[norm] = git.AuthConfig{TokenRef: s.TokenRef, SSHKeyRef: s.SSHKeyRef}
	}
	return out
}

func authRefsForRepo(byRepo map[string]git.AuthConfig, repoURL string) (git.AuthConfig, []string) {
	auth := byRepo[gitx.NormalizeRepoURL(repoURL)]
	var keys []string
	if auth.TokenRef != nil {
		keys = append(keys, *auth.TokenRef)
	}
	if auth.SSHKeyRef != nil {
		keys = append(keys, *auth.SSHKeyRef)
	}
	return auth, keys
}

func findSourceCredentialRefs(st *persistedRunState, repoURL string) (*string, *string) {
	norm := gitx.NormalizeRepoURL(repoURL)
	for _, key := range sortedMapKeys(st.Sources) {
		s := st.Sources[key]
		if norm == "" || gitx.NormalizeRepoURL(s.URL) == norm {
			return s.TokenRef, s.SSHKeyRef
		}
	}
	return nil, nil
}

func inferSingleSourceURL(st *persistedRunState, currentPlan *plan.Plan) string {
	if currentPlan != nil {
		var found string
		count := 0
		for _, n := range currentPlan.Nodes() {
			if n.Kind == "source" {
				if u := readCtyStringAttr(n.Config, "url"); u != "" {
					found = u
					count++
				}
			}
		}
		if count == 1 {
			return found
		}
	}
	urls := make(map[string]struct{}, len(st.Sources))
	var single string
	for _, s := range st.Sources {
		if s.URL != "" {
			urls[s.URL] = struct{}{}
			single = s.URL
		}
	}
	if len(urls) == 1 {
		return single
	}
	return ""
}

// plannedDynamicParallelism returns the positive parallelism declared on a dynamic_worker
// node, or nil when absent/non-positive so unbounded fan-out is preserved.
func plannedDynamicParallelism(cfg cty.Value) *int {
	p := readOptionalCtyIntPtr(cfg, "parallelism")
	if p == nil || *p < 1 {
		return nil
	}
	return p
}

func dynamicWorkerDispatchLimit(cfg cty.Value, persisted *int) int {
	if persisted != nil && *persisted >= 1 {
		return *persisted
	}
	if p := plannedDynamicParallelism(cfg); p != nil {
		return *p
	}
	return 0
}

func bundleDirForPlan(loaded *plan.LoadedArchive, p *plan.Plan) string {
	if loaded == nil {
		return ""
	}
	if p != nil && strings.TrimSpace(p.BundlePath()) != "" {
		candidate := filepath.Join(loaded.ExtractDir, filepath.FromSlash(p.BundlePath()))
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return candidate
		}
	}
	if loaded.ConfigDir != "" {
		return loaded.ConfigDir
	}
	return loaded.ExtractDir
}

func canonicalForNode(n plan.NodeSpec, modulePrefix string) string {
	if strings.TrimSpace(n.CanonicalAddress) != "" {
		return n.CanonicalAddress
	}
	if modulePrefix != "" {
		return modulePrefix + "." + n.Address
	}
	return n.Address
}

// resolveDynamicParent derives the expansion host and element key of a seeded instance address
// ("dynamic_worker.tasks[a]") so a reused record keeps its aggregate wiring.
func resolveDynamicParent(canon string, nodes map[string]*nodeStateRecord) (string, string) {
	if !strings.HasSuffix(canon, "]") {
		return "", ""
	}
	open := strings.LastIndex(canon, "[")
	if open <= 0 {
		return "", ""
	}
	parentCanon := canon[:open]
	parent := nodes[parentCanon]
	if parent == nil || (parent.Kind != "dynamic_worker" && parent.Kind != "serialized_worker") {
		return "", ""
	}
	return parentCanon, canon[open+1 : len(canon)-1]
}

func dynamicInstanceCanon(dynamicCanon, key string) string {
	return fmt.Sprintf("%s[%s]", dynamicCanon, key)
}

func nodeSimpleName(n plan.NodeSpec) string {
	addr := n.Address
	dot := strings.IndexByte(addr, '.')
	if dot >= 0 && dot+1 < len(addr) {
		rest := addr[dot+1:]
		if idx := strings.IndexByte(rest, '['); idx > 0 {
			return rest[:idx]
		}
		return rest
	}
	return addr
}

func sanitizePathSegment(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "run"
	}
	return b.String()
}

func getCtyAttr(val cty.Value, attr string) cty.Value {
	if val == cty.NilVal {
		return cty.NilVal
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().IsObjectType() || !unmarked.Type().HasAttribute(attr) {
		return cty.NilVal
	}
	return val.GetAttr(attr)
}

func readCtyStringAttr(val cty.Value, attr string) string {
	v := getCtyAttr(val, attr)
	if v == cty.NilVal {
		return ""
	}
	unmarked, _ := v.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.String) {
		return ""
	}
	return strings.TrimSpace(unmarked.AsString())
}

// readCtyBoolAttr reads a known boolean attribute, defaulting to false.
func readCtyBoolAttr(val cty.Value, attr string) bool {
	v := getCtyAttr(val, attr)
	if v == cty.NilVal {
		return false
	}
	unmarked, _ := v.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.Bool) {
		return false
	}
	return unmarked.True()
}

func readOptionalCtyStringPtr(val cty.Value, attr string) *string {
	s := readCtyStringAttr(val, attr)
	if s == "" {
		return nil
	}
	return &s
}

func readOptionalCtyIntPtr(val cty.Value, attr string) *int {
	v := getCtyAttr(val, attr)
	if v == cty.NilVal {
		return nil
	}
	unmarked, _ := v.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.Number) {
		return nil
	}
	i64, _ := unmarked.AsBigFloat().Int64()
	n := int(i64)
	return &n
}

func readCtyStringSlice(val cty.Value, attr string) []string {
	v := getCtyAttr(val, attr)
	if v == cty.NilVal {
		return nil
	}
	unmarked, _ := v.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() {
		return nil
	}
	out := make([]string, 0, unmarked.LengthInt())
	for it := unmarked.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		if elem.IsNull() || !elem.IsKnown() || !elem.Type().Equals(cty.String) {
			continue
		}
		out = append(out, elem.AsString())
	}
	return out
}

func readCtyStringMapAttr(val cty.Value, attr string) map[string]string {
	v := getCtyAttr(val, attr)
	if v == cty.NilVal {
		return nil
	}
	unmarked, _ := v.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || (!unmarked.Type().IsMapType() && !unmarked.Type().IsObjectType()) {
		return nil
	}
	out := make(map[string]string, unmarked.LengthInt())
	for it := unmarked.ElementIterator(); it.Next(); {
		k, elem := it.Element()
		if elem.IsNull() || !elem.IsKnown() || !elem.Type().Equals(cty.String) {
			continue
		}
		out[k.AsString()] = elem.AsString()
	}
	return out
}

func optionalCtyString(val cty.Value, scope string) (string, error) {
	if val == cty.NilVal {
		return "", nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return "", nil
	}
	if !unmarked.IsWhollyKnown() || !unmarked.Type().Equals(cty.String) {
		return "", fmt.Errorf("%s must be a wholly known string", scope)
	}
	return unmarked.AsString(), nil
}

func isMergeBranchRegisteredInLedger(snap gitx.LedgerSnapshot, repoURL, branch, ownerNode string, epoch uint64, baseSHA string) bool {
	normRepo := gitx.NormalizeRepoURL(repoURL)
	cleanBranch, err := gitx.NormalizeBranchName(branch)
	if err != nil {
		return false
	}
	for _, entry := range snap.Entries {
		if entry.Registered &&
			gitx.NormalizeRepoURL(entry.RepoURL) == normRepo &&
			entry.Branch == cleanBranch &&
			entry.Kind == gitx.KindMergeBranch &&
			entry.OwnerNode == ownerNode &&
			entry.Epoch == epoch &&
			entry.BaseSHA == baseSHA {
			return true
		}
	}
	return false
}

func restoreLedger(snap gitx.LedgerSnapshot) (*gitx.Ledger, error) {
	l := gitx.NewLedger(runBranchNamespaces)
	if err := l.Restore(snap); err != nil {
		return nil, err
	}
	return l, nil
}

var _ = corespec.IsSensitive
var _ = strconv.Itoa

// trapAnswerActions is the post-lock side-effect plan of one resolved `trap "human"` answer.
type nodeAdvanceAction struct {
	canonAddr string
	req       *AdvanceForReworkReq
}

type trapAnswerActions struct {
	advance      *nodeAdvanceAction
	resetActs    []string
	cancelMerges []cancelMergeAction
	reconcile    bool
	resetReason  string
	// sourceEpoch binds the advanced "single fallback advance" guard to the notification epoch
	// that authorized it, so a stale completion cannot clear a newer guard.
	sourceEpoch uint64
	// pollReminder (un)registers the periodic reminder of a polling trap step.
	pollReminder *trapPollReminderAction
	// terminalPublish publishes a run driven to a terminal status outside the plan loop (a human
	// abort of a closed PR) and tears its reminders down, since Reconcile short-circuits terminal
	// runs before its own terminal cleanup branch.
	terminalPublish bool
}

// applyTrapAnswerLocked resolves one `trap_human` answer against the parked after step bound by
// its card id. Resolution is idempotent: an unknown card or an already completed step is a no-op.
func applyTrapAnswerLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	rec *nodeStateRecord,
	notice *NodeEventNotification,
	nibOnly bool,
) (trapAnswerActions, error) {
	var act trapAnswerActions
	answer := notice.TrapAnswer
	if answer == nil || strings.TrimSpace(answer.CardID) == "" {
		return act, nil
	}
	step, trapNode, err := findAnsweredTrapStep(loaded, rec, notice.NodeAddr, answer.CardID)
	if err != nil || step == nil {
		return act, err
	}
	answerEpoch := answer.Epoch
	if answerEpoch == 0 {
		answerEpoch = notice.Epoch
	}
	if answerEpoch != 0 && answerEpoch != trapExecutionEpoch(rec) {
		return act, nil
	}

	selected := strings.TrimSpace(answer.SelectedOption)
	feedback := strings.TrimSpace(answer.AnswerText)
	if selected == "" {
		// Older callers only supplied `outcome`. Treat it as the declared human choice so the
		// option validation (including required feedback) still applies; when a selection is
		// present it is the sole routing source and a stale/contradictory outcome is ignored.
		selected = strings.TrimSpace(answer.Outcome)
	}
	if selected == "" {
		return act, fmt.Errorf("%w: trap answer for %q carries no declared human choice", ErrInvalidInput, step.Address)
	}
	if err := validateTrapAnswerOption(trapNode, selected, feedback); err != nil {
		return act, err
	}
	outcome := selected

	if trapOutcomeMatches(readCtyStringListAttr(trapNode.Config, "pass_on"), outcome, selected) {
		return applyTrapPassOnOutcome(st, rec, step, trapNode, outcome, feedback)
	}

	rework, ok := findTrapRework(decodeTrapReworksValue(getCtyAttr(trapNode.Config, "reworks")), outcome, selected)
	if !ok {
		return act, fmt.Errorf(
			"%w: outcome %q of trap %q is neither declared in pass_on nor handled by a rework",
			ErrInvalidInput, outcome, step.Address,
		)
	}

	reason := fmt.Sprintf("trap %s rework %q: %s", step.Address, rework.name, nonEmptyString(feedback, selected, outcome))
	return routeTrapReworkLocked(st, loaded, rec, step, rework, reason, trapExecutionEpoch(rec), true, nibOnly)
}

// findAnsweredTrapStep locates the parked step a card answer belongs to. A settled step already
// consumed its answer, so a redelivery returns (nil, nil) without re-running the rework budget.
func findAnsweredTrapStep(loaded *plan.LoadedArchive, rec *nodeStateRecord, nodeAddr, cardID string) (*AfterStepRecord, plan.NodeSpec, error) {
	index := -1
	for i := range rec.AfterSteps {
		if rec.AfterSteps[i].TrapCardID == strings.TrimSpace(cardID) {
			index = i
			break
		}
	}
	if index < 0 {
		return nil, plan.NodeSpec{}, nil
	}
	step := &rec.AfterSteps[index]
	if step.Status == StatusSucceeded || step.Status == StatusFailed {
		return nil, plan.NodeSpec{}, nil
	}
	trapNode, err := findTrapPlanNodeOrErr(loaded.Plan, nodeAddr, step.Address)
	if err != nil {
		return nil, plan.NodeSpec{}, err
	}
	return step, trapNode, nil
}

func validateTrapAnswerOption(trapNode plan.NodeSpec, selected, feedback string) error {
	if selected == "" {
		return nil
	}
	option, ok := lookupTrapOptionByID(decodeTrapOptionsValue(getCtyAttr(trapNode.Config, "options")), selected)
	if !ok {
		return fmt.Errorf("%w: option %q is not declared by trap %q", ErrInvalidDecision, selected, trapNode.Address)
	}
	if option.RequireFeedback && feedback == "" {
		return fmt.Errorf(
			"%w: option %q requires feedback: answer_text is required: %w",
			ErrInvalidInput, selected, ErrInvalidDecision,
		)
	}
	return nil
}

// applyTrapPassOnOutcome records the successful pass-on outcome of a trap step.
func applyTrapPassOnOutcome(st *persistedRunState, rec *nodeStateRecord, step *AfterStepRecord, trapNode plan.NodeSpec, outcome, feedback string) (trapAnswerActions, error) {
	var act trapAnswerActions
	output, err := encodeTrapStepOutput(map[string]cty.Value{
		"address":  cty.StringVal(step.Address),
		"kind":     cty.StringVal(AfterKindTrap),
		"type":     cty.StringVal("human"),
		"name":     cty.StringVal(readCtyStringAttr(trapNode.Config, "name")),
		"outcome":  cty.StringVal(outcome),
		"feedback": cty.StringVal(feedback),
	})
	if err != nil {
		return act, err
	}
	step.Status = StatusSucceeded
	step.Outcome = outcome
	step.Output = output
	step.ErrorMessage = ""
	if !hasIncompleteAfterChain(rec) {
		applyFinalAfterStepOutcome(st, rec)
	}
	act.reconcile = true
	return act, nil
}

// routeTrapReworkLocked is the shared 051 rework routing of a trap after step: it applies the
// `max_reworks` budget, resets the caller chain (or the declared target subtree) and renders the
// `AdvanceForRework` action. Both a human answer and a poll observation drive it, so the routing
// semantics can never drift between the two entry points.
func routeTrapReworkLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	rec *nodeStateRecord,
	step *AfterStepRecord,
	rework trapReworkSpec,
	reason string,
	sourceEpoch uint64,
	countTowardBudget bool,
	nibOnly bool,
) (trapAnswerActions, error) {
	var act trapAnswerActions
	if countTowardBudget && trapReworkBudgetExceeded(st, rec, step, rework) {
		return act, nil
	}
	step.ReworkName = rework.name
	target := strings.TrimSpace(rework.target)
	if target == "" || target == "caller" {
		return routeTrapCallerRework(st, rec, step, rework, reason, sourceEpoch, nibOnly), nil
	}
	return routeTrapTargetRework(st, loaded, rec, step, rework, target, reason, sourceEpoch, nibOnly), nil
}

// trapReworkBudgetExceeded applies one budget unit and fails the run when the trap exhausted it.
func trapReworkBudgetExceeded(st *persistedRunState, rec *nodeStateRecord, step *AfterStepRecord, rework trapReworkSpec) bool {
	if rec.TrapReworkCounts == nil {
		rec.TrapReworkCounts = make(map[string]int)
	}
	countKey := rec.CanonicalAddress + "|" + step.Address + "|" + rework.name
	rec.TrapReworkCounts[countKey]++
	budget := rework.budget()
	if rec.TrapReworkCounts[countKey] <= budget {
		return false
	}
	message := fmt.Sprintf(
		"trap %s rework %q exceeded max_reworks (%d)",
		step.Address, rework.name, budget,
	)
	failTrapReworkRun(st, rec, step, message)
	return true
}

func failTrapRework(rec *nodeStateRecord, step *AfterStepRecord, message string) {
	step.Status = StatusFailed
	step.ErrorMessage = message
	rec.Status = StatusFailed
	rec.ErrorMessage = message
}

func failTrapReworkRun(st *persistedRunState, rec *nodeStateRecord, step *AfterStepRecord, message string) {
	failTrapRework(rec, step, message)
	st.Status = RunStatusFailed
	st.ErrorMessage = fmt.Sprintf("node %s %s", rec.CanonicalAddress, message)
}

func failTrapRunRaw(st *persistedRunState, rec *nodeStateRecord, step *AfterStepRecord, message string) {
	failTrapRework(rec, step, message)
	st.Status = RunStatusFailed
	st.ErrorMessage = message
}

// routeTrapCallerRework resets the caller chain and renders its AdvanceForRework action.
func routeTrapCallerRework(st *persistedRunState, rec *nodeStateRecord, step *AfterStepRecord, rework trapReworkSpec, reason string, sourceEpoch uint64, nibOnly bool) trapAnswerActions {
	var act trapAnswerActions
	// A rework must never rewrite a commit that was CONFIRMED merged into an external branch
	// (already published outside the Run, so irreversible), and a slice of a rolling chain
	// must drag its whole suffix along with it (§3.3). Merges into the Run-exclusive managed
	// branch stay reworkable.
	suffixParent, _, suffix := serializedSliceSuffix(st, rec.CanonicalAddress)
	affected := append([]string{rec.CanonicalAddress}, suffix...)
	if msg := externalMergeRefusal(st, affected, nil); msg != "" {
		failTrapReworkRun(st, rec, step, msg)
		return act
	}
	// Caller rework: drop the whole resolved chain so the re-run resolves it again.
	bumpNibTaskGenerationIfOwned(rec)
	rec.AfterSteps = nil
	rec.AfterChainResolved = false
	rec.AfterChainArmed = false
	clearAfterChainPublicationState(rec)
	rec.Result = nil
	rec.Artifacts = nil
	rec.CommitSHA = ""
	rec.PendingFallbackReason = reason
	rec.PendingFallbackArtifacts = nil
	rec.Status = StatusPending
	rec.ErrorMessage = ""
	if rec.CurrentEpoch == 0 {
		rec.CurrentEpoch = 1
	}
	// Later slices were dispatched from the pre-rework commit: reset them so the strict
	// rolling chain re-serializes from the caller's new output instead of reusing a stale
	// baseline, while every EARLIER slice stays exactly as published.
	resetSerializedSuffix(st, suffix)
	if suffixParent != nil && len(suffix) > 0 {
		updateDynamicAggregateStatus(st, suffixParent)
	}
	expectedEpoch := rec.CurrentEpoch + 1
	if nibOnly {
		// In nib-only mode there is no legacy NodeActor to bump the epoch or emit
		// AdvanceForRework. Advance the business generation and reset locally so the normal
		// dispatch path submits a fresh task generation.
		prevEpoch := rec.CurrentEpoch
		rec.CurrentEpoch = expectedEpoch
		carryWritablePathGrantsAcrossEpoch(rec, prevEpoch, rec.CurrentEpoch)
		rec.FallbackAdvancing = nil
		act.sourceEpoch = sourceEpoch
		act.reconcile = !st.ManualPaused
		act.resetReason = reason
		return act
	}
	// The guard is what lets a later async Reconcile turn replay the advance after the
	// reducer returned; without it a pure reducer would lose the pending rework.
	rec.FallbackAdvancing = &fallbackAdvanceGuard{
		FallbackName:    "trap:" + rework.name,
		TriggerNodeAddr: rec.CanonicalAddress,
		SourceEpoch:     sourceEpoch,
		TargetNodeAddr:  rec.CanonicalAddress,
		ExpectedEpoch:   expectedEpoch,
		Reason:          reason,
		ResetNodeAddrs:  slices.Clone(suffix),
	}
	act.advance = &nodeAdvanceAction{
		canonAddr: rec.CanonicalAddress,
		req: &AdvanceForReworkReq{
			BaseSHA:       rec.BaseSHA,
			BasedSource:   rec.BasedSource,
			Reason:        reason,
			ExpectedEpoch: expectedEpoch,
		},
	}
	act.sourceEpoch = sourceEpoch
	act.resetActs = slices.Clone(suffix)
	act.reconcile = !st.ManualPaused
	act.resetReason = reason
	return act
}

// routeTrapTargetRework resets the declared target subtree and renders its AdvanceForRework action.
func routeTrapTargetRework(st *persistedRunState, loaded *plan.LoadedArchive, rec *nodeStateRecord, step *AfterStepRecord, rework trapReworkSpec, target, reason string, sourceEpoch uint64, nibOnly bool) trapAnswerActions {
	var act trapAnswerActions
	targetCanon := resolveModuleScopedTarget(rec.ModulePath, target)
	targetRec, targetOK := st.Nodes[targetCanon]
	if !targetOK {
		message := fmt.Sprintf("trap %s rework %q target %q not found", step.Address, rework.name, target)
		failTrapReworkRun(st, rec, step, message)
		return act
	}
	downstream := collectDownstreamNodes(loaded.Plan, st, targetCanon)
	if parent, _, suffix := serializedSliceSuffix(st, targetCanon); parent != nil {
		// Reworking one slice of a rolling chain always re-runs its whole suffix.
		downstream = append(downstream, suffix...)
	}
	probe := append(slices.Clone(downstream), targetCanon)
	if msg := externalMergeRefusal(st, probe, targetRec); msg != "" {
		failTrapRunRaw(st, rec, step, msg)
		return act
	}
	resetActs, cancelMerges := resetTrapCascadeRecords(st, downstream, "trap-rework:"+rework.name)
	bumpNibTaskGenerationIfOwned(targetRec)
	targetRec.Status = StatusPending
	targetRec.Result = nil
	targetRec.Artifacts = nil
	targetRec.CommitSHA = ""
	targetRec.PendingFallbackReason = reason
	targetRec.PendingFallbackArtifacts = nil
	if targetRec.CurrentEpoch == 0 {
		targetRec.CurrentEpoch = 1
	}
	expectedEpoch := targetRec.CurrentEpoch + 1
	if nibOnly {
		// Reset locally without an AdvanceForRework RPC: every reset downstream record will be
		// re-planned and resubmitted through nib under its bumped generation.
		targetPrevEpoch := targetRec.CurrentEpoch
		targetRec.CurrentEpoch = expectedEpoch
		carryWritablePathGrantsAcrossEpoch(targetRec, targetPrevEpoch, targetRec.CurrentEpoch)
		rec.FallbackAdvancing = nil
		for _, addr := range resetActs {
			if resetRec := st.Nodes[addr]; resetRec != nil {
				resetPrevEpoch := resetRec.CurrentEpoch
				if resetRec.CurrentEpoch == 0 {
					resetRec.CurrentEpoch = 1
				} else {
					resetRec.CurrentEpoch++
				}
				carryWritablePathGrantsAcrossEpoch(resetRec, resetPrevEpoch, resetRec.CurrentEpoch)
			}
		}
		act.resetActs = resetActs
		act.cancelMerges = cancelMerges
		act.sourceEpoch = sourceEpoch
		act.reconcile = !st.ManualPaused
		act.resetReason = reason
		return act
	}
	// The guard is installed after the cascade reset loop, which clears FallbackAdvancing.
	rec.FallbackAdvancing = &fallbackAdvanceGuard{
		FallbackName:    "trap:" + rework.name,
		TriggerNodeAddr: rec.CanonicalAddress,
		SourceEpoch:     sourceEpoch,
		TargetNodeAddr:  targetCanon,
		ExpectedEpoch:   expectedEpoch,
		Reason:          reason,
		ResetNodeAddrs:  slices.Clone(resetActs),
		CancelMerges:    persistedFallbackCancels(cancelMerges),
	}
	act.advance = &nodeAdvanceAction{
		canonAddr: targetCanon,
		req: &AdvanceForReworkReq{
			BaseSHA:       targetRec.BaseSHA,
			BasedSource:   targetRec.BasedSource,
			Reason:        reason,
			ExpectedEpoch: expectedEpoch,
		},
	}
	act.resetActs = resetActs
	act.cancelMerges = cancelMerges
	act.sourceEpoch = sourceEpoch
	act.reconcile = !st.ManualPaused
	act.resetReason = reason
	return act
}

// resetTrapCascadeRecords resets every downstream record of a target rework, cancelling any merge
// ticket with the given reason.
func resetTrapCascadeRecords(st *persistedRunState, downstream []string, cancelReason string) ([]string, []cancelMergeAction) {
	var resetActs []string
	var cancelMerges []cancelMergeAction
	for _, dsAddr := range downstream {
		if strings.HasSuffix(dsAddr, "::outputs") {
			modAddr := strings.TrimSuffix(dsAddr, "::outputs")
			if modRec := st.Nodes[modAddr]; modRec != nil && modRec.Kind == "module" {
				modRec.Status = StatusPending
				modRec.ModuleOutputs = nil
				modRec.ErrorMessage = ""
			}
			continue
		}
		dsRec := st.Nodes[dsAddr]
		if dsRec == nil {
			continue
		}
		switch dsRec.Kind {
		case "merge":
			if dsRec.RepoURL != "" && dsRec.TargetBranch != "" {
				cancelMerges = append(cancelMerges, cancelMergeAction{
					repoURL:      dsRec.RepoURL,
					targetBranch: dsRec.TargetBranch,
					req: &mergeapi.CancelByRunReq{
						RunID:         st.RunID,
						MergeNodeAddr: dsRec.CanonicalAddress,
						Reason:        cancelReason,
					},
				})
			}
			resetMergeRecordForCascade(dsRec)
		case "dynamic_worker":
			resetDynamicParentForCascade(st, dsRec, &resetActs)
		case "serialized_worker":
			resetSerializedParentForCascade(st, dsRec, &resetActs)
		case "module":
			resetModuleRecordForCascade(dsRec)
		case "worker":
			grants, grantEpoch := captureActiveWritablePathGrants(dsRec)
			resetWorkerRecordForCascade(dsRec, false)
			restoreWritablePathGrants(dsRec, grants, grantEpoch)
			if dsRec.ParentDynamicAddr != "" {
				if dyn := st.Nodes[dsRec.ParentDynamicAddr]; dyn != nil {
					updateDynamicAggregateStatus(st, dyn)
				}
			}
			resetActs = append(resetActs, dsAddr)
		}
	}
	return resetActs, cancelMerges
}

// lookupTrapOptionByID returns the declared trap option with this id.
func lookupTrapOptionByID(options []TrapOption, id string) (TrapOption, bool) {
	for _, option := range options {
		if option.ID == id {
			return option, true
		}
	}
	return TrapOption{}, false
}

// trapOutcomeMatches reports whether outcome (or the selected option id) is in a declared list.
func trapOutcomeMatches(values []string, outcome, selected string) bool {
	for _, v := range values {
		if v == outcome || (selected != "" && v == selected) {
			return true
		}
	}
	return false
}

// trapReworkSpec is the planned `rework` block of a `trap "human"` block.
type trapReworkSpec struct {
	name        string
	on          []string
	target      string
	maxReworks  int
	reworksSeen bool
}

// budget is the effective `max_reworks` of the rework. The planner always exports a positive
// value, but the runtime still applies the frozen default so the budget can never degrade into
// an unbounded one.
func (r trapReworkSpec) budget() int {
	if r.maxReworks > 0 {
		return r.maxReworks
	}
	return DefaultMaxReworks
}

// findTrapRework picks the rework whose `on` list handles the resolved outcome.
func findTrapRework(reworks []trapReworkSpec, outcome, selected string) (trapReworkSpec, bool) {
	for _, rework := range reworks {
		if trapOutcomeMatches(rework.on, outcome, selected) {
			return rework, true
		}
	}
	return trapReworkSpec{}, false
}

// decodeTrapReworksValue converts the planned `reworks` list into rework specs.
func decodeTrapReworksValue(val cty.Value) []trapReworkSpec {
	if val == cty.NilVal {
		return nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() {
		return nil
	}
	var out []trapReworkSpec
	for it := unmarked.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		elem, _ = elem.UnmarkDeep()
		if elem == cty.NilVal || elem.IsNull() || !elem.IsKnown() || !elem.Type().IsObjectType() {
			continue
		}
		rework := trapReworkSpec{
			name:        readCtyStringAttr(elem, "name"),
			on:          readCtyStringListAttr(elem, "on"),
			target:      readCtyStringAttr(elem, "target"),
			maxReworks:  DefaultMaxReworks,
			reworksSeen: true,
		}
		// `max_reworks_set == false` keeps the frozen default budget; an explicit positive
		// value replaces it.
		if readBoolAttrOr(elem, "max_reworks_set") {
			if maxVal := getCtyAttr(elem, "max_reworks"); maxVal != cty.NilVal && maxVal.IsKnown() && !maxVal.IsNull() && maxVal.Type().Equals(cty.Number) {
				if iv, acc := maxVal.AsBigFloat().Int64(); acc == big.Exact && iv > 0 {
					rework.maxReworks = int(iv)
				}
			}
		}
		out = append(out, rework)
	}
	return out
}

// readCtyStringListAttr reads a list-of-string attribute, returning nil when absent.
func readCtyStringListAttr(val cty.Value, attr string) []string {
	list := getCtyAttr(val, attr)
	if list == cty.NilVal {
		return nil
	}
	unmarked, _ := list.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() {
		return nil
	}
	var out []string
	for it := unmarked.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		elem, _ = elem.UnmarkDeep()
		if elem == cty.NilVal || elem.IsNull() || !elem.IsKnown() || !elem.Type().Equals(cty.String) {
			continue
		}
		out = append(out, elem.AsString())
	}
	return out
}

// SubmitTrapDecision resolves a Run-owned `trap_human` card of a merge host. It shares the exact
// resolution path of the NodeActor answer event; server/UI wiring is deferred to slice 053.
func validateSubmitTrapDecisionReq(req *SubmitTrapDecisionReq) (string, *SubmitTrapDecisionResp) {
	if req == nil {
		return "", &SubmitTrapDecisionResp{ErrorCode: ErrCodeInvalidInput, ErrorMessage: "request is nil"}
	}
	cardID := strings.TrimSpace(req.CardID)
	if cardID == "" {
		return "", &SubmitTrapDecisionResp{ErrorCode: ErrCodeInvalidInput, ErrorMessage: "card_id is required"}
	}
	return cardID, nil
}

func submitTrapDecisionDeletingResp(status RunStatus) *SubmitTrapDecisionResp {
	return &SubmitTrapDecisionResp{
		RunStatus:    status,
		ErrorCode:    ErrCodeConflict,
		StableCode:   ErrCodeInvalidState,
		ErrorMessage: fmt.Sprintf("cannot answer a trap decision of a run in state %s", status),
		ErrorMeta:    &ErrorMeta{ActualStatus: string(status)},
	}
}

func (a *RunActor) SubmitTrapDecision(ctx context.Context, req *SubmitTrapDecisionReq) (*SubmitTrapDecisionResp, error) {
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	cardID, badReq := validateSubmitTrapDecisionReq(req)
	if badReq != nil {
		return badReq, nil
	}

	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if !exists {
		a.mu.Unlock()
		return &SubmitTrapDecisionResp{ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if st.Status == RunStatusDeleting || st.Status == RunStatusDeleted {
		status := st.Status
		a.mu.Unlock()
		return submitTrapDecisionDeletingResp(status), nil
	}
	cardIdx, hostAddr, badResp := findPendingTrapDecision(st, cardID)
	if badResp != nil {
		a.mu.Unlock()
		return badResp, nil
	}
	loaded, err := a.ensureArchiveLoadedNoLockHint(&st)
	if err != nil {
		a.mu.Unlock()
		loaded, err = a.ensureArchiveLoaded(ctx, st)
		if err != nil {
			return nil, err
		}
		a.mu.Lock()
		st, exists, err = a.loadStateLocked(ctx)
		if err != nil || !exists {
			a.mu.Unlock()
			return &SubmitTrapDecisionResp{ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil //nolint:nilerr // a missing run after archive reload is surfaced as NotFound
		}
	}
	if fenceMeta, fenceErr := a.divergeAdmissionFenceMetaLocked(ctx, st); fenceErr != nil {
		a.mu.Unlock()
		return nil, fenceErr
	} else if fenceMeta != nil {
		a.mu.Unlock()
		return &SubmitTrapDecisionResp{
			RunStatus:    st.Status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: divergeAdmissionFenceMessage,
			ErrorMeta:    fenceMeta,
		}, nil
	}
	card := &st.TrapDecisions[cardIdx]
	rec := st.Nodes[hostAddr]
	if !pendingTrapCardAnswerable(rec, card) {
		status := st.Status
		a.mu.Unlock()
		return &SubmitTrapDecisionResp{
			RunStatus:    status,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeStaleGeneration,
			ErrorMessage: "trap decision has been superseded by a newer rerun epoch",
			ErrorMeta:    &ErrorMeta{ActualStatus: string(status)},
		}, nil
	}
	answer := TrapAnswer{
		CardID:         cardID,
		TrapType:       card.TrapType,
		TrapName:       card.TrapName,
		SelectedOption: req.SelectedOption,
		AnswerText:     req.AnswerText,
		Epoch:          card.Epoch,
	}
	act, err := a.applyTrapDecisionAnswer(&st, loaded, rec, card, hostAddr, req, &answer)
	if err != nil {
		runStatus := st.Status
		a.mu.Unlock()
		if errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrInvalidDecision) {
			return &SubmitTrapDecisionResp{ErrorCode: ErrCodeInvalidInput, ErrorMessage: err.Error(), RunStatus: runStatus}, nil
		}
		return nil, err
	}
	answeredAt := time.Now().UTC()
	card.Status = DecisionStatusAnswered
	card.SelectedOption = req.SelectedOption
	card.AnswerText = req.AnswerText
	card.AnsweredAt = &answeredAt
	card.UpdatedAt = answeredAt
	runStatus := st.Status
	runID := st.RunID
	if err := a.saveStateLocked(ctx, st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()
	return a.completeTrapDecisionSubmission(ctx, hostAddr, runID, act, card, &answer, runStatus), nil
}

func (a *RunActor) completeTrapDecisionSubmission(
	ctx context.Context,
	hostAddr, runID string,
	act trapAnswerActions,
	card *DecisionCard,
	answer *TrapAnswer,
	runStatus RunStatus,
) *SubmitTrapDecisionResp {
	if a.isAsyncMode() {
		// Pure reducer (C1): persist the answer, publish the reduced state, and let the woken
		// Reconcile turn perform EVERY reminder teardown and every rework action. No reminder RPC may
		// run here, so a slow reminder service can never hold up the abort delivery. A poll reminder
		// that is no longer bound to a parked step tears itself down on its next fire
		// (prepareTrapPollReminder), and a terminal run is swept by teardownTerminalReminders.
		if act.terminalPublish {
			a.publishTerminalRun(ctx, false)
		}
		if (act.reconcile || isTerminalRunStatus(runStatus)) && runStatus != RunStatusDeleted {
			// A terminal reduction still wakes the follow-up turn: that turn owns the reminder
			// teardown this reducer deliberately skipped.
			a.wakeReconcileAsync(ctx, "trap_decision")
		}
		return &SubmitTrapDecisionResp{Accepted: true, Card: *card, TrapAnswer: answer, RunStatus: runStatus}
	}

	a.applyTrapAnswerActions(ctx, runID, hostAddr, act)
	return &SubmitTrapDecisionResp{Accepted: true, Card: *card, TrapAnswer: answer, RunStatus: runStatus}
}

// findPendingTrapDecision locates a pending card and its host, returning a ready-made NotFound
// response when either is missing.
func findPendingTrapDecision(st persistedRunState, cardID string) (int, string, *SubmitTrapDecisionResp) {
	cardIdx := -1
	for i := range st.TrapDecisions {
		if st.TrapDecisions[i].CardID == cardID && st.TrapDecisions[i].Status == DecisionStatusPending {
			cardIdx = i
			break
		}
	}
	if cardIdx < 0 {
		return -1, "", &SubmitTrapDecisionResp{ErrorCode: ErrCodeNotFound, ErrorMessage: "pending trap decision not found"}
	}
	hostAddr := st.TrapDecisions[cardIdx].NodeAddr
	if st.Nodes[hostAddr] == nil {
		return -1, "", &SubmitTrapDecisionResp{ErrorCode: ErrCodeNotFound, ErrorMessage: "trap host not found"}
	}
	return cardIdx, hostAddr, nil
}

func (a *RunActor) applyTrapDecisionAnswer(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	rec *nodeStateRecord,
	card *DecisionCard,
	hostAddr string,
	req *SubmitTrapDecisionReq,
	answer *TrapAnswer,
) (trapAnswerActions, error) {
	if card.Kind == DecisionKindTrapPRClosed {
		return applyTrapPRClosedAnswerLocked(st, rec, card, req.SelectedOption, a.opts.NodeController == nil)
	}
	return applyTrapAnswerLocked(st, loaded, rec, &NodeEventNotification{
		RunID:      st.RunID,
		NodeAddr:   hostAddr,
		Epoch:      card.Epoch,
		TrapAnswer: answer,
	}, a.opts.NodeController == nil)
}

// applyTrapPRClosedAnswerLocked resolves a RunActor-owned `trap_pr_closed` card. The human choice
// always bypasses `max_reworks`: a closed-without-merge PR is an operator decision, not a budget
// consumption of the trap. Both branches are idempotent on an already answered card.
func applyTrapPRClosedAnswerLocked(
	st *persistedRunState,
	rec *nodeStateRecord,
	card *DecisionCard,
	answer string,
	nibOnly bool,
) (trapAnswerActions, error) {
	option := strings.TrimSpace(answer)
	step, err := findPRClosedTrapStep(rec, card)
	if err != nil {
		return trapAnswerActions{}, err
	}
	prLabel := "#" + nonEmptyString(strings.TrimSpace(cardPRNumber(card)), "unknown")
	switch option {
	case "continue_rework":
		return applyPRClosedContinueRework(st, rec, card, step, prLabel, nibOnly), nil
	case "abort_run":
		return applyPRClosedAbortRun(st, rec, step, prLabel), nil
	default:
		return trapAnswerActions{}, fmt.Errorf(
			"%w: trap PR closed decision: unsupported option %q",
			ErrInvalidDecision, option,
		)
	}
}

// findPRClosedTrapStep finds the still-parked github_pr trap step a PR-closed card refers to.
func findPRClosedTrapStep(rec *nodeStateRecord, card *DecisionCard) (*AfterStepRecord, error) {
	if trapCardEpochSuperseded(rec, *card) {
		return nil, fmt.Errorf(
			"%w: PR closed card %q belongs to a superseded epoch",
			ErrInvalidDecision, card.CardID,
		)
	}
	for i := len(rec.AfterSteps) - 1; i >= 0; i-- {
		candidate := rec.AfterSteps[i]
		if candidate.Kind != AfterKindTrap || candidate.TrapType != TrapTypeGitHubPR {
			continue
		}
		if candidate.Address != card.TrapName || candidate.Status != StatusWaitingHuman {
			continue
		}
		return &rec.AfterSteps[i], nil
	}
	return nil, fmt.Errorf(
		"%w: PR closed card %q is not bound to a parked trap step",
		ErrInvalidDecision, card.CardID,
	)
}

// applyPRClosedContinueRework drops the chain and arms one more caller rework round.
func applyPRClosedContinueRework(st *persistedRunState, rec *nodeStateRecord, card *DecisionCard, step *AfterStepRecord, prLabel string, nibOnly bool) trapAnswerActions {
	var act trapAnswerActions
	reason := fmt.Sprintf(
		"GitHub PR %s closed without merge; human requested another rework round", prLabel,
	)
	bumpNibTaskGenerationIfOwned(rec)
	rec.AfterSteps = nil
	rec.AfterChainResolved = false
	rec.AfterChainArmed = false
	clearAfterChainPublicationState(rec)
	rec.Result = nil
	rec.Artifacts = nil
	rec.CommitSHA = ""
	rec.PendingFallbackReason = reason
	rec.PendingFallbackArtifacts = nil
	rec.Status = StatusPending
	rec.ErrorMessage = ""
	if st.Status == RunStatusWaitingHuman {
		st.Status = RunStatusRunning
	}
	st.AwaitedStepCanon = ""
	st.AwaitedStepIndex = 0
	if rec.CurrentEpoch == 0 {
		rec.CurrentEpoch = 1
	}
	// Another rework round re-serializes the chain from this caller, so the dispatched
	// suffixes must be reset exactly once (before the advance is replayed).
	suffixParent, _, suffix := serializedSliceSuffix(st, rec.CanonicalAddress)
	resetSerializedSuffix(st, suffix)
	if suffixParent != nil && len(suffix) > 0 {
		updateDynamicAggregateStatus(st, suffixParent)
	}
	expectedEpoch := rec.CurrentEpoch + 1
	if nibOnly {
		// Nib-only runs have no legacy NodeActor to receive AdvanceForRework or reset
		// suffix epochs. Advance the caller locally and let normal reconciliation submit a
		// fresh task generation without arming a fallback guard.
		prevEpoch := rec.CurrentEpoch
		rec.CurrentEpoch = expectedEpoch
		carryWritablePathGrantsAcrossEpoch(rec, prevEpoch, rec.CurrentEpoch)
		rec.FallbackAdvancing = nil
		act.sourceEpoch = card.Epoch
		act.reconcile = !st.ManualPaused
		act.resetReason = reason
		return act
	}
	rec.FallbackAdvancing = &fallbackAdvanceGuard{
		FallbackName:    "trap_pr_closed:" + card.TrapName,
		TriggerNodeAddr: rec.CanonicalAddress,
		SourceEpoch:     card.Epoch,
		TargetNodeAddr:  rec.CanonicalAddress,
		ExpectedEpoch:   expectedEpoch,
		Reason:          reason,
		ResetNodeAddrs:  slices.Clone(suffix),
	}
	act.advance = &nodeAdvanceAction{
		canonAddr: rec.CanonicalAddress,
		req: &AdvanceForReworkReq{
			BaseSHA:       rec.BaseSHA,
			BasedSource:   rec.BasedSource,
			Reason:        reason,
			ExpectedEpoch: expectedEpoch,
		},
	}
	act.sourceEpoch = card.Epoch
	act.resetActs = slices.Clone(suffix)
	act.reconcile = true
	act.resetReason = reason
	return act
}

// applyPRClosedAbortRun fails the host and the run without consuming a rework round.
func applyPRClosedAbortRun(st *persistedRunState, rec *nodeStateRecord, step *AfterStepRecord, prLabel string) trapAnswerActions {
	var act trapAnswerActions
	message := fmt.Sprintf("GitHub PR %s was closed without merge; run aborted by human", prLabel)
	step.Status = StatusFailed
	step.Outcome = "aborted"
	step.ErrorMessage = message
	step.PollInFlight = false
	rec.Status = StatusFailed
	rec.ErrorMessage = message
	st.Status = RunStatusFailed
	st.ErrorMessage = fmt.Sprintf("node %s %s", rec.CanonicalAddress, message)
	st.AwaitedStepCanon = ""
	st.AwaitedStepIndex = 0
	if st.TrapPollReminders != nil {
		delete(st.TrapPollReminders, rec.CanonicalAddress)
	}
	if step.PollReminderName != "" {
		act.pollReminder = &trapPollReminderAction{
			canon:      rec.CanonicalAddress,
			name:       step.PollReminderName,
			unregister: true,
		}
		step.PollReminderName = ""
	}
	// Reconcile short-circuits terminal runs before its terminal cleanup branch, so an abort
	// must run the same publication and reminder teardown inline.
	act.terminalPublish = true
	return act
}

// resetSerializedSuffix clears every later slice of a rolling chain.
func resetSerializedSuffix(st *persistedRunState, suffix []string) {
	for _, addr := range suffix {
		inst := st.Nodes[addr]
		if inst == nil || inst.Kind != "worker" {
			continue
		}
		grants, grantEpoch := captureActiveWritablePathGrants(inst)
		resetWorkerRecordForCascade(inst, true)
		restoreWritablePathGrants(inst, grants, grantEpoch)
		inst.WorkBranch = ""
	}
}

// cardPRNumber recovers the PR number a RunActor-owned card was raised for. The question is
// rendered from the poll details, so the first `#<digits>` run is the PR number.
func cardPRNumber(card *DecisionCard) string {
	if card == nil {
		return ""
	}
	question := card.Question
	for i := 0; i < len(question); i++ {
		if question[i] != '#' {
			continue
		}
		end := i + 1
		for end < len(question) && question[end] >= '0' && question[end] <= '9' {
			end++
		}
		if end > i+1 {
			return question[i+1 : end]
		}
	}
	return ""
}

// applyTrapAnswerActions performs the post-lock side effects of a resolved trap answer.
func (a *RunActor) applyTrapAnswerActions(ctx context.Context, runID, hostAddr string, act trapAnswerActions) {
	a.executeTrapAnswerActions(ctx, runID, hostAddr, act, true)
}

// executeTrapAnswerActions applies the post-lock trap side effects. Callers that are already
// inside a Reconcile pass pass allowReconcile=false so the outer pass replans without recursion.
func (a *RunActor) executeTrapAnswerActions(
	ctx context.Context,
	runID, hostAddr string,
	act trapAnswerActions,
	allowReconcile bool,
) {
	for _, cm := range act.cancelMerges {
		if a.opts.MergeController == nil {
			continue
		}
		stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		_, _ = a.opts.MergeController.CancelByRun(stepCtx, cm.repoURL, cm.targetBranch, cm.req)
		cancel()
	}
	// A confirmed reset is checkpointed before the caller is advanced: if the advance below fails,
	// the persisted guard no longer contains this address, so nothing resets it a second time.
	resetFailures := 0
	for _, rs := range act.resetActs {
		if a.opts.NodeController == nil {
			continue
		}
		stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		resp, rErr := a.opts.NodeController.ResetForRerun(stepCtx, runID, rs, &ResetForRerunReq{
			ClearBaseSHA: true,
			Reason:       act.resetReason,
		})
		cancel()
		if rErr != nil || resp == nil {
			resetFailures++
			continue
		}
		a.updateNodeEpochFromRPC(ctx, rs, resp.Epoch, StatusPending)
		if act.advance != nil {
			a.confirmFallbackReset(ctx, hostAddr, act.sourceEpoch, act.advance.canonAddr, rs)
		}
	}
	if act.pollReminder != nil && a.opts.ReminderScheduler != nil && a.ID() != "" {
		stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		if act.pollReminder.unregister {
			_ = a.opts.ReminderScheduler.UnregisterStepReminder(stepCtx, RunActorType, a.ID(), act.pollReminder.name)
		} else {
			err := a.opts.ReminderScheduler.EnsurePeriodicStepReminder(
				stepCtx, RunActorType, a.ID(), act.pollReminder.name, act.pollReminder.dueTime, act.pollReminder.period,
			)
			a.recordTrapPollReminderRegistration(ctx, act.pollReminder.canon, a.opts.Clock().Add(act.pollReminder.dueTime), err == nil)
		}
		cancel()
	}
	if act.advance != nil && resetFailures == 0 && a.opts.NodeController != nil {
		a.runFallbackAdvanceRPC(ctx, runID, hostAddr, act.sourceEpoch, act.advance.canonAddr, act.advance.req)
	}
	if act.terminalPublish {
		a.publishTerminalRun(ctx, true)
	}
	if act.reconcile && allowReconcile {
		if a.isAsyncMode() {
			// The answer is durable; the follow-up turn replays the plan off this turn's stack.
			a.wakeReconcileAsync(ctx, "trap_answer")
			return
		}
		_, _ = a.Reconcile(ctx, &ReconcileReq{Reason: "trap_answer"})
	}
}

// ErrWritablePathScopeUnresolved is returned until the node's authoritative static
// writable_paths scope has been resolved from a dispatch. Callers may retry after dispatch.
var ErrWritablePathScopeUnresolved = fmt.Errorf("run: writable_paths scope unresolved")

// GrantNodeWritablePaths appends validated temporary writable_paths grants to an active node
// (Issue #167). It persists the accumulated grants atomically, records an audited
// ConversationEntry on the node board, and flags a RUNNING node whose effective writable allowlist
// grew so the worker session refreshes its scope. A nil initial allowlist (unrestricted) stays
// unrestricted, so grants never narrow or change it. The static scope must already be resolved
// from dispatch; an unresolved scope is never treated as unrestricted.
func (a *RunActor) GrantNodeWritablePaths(ctx context.Context, req *GrantNodeWritablePathsReq) (*GrantNodeWritablePathsResp, error) {
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	if req == nil || strings.TrimSpace(req.NodeAddr) == "" {
		return nil, fmt.Errorf("%w: grant writable paths: node_addr is required", ErrInvalidInput)
	}
	paths, err := coresession.ValidateWritablePathGrant(req.Paths)
	if err != nil {
		return nil, fmt.Errorf("%w: grant writable paths: %w", ErrInvalidInput, err)
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("%w: grant writable paths: at least one path is required", ErrInvalidInput)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: grant writable paths", ErrRunNotFound)
	}
	if meta, fenceErr := a.divergeAdmissionFenceMetaLocked(ctx, st); fenceErr != nil {
		return nil, fenceErr
	} else if meta != nil {
		return nil, divergeAdmissionFenceError(meta)
	}
	rec := lookupNodeRecordLocked(&st, req.NodeAddr)
	if rec == nil {
		return nil, fmt.Errorf("%w: grant writable paths: node %q not found", ErrNodeNotFound, strings.TrimSpace(req.NodeAddr))
	}
	if isWritablePathGrantSettledStatus(rec.Status) {
		return nil, fmt.Errorf("%w: grant writable paths: node %q is terminal or settled (%s)", ErrRunConflict, rec.CanonicalAddress, rec.Status)
	}
	initial, resolved := rec.resolvedInitialWritablePaths()
	if !resolved {
		return nil, fmt.Errorf("%w: %w: node %q has not resolved its static writable_paths scope yet; retry after dispatch", ErrRunConflict, ErrWritablePathScopeUnresolved, rec.CanonicalAddress)
	}
	rec.dropStaleWritablePathGrantsLocked()
	previousEffective := session.ComputeEffectiveWritablePaths(initial, rec.GrantedWritablePaths)
	merged := mergeWritablePathGrants(rec.GrantedWritablePaths, paths)
	if len(merged) > session.MaxWritablePathGrants {
		return nil, fmt.Errorf("%w: grant writable paths: node %q exceeds max %d grants", ErrInvalidInput, rec.CanonicalAddress, session.MaxWritablePathGrants)
	}
	effective := session.ComputeEffectiveWritablePaths(initial, merged)
	grew := writablePathSetGrew(previousEffective, effective)
	refreshNeeded := false
	switch rec.Status {
	case StatusRunning:
		if grew {
			refreshNeeded = true
			rec.WritablePathsRefreshNeeded = true
			st.PendingWritablePathsRefreshResume = true
		}
	case StatusPaused:
		// Replaying the grant after a settled cooperative pause must converge the pending mount
		// refresh unless a newer operator pause superseded the grant-owned resume intent.
		if rec.WritablePathsRefreshNeeded && st.PendingWritablePathsRefreshResume {
			refreshNeeded = true
		}
	}
	rec.GrantedWritablePaths = merged
	rec.GrantedWritablePathsEpoch = rec.CurrentEpoch
	appendWritablePathGrantAudit(rec, req, paths, a.opts.Clock())
	if err := a.saveStateLocked(ctx, st); err != nil {
		return nil, err
	}
	return &GrantNodeWritablePathsResp{
		InitialWritablePaths:   nilPreservingCloneStrings(initial),
		GrantedWritablePaths:   nilPreservingCloneStrings(rec.GrantedWritablePaths),
		EffectiveWritablePaths: nilPreservingCloneStrings(effective),
		RefreshNeeded:          refreshNeeded,
	}, nil
}

// encodeGrantNodeWritablePathsRPCError classifies expected grant rejections into stable wire
// codes. Unclassified errors return an empty code so they remain genuine transport failures.
func encodeGrantNodeWritablePathsRPCError(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	switch {
	case errors.Is(err, ErrInvalidInput):
		return GrantWritablePathsErrCodeInvalidInput, err.Error()
	case errors.Is(err, ErrRunNotFound):
		return GrantWritablePathsErrCodeRunNotFound, err.Error()
	case errors.Is(err, ErrNodeNotFound):
		return GrantWritablePathsErrCodeNodeNotFound, err.Error()
	case errors.Is(err, ErrWritablePathScopeUnresolved):
		return GrantWritablePathsErrCodeScopeUnresolved, err.Error()
	case errors.Is(err, ErrRunConflict):
		return GrantWritablePathsErrCodeConflict, err.Error()
	default:
		return "", ""
	}
}

// GrantNodeWritablePathsRPC is the Dapr-safe wrapper around GrantNodeWritablePaths. Dapr's HTTP
// actor callback replaces any non-nil actor error with ErrActorInvokeFailed (empty HTTP 500), so
// expected rejections are serialized into the successful reply and reconstructed by daprBackend.
func (a *RunActor) GrantNodeWritablePathsRPC(ctx context.Context, req *GrantNodeWritablePathsReq) (*GrantNodeWritablePathsRPCResp, error) {
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	resp, err := a.GrantNodeWritablePaths(ctx, req)
	if err == nil {
		return &GrantNodeWritablePathsRPCResp{Resp: resp}, nil
	}
	if code, msg := encodeGrantNodeWritablePathsRPCError(err); code != "" {
		return &GrantNodeWritablePathsRPCResp{ErrorCode: code, ErrorMessage: msg}, nil
	}
	return nil, err
}

// initialWritablePaths returns the node's static allowlist while preserving the Issue #47
// tri-state: a restricted node with an explicitly empty allowlist yields a non-nil empty slice.
func (rec *nodeStateRecord) initialWritablePaths() []string {
	if rec == nil {
		return nil
	}
	if rec.InitialWritablePaths == nil && rec.InitialWritablePathsRestricted {
		return []string{}
	}
	return nilPreservingCloneStrings(rec.InitialWritablePaths)
}

// resolvedInitialWritablePaths returns the authoritative static allowlist only once dispatch has
// resolved it. The second result reports whether the scope is known; an unresolved scope must
// never be interpreted as unrestricted.
func (rec *nodeStateRecord) resolvedInitialWritablePaths() ([]string, bool) {
	if rec == nil || !rec.InitialWritablePathsResolved {
		return nil, false
	}
	if rec.InitialWritablePaths == nil && rec.InitialWritablePathsRestricted {
		return []string{}, true
	}
	return nilPreservingCloneStrings(rec.InitialWritablePaths), true
}

// projectedInitialWritablePaths returns the persisted static allowlist for read projections.
func (rec *nodeStateRecord) projectedInitialWritablePaths() []string {
	if rec == nil || !rec.InitialWritablePathsResolved {
		return nil
	}
	if rec.InitialWritablePaths == nil && rec.InitialWritablePathsRestricted {
		return []string{}
	}
	return nilPreservingCloneStrings(rec.InitialWritablePaths)
}

// activeGrantedWritablePaths returns grants only when they belong to the node's current epoch.
func (rec *nodeStateRecord) activeGrantedWritablePaths() []string {
	if rec == nil || len(rec.GrantedWritablePaths) == 0 {
		return nil
	}
	if rec.GrantedWritablePathsEpoch != rec.CurrentEpoch {
		return nil
	}
	return nilPreservingCloneStrings(rec.GrantedWritablePaths)
}

// dropStaleWritablePathGrantsLocked fences grants to their owning epoch: any grants carried over
// from an earlier epoch are discarded (audit conversation survives) before a new grant applies.
func (rec *nodeStateRecord) dropStaleWritablePathGrantsLocked() {
	if rec == nil {
		return
	}
	if rec.GrantedWritablePathsEpoch != rec.CurrentEpoch {
		rec.GrantedWritablePaths = nil
		rec.WritablePathsRefreshNeeded = false
		rec.GrantedWritablePathsEpoch = rec.CurrentEpoch
	}
}

func nilPreservingCloneStrings(values []string) []string {
	if values == nil {
		return nil
	}
	out := make([]string, len(values))
	copy(out, values)
	return out
}

func lookupNodeRecordLocked(st *persistedRunState, addr string) *nodeStateRecord {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" || st == nil {
		return nil
	}
	if rec := st.Nodes[trimmed]; rec != nil {
		return rec
	}
	for _, key := range sortedMapKeys(st.Nodes) {
		rec := st.Nodes[key]
		if rec == nil {
			continue
		}
		if strings.TrimSpace(rec.Address) == trimmed || strings.TrimSpace(rec.CanonicalAddress) == trimmed {
			return rec
		}
	}
	return nil
}

func isTerminalNodeStatus(status NodeStatus) bool {
	return status == StatusSucceeded || status == StatusFailed
}

// isWritablePathGrantSettledStatus rejects every status whose epoch can no longer accept a grant.
func isWritablePathGrantSettledStatus(status NodeStatus) bool {
	return isTerminalNodeStatus(status) || status == StatusFallbackTriggered
}

// resetWritablePathState clears epoch-scoped writable-path grants and refresh flags.
func resetWritablePathState(rec *nodeStateRecord) {
	if rec == nil {
		return
	}
	rec.GrantedWritablePaths = nil
	rec.GrantedWritablePathsEpoch = 0
	rec.WritablePathsRefreshNeeded = false
}

// captureActiveWritablePathGrants snapshots grants owned by the record's current epoch so a
// cascade reset can hand them to the re-entry epoch bump (Issue #209).
func captureActiveWritablePathGrants(rec *nodeStateRecord) ([]string, uint64) {
	if rec == nil || len(rec.GrantedWritablePaths) == 0 || rec.GrantedWritablePathsEpoch != rec.CurrentEpoch {
		return nil, 0
	}
	return slices.Clone(rec.GrantedWritablePaths), rec.GrantedWritablePathsEpoch
}

// restoreWritablePathGrants restores a snapshot captured before a cascade reset.
func restoreWritablePathGrants(rec *nodeStateRecord, paths []string, grantEpoch uint64) {
	if rec == nil || len(paths) == 0 || grantEpoch == 0 {
		return
	}
	rec.GrantedWritablePaths = paths
	rec.GrantedWritablePathsEpoch = grantEpoch
}

// carryWritablePathGrantsAcrossEpoch keeps grants that were active in previousEpoch alive by
// re-owning them to nextEpoch during any re-entry epoch advance: MergeRework, TrapRework, Resume
// and Diverge/Rerun (Issue #208, Issue #209). Grants that were already stale for previousEpoch are
// dropped rather than revived.
func carryWritablePathGrantsAcrossEpoch(rec *nodeStateRecord, previousEpoch, nextEpoch uint64) {
	if rec == nil {
		return
	}
	rec.WritablePathsRefreshNeeded = false
	if len(rec.GrantedWritablePaths) == 0 || nextEpoch == 0 || rec.GrantedWritablePathsEpoch != previousEpoch {
		rec.GrantedWritablePaths = nil
		rec.GrantedWritablePathsEpoch = 0
		return
	}
	rec.GrantedWritablePathsEpoch = nextEpoch
}

type writablePathsRefreshTarget struct {
	canon           string
	taskID          string
	generation      uint64
	inheritedSeq    uint64
	inheritedDigest string
	inheritedKey    string
	checkpoint      resumeCheckpointRef
	hasCheckpoint   bool
}

func collectWritablePathsRefreshTargetsLocked(st persistedRunState) []writablePathsRefreshTarget {
	canons := make([]string, 0, len(st.Nodes))
	for canon, rec := range st.Nodes {
		if rec != nil && rec.Status == StatusPaused && rec.WritablePathsRefreshNeeded && rec.TaskID != "" {
			canons = append(canons, canon)
		}
	}
	if len(canons) == 0 {
		return nil
	}
	sort.Strings(canons)
	targets := make([]writablePathsRefreshTarget, 0, len(canons))
	for _, canon := range canons {
		rec := st.Nodes[canon]
		targets = append(targets, writablePathsRefreshTarget{
			canon:           canon,
			taskID:          rec.TaskID,
			generation:      nibNodeGeneration(rec),
			inheritedSeq:    rec.inheritedCheckpointSourceSeq(),
			inheritedDigest: rec.InheritedCheckpointDigest,
			inheritedKey:    rec.InheritedCheckpointBlobKey,
		})
	}
	return targets
}

func (a *RunActor) resolveWritablePathsRefreshCheckpoints(
	ctx context.Context,
	targets []writablePathsRefreshTarget,
) ([]writablePathsRefreshTarget, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	bridge := a.nibBridge()
	out := append([]writablePathsRefreshTarget(nil), targets...)
	for i := range out {
		snapshot := &task.GetTaskResp{}
		if bridge != nil {
			stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultFastActorRPCTimeout)
			got, err := bridge.GetTask(stepCtx, out[i].taskID, out[i].generation)
			cancelStep()
			if err != nil {
				// A missing nib task or unconfigured bridge cannot supply a task snapshot, but the
				// RunActor's independently persisted inherited checkpoint reference must still be
				// validated and used instead of silently starting the replacement fresh.
				if !isNibTaskNotFound(err) && !errors.Is(err, ErrNibTaskClientMissing) {
					return nil, err
				}
			} else if got != nil && got.Found {
				snapshot = got
			}
		}
		candidates := resumeCheckpointCandidates(snapshot, resumeFailedNodePrior{
			inheritedSeq:     out[i].inheritedSeq,
			inheritedDigest:  out[i].inheritedDigest,
			inheritedBlobKey: out[i].inheritedKey,
		})
		for j, candidate := range candidates {
			ref, record, valid, _, readErr := decodeResumeCheckpointCandidate(ctx, a.opts.BlobStore, candidate)
			if readErr != nil {
				return nil, readErr
			}
			if valid {
				if err := a.resolveResumeGatekeeperProof(ctx, &ref, record, candidates[j+1:]); err != nil {
					return nil, err
				}
				out[i].checkpoint = ref
				out[i].hasCheckpoint = true
				break
			}
		}
	}
	return out, nil
}

func (a *RunActor) ensureReconcileReminder(ctx context.Context) {
	a.ensureReconcileReminderDue(ctx, a.opts.ReconcileInterval)
}

func (a *RunActor) ensureReconcileReminderDue(ctx context.Context, due time.Duration) {
	if a.opts.ReminderScheduler == nil || a.ID() == "" {
		return
	}
	timeout := a.opts.ReminderArmTimeout
	if timeout <= 0 {
		timeout = protocol.DefaultFastActorRPCTimeout
	}
	armCtx, cancel := protocol.NewStepContext(context.WithoutCancel(ctx), timeout)
	defer cancel()
	_ = a.opts.ReminderScheduler.EnsureReconcileReminder(
		armCtx,
		RunActorType,
		a.ID(),
		a.opts.ReconcileReminder,
		due,
		a.opts.ReconcileInterval,
	)
}

func (a *RunActor) persistOwnedRefreshResumeLocked(
	ctx context.Context,
	st *persistedRunState,
	source string,
	generation uint64,
	globalGen bool,
) error {
	st.ResumeQueued = true
	st.ResumeQueuedSource = source
	if globalGen {
		st.ResumeQueuedGeneration = generation
	} else {
		st.ResumeQueuedGeneration = 0
	}
	st.PendingWritablePathsRefreshResume = true
	return a.saveStateLocked(ctx, *st)
}

func applyWritablePathsRefreshTargetsLocked(st *persistedRunState, targets []writablePathsRefreshTarget) {
	for _, target := range targets {
		rec := st.Nodes[target.canon]
		if rec == nil || rec.Status != StatusPaused || !rec.WritablePathsRefreshNeeded {
			continue
		}
		if rec.TaskID != target.taskID || nibNodeGeneration(rec) != target.generation {
			continue
		}
		oldTaskID := strings.TrimSpace(rec.TaskID)
		oldGeneration := nibNodeGeneration(rec)
		oldControlVersion := rec.ControlVersion + 1
		bumpNibTaskGenerationIfOwned(rec)
		rec.WritablePathsRefreshNeeded = false
		// Drop any stale transient resume context so only the checkpoint resolved for this new
		// generation is applied to it.
		clearTransientResumeFields(rec)
		if oldTaskID != "" {
			st.PendingSupersededNibCancels = appendPendingSupersededNibCancel(
				st.PendingSupersededNibCancels,
				pendingSupersededNibCancel{
					NodeAddr:          target.canon,
					NibTaskID:         oldTaskID,
					NibGeneration:     oldGeneration,
					NibControlVersion: oldControlVersion,
				},
			)
		}
		if target.hasCheckpoint {
			rec.ResumeGeneration = nibNodeGeneration(rec)
			rec.ResumeCheckpointSeq = target.checkpoint.Seq
			rec.ResumeCheckpointDigest = target.checkpoint.Digest
			rec.ResumeCheckpointBlobKey = target.checkpoint.BlobKey
			rec.ResumeCheckpointGatekeeperTree = target.checkpoint.gatekeeperTree
			rec.ResumeConsumedQCRound = target.checkpoint.ConsumedQCRound
			rec.InheritedCheckpointSeq = target.checkpoint.Seq
			rec.InheritedCheckpointActorSeq = target.checkpoint.actorSeq
			rec.InheritedCheckpointDigest = target.checkpoint.Digest
			rec.InheritedCheckpointBlobKey = target.checkpoint.BlobKey
		}
	}
	if !runHasPendingWritablePathsRefresh(*st) {
		st.PendingWritablePathsRefreshResume = false
	}
}

func appendPendingSupersededNibCancel(existing []pendingSupersededNibCancel, action pendingSupersededNibCancel) []pendingSupersededNibCancel {
	if strings.TrimSpace(action.NibTaskID) == "" {
		return existing
	}
	for _, cur := range existing {
		if cur.NodeAddr == action.NodeAddr && cur.NibTaskID == action.NibTaskID && cur.NibGeneration == action.NibGeneration {
			return existing
		}
	}
	return append(existing[:len(existing):len(existing)], action)
}

func runHasPendingWritablePathsRefresh(st persistedRunState) bool {
	for _, rec := range st.Nodes {
		if rec != nil && rec.WritablePathsRefreshNeeded {
			return true
		}
	}
	return false
}

func runHasPendingSupersededNibCancels(st persistedRunState) bool {
	return len(st.PendingSupersededNibCancels) > 0
}

func (a *RunActor) settleParkedRetirementReminder(ctx context.Context, reminderName string, pollReminder bool) {
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	a.mu.Unlock()
	if err != nil || !exists || runHasPendingSupersededNibCancels(st) {
		return
	}
	if isTerminalRunStatus(st.Status) && !hasPendingForceAccept(st) {
		a.unregisterReminder(ctx, reminderName, pollReminder)
		return
	}
	if st.Status != RunStatusPaused || pollReminder {
		return
	}
	if st.ResumeQueued || st.PendingRunProjection != nil || a.pendingProjection.Load() != nil {
		return
	}
	a.unregisterReminder(ctx, reminderName, pollReminder)
}

func mergeWritablePathGrants(existing, added []string) []string {
	out := make([]string, 0, len(existing)+len(added))
	seen := make(map[string]struct{}, len(existing)+len(added))
	for _, list := range [][]string{existing, added} {
		for _, raw := range list {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	return out
}

func writablePathSetGrew(previous, current []string) bool {
	if current == nil {
		return false
	}
	if previous == nil {
		return true
	}
	seen := make(map[string]struct{}, len(previous))
	for _, p := range previous {
		seen[p] = struct{}{}
	}
	for _, p := range current {
		if _, ok := seen[p]; ok {
			continue
		}
		// A newly granted literal that is already covered by an existing recursive directory
		// grant (e.g. "docs/guide.md" under "docs/") does not widen the effective scope.
		// For recursive trailing-slash grants, use conservative subtree containment rather
		// than a point/synthetic-descendant match: a prior literal "docs" or narrow glob such
		// as "docs/*/*" does not cover the full recursive "docs/" subtree.
		if !strings.ContainsAny(p, "*?") {
			if strings.HasSuffix(p, "/") {
				if writablePathRecursiveGrantCovered(previous, p) {
					continue
				}
			} else if session.PathWithinWritablePaths(previous, p) {
				continue
			}
		}
		return true
	}
	return false
}

// writablePathRecursiveGrantCovered reports whether an existing writable_paths rule
// demonstrably contains the full recursive subtree of a trailing-slash grant. It only accepts
// an unrestricted rule or a recursive rule whose directory pattern matches the grant directory
// or one of its ancestors; narrow globs and literal point entries intentionally return false so
// a RUNNING worker receives a refresh.
func writablePathRecursiveGrantCovered(previous []string, grant string) bool {
	if !strings.HasSuffix(grant, "/") {
		return false
	}
	grantBase := path.Clean(strings.TrimSuffix(strings.TrimSpace(grant), "/"))
	grantBase = strings.TrimPrefix(grantBase, "./")
	if grantBase == "" || grantBase == "." || strings.ContainsAny(grantBase, "*?") {
		return false
	}
	grantSegments := strings.Split(grantBase, "/")
	for _, raw := range previous {
		rule := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
		if rule == "" {
			continue
		}
		if strings.HasSuffix(rule, "/") {
			rule += "**"
		}
		rule = path.Clean(rule)
		rule = strings.TrimPrefix(rule, "./")
		if rule == "**" {
			return true
		}
		if !strings.HasSuffix(rule, "/**") {
			continue
		}
		prefix := strings.TrimSuffix(rule, "/**")
		if prefix == "" || strings.ContainsAny(prefix, "*?") {
			continue
		}
		// Compare directory segments byte-for-byte without re-trimming the extracted prefix:
		// a rule such as "docs /**" targets the distinct directory "docs " and must not cover "docs/".
		prefixSegments := strings.Split(prefix, "/")
		if len(prefixSegments) > len(grantSegments) {
			continue
		}
		matched := true
		for i, seg := range prefixSegments {
			if seg != grantSegments[i] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func appendWritablePathGrantAudit(rec *nodeStateRecord, req *GrantNodeWritablePathsReq, paths []string, now time.Time) {
	seq := nextNodeConversationTimelineSeq(rec)
	text := fmt.Sprintf("Granted temporary writable_paths: %s", strings.Join(paths, ", "))
	if reason := strings.TrimSpace(req.Reason); reason != "" {
		text += fmt.Sprintf(" (reason: %s)", reason)
	}
	if grantedBy := strings.TrimSpace(req.GrantedBy); grantedBy != "" {
		text += fmt.Sprintf(" [granted_by: %s]", grantedBy)
	}
	if decisionID := strings.TrimSpace(req.DecisionID); decisionID != "" {
		text += fmt.Sprintf(" [decision_id: %s]", decisionID)
	}
	entry := session.ConversationEntry{
		ID:           uuid.NewString(),
		TimelineSeq:  seq,
		Epoch:        rec.CurrentEpoch,
		Kind:         session.ConversationKindDecisionResponse,
		Text:         text,
		CardID:       strings.TrimSpace(req.DecisionID),
		DecisionKind: "writable_paths_grant",
		CreatedAt:    now.UTC(),
		Source:       session.CallerSource{Kind: session.CallerKindHuman},
	}
	rec.Conversation = append(rec.Conversation, entry)
	if seq+1 > rec.BoardTimelineHighWater {
		rec.BoardTimelineHighWater = seq + 1
	}
}

// nextNodeConversationTimelineSeq returns the next free sequence above every actor-owned audit
// entry and above the durable board high-water floor supplied by the control plane.
func nextNodeConversationTimelineSeq(rec *nodeStateRecord) uint64 {
	next := uint64(1)
	for _, entry := range rec.Conversation {
		if entry.TimelineSeq >= next {
			next = entry.TimelineSeq + 1
		}
	}
	if rec.ResumeNextTimelineSeq > next {
		next = rec.ResumeNextTimelineSeq
	}
	if rec.BoardTimelineHighWater > next {
		next = rec.BoardTimelineHighWater
	}
	return next
}
