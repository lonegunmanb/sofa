package run

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/checkpoint"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	mcppkg "github.com/lonegunmanb/sofa/nib/mcp"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/lonegunmanb/sofa/nib/session"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
)

const (
	// ActorType is the fixed Dapr Actor type name for per-node authoritative state machines.
	ActorType = "NodeActor"
	// DefaultSlotRetryInterval is the default reminder retry period when worker slots are saturated.
	DefaultSlotRetryInterval = 1 * time.Second
	// DefaultSlotRetryReminderName is the persistent Dapr reminder name for QUEUED_SLOT dispatch retries.
	DefaultSlotRetryReminderName = "node-slot-retry"
	// still fails after this many attempts is retained and retried on the next scheduling sweep.
	// DefaultEventAckReminderName is the persistent Dapr reminder name for RunActor acknowledgement retries.
	DefaultEventAckReminderName = "node-ack-retry"
	// DefaultClaimReleaseRetryReminderName is the persistent Dapr reminder name that retries a
	// cancelled attempt's unconfirmed registry claim release. It is independent of the slot retry
	// reminder: a paused node keeps no queued slot and its slot reminder is unregistered, yet its
	// claim must still be released long before the registry's pending-claim TTL expires (FR-019).
	DefaultClaimReleaseRetryReminderName = "node-claim-release-retry"
	// shorter than registry.DefaultPendingClaimTTL so a retained claim is handed back well inside
	// the TTL, and far longer than the immediate retry loop so a registry outage is not hot-spun.
)

var (
	// ErrInvalidActorID indicates a malformed NodeActor ID that cannot be decoded losslessly.
	ErrInvalidActorID = errors.New("node: invalid node actor id")
	// ErrInvalidDecision indicates an invalid, stale, or version-mismatched SubmitDecision call.
	ErrInvalidDecision = errors.New("node: invalid human decision submission")
	// ErrInvalidInput indicates a well-formed request carrying semantically invalid input, such as a
	// blank answer for an option that declares `require_feedback = true`.
	ErrInvalidInput = errors.New("node: invalid input")
	// ErrInvalidState indicates that the node's current status forbids the requested transition, such
	// as waking a SUCCEEDED node or bypassing a pending trap card with a board message.
	ErrInvalidState = errors.New("node: invalid node state for this operation")
)

// EncodeNodeActorID encodes (runID, canonicalNodeAddr) into a URL-safe, lossless Dapr Actor ID
// containing strictly [A-Za-z0-9_-] characters.
func EncodeNodeActorID(runID, canonicalNodeAddr string) (string, error) {
	if strings.TrimSpace(runID) == "" {
		return "", fmt.Errorf("%w: run_id is required", ErrInvalidActorID)
	}
	if strings.TrimSpace(canonicalNodeAddr) == "" {
		return "", fmt.Errorf("%w: canonical_node_addr is required", ErrInvalidActorID)
	}
	payload := strconv.Itoa(len(runID)) + ":" + runID + canonicalNodeAddr
	encoded := base64.RawURLEncoding.EncodeToString([]byte(payload))
	prefix := "na-" + sanitizeActorHint(runID, "run") + "-" + sanitizeActorHint(canonicalNodeAddr, "node")
	return prefix + "__" + encoded, nil
}

// DecodeNodeActorID decodes a URL-safe NodeActor ID back into the exact original (runID, canonicalNodeAddr).
func DecodeNodeActorID(actorID string) (string, string, error) {
	idx := strings.Index(actorID, "__")
	if idx <= 0 || idx+2 >= len(actorID) {
		return "", "", fmt.Errorf("%w: missing encoded payload separator", ErrInvalidActorID)
	}
	rawPayload, err := base64.RawURLEncoding.DecodeString(actorID[idx+2:])
	if err != nil {
		return "", "", fmt.Errorf("%w: decode base64 payload: %w", ErrInvalidActorID, err)
	}
	payload := string(rawPayload)
	colonIdx := strings.IndexByte(payload, ':')
	if colonIdx <= 0 {
		return "", "", fmt.Errorf("%w: missing run_id length prefix", ErrInvalidActorID)
	}
	runLen, err := strconv.Atoi(payload[:colonIdx])
	if err != nil || runLen <= 0 {
		return "", "", fmt.Errorf("%w: invalid run_id length prefix", ErrInvalidActorID)
	}
	rest := payload[colonIdx+1:]
	if len(rest) <= runLen {
		return "", "", fmt.Errorf("%w: truncated run_id/node_addr payload", ErrInvalidActorID)
	}
	runID := rest[:runLen]
	nodeAddr := rest[runLen:]
	if strings.TrimSpace(runID) == "" || strings.TrimSpace(nodeAddr) == "" {
		return "", "", fmt.Errorf("%w: empty decoded run_id or node_addr", ErrInvalidActorID)
	}
	return runID, nodeAddr, nil
}

func sanitizeActorHint(raw, fallback string) string {
	var b strings.Builder
	prevDash := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 && b.Len() < 24 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 24 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return fallback
	}
	return out
}

// NodeStatus represents the authoritative lifecycle state of a NodeActor.
type NodeStatus string

const (
	StatusPending      NodeStatus = "PENDING"
	StatusQueuedSlot   NodeStatus = "QUEUED_SLOT"
	StatusRunning      NodeStatus = "RUNNING"
	StatusWaitingHuman NodeStatus = "WAITING_HUMAN"
	// StatusArmed is a zero-slot suspension used by `after` chain steps that wait on a timer trap.
	StatusArmed             NodeStatus = "ARMED"
	StatusSucceeded         NodeStatus = "SUCCEEDED"
	StatusFallbackTriggered NodeStatus = "FALLBACK_TRIGGERED"
	StatusFailed            NodeStatus = "FAILED"
	StatusPaused            NodeStatus = "PAUSED"
)

// DecisionCardKind classifies the source of a human pause requiring operator response.
type DecisionCardKind string

const (
	DecisionKindRequestDecision DecisionCardKind = "request_decision"
	DecisionKindPauseForHuman   DecisionCardKind = "pause_for_human"
	// DecisionKindTrapHuman is raised by a `trap "human"` step on the host's `after` chain.
	DecisionKindTrapHuman DecisionCardKind = "trap_human"
	// DecisionKindTrapPRClosed is raised when a `trap "github_pr"` poll observes the PR closed
	// without merge; the RunActor owns the card and offers continue_rework / abort_run.
	DecisionKindTrapPRClosed DecisionCardKind = "trap_pr_closed"
	// DecisionKindArbitration is raised by the duo_review arbitrator when the node pauses for a
	// human override confirmation or a split-verdict ruling (Stage 10).
	DecisionKindArbitration DecisionCardKind = "arbitration"
)

