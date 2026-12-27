// Package mcpserver exposes the sofa control plane over the Model Context Protocol Streamable
// HTTP transport.
//
// The package owns the MCP surface only: it never talks to Dapr or the actor runtime directly.
// Every read is delegated to the Service port, which internal/server implements on top of the very
// same projections the REST API uses, so the MCP view can never drift away from the dashboard.
//
// Import direction is deliberate: internal/server imports this package to mount /mcp, therefore
// this package must never import internal/server.
package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/session"
)

const (
	// ServerName is the MCP server identity announced during initialize.
	ServerName = "sofa"
	// DevPrincipal is the principal recorded for tokenless dev-loopback sessions.
	DevPrincipal = "dev-loopback"
	// TokenPrincipalPrefix namespaces token-derived principals to their first 16 hex digits.
	TokenPrincipalPrefix = "token:"
	// sensitiveMaskLiteral is the exact placeholder emitted for every masked value. It matches the
	// REST projection so a client sees the same literal on both surfaces.
	sensitiveMaskLiteral = "<sensitive>"
)

// Service is the control-plane port the MCP surface needs. Every method is a projection of state the
// REST API already serves, so callers keep a single source of truth.
//
// The port is consumer-owned on purpose: internal/server imports this package to mount /mcp, so this
// package must never import internal/server. The write methods therefore live here and are
// implemented by *server.Server on top of the very same orchestration the REST handlers use.
//
// The MCP prefix keeps the port methods distinguishable from the REST handlers they delegate to.
type Service interface {
	MCPListRuns(ctx context.Context, q RunListQuery) ([]run.RunSummary, error)
	MCPRunDetail(ctx context.Context, q RunDetailQuery) (*RunProjection, error)
	MCPNodeDetail(ctx context.Context, q NodeDetailQuery) (*NodeProjection, error)
	MCPNodeLogs(ctx context.Context, q NodeLogsQuery) (*NodeLogsPage, error)
	MCPDecisions(ctx context.Context, q DecisionsQuery) ([]DecisionView, error)
	MCPDecisionBrief(ctx context.Context, q DecisionBriefQuery) (*DecisionView, error)
	MCPListVars(ctx context.Context, q ScopeVarsQuery) ([]config.VarEntryView, error)
	MCPFindArtifact(ctx context.Context, q ArtifactQuery) (*ArtifactProjection, error)
	MCPSensitiveValues(ctx context.Context, runID string) ([]string, error)
	MCPWorkerCapacity(ctx context.Context) (json.RawMessage, error)

	MCPMintPlanUpload(ctx context.Context, q MintUploadQuery) (*MintUploadResult, error)
	MCPForkRun(ctx context.Context, q ForkRunQuery) (*ForkRunResult, error)
	MCPPauseRun(ctx context.Context, q RunLifecycleQuery) (*RunLifecycleResult, error)
	MCPResumeRun(ctx context.Context, q RunLifecycleQuery) (*RunLifecycleResult, error)
	MCPSystemPauseStatus(ctx context.Context) (*run.SystemPauseResp, error)
	MCPSystemPause(ctx context.Context, q SystemPauseQuery) (*run.SystemPauseResp, error)
	MCPSystemEmergencyStop(ctx context.Context, q SystemEmergencyStopQuery) (*run.SystemPauseResp, error)
	MCPSystemResume(ctx context.Context) (*run.SystemPauseResp, error)
	MCPDeleteRun(ctx context.Context, q RunLifecycleQuery) (*RunLifecycleResult, error)
	MCPRerunNode(ctx context.Context, q RerunNodeQuery) (*RerunNodeResult, error)
	MCPResumeFailedNode(ctx context.Context, q ResumeFailedNodeQuery) (*ResumeFailedNodeResult, error)
	MCPForceSucceedNode(ctx context.Context, q ForceSucceedNodeQuery) (*ForceSucceedNodeResult, error)
	MCPDivergeNode(ctx context.Context, q DivergeNodeQuery) (*DivergeNodeResult, error)
	MCPPostBoardMessage(ctx context.Context, q BoardMessageQuery) (*BoardMessageResult, error)
	MCPRespondDecision(ctx context.Context, q RespondDecisionQuery) (*DecisionResolutionView, error)
	MCPGrantNodeWritablePaths(ctx context.Context, q GrantNodeWritablePathsQuery) (*GrantNodeWritablePathsResult, error)
	MCPUpsertVars(ctx context.Context, q UpsertVarsQuery) (*VarsWriteResult, error)
	MCPDeleteVar(ctx context.Context, q DeleteVarQuery) (*VarsWriteResult, error)
	MCPUpdateWorkerTaints(ctx context.Context, q UpdateWorkerTaintsQuery) (*WorkerTaintsResult, error)

	MCPSidecarAsk(ctx context.Context, q SidecarAskQuery) (*SidecarAskResult, error)
	MCPSidecarGet(ctx context.Context, q SidecarGetQuery) (*SidecarStatusView, error)
	MCPSidecarReset(ctx context.Context, q SidecarResetQuery) (*SidecarResetResult, error)
}

