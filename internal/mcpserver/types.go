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
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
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

// Service is the read-only control-plane port the MCP surface needs. Every method is a projection
// of state the REST API already serves, so callers keep a single source of truth.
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
	ManagedBranches []git.BranchEntry    `json:"managed_branches,omitempty"`
	CreatedAt       time.Time            `json:"created_at"`
	UpdatedAt       time.Time            `json:"updated_at"`
}

// NodeProjection merges the run-plan node summary with the NodeActor state projection. It carries
// no widget HTML and no host-only session/interjection detail: the MCP surface is text-only.
type NodeProjection struct {
	RunID                      string                        `json:"run_id"`
	NodeAddr                   string                        `json:"node_addr"`
	Kind                       string                        `json:"kind,omitempty"`
	Status                     node.NodeStatus               `json:"status"`
	CurrentEpoch               uint64                        `json:"current_epoch"`
	ManualPaused               bool                          `json:"manual_paused,omitempty"`
	LastError                  string                        `json:"last_error,omitempty"`
	WorkerProcessID            string                        `json:"worker_process_id,omitempty"`
	WorkerAppID                string                        `json:"worker_app_id,omitempty"`
	WorkerConfig               *node.WorkerConfigSummary     `json:"worker_config,omitempty"`
	ActivePhase                string                        `json:"active_phase,omitempty"`
	Checkpoints                []checkpoint.CheckpointRecord `json:"checkpoints,omitempty"`
	Conversation               []session.ConversationEntry   `json:"conversation,omitempty"`
	PendingUnrepliedHumanCount int                           `json:"pending_unreplied_human_count"`
	DecisionCards              []node.DecisionCard           `json:"decision_cards,omitempty"`
	Artifacts                  []artifact.PublishedArtifact  `json:"artifacts,omitempty"`
	Summary                    *run.NodeRunSummary           `json:"summary,omitempty"`
	HCL                        *run.NodeHCLResponse          `json:"hcl,omitempty"`
	HCLError                   string                        `json:"hcl_error,omitempty"`
}

// DecisionView is one decision-board card enriched with topology-derived triage fields.
type DecisionView struct {
	Card          node.DecisionCard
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