// ArbitrationDecisionContext is the durable duo_review evidence attached to an arbitration card so
// the dashboard can render both expert opinions and the exact e2 result awaiting approval.
type ArbitrationDecisionContext struct {
	TriggerRound      int                        `json:"trigger_round"`
	RouteReason       string                     `json:"route_reason,omitempty"`
	SplitReason       string                     `json:"split_reason,omitempty"`
	FailedCriteria    []string                   `json:"failed_criteria,omitempty"`
	QCSummary         string                     `json:"qc_summary,omitempty"`
	Expert1           *session.ArbitratorOpinion `json:"expert1,omitempty"`
	Expert2           *session.ArbitratorOpinion `json:"expert2,omitempty"`
	IsOverrideConfirm bool                       `json:"is_override_confirm,omitempty"`
	IsBudgetExhausted bool                       `json:"is_budget_exhausted,omitempty"`
	ArbitrationsUsed  int                        `json:"arbitrations_used,omitempty"`
	MaxArbitrations   int                        `json:"max_arbitrations,omitempty"`
	ResultJSON        json.RawMessage            `json:"result_json,omitempty"`
	// The exact arbitration pause checkpoint fingerprint carried into approve_e2.
	CheckpointSeq   uint64 `json:"checkpoint_seq,omitempty"`
	FinalSHA        string `json:"final_sha,omitempty"`
	HasArtifacts    bool   `json:"has_artifacts,omitempty"`
	ArtifactsSHA256 string `json:"artifacts_sha256,omitempty"`
}

// TrapOption is one selectable answer of a `trap "human"` decision card.
type TrapOption struct {
	ID              string `json:"id"`
	Label           string `json:"label"`
	RequireFeedback bool   `json:"require_feedback,omitempty"`
}

// DecisionCardStatus represents the lifecycle state of a DecisionCard.
type DecisionCardStatus string

const (
	DecisionStatusPending     DecisionCardStatus = "PENDING"
	DecisionStatusAnswered    DecisionCardStatus = "ANSWERED"
	DecisionStatusInvalidated DecisionCardStatus = "INVALIDATED"
)

// DecisionCategory aliases the session protocol classification so a card field reads naturally
// without duplicating the frozen enum.
type DecisionCategory = session.DecisionCategory

// DecisionAnswer is the operator's structured answer for one question of a multi-question card.
type DecisionAnswer struct {
	SelectedOptions []string `json:"selected_options,omitempty"`
	Text            string   `json:"text,omitempty"`
}

// DecisionContextSnapshot is the objective, host-observed context attached to every decision card so
// an operator never has to reconstruct what the node looked like when it asked. It deliberately
// excludes prompt, system-prompt, QC-prompt, resolved-env, and secret material: those channels can
// carry credentials, and a decision card is shown to humans and persisted into the board timeline.
type DecisionContextSnapshot struct {
	NodeKind           string   `json:"node_kind"`
	WorkBranch         string   `json:"work_branch,omitempty"`
	CommitSHA          string   `json:"commit_sha,omitempty"`
	LastCheckpointSeq  uint64   `json:"last_checkpoint_seq"`
	Completed          []string `json:"completed,omitempty"`     //nolint:tmgocheck // optional decision-snapshot field omitted when empty by frozen wire contract
	TestEvidence       []string `json:"test_evidence,omitempty"` //nolint:tmgocheck // optional decision-snapshot field omitted when empty by frozen wire contract
	RecentHumanContext string   `json:"recent_human_context,omitempty"`
}

// DecisionCard represents an actionable human decision or version-bound approval card.
type DecisionCard struct {
	CardID            string                       `json:"card_id"`
	RunID             string                       `json:"run_id"`
	NodeAddr          string                       `json:"node_addr"`
	Epoch             uint64                       `json:"epoch"`
	Kind              DecisionCardKind             `json:"kind"`
	Status            DecisionCardStatus           `json:"status"`
	Question          string                       `json:"question,omitempty"`
	Context           string                       `json:"context,omitempty"`
	Options           []string                     `json:"options,omitempty"`
	TrapOptions       []TrapOption                 `json:"trap_options,omitempty"`
	TrapType          string                       `json:"trap_type,omitempty"`
	TrapName          string                       `json:"trap_name,omitempty"`
	Recommended       string                       `json:"recommended,omitempty"`
	PauseReason       string                       `json:"pause_reason,omitempty"`
	CommitSHA         string                       `json:"commit_sha,omitempty"`
	ArtifactIDs       []string                     `json:"artifact_ids,omitempty"`
	Artifacts         []artifact.PublishedArtifact `json:"artifacts,omitempty"`
	ResultJSON        json.RawMessage              `json:"result_json,omitempty"`
	SelectedOption    string                       `json:"selected_option,omitempty"`
	AnswerText        string                       `json:"answer_text,omitempty"`
	InvalidatedReason string                       `json:"invalidated_reason,omitempty"`
	// Category is the machine-triageable classification (see session.DecisionCategory).
	Category DecisionCategory `json:"category,omitempty"`
	// Tags are normalized kebab-case labels.
	Tags              []string                   `json:"tags,omitempty"`
	RecommendedReason string                     `json:"recommended_reason,omitempty"`
	OptionHints       map[string]string          `json:"option_hints,omitempty"`
	Questions         []session.DecisionQuestion `json:"questions,omitempty"`
	Answers           map[string]DecisionAnswer  `json:"answers,omitempty"`
	// RequestedWritablePaths lists workspace-relative paths the node requested temporary write
	// access to (Issue #167). The host validates and grants them; the worker never self-grants.
	RequestedWritablePaths []string `json:"requested_writable_paths,omitempty"` //nolint:tmgocheck // optional decision field omitted when empty
	// GrantedWritablePaths records the temporary writable_paths grants the host approved for this
	// decision (Issue #167).
	GrantedWritablePaths []string `json:"granted_writable_paths,omitempty"` //nolint:tmgocheck // optional decision field omitted when empty
	HasWidget            bool     `json:"has_widget,omitempty"`
	// WidgetBlobKey/WidgetSHA256 locate the offloaded widget HTML; WidgetHTML is the in-memory
	// fallback used only when the actor has no BlobStore or the upload failed.
	WidgetBlobKey string                   `json:"widget_blob_key,omitempty"`
	WidgetSHA256  string                   `json:"widget_sha256,omitempty"`
	WidgetHTML    string                   `json:"widget_html,omitempty"`
	Snapshot      *DecisionContextSnapshot `json:"snapshot,omitempty"`
	// Arbitration carries the duo_review evidence for DecisionKindArbitration cards only.
	Arbitration *ArbitrationDecisionContext `json:"arbitration,omitempty"`
	CreatedAt   time.Time                   `json:"created_at"`
	UpdatedAt   time.Time                   `json:"updated_at"`
	AnsweredAt  *time.Time                  `json:"answered_at,omitempty"`
}

// InterjectionStatus tracks delivery and wait_for_confirmation acknowledgment for human interjections.
type InterjectionStatus string

const (
	InterjectionStatusPending              InterjectionStatus = "PENDING"
	InterjectionStatusPartiallyDrained     InterjectionStatus = "PARTIALLY_DRAINED"
	InterjectionStatusDrained              InterjectionStatus = "DRAINED"
	InterjectionStatusAwaitingConfirmation InterjectionStatus = "AWAITING_CONFIRMATION"
	InterjectionStatusConfirmed            InterjectionStatus = "CONFIRMED"
)