// CallerIdentity is the trusted caller provenance derived from the MCP handshake. The server port
// turns it into a session.CallerSource, so an MCP-authored board message or decision answer is
// fenced in the worker prompt exactly like every other MCP record.
type CallerIdentity struct {
	Kind       session.CallerKind `json:"kind,omitempty"`
	ClientName string             `json:"client_name,omitempty"`
}

// MintUploadQuery requests a single-use `.sofaplan` upload ticket.
type MintUploadQuery struct {
	Namespace string         `json:"namespace,omitempty"`
	Caller    CallerIdentity `json:"caller,omitempty"`
}

// MintUploadResult is the ticket envelope returned to the client.
type MintUploadResult struct {
	UploadURL string    `json:"upload_url"`
	RunID     string    `json:"run_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ForkRunQuery selects the parent Run and the variable overrides of a fork. The namespace is always
// inherited from the parent, so there is deliberately no namespace field here.
type ForkRunQuery struct {
	RunID  string                     `json:"run_id"`
	Vars   map[string]json.RawMessage `json:"vars,omitempty"`
	Caller CallerIdentity             `json:"caller,omitempty"`
}

// ForkRunResult reports the derived Run.
type ForkRunResult struct {
	RunID      string        `json:"run_id"`
	Namespace  string        `json:"namespace,omitempty"`
	Status     run.RunStatus `json:"status,omitempty"`
	PlanSHA256 string        `json:"plan_sha256,omitempty"`
}

// SystemPauseQuery requests a global system pause. GraceSeconds and Immediate are mutually exclusive.
type SystemPauseQuery struct {
	Reason       string         `json:"reason,omitempty"`
	GraceSeconds *int           `json:"grace_seconds,omitempty"`
	Immediate    bool           `json:"immediate,omitempty"`
	Caller       CallerIdentity `json:"caller,omitempty"`
}

// SystemEmergencyStopQuery requests a global emergency stop. E-Stop immediately commits the durable
// lock and hard-kills every worker workload without cooperative pause or checkpoints.
type SystemEmergencyStopQuery struct {
	Reason string         `json:"reason,omitempty"`
	Caller CallerIdentity `json:"caller,omitempty"`
}

// RunLifecycleQuery addresses one pause/resume/delete operation. GraceSeconds and Immediate are only
// meaningful for pause; NoWait is only meaningful for delete.
type RunLifecycleQuery struct {
	RunID        string         `json:"run_id"`
	GraceSeconds *int           `json:"grace_seconds,omitempty"`
	Immediate    bool           `json:"immediate,omitempty"`
	NoWait       bool           `json:"no_wait,omitempty"`
	Caller       CallerIdentity `json:"caller,omitempty"`
}

// RunLifecycleResult reports the resulting run status.
type RunLifecycleResult struct {
	RunID  string        `json:"run_id"`
	Status run.RunStatus `json:"status,omitempty"`
	Queued bool          `json:"queued,omitempty"`
}

// RerunNodeQuery selects one node to re-execute.
type RerunNodeQuery struct {
	RunID    string         `json:"run_id"`
	NodeAddr string         `json:"node_addr"`
	Caller   CallerIdentity `json:"caller,omitempty"`
}

// RerunNodeResult reports the re-queued node.
type RerunNodeResult struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
	Status   string `json:"status,omitempty"`
}

// ResumeFailedNodeQuery resumes a FAILED worker node from its latest checkpoint with a reset QC budget.
type ResumeFailedNodeQuery struct {
	RunID         string         `json:"run_id"`
	NodeAddr      string         `json:"node_addr"`
	ResetQCRounds *bool          `json:"reset_qc_rounds,omitempty"`
	ExtraQCRounds int            `json:"extra_qc_rounds,omitempty"`
	Message       string         `json:"message,omitempty"`
	Caller        CallerIdentity `json:"caller,omitempty"`
}

// ResumeFailedNodeResult reports the accepted checkpoint resume.
type ResumeFailedNodeResult struct {
	Resumed       bool   `json:"resumed"`
	RunID         string `json:"run_id"`
	NodeAddr      string `json:"node_addr"`
	Status        string `json:"status,omitempty"`
	Generation    uint64 `json:"generation,omitempty"`
	QCRoundBudget int    `json:"qc_round_budget,omitempty"`
	CheckpointRef string `json:"checkpoint_ref,omitempty"`
	GuidanceID    string `json:"guidance_id,omitempty"`
}

// ForceSucceedNodeQuery force-accepts a FAILED worker node's latest valid checkpoint as SUCCEEDED.
type ForceSucceedNodeQuery struct {
	RunID                     string         `json:"run_id"`
	NodeAddr                  string         `json:"node_addr"`
	Reason                    string         `json:"reason"`
	AllowUnverifiedGatekeeper bool           `json:"allow_unverified_gatekeeper,omitempty"`
	ExpectedCheckpointSHA     string         `json:"expected_checkpoint_sha,omitempty"`
	Caller                    CallerIdentity `json:"caller,omitempty"`
}

// ForceSucceedNodeResult reports the promoted checkpoint and awakened downstream nodes.
type ForceSucceedNodeResult struct {
	Succeeded          bool     `json:"succeeded"`
	Pending            bool     `json:"pending,omitempty"`
	ForceAccepted      bool     `json:"force_accepted"`
	AlreadySucceeded   bool     `json:"already_succeeded,omitempty"`
	RunID              string   `json:"run_id"`
	NodeAddr           string   `json:"node_addr"`
	Status             string   `json:"status,omitempty"`
	WorkBranch         string   `json:"work_branch,omitempty"`
	CommitSHA          string   `json:"commit_sha,omitempty"`
	AwakenedDownstream []string `json:"awakened_downstream,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	RunStatus          string   `json:"run_status,omitempty"`
	CheckpointSeq      uint64   `json:"checkpoint_seq,omitempty"`
	CheckpointSHA      string   `json:"checkpoint_sha,omitempty"`
	GatekeeperVerified bool     `json:"gatekeeper_verified"`
}