// InterjectionRecord captures an auditable human interjection and its confirmation status.
type InterjectionRecord struct {
	ID                  string             `json:"id"`
	Message             string             `json:"message"`
	Target              string             `json:"target,omitempty"`
	WaitForConfirmation bool               `json:"wait_for_confirmation"`
	Status              InterjectionStatus `json:"status"`
	// DeliveredTo is the independent consumption ledger: one entry per session role that drained the
	// message. A `both` interjection stays queued until every target role appears here.
	DeliveredTo []string   `json:"delivered_to,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	CreatedAt   time.Time  `json:"created_at"`
	DrainedAt   *time.Time `json:"drained_at,omitempty"`
	ConfirmedAt *time.Time `json:"confirmed_at,omitempty"`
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

// WorkerDispatcher dispatches and aborts node tasks on WorkerDaemon instances.
type WorkerDispatcher interface {
	StartNode(ctx context.Context, appID string, req runner.StartNodeRequest) (runner.StartNodeResponse, error)
	AbortNode(ctx context.Context, appID string, req runner.AbortNodeRequest) (runner.AbortNodeResponse, error)
	PauseNode(ctx context.Context, appID string, req runner.PauseNodeRequest) (runner.PauseNodeResponse, error)
}

// BranchOutboxMessageID returns the deterministic outbox identity of one managed-branch
// registration. The prefix keeps it disjoint from NodeOutboxMessageID, so an acknowledgement can
// address a row in either outbox queue by MessageID alone.
func BranchOutboxMessageID(req RegisterManagedBranchReq) string {
	return fmt.Sprintf("BRANCH|%s|%s|%d|%s|%s", req.RunID, req.NodeAddr, req.Epoch, req.Kind, req.Branch)
}

// NodeEventNotification informs RunActor when a NodeActor transitions state, pauses for human input, or finishes.
type NodeEventNotification struct {
	RunID        string              `json:"run_id"`
	NodeAddr     string              `json:"node_addr"`
	Epoch        uint64              `json:"epoch"`
	Status       NodeStatus          `json:"status"`
	Outcome      *runner.NodeOutcome `json:"outcome,omitempty"`
	DecisionCard *DecisionCard       `json:"decision_card,omitempty"`
	TrapAnswer   *TrapAnswer         `json:"trap_answer,omitempty"`
	ErrorMessage string              `json:"error_message,omitempty"`
	OccurredAt   time.Time           `json:"occurred_at"`
	// RegisteredBranches piggybacks this node's managed-branch snapshot so the Run ledger converges
	// without one cross-actor RPC per branch registration (slice 108b).
	RegisteredBranches []RefEntry `json:"registered_branches,omitempty"`
}

// TrapAnswer is the resolved answer of a `trap "human"` decision card submitted by a human.
// It is delivered to the RunActor, which owns the `after` chain state machine.
type TrapAnswer struct {
	CardID         string    `json:"card_id"`
	TrapType       string    `json:"trap_type,omitempty"`
	TrapName       string    `json:"trap_name,omitempty"`
	SelectedOption string    `json:"selected_option"`
	AnswerText     string    `json:"answer_text,omitempty"`
	Outcome        string    `json:"outcome"`
	CommitSHA      string    `json:"commit_sha,omitempty"`
	ArtifactIDs    []string  `json:"artifact_ids,omitempty"`
	Epoch          uint64    `json:"epoch"`
	AnsweredAt     time.Time `json:"answered_at,omitempty"`
}

// NodeOutboxMessageID returns the deterministic outbox identity of one node event, so an
// acknowledgement can only ever clear the exact row it was emitted for. A trap answer is keyed by
// card because several answers legitimately share one (epoch, status) pair; a plain status event is
// keyed by its status.
func NodeOutboxMessageID(ev NodeEventNotification) string {
	if ev.TrapAnswer != nil {
		return fmt.Sprintf("%s|%s|%d|TRAP|%s", ev.RunID, ev.NodeAddr, ev.Epoch, strings.TrimSpace(ev.TrapAnswer.CardID))
	}
	return fmt.Sprintf("%s|%s|%d|STATE|%s", ev.RunID, ev.NodeAddr, ev.Epoch, ev.Status)
}

// TryDispatchReq is the empty payload of the asynchronous dispatch wake.
type TryDispatchReq struct{}

// TryDispatchResp reports whether a dispatch wake found an eligible QUEUED_SLOT epoch.
type TryDispatchResp struct {
	Dispatched bool `json:"dispatched"`
}

// RaiseTrapDecisionReq asks the NodeActor to raise a `trap "human"` decision card and park in
// WAITING_HUMAN without bumping the epoch, clearing the lease, or re-dispatching the worker.
type RaiseTrapDecisionReq struct {
	RunID       string                       `json:"run_id,omitempty"`
	NodeAddr    string                       `json:"node_addr,omitempty"`
	CardID      string                       `json:"card_id"`
	Prompt      string                       `json:"prompt"`
	Context     string                       `json:"context,omitempty"`
	TrapType    string                       `json:"trap_type"`
	TrapName    string                       `json:"trap_name"`
	CommitSHA   string                       `json:"commit_sha,omitempty"`
	Artifacts   []artifact.PublishedArtifact `json:"artifacts,omitempty"`
	ArtifactIDs []string                     `json:"artifact_ids,omitempty"`
	TrapOptions []TrapOption                 `json:"trap_options,omitempty"`
}

// RaiseTrapDecisionResp acknowledges a raised trap human decision card.
type RaiseTrapDecisionResp struct {
	Accepted bool         `json:"accepted"`
	Card     DecisionCard `json:"card"`
	Epoch    uint64       `json:"epoch"`
	Status   NodeStatus   `json:"status"`
}

// RunNotifier abstracts synchronous RunActor ledger registration and node lifecycle callbacks.
type RunNotifier interface {
	RegisterManagedBranch(ctx context.Context, req RegisterManagedBranchReq) error
	NotifyNodeEvent(ctx context.Context, event NodeEventNotification) protocol.AckVerdict
}

// DispatchSpec holds the persisted execution configuration used for initial dispatch,
// reminder retries, worker dead takeover, and post-decision auto-resume.
type DispatchSpec struct {
	RunID           string            `json:"run_id"`
	NodeAddr        string            `json:"node_addr"`
	Namespace       string            `json:"namespace,omitempty"`
	RunOverrides    map[string]string `json:"run_overrides,omitempty"`
	RequiredEnvKeys []string          `json:"required_env_keys,omitempty"`
	TokenRef        *string           `json:"token_ref,omitempty"`
	SSHKeyRef       *string           `json:"ssh_key_ref,omitempty"`
	RepoURL         string            `json:"repo_url"`
	// BasedSource carries the resolved upstream ref (ResolvedUpstream.Ref); the legacy HCL attribute was removed in 045.
	BasedSource string `json:"based_source,omitempty"`
	// ProtectedSources mirrors the Run ledger's protected source refs so this node can fence branch
	// registrations locally, without an upward RunActor RPC (slice 108b).
	ProtectedSources []SourceRef `json:"protected_sources,omitempty"`
	// BaseAnchorRef is the Run-owned `sofa/base/<run>/<node>` ref that serves BaseSHA. The worker
	// clones from it instead of the rewritable upstream ref, so a forced source rewrite can never
	// make a pinned base unfetchable.
	BaseAnchorRef string          `json:"base_anchor_ref,omitempty"`
	BaseSHA       string          `json:"base_sha,omitempty"`
	RequiredArch  string          `json:"required_arch,omitempty"`
	Worker        json.RawMessage `json:"worker"`
	// GrantedWritablePaths carries the node's accumulated temporary writable_paths grants (Issue #167).
	GrantedWritablePaths []string `json:"granted_writable_paths,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	SystemPrompt         string   `json:"system_prompt,omitempty"`
	Prompt               string   `json:"prompt,omitempty"`
	QCPrompt             string   `json:"qc_prompt,omitempty"`
	// SystemPromptSensitive/PromptSensitive remember the sensitivity marks of the planned prompt
	// values. The state store does not preserve cty value marks, so they are captured at dispatch
	// time for the read-only config projection.
	SystemPromptSensitive bool                                    `json:"system_prompt_sensitive,omitempty"`
	PromptSensitive       bool                                    `json:"prompt_sensitive,omitempty"`
	Sandboxes             map[string]sandboxspec.SandboxConfig    `json:"sandboxes,omitempty"`
	Harnesses             map[string]harnessspec.HarnessConfig    `json:"harnesses,omitempty"`
	ModelProviders        map[string]provider.Config              `json:"model_providers,omitempty"`
	MCPServers            []mcppkg.Config                         `json:"mcp_servers,omitempty"`
	MCPResources          []toolruntime.MCPResourceSpec           `json:"mcp_resources,omitempty"`
	Tools                 map[string]plan.ToolSpec                `json:"tools,omitempty"`
	ToolEnvs              map[string]runner.ExternalToolEnvConfig `json:"tool_envs,omitempty"`
	Imports               []artifact.ImportRequest                `json:"imports,omitempty"`
	PlanBlobKey           string                                  `json:"plan_blob_key,omitempty"`
	PlanSHA256            string                                  `json:"plan_sha256,omitempty"`
	// SensitiveVarValues carries the unmarked raw values of sensitive input variables so the worker
	// can scrub them from logs and metadata; it must never be forwarded into the container env.
	SensitiveVarValues []string                   `json:"sensitive_var_values,omitempty"`
	BundlePath         string                     `json:"bundle_path,omitempty"`
	TargetPlatform     *harnessinstaller.Platform `json:"target_platform,omitempty"`
	// AllocatedDevices carries the accelerator devices leased to this node execution; it is cloned
	// into every worker dispatch and never used to derive scheduler resource limits (slice 065).
	AllocatedDevices      []sandboxspec.AllocatedDevice `json:"allocated_devices,omitempty"`
	MaxGatekeeperReworks  int                           `json:"max_gatekeeper_reworks,omitempty"`
	MaxArtifactReworks    int                           `json:"max_artifact_reworks,omitempty"`
	StallTimeout          time.Duration                 `json:"stall_timeout,omitempty"`
	WatchdogCheckInterval time.Duration                 `json:"watchdog_check_interval,omitempty"`
}

// StartOrResumeReq dispatches or resumes a NodeActor execution.
type StartOrResumeReq struct {
	RunID           string            `json:"run_id"`
	NodeAddr        string            `json:"node_addr"`
	Namespace       string            `json:"namespace,omitempty"`
	RunOverrides    map[string]string `json:"run_overrides,omitempty"`
	RequiredEnvKeys []string          `json:"required_env_keys,omitempty"`
	TokenRef        *string           `json:"token_ref,omitempty"`
	SSHKeyRef       *string           `json:"ssh_key_ref,omitempty"`
	Auth            git.AuthConfig    `json:"auth,omitempty"`
	RepoURL         string            `json:"repo_url"`
	// BasedSource carries the resolved upstream ref (ResolvedUpstream.Ref); the legacy HCL attribute was removed in 045.
	BasedSource string `json:"based_source,omitempty"`
	// ProtectedSources mirrors the Run ledger's protected source refs so this node can fence branch
	// registrations locally, without an upward RunActor RPC (slice 108b).
	ProtectedSources []SourceRef `json:"protected_sources,omitempty"`
	// BaseAnchorRef is the Run-owned `sofa/base/<run>/<node>` ref that serves BaseSHA. The worker
	// clones from it instead of the rewritable upstream ref, so a forced source rewrite can never
	// make a pinned base unfetchable.
	BaseAnchorRef string          `json:"base_anchor_ref,omitempty"`
	BaseSHA       string          `json:"base_sha,omitempty"`
	RequiredArch  string          `json:"required_arch,omitempty"`
	Worker        json.RawMessage `json:"worker"`
	SystemPrompt  string          `json:"system_prompt,omitempty"`
	Prompt        string          `json:"prompt,omitempty"`
	QCPrompt      string          `json:"qc_prompt,omitempty"`
	// SystemPromptSensitive/PromptSensitive remember the sensitivity marks of the planned prompt
	// values. The state store does not preserve cty value marks, so they are captured at dispatch
	// time for the read-only config projection.
	SystemPromptSensitive bool                                    `json:"system_prompt_sensitive,omitempty"`
	PromptSensitive       bool                                    `json:"prompt_sensitive,omitempty"`
	Sandboxes             map[string]sandboxspec.SandboxConfig    `json:"sandboxes,omitempty"`
	Harnesses             map[string]harnessspec.HarnessConfig    `json:"harnesses,omitempty"`
	ModelProviders        map[string]provider.Config              `json:"model_providers,omitempty"`
	MCPServers            []mcppkg.Config                         `json:"mcp_servers,omitempty"`
	MCPResources          []toolruntime.MCPResourceSpec           `json:"mcp_resources,omitempty"`
	Tools                 map[string]plan.ToolSpec                `json:"tools,omitempty"`
	ToolEnvs              map[string]runner.ExternalToolEnvConfig `json:"tool_envs,omitempty"`
	Imports               []artifact.ImportRequest                `json:"imports,omitempty"`
	PlanBlobKey           string                                  `json:"plan_blob_key,omitempty"`
	PlanSHA256            string                                  `json:"plan_sha256,omitempty"`
	// SensitiveVarValues carries the unmarked raw values of sensitive input variables so the worker
	// can scrub them from logs and metadata; it must never be forwarded into the container env.
	SensitiveVarValues []string `json:"sensitive_var_values,omitempty"`
	// GrantedWritablePaths carries the node's accumulated temporary writable_paths grants
	// (Issue #167) so a resumed or refreshed dispatch re-applies them to the worker session.
	GrantedWritablePaths  []string                   `json:"granted_writable_paths,omitempty"` //nolint:tmgocheck // optional dispatch field omitted when empty
	BundlePath            string                     `json:"bundle_path,omitempty"`
	TargetPlatform        *harnessinstaller.Platform `json:"target_platform,omitempty"`
	MaxGatekeeperReworks  int                        `json:"max_gatekeeper_reworks,omitempty"`
	MaxArtifactReworks    int                        `json:"max_artifact_reworks,omitempty"`
	StallTimeout          time.Duration              `json:"stall_timeout,omitempty"`
	WatchdogCheckInterval time.Duration              `json:"watchdog_check_interval,omitempty"`
	ForceResume           bool                       `json:"force_resume,omitempty"`
	// ResumeCheckpointSeq/Digest/BlobKey carry the latest persisted checkpoint of a FAILED
	// node being resumed from a new nib task generation so the worker can import it.
	ResumeCheckpointSeq     uint64 `json:"resume_checkpoint_seq,omitempty"`
	ResumeCheckpointDigest  string `json:"resume_checkpoint_digest,omitempty"`
	ResumeCheckpointBlobKey string `json:"resume_checkpoint_blob_key,omitempty"`
	// ResetQCRounds resets the worker's QC round counter and budget on resume.
	ResetQCRounds bool `json:"reset_qc_rounds,omitempty"`
	// QCRoundBudget, when > 0, overrides the effective max QC rounds for the resumed attempt.
	QCRoundBudget  int    `json:"qc_round_budget,omitempty"`
	ResumeGuidance string `json:"resume_guidance,omitempty"`
	// ResumeGuidanceID/Source preserve the durable guidance identity and caller provenance.
	ResumeGuidanceID      string                      `json:"resume_guidance_id,omitempty"`
	ResumeGuidanceSource  session.CallerSource        `json:"resume_guidance_source,omitempty"`
	ResumeConversation    []session.ConversationEntry `json:"resume_conversation,omitempty"`
	ResumeNextTimelineSeq uint64                      `json:"resume_next_timeline_seq,omitempty"`
	ResumeConsumedQCRound int                         `json:"resume_consumed_qc_round,omitempty"`
}