// DivergeNodeQuery selects one node to branch into a self-contained clone.
type DivergeNodeQuery struct {
	RunID        string         `json:"run_id"`
	NodeAddr     string         `json:"node_addr"`
	OverrideMode string         `json:"override_mode,omitempty"`
	HCLOverride  string         `json:"hcl_override,omitempty"`
	BaseMode     string         `json:"base_mode,omitempty"`
	Caller       CallerIdentity `json:"caller,omitempty"`
}

// DivergeNodeResult reports the derived Run.
type DivergeNodeResult struct {
	RunID            string        `json:"run_id"`
	ParentRunID      string        `json:"parent_run_id,omitempty"`
	DivergedFromNode string        `json:"diverged_from_node,omitempty"`
	BaseMode         string        `json:"base_mode,omitempty"`
	Namespace        string        `json:"namespace,omitempty"`
	Status           run.RunStatus `json:"status,omitempty"`
}

// BoardMessageQuery posts one human-visible message onto a node's board conversation.
type BoardMessageQuery struct {
	RunID               string         `json:"run_id"`
	NodeAddr            string         `json:"node_addr"`
	Message             string         `json:"message"`
	Target              string         `json:"target,omitempty"`
	WaitForConfirmation bool           `json:"wait_for_confirmation,omitempty"`
	Caller              CallerIdentity `json:"caller,omitempty"`
}