// StartOrResumeResp describes the resulting epoch, status, and optional worker lease.
type StartOrResumeResp struct {
	Accepted        bool       `json:"accepted"`
	Epoch           uint64     `json:"epoch"`
	Status          NodeStatus `json:"status"`
	LeaseID         string     `json:"lease_id,omitempty"`
	WorkerProcessID string     `json:"worker_process_id,omitempty"`
	WorkerAppID     string     `json:"worker_app_id,omitempty"`
	ErrorMessage    string     `json:"error_message,omitempty"`
}

// OnWorkerDeadResp reports whether the dead worker notification triggered epoch++ takeover.
type OnWorkerDeadResp struct {
	Handled bool       `json:"handled"`
	Epoch   uint64     `json:"epoch"`
	Status  NodeStatus `json:"status"`
}

// PauseNodeReq asks the node to pause. Force aborts a running worker immediately (epoch bump,
// lease release); without Force a RUNNING node is asked to hand in its work cooperatively.
type PauseNodeReq struct {
	Reason string `json:"reason,omitempty"`
	Force  bool   `json:"force,omitempty"`
}

// PauseNodeResp reports the resulting paused state and whether an active worker was aborted.
type PauseNodeResp struct {
	Paused        bool       `json:"paused"`
	Epoch         uint64     `json:"epoch"`
	Status        NodeStatus `json:"status"`
	AbortedWorker bool       `json:"aborted_worker,omitempty"`
	// PausePending reports that a RUNNING node accepted a cooperative pause request and will hand
	// in its work; the node stays RUNNING until the worker reports runner.StatusPaused.
	PausePending bool `json:"pause_pending,omitempty"`
	// RegisteredBranches lets DeleteRun recover registrations that never reached the Run ledger.
	RegisteredBranches []RefEntry `json:"registered_branches,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// AdvanceForReworkReq advances epoch for fallback or MergeReworkSource repair.
type AdvanceForReworkReq struct {
	BaseSHA string `json:"base_sha,omitempty"`
	// BasedSource carries the resolved upstream ref (ResolvedUpstream.Ref); the legacy HCL attribute was removed in 045.
	BasedSource       string                       `json:"based_source,omitempty"`
	Reason            string                       `json:"reason,omitempty"`
	ExpectedEpoch     uint64                       `json:"expected_epoch,omitempty"`
	FallbackArtifacts []artifact.PublishedArtifact `json:"fallback_artifacts,omitempty"`
	ClearCheckpoints  bool                         `json:"clear_checkpoints,omitempty"`
}

// AdvanceForReworkResp reports the new epoch and reset status after rework preparation.
type AdvanceForReworkResp struct {
	Epoch         uint64     `json:"epoch"`
	Status        NodeStatus `json:"status"`
	AbortedWorker bool       `json:"aborted_worker,omitempty"`
}

// ResetForRerunReq resets the node (or cascades downstream invalidation) for fresh rerun.
type ResetForRerunReq struct {
	BaseSHA string `json:"base_sha,omitempty"`
	// BasedSource carries the resolved upstream ref (ResolvedUpstream.Ref); the legacy HCL attribute was removed in 045.
	BasedSource        string `json:"based_source,omitempty"`
	ClearBaseSHA       bool   `json:"clear_base_sha,omitempty"`
	ClearInterjections bool   `json:"clear_interjections,omitempty"`
	Reason             string `json:"reason,omitempty"`
	// RerunSequence fences recovery retries after the RunActor has already committed a reset.
	// Zero preserves the legacy unconditional reset contract for direct callers.
	RerunSequence uint64 `json:"rerun_sequence,omitempty"`
	// ClearConversation archives the persisted board conversation and zeroes the unreplied counter
	// before the rerun divider is appended. Cascaded sibling resets must never set it.
	ClearConversation bool `json:"clear_conversation,omitempty"`
}

// ResetForRerunResp reports the new epoch and reset PENDING status.
type ResetForRerunResp struct {
	Epoch         uint64     `json:"epoch"`
	Status        NodeStatus `json:"status"`
	AbortedWorker bool       `json:"aborted_worker,omitempty"`
}

// ReportNodeOutcomeResp acknowledges worker outcome reporting or flags stale/aborted runs.
type ReportNodeOutcomeResp struct {
	Accepted       bool          `json:"accepted"`
	StaleEpoch     bool          `json:"stale_epoch,omitempty"`
	IgnoredAborted bool          `json:"ignored_aborted,omitempty"`
	CurrentEpoch   uint64        `json:"current_epoch"`
	Status         NodeStatus    `json:"status"`
	DecisionCard   *DecisionCard `json:"decision_card,omitempty"`
}

// SubmitDecisionReq submits an operator answer or version-bound approval for a DecisionCard.
// Answers carries the structured per-question response for multi-question cards; SelectedOption and
// AnswerText remain the legacy single-question (and trap) wire format.
type SubmitDecisionReq struct {
	CardID         string                    `json:"card_id,omitempty"`
	SelectedOption string                    `json:"selected_option,omitempty"`
	AnswerText     string                    `json:"answer_text,omitempty"`
	Answers        map[string]DecisionAnswer `json:"answers,omitempty"`
	RunPaused      bool                      `json:"run_paused,omitempty"`
	// Source is the trusted caller provenance, persisted on the answer record so the transcript
	// records whether a human or an MCP client resolved the card.
	Source session.CallerSource `json:"source,omitempty"`
	// GrantWritablePaths carries the operator-approved temporary writable_paths grants attached to
	// a decision answer (Issue #167). The host validates and applies them; the worker never
	// self-grants.
	GrantWritablePaths []string `json:"grant_writable_paths,omitempty"` //nolint:tmgocheck // optional decision field omitted when empty
}

// SubmitDecisionResp returns the updated DecisionCard and whether execution auto-resumed.
type SubmitDecisionResp struct {
	Accepted    bool          `json:"accepted"`
	Card        *DecisionCard `json:"card,omitempty"`
	Epoch       uint64        `json:"epoch"`
	Status      NodeStatus    `json:"status"`
	AutoResumed bool          `json:"auto_resumed"`
	// GrantedWritablePaths echoes the node's accumulated temporary writable_paths grants after the
	// decision was applied (Issue #167).
	GrantedWritablePaths []string `json:"granted_writable_paths,omitempty"` //nolint:tmgocheck // optional decision field omitted when empty
}

// GrantNodeWritablePathsReq appends temporary writable_paths grants to a running node
// (Issue #167). Paths are workspace-relative and validated by ValidateWritablePathGrant.
type GrantNodeWritablePathsReq struct {
	RunID      string   `json:"run_id,omitempty"`
	NodeAddr   string   `json:"node_addr,omitempty"`
	Paths      []string `json:"paths"`
	Reason     string   `json:"reason,omitempty"`
	GrantedBy  string   `json:"granted_by,omitempty"`
	DecisionID string   `json:"decision_id,omitempty"`
}

// GrantNodeWritablePathsResp reports the node's writable_paths state after a grant.
type GrantNodeWritablePathsResp struct {
	// InitialWritablePaths is the node's static initial allowlist. It is deliberately encoded
	// without omitempty so nil (unrestricted) marshals as null and an explicitly empty restricted
	// allowlist marshals as [] across the wire (Issue #167).
	InitialWritablePaths []string `json:"initial_writable_paths"`
	// GrantedWritablePaths is the accumulated temporary grant list.
	GrantedWritablePaths []string `json:"granted_writable_paths"`
	// EffectiveWritablePaths is ComputeEffectiveWritablePaths(initial, granted); nil stays
	// unrestricted (null) while a restricted node serializes its explicit effective set.
	EffectiveWritablePaths []string `json:"effective_writable_paths"`
	// RefreshNeeded is true when the node is RUNNING and the effective set grew, so the worker
	// session must refresh its writable scope.
	RefreshNeeded bool `json:"refresh_needed,omitempty"`
}

// Stable wire codes for expected GrantNodeWritablePaths rejections carried inside
// GrantNodeWritablePathsRPCResp. Dapr's HTTP actor callback collapses any non-nil actor error into
// ErrActorInvokeFailed (empty HTTP 500), so expected rejections are serialized in-band instead.
const (
	GrantWritablePathsErrCodeInvalidInput    = "invalid_input"
	GrantWritablePathsErrCodeRunNotFound     = "run_not_found"
	GrantWritablePathsErrCodeNodeNotFound    = "node_not_found"
	GrantWritablePathsErrCodeConflict        = "conflict"
	GrantWritablePathsErrCodeScopeUnresolved = "conflict_scope_unresolved"
)

// GrantNodeWritablePathsRPCResp is the transport-safe envelope returned by
// RunActor.GrantNodeWritablePathsRPC. A nil Go error with a non-empty ErrorCode represents an
// expected typed rejection; infrastructure failures remain real actor errors (HTTP 500).
type GrantNodeWritablePathsRPCResp struct {
	Resp         *GrantNodeWritablePathsResp `json:"resp,omitempty"`
	ErrorCode    string                      `json:"error_code,omitempty"`
	ErrorMessage string                      `json:"error_message,omitempty"`
}

// GrantNodeWritablePathsRPCError reconstructs a typed grant rejection decoded from the RPC
// envelope so server error mapping never relies on arbitrary error text.
type GrantNodeWritablePathsRPCError struct {
	Code    string
	Message string
}

func (e *GrantNodeWritablePathsRPCError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func (e *GrantNodeWritablePathsRPCError) Is(target error) bool {
	if e == nil {
		return false
	}
	switch e.Code {
	case GrantWritablePathsErrCodeInvalidInput:
		return target == ErrInvalidInput
	case GrantWritablePathsErrCodeRunNotFound:
		return target == ErrRunNotFound
	case GrantWritablePathsErrCodeNodeNotFound:
		return target == ErrNodeNotFound
	case GrantWritablePathsErrCodeConflict:
		return target == ErrRunConflict
	case GrantWritablePathsErrCodeScopeUnresolved:
		return target == ErrRunConflict || target == ErrWritablePathScopeUnresolved
	}
	return false
}

// GetNodeStateReq queries the full authoritative state of a NodeActor.
type GetNodeStateReq struct{}

// GetNodeStateResp returns a deep-copied snapshot of the NodeActor state for 028/029 APIs.
// SessionConfigSummary is the configured model/harness/sandbox identity of a worker or QC
// session, derived from the persisted dispatch spec. It is additive metadata for the Web UI.
type SessionConfigSummary struct {
	Model           string `json:"model,omitempty"`
	Profile         string `json:"profile,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	ModelProvider   string `json:"model_provider,omitempty"`
	Harness         string `json:"harness,omitempty"`
	Sandbox         string `json:"sandbox,omitempty"`
	MaxQCRounds     int    `json:"max_qc_rounds,omitempty"`
}