// BoardMessageResult reports the queued interjection.
type BoardMessageResult struct {
	ID          string `json:"id"`
	Target      string `json:"target,omitempty"`
	Status      string `json:"status,omitempty"`
	Epoch       uint64 `json:"epoch,omitempty"`
	AutoResumed bool   `json:"auto_resumed,omitempty"`
}

// RespondDecisionQuery answers exactly one decision card. NodeAddr may be empty: the server resolves
// the owning node (including a RunActor-owned merge trap) from the card id.
type RespondDecisionQuery struct {
	RunID              string                        `json:"run_id"`
	CardID             string                        `json:"card_id"`
	NodeAddr           string                        `json:"node_addr,omitempty"`
	SelectedOption     string                        `json:"selected_option,omitempty"`
	AnswerText         string                        `json:"answer_text,omitempty"`
	Answers            map[string]run.DecisionAnswer `json:"answers,omitempty"`
	GrantWritablePaths []string                      `json:"grant_writable_paths,omitempty"`
	Caller             CallerIdentity                `json:"caller,omitempty"`
}

// GrantNodeWritablePathsQuery persists a dynamic temporary writable_paths grant onto one node.
// Operator-only: the MCP tool refuses callers without an authenticated operator principal.
type GrantNodeWritablePathsQuery struct {
	RunID    string         `json:"run_id"`
	NodeAddr string         `json:"node_addr"`
	Paths    []string       `json:"paths"`
	Reason   string         `json:"reason,omitempty"`
	Caller   CallerIdentity `json:"caller,omitempty"`
}

// GrantNodeWritablePathsResult reports the node's initial, cumulative granted, and effective
// writable_paths scopes after the grant.
type GrantNodeWritablePathsResult struct {
	InitialWritablePaths   []string `json:"initial_writable_paths"`
	GrantedWritablePaths   []string `json:"granted_writable_paths"`
	EffectiveWritablePaths []string `json:"effective_writable_paths"`
}

// DecisionResolutionView reports which Actor resolved the card.
type DecisionResolutionView struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr,omitempty"`
	Target   string `json:"target"`
	Payload  any    `json:"payload,omitempty"`
}

// VarWriteEntry is one variable to upsert.
type VarWriteEntry struct {
	Name      string          `json:"name"`
	Value     json.RawMessage `json:"value"`
	Sensitive bool            `json:"sensitive,omitempty"`
}

// UpsertVarsQuery writes variables at the global or namespace tier only.
type UpsertVarsQuery struct {
	Scope     string          `json:"scope"`
	Namespace string          `json:"namespace,omitempty"`
	Entries   []VarWriteEntry `json:"entries"`
	Caller    CallerIdentity  `json:"caller,omitempty"`
}

// DeleteVarQuery removes one variable at the global or namespace tier only.
type DeleteVarQuery struct {
	Scope     string         `json:"scope"`
	Namespace string         `json:"namespace,omitempty"`
	Name      string         `json:"name"`
	Caller    CallerIdentity `json:"caller,omitempty"`
}

// VarsWriteResult reports the scope that was written and the affected names.
type VarsWriteResult struct {
	Scope     string   `json:"scope"`
	Namespace string   `json:"namespace,omitempty"`
	Names     []string `json:"names"`
}

// UpdateWorkerTaintsQuery mutates one worker's taint set. Mode is one of set, add or remove; set
// replaces (an empty list clears), add unions, remove subtracts.
type UpdateWorkerTaintsQuery struct {
	ProcessID string         `json:"process_id"`
	Mode      string         `json:"mode"`
	Taints    []string       `json:"taints"`
	Caller    CallerIdentity `json:"caller,omitempty"`
}

// WorkerTaintsResult is the projection after one taint mutation. Taint slices are always non-nil.
type WorkerTaintsResult struct {
	ProcessID      string   `json:"process_id"`
	Status         string   `json:"status"`
	Taints         []string `json:"taints"`
	PreviousTaints []string `json:"previous_taints"`
	ActiveSlots    int      `json:"active_slots"`
	MaxConcurrency int      `json:"max_concurrency"`
	Drained        bool     `json:"drained"`
}