type GetNodeStateResp struct {
	RunID           string                `json:"run_id"`
	NodeAddr        string                `json:"node_addr"`
	CurrentEpoch    uint64                `json:"current_epoch"`
	Status          NodeStatus            `json:"status"`
	ManualPaused    bool                  `json:"manual_paused"`
	LeaseID         string                `json:"lease_id,omitempty"`
	LeaseKey        string                `json:"lease_key,omitempty"`
	WorkerProcessID string                `json:"worker_process_id,omitempty"`
	WorkerAppID     string                `json:"worker_app_id,omitempty"`
	LastError       string                `json:"last_error,omitempty"`
	WorkerSession   *SessionConfigSummary `json:"worker_session,omitempty"`
	QCSession       *SessionConfigSummary `json:"qc_session,omitempty"`
	// WorkerConfig is the sanitized effective configuration projection. It is nil until the node
	// has been dispatched (see slice 113).
	WorkerConfig               *WorkerConfigSummary          `json:"worker_config,omitempty"`
	Checkpoints                []checkpoint.CheckpointRecord `json:"checkpoints,omitempty"`           //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	PendingInterjections       []session.HumanInterjection   `json:"pending_interjections,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	InterjectionLog            []InterjectionRecord          `json:"interjection_log,omitempty"`      //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	DecisionCards              []DecisionCard                `json:"decision_cards,omitempty"`        //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Outcome                    *runner.NodeOutcome           `json:"outcome,omitempty"`
	Dispatch                   *DispatchSpec                 `json:"dispatch,omitempty"`
	AfterSteps                 []NodeAfterStepRecord         `json:"after_steps,omitempty"`  //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Conversation               []session.ConversationEntry   `json:"conversation,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	PendingUnrepliedHumanCount int                           `json:"pending_unreplied_human_count"`
	// ReusedFrom is set when this node was cloned from a diverged parent Run instead of executed.
	ReusedFrom *ReusedNodeOrigin `json:"reused_from,omitempty"`
	// RegisteredBranches lets DeleteRun recover registrations from a finished-but-unsynced node.
	RegisteredBranches []RefEntry `json:"registered_branches,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// ReusedNodeOrigin records the parent Run and epoch a cloned node's outcome was copied from.
type ReusedNodeOrigin struct {
	SourceRunID string `json:"source_run_id"`
	SourceEpoch uint64 `json:"source_epoch"`
}

// SeedReusedNodeReq clones the succeeded outcome of a parent Run's node into this pristine
// NodeActor so a diverged Run can start downstream without re-executing reused upstream nodes.
type SeedReusedNodeReq struct {
	RunID       string                       `json:"run_id"`
	NodeAddr    string                       `json:"node_addr"`
	BasedSource string                       `json:"based_source,omitempty"`
	BaseSHA     string                       `json:"base_sha,omitempty"`
	CommitSHA   string                       `json:"commit_sha,omitempty"`
	Result      *string                      `json:"result,omitempty"`
	Artifacts   []artifact.PublishedArtifact `json:"artifacts,omitempty"`
	ReusedFrom  ReusedNodeOrigin             `json:"reused_from"`
}

// SeedReusedNodeResp reports whether the seed was applied, was already applied, or was refused
// because the node already holds real execution state.
type SeedReusedNodeResp struct {
	Seeded        bool       `json:"seeded"`
	AlreadySeeded bool       `json:"already_seeded,omitempty"`
	Epoch         uint64     `json:"epoch"`
	Status        NodeStatus `json:"status"`
}

// AfterStepRecord is the read-model mirror of one `after` chain step owned by the RunActor.
// The RunActor state stays authoritative; this copy only lets GetState render the chain.
// Output is the serialised RunActor WireValue because the node package must not import run.
type NodeAfterStepRecord struct {
	Index         int             `json:"index"`
	Address       string          `json:"address"`
	Kind          string          `json:"kind"`
	Status        NodeStatus      `json:"status"`
	Output        json.RawMessage `json:"output,omitempty"`
	UpdatedURL    string          `json:"updated_url,omitempty"`
	UpdatedBranch string          `json:"updated_branch,omitempty"`
	UpdatedSHA    string          `json:"updated_sha,omitempty"`
	ErrorMessage  string          `json:"error_message,omitempty"`
	TrapType      string          `json:"trap_type,omitempty"`
	TrapCardID    string          `json:"trap_card_id,omitempty"`
	DeadlineAt    *time.Time      `json:"deadline_at,omitempty"`
	ReworkName    string          `json:"rework_name,omitempty"`
	Outcome       string          `json:"outcome,omitempty"`
}

// RecordAfterStepsReq replaces the mirrored `after` chain of this NodeActor (idempotent).
type RecordAfterStepsReq struct {
	AfterSteps []NodeAfterStepRecord `json:"after_steps"`
}

// RecordAfterStepsResp reports how many steps the read model now holds.
type RecordAfterStepsResp struct {
	Recorded int        `json:"recorded"`
	Status   NodeStatus `json:"status"`
}

// EpochFencedResp carries lossless epoch/domain error metadata across dapr/go-sdk InvokeActor.
type EpochFencedResp struct {
	OK           bool   `json:"ok"`
	StaleEpoch   bool   `json:"stale_epoch,omitempty"`
	CurrentEpoch uint64 `json:"current_epoch,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

// MintScopedBlobURLReq asks a NodeActor to mint a short-lived scoped object URL for one
// blob key. The actor enforces the epoch fence and a strict key allow-list; the minted URL
// never carries long-lived credentials.
type MintScopedBlobURLReq struct {
	Epoch      uint64 `json:"epoch"`
	Method     string `json:"method"`
	Key        string `json:"key"`
	SHA256     string `json:"sha256,omitempty"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
	TTLSeconds int64  `json:"ttl_seconds,omitempty"`
}

// MintScopedBlobURLResp carries the minted URL capability or a deterministic denial.
type MintScopedBlobURLResp struct {
	OK           bool              `json:"ok"`
	StaleEpoch   bool              `json:"stale_epoch,omitempty"`
	ErrorCode    string            `json:"error_code,omitempty"`
	ErrorMessage string            `json:"error_message,omitempty"`
	URL          string            `json:"url,omitempty"`
	Method       string            `json:"method,omitempty"`
	ExpiresAt    time.Time         `json:"expires_at,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// RegisterCheckpointBranchReq registers an epoch-scoped checkpoint branch before first remote push.
type RegisterCheckpointBranchReq struct {
	Epoch   uint64 `json:"epoch"`
	RepoURL string `json:"repo_url"`
	Branch  string `json:"branch"`
	BaseSHA string `json:"base_sha"`
}

// BindMigrationStartReq asks NodeActor to atomically bind the epoch's deterministic migration
// start SHA and register the epoch checkpoint branch with BaseSHA=the same start.
type BindMigrationStartReq struct {
	Epoch   uint64 `json:"epoch"`
	RepoURL string `json:"repo_url"`
	Branch  string `json:"branch"`
	BaseSHA string `json:"base_sha"`
}

// BindMigrationStartResp reports the first-writer-wins migration start for the epoch.
type BindMigrationStartResp struct {
	OK           bool   `json:"ok"`
	StaleEpoch   bool   `json:"stale_epoch,omitempty"`
	CurrentEpoch uint64 `json:"current_epoch,omitempty"`
	BaseSHA      string `json:"base_sha,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

// GetMigrationStartReq queries the migration start bound to one epoch.
type GetMigrationStartReq struct {
	Epoch uint64 `json:"epoch"`
}

// GetMigrationStartResp reports whether the epoch has a bound migration start.
type GetMigrationStartResp struct {
	OK           bool   `json:"ok"`
	StaleEpoch   bool   `json:"stale_epoch,omitempty"`
	CurrentEpoch uint64 `json:"current_epoch,omitempty"`
	Bound        bool   `json:"bound,omitempty"`
	BaseSHA      string `json:"base_sha,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

// RegisterWorkBranchReq registers a final work branch before push.
type RegisterWorkBranchReq struct {
	Epoch   uint64 `json:"epoch"`
	RepoURL string `json:"repo_url"`
	Branch  string `json:"branch"`
	BaseSHA string `json:"base_sha"`
}

// BeginCheckpointReq initiates Phase 1 pending checkpoint diary persistence.
type BeginCheckpointReq struct {
	Epoch      uint64             `json:"epoch"`
	Branch     string             `json:"branch"`
	InitialSHA string             `json:"initial_sha"`
	Diary      session.DiaryInput `json:"diary"`
}

// BeginCheckpointResp returns the allocated checkpoint sequence number or lossless error metadata.
type BeginCheckpointResp struct {
	Seq          uint64 `json:"seq,omitempty"`
	StaleEpoch   bool   `json:"stale_epoch,omitempty"`
	CurrentEpoch uint64 `json:"current_epoch,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

// AppendFinalSHAReq records a committed final SHA on a pending checkpoint.
type AppendFinalSHAReq struct {
	Epoch    uint64 `json:"epoch"`
	Seq      uint64 `json:"seq"`
	FinalSHA string `json:"final_sha"`
}

// CompleteCheckpointReq finalizes Phase 3 three-way-aligned checkpoint completion.
type CompleteCheckpointReq struct {
	Epoch             uint64           `json:"epoch"`
	Seq               uint64           `json:"seq"`
	FinalSHA          string           `json:"final_sha"`
	ArtifactsSnapshot *blob.ObjectMeta `json:"artifacts_snapshot,omitempty"`
	QCReprosSnapshot  *blob.ObjectMeta `json:"qc_repros_snapshot,omitempty"`
}

// ListCheckpointsReq requests all checkpoint records ordered newest-to-oldest.
type ListCheckpointsReq struct{}

// ListCheckpointsResp returns checkpoint records ordered descending by Seq.
type ListCheckpointsResp struct {
	Records []checkpoint.CheckpointRecord `json:"records,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// ListConversationReq reads the node board conversation after a timeline cursor.
type ListConversationReq struct {
	RunID    string `json:"run_id,omitempty"`
	NodeAddr string `json:"node_addr,omitempty"`
	// AfterSeq is an exclusive TimelineSeq cursor; 0 returns the whole conversation.
	AfterSeq uint64 `json:"after_seq,omitempty"`
}

// ListConversationResp returns ascending conversation entries and the unreplied-human counter.
type ListConversationResp struct {
	OK                         bool                        `json:"ok"`
	Entries                    []session.ConversationEntry `json:"entries,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	PendingUnrepliedHumanCount int                         `json:"pending_unreplied_human_count"`
	CurrentEpoch               uint64                      `json:"current_epoch"`
	ErrorCode                  string                      `json:"error_code,omitempty"`
	ErrorMessage               string                      `json:"error_message,omitempty"`
}

// PostBoardMessageReq appends a human board message under epoch fencing.
type PostBoardMessageReq struct {
	RunID    string `json:"run_id,omitempty"`
	NodeAddr string `json:"node_addr,omitempty"`
	Epoch    uint64 `json:"epoch"`
	Text     string `json:"text"`
}

// PostBoardMessageResp reports the persisted agent reply entry for the node board.
type PostBoardMessageResp struct {
	OK           bool   `json:"ok"`
	StaleEpoch   bool   `json:"stale_epoch,omitempty"`
	CurrentEpoch uint64 `json:"current_epoch,omitempty"`
	Seq          uint64 `json:"seq,omitempty"`
	Reply        string `json:"reply,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

// BootstrapSessionContextReq binds checkpoints, conversation and pending interjections atomically.
type BootstrapSessionContextReq struct {
	RunID    string `json:"run_id,omitempty"`
	NodeAddr string `json:"node_addr,omitempty"`
	Epoch    uint64 `json:"epoch"`
	// Role selects whose pending interjections and conversation this bootstrap returns. It defaults
	// to worker, because only the Worker session bootstraps an epoch.
	Role string `json:"role,omitempty"`
}

// BootstrapSessionContextResp carries the single-shot session bootstrap payload. The pending
// interjection queue is drained by the same call so a message can never be delivered twice.
type BootstrapSessionContextResp struct {
	OK                    bool                          `json:"ok"`
	StaleEpoch            bool                          `json:"stale_epoch,omitempty"`
	CurrentEpoch          uint64                        `json:"current_epoch,omitempty"`
	Checkpoints           []checkpoint.CheckpointRecord `json:"checkpoints,omitempty"`  //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Conversation          []session.ConversationEntry   `json:"conversation,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	UnrepliedHumanCount   int                           `json:"unreplied_human_count"`
	RestoredCheckpointSeq uint64                        `json:"restored_checkpoint_seq,omitempty"`
	NextTimelineSeq       uint64                        `json:"next_timeline_seq,omitempty"`
	PendingInterjections  []session.HumanInterjection   `json:"pending_interjections,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// EnqueueInterjectionReq queues a live human interjection into the node's FIFO queue.
type EnqueueInterjectionReq struct {
	ID                  string `json:"id,omitempty"`
	Message             string `json:"message"`
	WaitForConfirmation bool   `json:"wait_for_confirmation,omitempty"`
	// Target selects the consuming session role: worker (default), qc, or both.
	Target string `json:"target,omitempty"`
	// RunPaused marks the Run as manually paused, so the interjection is recorded for audit only and
	// must never wake or dispatch the node.
	RunPaused bool `json:"run_paused,omitempty"`
	// Source is the trusted caller provenance. An MCP-authored message is fenced in the worker
	// prompt exactly like every other MCP record.
	Source session.CallerSource `json:"source,omitempty"`
}

// EnqueueInterjectionResp returns the assigned interjection ID and queue status.
type EnqueueInterjectionResp struct {
	ID                  string             `json:"id"`
	Target              string             `json:"target,omitempty"`
	WaitForConfirmation bool               `json:"wait_for_confirmation"`
	Status              InterjectionStatus `json:"status"`
	QueuedCount         int                `json:"queued_count"`
	// Epoch is the authoritative epoch after the call, so a RunActor wake can adopt the fresh epoch
	// the node opened instead of guessing it.
	Epoch uint64 `json:"epoch,omitempty"`
	// AutoResumed reports whether *this* request woke the node: its epoch was advanced and a
	// dispatch was attempted. A message queued on an already queueable node leaves it false.
	AutoResumed bool `json:"auto_resumed"`
}

// DrainInterjectionsReq atomically drains pending interjections. Role selects the consuming session
// role (worker, the default, or qc); Epoch optionally fences the drain.
type DrainInterjectionsReq struct {
	Epoch uint64 `json:"epoch,omitempty"`
	Role  string `json:"role,omitempty"`
}

// DrainInterjectionsResp returns drained interjections or lossless StaleEpoch fencing.
type DrainInterjectionsResp struct {
	Items        []session.HumanInterjection `json:"items,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	StaleEpoch   bool                        `json:"stale_epoch,omitempty"`
	CurrentEpoch uint64                      `json:"current_epoch,omitempty"`
}

// HasPendingInterjectionsReq checks whether undrained interjections remain for a session role.
type HasPendingInterjectionsReq struct {
	Role string `json:"role,omitempty"`
}

// HasPendingInterjectionsResp reports queue non-emptiness.
type HasPendingInterjectionsResp struct {
	HasPending bool `json:"has_pending"`
}

// SaveQCLedgerSnapshotReq persists the cross-round QC ledger snapshot under epoch fencing.
type SaveQCLedgerSnapshotReq struct {
	Epoch    uint64 `json:"epoch"`
	Snapshot []byte `json:"snapshot,omitempty"`
}

// LoadQCLedgerSnapshotReq reads the saved QC ledger snapshot.
type LoadQCLedgerSnapshotReq struct{}

// LoadQCLedgerSnapshotResp returns the saved QC ledger snapshot bytes.
type LoadQCLedgerSnapshotResp struct {
	Snapshot []byte `json:"snapshot,omitempty"`
}