// RunListQuery filters the run list projection.
type RunListQuery struct {
	Namespace string
	Status    string
}

// RunDetailQuery selects one run projection. RevealSensitive is always false for MCP callers.
type RunDetailQuery struct {
	RunID           string
	RevealSensitive bool
}

// NodeDetailQuery selects one node projection, optionally including the editable HCL export.
type NodeDetailQuery struct {
	RunID      string
	NodeAddr   string
	IncludeHCL bool
}

// NodeLogsQuery selects a bounded newest-lines window of one node's cross-epoch log archive.
type NodeLogsQuery struct {
	RunID     string
	NodeAddr  string
	Epoch     uint64
	EventKind string
	TailLines int
}

// DecisionsQuery filters the decision-board projection.
type DecisionsQuery struct {
	RunID          string
	Namespace      string
	Status         string
	Category       string
	Tag            string
	Priority       string
	ExcludeWidgets bool
}

// DecisionBriefQuery selects exactly one card.
type DecisionBriefQuery struct {
	RunID    string
	CardID   string
	NodeAddr string
}

// ScopeVarsQuery selects one variable scope.
type ScopeVarsQuery struct {
	Scope     string
	Namespace string
	RunID     string
}

// ArtifactQuery selects one published artifact of a run.
type ArtifactQuery struct {
	RunID      string
	ArtifactID string
}

// OutputView is the always-masked projection of one run output value.
type OutputView struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Sensitive   bool   `json:"sensitive"`
	Unknown     bool   `json:"unknown,omitempty"`
	Value       any    `json:"value"`
}

// RunProjection mirrors the REST run detail with a list-shaped, always-masked output projection.
type RunProjection struct {
	RunID           string               `json:"run_id"`
	Namespace       string               `json:"namespace"`
	Status          run.RunStatus        `json:"status"`
	ManualPaused    bool                 `json:"manual_paused"`
	PlanSHA256      string               `json:"plan_sha256,omitempty"`
	ErrorMessage    string               `json:"error_message,omitempty"`
	MCPLineageDepth uint32               `json:"mcp_lineage_depth,omitempty"`
	Outputs         []OutputView         `json:"outputs"`
	Nodes           []run.NodeRunSummary `json:"nodes"`
	ManagedBranches []gitx.BranchEntry   `json:"managed_branches,omitempty"`
	CreatedAt       time.Time            `json:"created_at"`
	UpdatedAt       time.Time            `json:"updated_at"`
}

// NodeProjection merges the run-plan node summary with the NodeActor state projection. It carries
// no widget HTML and no host-only session/interjection detail: the MCP surface is text-only.
type NodeProjection struct {
	RunID                      string                        `json:"run_id"`
	NodeAddr                   string                        `json:"node_addr"`
	Kind                       string                        `json:"kind,omitempty"`
	Status                     run.NodeStatus                `json:"status"`
	CurrentEpoch               uint64                        `json:"current_epoch"`
	ManualPaused               bool                          `json:"manual_paused,omitempty"`
	LastError                  string                        `json:"last_error,omitempty"`
	WorkerProcessID            string                        `json:"worker_process_id,omitempty"`
	WorkerAppID                string                        `json:"worker_app_id,omitempty"`
	WorkerConfig               *run.WorkerConfigSummary      `json:"worker_config,omitempty"`
	ActivePhase                string                        `json:"active_phase,omitempty"`
	Checkpoints                []checkpoint.CheckpointRecord `json:"checkpoints,omitempty"`
	Conversation               []session.ConversationEntry   `json:"conversation,omitempty"`
	PendingUnrepliedHumanCount int                           `json:"pending_unreplied_human_count"`
	DecisionCards              []run.DecisionCard            `json:"decision_cards,omitempty"`
	Artifacts                  []artifact.PublishedArtifact  `json:"artifacts,omitempty"`
	Summary                    *run.NodeRunSummary           `json:"summary,omitempty"`
	HCL                        *run.NodeHCLResponse          `json:"hcl,omitempty"`
	HCLError                   string                        `json:"hcl_error,omitempty"`
}

// DecisionView is one decision-board card enriched with topology-derived triage fields.
type DecisionView struct {
	Card          run.DecisionCard
	Namespace     string
	Priority      string
	BlockingCount int
	BlockingNodes []string
	RunID         string
}

// NodeLogsPage is one bounded newest-lines window of a node's log archive.
type NodeLogsPage struct {
	NodeAddr  string
	Epoch     uint64
	Lines     []string
	Truncated bool
}

// ArtifactProjection locates one published artifact and the node that published it.
type ArtifactProjection struct {
	RunID    string
	NodeAddr string
	Artifact artifact.PublishedArtifact
}

// --------------------------------------------------------------------------- sidecar ports

// SidecarAskQuery asks the control plane to open one read-only sidecar turn on a worker node.
//
// Question stays verbatim: it is what the operator typed and what the dashboard, the REST GET and
// sofa_sidecar_get must display. LLMQuestion is the fenced prompt the worker hands to RunTurn, so a
// fence can never leak into the persisted record.
type SidecarAskQuery struct {
	RunID       string         `json:"run_id"`
	NodeAddr    string         `json:"node_addr"`
	Question    string         `json:"question"`
	LLMQuestion string         `json:"llm_question,omitempty"`
	SessionRole string         `json:"session_role,omitempty"`
	Reset       bool           `json:"reset,omitempty"`
	Caller      CallerIdentity `json:"caller,omitempty"`
}

// SidecarAskResult acknowledges one accepted sidecar turn.
type SidecarAskResult struct {
	TurnID           string `json:"turn_id"`
	SidecarSessionID string `json:"sidecar_session_id,omitempty"`
	SourceRole       string `json:"source_role,omitempty"`
	SourceSessionID  string `json:"source_session_id,omitempty"`
}

// SidecarGetQuery reads the live sidecar projection of one node execution.
type SidecarGetQuery struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
}

// SidecarRoleView is one forkable live harness session of the node.
type SidecarRoleView struct {
	SessionID           string `json:"session_id"`
	Role                string `json:"role"`
	SupportsSessionFork bool   `json:"supports_session_fork"`
	Active              bool   `json:"active"`
}

// SidecarTurnView is the in-memory record of one sidecar turn. Question is always the raw
// operator text, never the fenced prompt.
type SidecarTurnView struct {
	TurnID           string `json:"turn_id"`
	SidecarSessionID string `json:"sidecar_session_id,omitempty"`
	SourceRole       string `json:"source_role,omitempty"`
	SourceSessionID  string `json:"source_session_id,omitempty"`
	Question         string `json:"question,omitempty"`
	Answer           string `json:"answer,omitempty"`
	Status           string `json:"status"`
	Error            string `json:"error,omitempty"`
}

// SidecarStatusView is the read-only projection of one node's sidecar state. Roles and Turns are
// always non-nil so a client can iterate them without a nil check.
type SidecarStatusView struct {
	RunID      string            `json:"run_id,omitempty"`
	NodeAddr   string            `json:"node_addr,omitempty"`
	Running    bool              `json:"running"`
	Supported  bool              `json:"supported"`
	SessionID  string            `json:"session_id,omitempty"`
	ActiveRole string            `json:"active_role,omitempty"`
	Roles      []SidecarRoleView `json:"roles"`
	Turns      []SidecarTurnView `json:"turns"`
}

// SidecarResetQuery tears the live sidecar session of one node execution down.
type SidecarResetQuery struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
}

// SidecarResetResult reports whether a live sidecar session was torn down.
type SidecarResetResult struct {
	Closed bool `json:"closed"`
}

// SidecarError is a structured sidecar rejection carrying one frozen code. The MCP layer surfaces it
// as a JSON-RPC error whose message is the code and whose data carries the same code, so a client
// branches on one string on both the REST and MCP surfaces.
type SidecarError struct {
	Code    string `json:"code"`
	Message string `json:"error,omitempty"`
}

// NewSidecarError builds a structured sidecar rejection.
func NewSidecarError(code, message string) *SidecarError {
	return &SidecarError{Code: code, Message: message}
}

func (e *SidecarError) Error() string {
	if e == nil {
		return ""
	}
	if strings.TrimSpace(e.Message) == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}
