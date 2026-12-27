package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/session"
)

const (
	// defaultListLimit is the page size of every list tool when the caller omits `limit`.
	defaultListLimit = 50
	// maxListLimit is the hard ceiling of every list tool.
	maxListLimit = 200
	// DefaultTailLines is the log window when the caller omits `tail_lines`.
	DefaultTailLines = 100
	// MaxTailLines is the hard ceiling of the log window.
	MaxTailLines = 200
	// maxLogLineBytes clamps a single NDJSON record. One pathological record must never let a
	// client pull an unbounded payload through the log tool.
	maxLogLineBytes = 4096
)

func registerReadTools(server *mcp.Server, h *Handler) {
	mcp.AddTool(server, &mcp.Tool{
		Name:  "sofa_list_runs",
		Title: "List runs",
		Description: "List sofaware factory runs, newest first. `limit` defaults to 50 and is " +
			"clamped to 200.",
		Annotations: readOnlyAnnotations("List runs"),
		InputSchema: nil,
	}, h.listRunsTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  "sofa_get_run",
		Title: "Get run",
		Description: "Read one run: status, node summaries, managed branch ledger, agent lineage " +
			"depth and outputs. Sensitive outputs are always masked.",
		Annotations: readOnlyAnnotations("Get run"),
	}, h.getRunTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  "sofa_get_node",
		Title: "Get node",
		Description: "Read one node: status, epoch, checkpoints, board conversation, decision " +
			"cards, artifacts and, on request, the editable HCL export. Widget HTML is never " +
			"returned.",
		Annotations: readOnlyAnnotations("Get node"),
	}, h.getNodeTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  "sofa_query_node_logs",
		Title: "Query node logs",
		Description: "Read the newest log records of one node across every execution epoch. " +
			"`tail_lines` defaults to 100 and is clamped to 200; each record is clamped to 4 KiB " +
			"and scrubbed of sensitive values.",
		Annotations: readOnlyAnnotations("Query node logs"),
	}, h.queryNodeLogsTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  "sofa_list_decisions",
		Title: "List decisions",
		Description: "List every pending decision card of the active runs, ordered by blast " +
			"radius P0 > P1 > P2. Widget HTML is never returned.",
		Annotations: readOnlyAnnotations("List decisions"),
	}, h.listDecisionsTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  "sofa_get_decision_brief",
		Title: "Get decision brief",
		Description: "Read exactly one decision card: question, context snapshot, options, " +
			"recommendation and the dashboard deep link. Widget HTML is never returned.",
		Annotations: readOnlyAnnotations("Get decision brief"),
	}, h.getDecisionBriefTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolSystemPauseStatus,
		Title: "Get system pause status",
		Description: "Read the durable global pause lock: whether the system is globally paused plus " +
			"global_paused_count vs manual_paused_count and the most recent affected run ids.",
		Annotations: readOnlyAnnotations("Get system pause status"),
	}, h.systemPauseStatusTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  "sofa_list_vars",
		Title: "List variables",
		Description: "List Input Variables of one scope (`global`, `namespace` or `run`). A " +
			"sensitive variable always reports `value: null`.",
		Annotations: readOnlyAnnotations("List variables"),
	}, h.listVarsTool)
}

func (h *Handler) systemPauseStatusTool(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, run.SystemPauseResp, error) {
	if err := h.requireService(); err != nil {
		return nil, run.SystemPauseResp{}, err
	}
	resp, err := h.svc.MCPSystemPauseStatus(ctx)
	if err != nil {
		return nil, run.SystemPauseResp{}, fmt.Errorf("get system pause status: %w", err)
	}
	if resp == nil {
		return nil, run.SystemPauseResp{}, nil
	}
	return nil, *resp, nil
}

// readOnlyAnnotations marks a tool as a pure read so a client can auto-approve it.
func readOnlyAnnotations(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, IdempotentHint: true}
}

func clampLimit(requested int) int {
	if requested <= 0 {
		return defaultListLimit
	}
	if requested > maxListLimit {
		return maxListLimit
	}
	return requested
}

// --------------------------------------------------------------------------- sofa_list_runs

type listRunsIn struct {
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace filter"`
	Status    string `json:"status,omitempty" jsonschema:"run status filter, for example RUNNING or WAITING_HUMAN"`
	Limit     int    `json:"limit,omitempty" jsonschema:"maximum number of runs to return (default 50, max 200)"`
}

type runBriefOut struct {
	RunID           string `json:"run_id"`
	Namespace       string `json:"namespace,omitempty"`
	Status          string `json:"status"`
	PlanSHA256      string `json:"plan_sha256,omitempty"`
	ErrorMessage    string `json:"error_message,omitempty"`
	MCPLineageDepth uint32 `json:"mcp_lineage_depth,omitempty"`
	CreatedAt       string `json:"created_at,omitempty"`
	UpdatedAt       string `json:"updated_at,omitempty"`
	Deeplink        string `json:"deeplink"`
}

type listRunsOut struct {
	Runs  []runBriefOut `json:"runs"`
	Count int           `json:"count"`
	Limit int           `json:"limit"`
}

// nodeSummaryOut is the compact per-node projection embedded in `sofa_get_run`.
type nodeSummaryOut struct {
	NodeAddr     string   `json:"node_addr"`
	Kind         string   `json:"kind,omitempty"`
	Status       string   `json:"status"`
	CurrentEpoch uint64   `json:"current_epoch,omitempty"`
	WorkBranch   string   `json:"work_branch,omitempty"`
	CommitSHA    string   `json:"commit_sha,omitempty"`
	DependsOn    []string `json:"depends_on,omitempty"`
	ErrorMessage string   `json:"error_message,omitempty"`
	Deeplink     string   `json:"deeplink"`
}

func (h *Handler) listRunsTool(ctx context.Context, _ *mcp.CallToolRequest, in listRunsIn) (*mcp.CallToolResult, listRunsOut, error) {
	if err := h.requireService(); err != nil {
		return nil, listRunsOut{}, err
	}
	limit := clampLimit(in.Limit)
	runs, err := h.svc.MCPListRuns(ctx, RunListQuery{
		Namespace: strings.TrimSpace(in.Namespace),
		Status:    strings.TrimSpace(in.Status),
	})
	if err != nil {
		return nil, listRunsOut{}, fmt.Errorf("list runs: %w", err)
	}
	// Newest first: an operator watching a board always wants the most recent activity on top.
	sorted := append([]run.RunSummary(nil), runs...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].CreatedAt.Equal(sorted[j].CreatedAt) {
			return sorted[i].CreatedAt.After(sorted[j].CreatedAt)
		}
		return sorted[i].RunID < sorted[j].RunID
	})
	if len(sorted) > limit {
		sorted = sorted[:limit]
	}
	out := listRunsOut{Runs: make([]runBriefOut, 0, len(sorted)), Count: len(sorted), Limit: limit}
	for _, item := range sorted {
		out.Runs = append(out.Runs, runBriefOut{
			RunID:           item.RunID,
			Namespace:       item.Namespace,
			Status:          string(item.Status),
			PlanSHA256:      item.PlanSHA256,
			ErrorMessage:    item.ErrorMessage,
			MCPLineageDepth: item.MCPLineageDepth,
			CreatedAt:       formatTime(item.CreatedAt),
			UpdatedAt:       formatTime(item.UpdatedAt),
			Deeplink:        "/runs/" + item.RunID,
		})
	}
	return nil, out, nil
}

// --------------------------------------------------------------------------- sofa_get_run

type getRunIn struct {
	RunID string `json:"run_id" jsonschema:"the run to read"`
}

type branchOut struct {
	Branch     string `json:"branch"`
	RepoURL    string `json:"repo_url,omitempty"`
	BaseSHA    string `json:"base_sha,omitempty"`
	Kind       string `json:"kind,omitempty"`
	OwnerNode  string `json:"owner_node,omitempty"`
	Epoch      uint64 `json:"epoch,omitempty"`
	Registered bool   `json:"registered"`
}

type getRunOut struct {
	RunID           string           `json:"run_id"`
	Namespace       string           `json:"namespace,omitempty"`
	Status          string           `json:"status"`
	ManualPaused    bool             `json:"manual_paused,omitempty"`
	PlanSHA256      string           `json:"plan_sha256,omitempty"`
	ErrorMessage    string           `json:"error_message,omitempty"`
	MCPLineageDepth uint32           `json:"mcp_lineage_depth,omitempty"`
	RevealSensitive bool             `json:"reveal_sensitive"`
	Outputs         []OutputView     `json:"outputs"`
	Nodes           []nodeSummaryOut `json:"nodes,omitempty"`
	ManagedBranches []branchOut      `json:"managed_branches,omitempty"`
	CreatedAt       string           `json:"created_at,omitempty"`
	UpdatedAt       string           `json:"updated_at,omitempty"`
	Deeplink        string           `json:"deeplink"`
}

func (h *Handler) getRunTool(ctx context.Context, _ *mcp.CallToolRequest, in getRunIn) (*mcp.CallToolResult, getRunOut, error) {
	if err := h.requireService(); err != nil {
		return nil, getRunOut{}, err
	}
	runID := strings.TrimSpace(in.RunID)
	if runID == "" {
		return nil, getRunOut{}, errors.New("run_id is required")
	}
	projection, err := h.svc.MCPRunDetail(ctx, RunDetailQuery{RunID: runID, RevealSensitive: false})
	if err != nil {
		return nil, getRunOut{}, fmt.Errorf("get run %q: %w", runID, err)
	}
	if projection == nil {
		return nil, getRunOut{}, fmt.Errorf("run %q not found", runID)
	}

	outputs := append([]OutputView(nil), projection.Outputs...)
	for i := range outputs {
		if !outputs[i].Sensitive {
			continue
		}
		// Fail closed: a sensitive output is masked even if the projection forgot to mask it.
		outputs[i].Value = sensitiveMaskLiteral
	}
	out := getRunOut{
		RunID:           projection.RunID,
		Namespace:       projection.Namespace,
		Status:          string(projection.Status),
		ManualPaused:    projection.ManualPaused,
		PlanSHA256:      projection.PlanSHA256,
		ErrorMessage:    projection.ErrorMessage,
		MCPLineageDepth: projection.MCPLineageDepth,
		RevealSensitive: false,
		Outputs:         outputs,
		CreatedAt:       formatTime(projection.CreatedAt),
		UpdatedAt:       formatTime(projection.UpdatedAt),
		Deeplink:        "/runs/" + projection.RunID,
	}
	if out.Outputs == nil {
		out.Outputs = []OutputView{}
	}
	for _, node := range projection.Nodes {
		addr := strings.TrimSpace(node.CanonicalAddress)
		if addr == "" {
			addr = strings.TrimSpace(node.Address)
		}
		out.Nodes = append(out.Nodes, nodeSummaryOut{
			NodeAddr:     addr,
			Kind:         node.Kind,
			Status:       string(node.Status),
			CurrentEpoch: node.CurrentEpoch,
			WorkBranch:   node.WorkBranch,
			CommitSHA:    node.CommitSHA,
			DependsOn:    append([]string(nil), node.DependsOn...),
			ErrorMessage: node.ErrorMessage,
			Deeplink:     runDeeplink(projection.RunID, addr),
		})
	}
	for _, branch := range projection.ManagedBranches {
		out.ManagedBranches = append(out.ManagedBranches, branchOut{
			Branch:     branch.Branch,
			RepoURL:    branch.RepoURL,
			BaseSHA:    branch.BaseSHA,
			Kind:       string(branch.Kind),
			OwnerNode:  branch.OwnerNode,
			Epoch:      branch.Epoch,
			Registered: branch.Registered,
		})
	}
	return nil, out, nil
}

// --------------------------------------------------------------------------- sofa_get_node

type getNodeIn struct {
	RunID      string `json:"run_id" jsonschema:"owning run id"`
	NodeAddr   string `json:"node_addr" jsonschema:"canonical node address"`
	IncludeHCL bool   `json:"include_hcl,omitempty" jsonschema:"include the editable HCL export of the node"`
}

type cardOut struct {
	CardID            string            `json:"card_id"`
	RunID             string            `json:"run_id,omitempty"`
	NodeAddr          string            `json:"node_addr,omitempty"`
	Kind              string            `json:"kind,omitempty"`
	Status            string            `json:"status,omitempty"`
	Epoch             uint64            `json:"epoch,omitempty"`
	Question          string            `json:"question,omitempty"`
	Context           string            `json:"context,omitempty"`
	Options           []string          `json:"options,omitempty"`
	OptionHints       map[string]string `json:"option_hints,omitempty"`
	Recommended       string            `json:"recommended,omitempty"`
	RecommendedReason string            `json:"recommended_reason,omitempty"`
	Category          string            `json:"category,omitempty"`
	Tags              []string          `json:"tags,omitempty"`
	TrapType          string            `json:"trap_type,omitempty"`
	TrapName          string            `json:"trap_name,omitempty"`
	Priority          string            `json:"priority,omitempty"`
	BlockingCount     int               `json:"blocking_count,omitempty"`
	BlockingNodes     []string          `json:"blocking_nodes,omitempty"`
	Questions         []questionOut     `json:"questions,omitempty"`
	// Snapshot is the host-observed decision context; it never carries prompt, system-prompt,
	// resolved-env or secret material.
	Snapshot  *run.DecisionContextSnapshot `json:"snapshot,omitempty"`
	CreatedAt string                       `json:"created_at,omitempty"`
	UpdatedAt string                       `json:"updated_at,omitempty"`
	Deeplink  string                       `json:"deeplink,omitempty"`
}

type questionOut struct {
	ID          string            `json:"id"`
	Question    string            `json:"question,omitempty"`
	Options     []string          `json:"options,omitempty"`
	OptionHints map[string]string `json:"option_hints,omitempty"`
	MultiSelect bool              `json:"multi_select,omitempty"`
}

type checkpointOut struct {
	Seq         uint64   `json:"seq"`
	TimelineSeq uint64   `json:"timeline_seq,omitempty"`
	Epoch       uint64   `json:"epoch,omitempty"`
	Status      string   `json:"status,omitempty"`
	FinalSHA    string   `json:"final_sha,omitempty"`
	Completed   []string `json:"completed,omitempty"`
	NextSteps   []string `json:"next_steps,omitempty"`
}

type messageOut struct {
	ID        string `json:"id,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Text      string `json:"text,omitempty"`
	Epoch     uint64 `json:"epoch,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
}

type artifactOut struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	Type      string `json:"type,omitempty"`
	RelPath   string `json:"rel_path,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
}

type hclOut struct {
	Kind        string `json:"kind,omitempty"`
	HCL         string `json:"hcl"`
	HasWorkHead bool   `json:"has_work_head"`
	WorkHeadSHA string `json:"work_head_sha,omitempty"`
	BaseSHA     string `json:"base_sha,omitempty"`
}

type getNodeOut struct {
	RunID                      string                   `json:"run_id"`
	NodeAddr                   string                   `json:"node_addr"`
	Kind                       string                   `json:"kind,omitempty"`
	Status                     string                   `json:"status"`
	CurrentEpoch               uint64                   `json:"current_epoch"`
	ManualPaused               bool                     `json:"manual_paused,omitempty"`
	LastError                  string                   `json:"last_error,omitempty"`
	ActivePhase                string                   `json:"active_phase,omitempty"`
	WorkerProcessID            string                   `json:"worker_process_id,omitempty"`
	WorkerAppID                string                   `json:"worker_app_id,omitempty"`
	PendingUnrepliedHumanCount int                      `json:"pending_unreplied_human_count"`
	Checkpoints                []checkpointOut          `json:"checkpoints,omitempty"`
	Conversation               []messageOut             `json:"conversation,omitempty"`
	DecisionCards              []cardOut                `json:"decision_cards,omitempty"`
	Artifacts                  []artifactOut            `json:"artifacts,omitempty"`
	WorkerConfig               *run.WorkerConfigSummary `json:"worker_config,omitempty"`
	HCL                        *hclOut                  `json:"hcl,omitempty"`
	HCLError                   string                   `json:"hcl_error,omitempty"`
	Deeplink                   string                   `json:"deeplink"`
}

func (h *Handler) getNodeTool(ctx context.Context, _ *mcp.CallToolRequest, in getNodeIn) (*mcp.CallToolResult, getNodeOut, error) {
	if err := h.requireService(); err != nil {
		return nil, getNodeOut{}, err
	}
	runID := strings.TrimSpace(in.RunID)
	nodeAddr := strings.TrimSpace(in.NodeAddr)
	if runID == "" || nodeAddr == "" {
		return nil, getNodeOut{}, errors.New("run_id and node_addr are required")
	}
	projection, err := h.svc.MCPNodeDetail(ctx, NodeDetailQuery{
		RunID:      runID,
		NodeAddr:   nodeAddr,
		IncludeHCL: in.IncludeHCL,
	})
	if err != nil {
		return nil, getNodeOut{}, fmt.Errorf("get node %q of run %q: %w", nodeAddr, runID, err)
	}
	if projection == nil {
		return nil, getNodeOut{}, fmt.Errorf("node %q not found in run %q", nodeAddr, runID)
	}
	return nil, h.buildGetNodeOut(projection), nil
}

func (h *Handler) buildGetNodeOut(projection *NodeProjection) getNodeOut {
	out := getNodeOut{
		RunID:                      projection.RunID,
		NodeAddr:                   projection.NodeAddr,
		Kind:                       projection.Kind,
		Status:                     string(projection.Status),
		CurrentEpoch:               projection.CurrentEpoch,
		ManualPaused:               projection.ManualPaused,
		LastError:                  projection.LastError,
		ActivePhase:                projection.ActivePhase,
		WorkerProcessID:            projection.WorkerProcessID,
		WorkerAppID:                projection.WorkerAppID,
		PendingUnrepliedHumanCount: projection.PendingUnrepliedHumanCount,
		HCLError:                   projection.HCLError,
		Deeplink:                   runDeeplink(projection.RunID, projection.NodeAddr),
	}
	if projection.WorkerConfig != nil {
		workerConfig := *projection.WorkerConfig
		out.WorkerConfig = &workerConfig
	}
	out.Checkpoints = projectNodeCheckpoints(projection.Checkpoints)
	out.Conversation = projectNodeConversation(projection.Conversation)
	out.DecisionCards = h.projectNodeDecisionCards(projection)
	out.Artifacts = projectNodeArtifacts(projection.Artifacts)
	out.HCL = projectNodeHCL(projection.HCL)
	return out
}

func projectNodeCheckpoints(checkpoints []checkpoint.CheckpointRecord) []checkpointOut {
	out := make([]checkpointOut, 0, len(checkpoints))
	for _, cp := range checkpoints {
		out = append(out, checkpointOut{
			Seq:         cp.Seq,
			TimelineSeq: cp.TimelineSeq,
			Epoch:       cp.Epoch,
			Status:      string(cp.Status),
			FinalSHA:    cp.FinalSHA,
			Completed:   cp.Diary.Completed,
			NextSteps:   cp.Diary.NextSteps,
		})
	}
	return out
}

func projectNodeConversation(entries []session.ConversationEntry) []messageOut {
	out := make([]messageOut, 0, len(entries))
	for _, entry := range entries {
		out = append(out, messageOut{
			ID:        entry.ID,
			Kind:      string(entry.Kind),
			Text:      entry.Text,
			Epoch:     entry.Epoch,
			CreatedAt: formatTime(entry.CreatedAt),
		})
	}
	return out
}

func (h *Handler) projectNodeDecisionCards(projection *NodeProjection) []cardOut {
	out := make([]cardOut, 0, len(projection.DecisionCards))
	for _, card := range projection.DecisionCards {
		out = append(out, h.cardOut(DecisionView{
			Card:  card,
			RunID: projection.RunID,
		}))
	}
	return out
}

func projectNodeArtifacts(artifacts []artifact.PublishedArtifact) []artifactOut {
	out := make([]artifactOut, 0, len(artifacts))
	for _, art := range artifacts {
		out = append(out, artifactOut{
			ID:        art.ID,
			Name:      art.Name,
			Type:      art.Type,
			RelPath:   art.RelPath,
			SHA256:    art.SHA256,
			SizeBytes: art.SizeBytes,
		})
	}
	return out
}

func projectNodeHCL(hcl *run.NodeHCLResponse) *hclOut {
	if hcl == nil {
		return nil
	}
	return &hclOut{
		Kind:        hcl.Kind,
		HCL:         hcl.HCL,
		HasWorkHead: hcl.HasWorkHead,
		WorkHeadSHA: hcl.WorkHeadSHA,
		BaseSHA:     hcl.BaseSHA,
	}
}

// cardOut projects one decision card into the text-only MCP shape. It never carries widget HTML or a
// widget blob key: agent-authored HTML is only ever rendered inside the dashboard sandbox.
func (h *Handler) cardOut(view DecisionView) cardOut {
	card := view.Card
	runID := strings.TrimSpace(view.RunID)
	if runID == "" {
		runID = card.RunID
	}
	out := cardOut{
		CardID:            card.CardID,
		RunID:             runID,
		NodeAddr:          card.NodeAddr,
		Kind:              string(card.Kind),
		Status:            string(card.Status),
		Epoch:             card.Epoch,
		Question:          card.Question,
		Context:           card.Context,
		Options:           append([]string(nil), card.Options...),
		OptionHints:       card.OptionHints,
		Recommended:       card.Recommended,
		RecommendedReason: card.RecommendedReason,
		Category:          string(card.Category),
		Tags:              append([]string(nil), card.Tags...),
		TrapType:          card.TrapType,
		TrapName:          card.TrapName,
		Priority:          view.Priority,
		BlockingCount:     view.BlockingCount,
		BlockingNodes:     append([]string(nil), view.BlockingNodes...),
		CreatedAt:         formatTime(card.CreatedAt),
		UpdatedAt:         formatTime(card.UpdatedAt),
		Deeplink:          decisionDeeplink(card.CardID, runID, card.NodeAddr),
	}
	if card.Snapshot != nil {
		snapshot := *card.Snapshot
		out.Snapshot = &snapshot
	}
	for _, question := range card.Questions {
		out.Questions = append(out.Questions, questionOut{
			ID:          question.ID,
			Question:    question.Question,
			Options:     append([]string(nil), question.Options...),
			OptionHints: question.OptionHints,
			MultiSelect: question.MultiSelect,
		})
	}
	return out
}

func decisionDeeplink(cardID, runID, nodeAddr string) string {
	link := "/decisions/" + cardID + "?run=" + runID
	if strings.TrimSpace(nodeAddr) != "" {
		link += "&node=" + nodeAddr
	}
	return link
}

// --------------------------------------------------------------------------- sofa_query_node_logs

type queryNodeLogsIn struct {
	RunID     string `json:"run_id" jsonschema:"owning run id"`
	NodeAddr  string `json:"node_addr" jsonschema:"canonical node address"`
	Epoch     uint64 `json:"epoch,omitempty" jsonschema:"restrict the read to one execution epoch"`
	EventKind string `json:"event_kind,omitempty" jsonschema:"only return records whose kind equals this value"`
	TailLines int    `json:"tail_lines,omitempty" jsonschema:"newest records to return (default 100, max 200)"`
}

type queryNodeLogsOut struct {
	RunID     string   `json:"run_id"`
	NodeAddr  string   `json:"node_addr"`
	Epoch     uint64   `json:"epoch" jsonschema:"the newest epoch that was read"`
	EventKind string   `json:"event_kind,omitempty"`
	TailLines int      `json:"tail_lines"`
	Count     int      `json:"count"`
	Truncated bool     `json:"truncated,omitempty"`
	Lines     []string `json:"lines"`
	Deeplink  string   `json:"deeplink"`
}

func (h *Handler) queryNodeLogsTool(ctx context.Context, _ *mcp.CallToolRequest, in queryNodeLogsIn) (*mcp.CallToolResult, queryNodeLogsOut, error) {
	if err := h.requireService(); err != nil {
		return nil, queryNodeLogsOut{}, err
	}
	runID := strings.TrimSpace(in.RunID)
	nodeAddr := strings.TrimSpace(in.NodeAddr)
	if runID == "" || nodeAddr == "" {
		return nil, queryNodeLogsOut{}, errors.New("run_id and node_addr are required")
	}
	tailLines := in.TailLines
	if tailLines <= 0 {
		tailLines = DefaultTailLines
	}
	if tailLines > MaxTailLines {
		tailLines = MaxTailLines
	}
	page, err := h.svc.MCPNodeLogs(ctx, NodeLogsQuery{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     in.Epoch,
		EventKind: strings.TrimSpace(in.EventKind),
		TailLines: tailLines,
	})
	if err != nil {
		return nil, queryNodeLogsOut{}, fmt.Errorf("query logs of node %q in run %q: %w", nodeAddr, runID, err)
	}

	out := queryNodeLogsOut{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		TailLines: tailLines,
		EventKind: strings.TrimSpace(in.EventKind),
		Lines:     []string{},
	}
	if page != nil {
		out.NodeAddr = page.NodeAddr
		out.Epoch = page.Epoch
		out.Truncated = page.Truncated
		out.Lines = page.Lines
	}
	// The port already scrubs, but the egress policy is enforced here as well: a future projection
	// change must not be able to leak a secret or an unbounded record through this tool.
	secrets, secretErr := h.svc.MCPSensitiveValues(ctx, runID)
	if secretErr != nil {
		return nil, queryNodeLogsOut{}, fmt.Errorf("log redaction unavailable: %w", secretErr)
	}
	scrubber := redact.New(secrets)
	if out.EventKind != "" {
		out.Lines = filterLogKind(out.Lines, out.EventKind)
	}
	for i := range out.Lines {
		out.Lines[i] = clampLogLine(scrubber.Scrub(out.Lines[i]))
	}
	out.Count = len(out.Lines)
	out.Deeplink = runDeeplink(runID, out.NodeAddr)
	return nil, out, nil
}

func filterLogKind(lines []string, kind string) []string {
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		var record struct {
			Kind string `json:"kind"`
		}
		if json.Unmarshal([]byte(line), &record) != nil {
			continue
		}
		if record.Kind == kind {
			kept = append(kept, line)
		}
	}
	return kept
}

// logLineClampMarker is appended to a pathological NDJSON record. It is charged against
// maxLogLineBytes, so a clamped record never exceeds the frozen per-line ceiling.
const logLineClampMarker = "...[clamped]"

func clampLogLine(line string) string {
	if len(line) <= maxLogLineBytes {
		return line
	}
	return line[:clampRuneCut(line, maxLogLineBytes-len(logLineClampMarker))] + logLineClampMarker
}

// --------------------------------------------------------------------------- sofa_list_decisions

type listDecisionsIn struct {
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace filter"`
	RunID     string `json:"run_id,omitempty" jsonschema:"restrict the listing to one run"`
}

type listDecisionsOut struct {
	RunID         string    `json:"run_id,omitempty"`
	Namespace     string    `json:"namespace,omitempty"`
	Count         int       `json:"count"`
	Decisions     []cardOut `json:"decisions"`
	BoardDeeplink string    `json:"board_deeplink"`
}

func (h *Handler) listDecisionsTool(ctx context.Context, _ *mcp.CallToolRequest, in listDecisionsIn) (*mcp.CallToolResult, listDecisionsOut, error) {
	if err := h.requireService(); err != nil {
		return nil, listDecisionsOut{}, err
	}
	q := DecisionsQuery{
		RunID:          strings.TrimSpace(in.RunID),
		Namespace:      strings.TrimSpace(in.Namespace),
		Status:         string(run.DecisionStatusPending),
		ExcludeWidgets: true,
	}
	views, err := h.svc.MCPDecisions(ctx, q)
	if err != nil {
		return nil, listDecisionsOut{}, fmt.Errorf("list decisions: %w", err)
	}
	out := listDecisionsOut{
		RunID:         q.RunID,
		Namespace:     q.Namespace,
		Decisions:     make([]cardOut, 0, len(views)),
		BoardDeeplink: "/decisions",
	}
	for _, view := range views {
		out.Decisions = append(out.Decisions, h.cardOut(view))
	}
	out.Count = len(out.Decisions)
	return nil, out, nil
}

// --------------------------------------------------------------------------- sofa_get_decision_brief

type getDecisionBriefIn struct {
	RunID    string `json:"run_id" jsonschema:"owning run id"`
	CardID   string `json:"card_id" jsonschema:"decision card id"`
	NodeAddr string `json:"node_addr,omitempty" jsonschema:"owning node address (speeds up the O(1) lookup)"`
}

func (h *Handler) getDecisionBriefTool(ctx context.Context, _ *mcp.CallToolRequest, in getDecisionBriefIn) (*mcp.CallToolResult, cardOut, error) {
	if err := h.requireService(); err != nil {
		return nil, cardOut{}, err
	}
	runID := strings.TrimSpace(in.RunID)
	cardID := strings.TrimSpace(in.CardID)
	if cardID == "" {
		return nil, cardOut{}, errors.New("card_id is required")
	}
	view, err := h.svc.MCPDecisionBrief(ctx, DecisionBriefQuery{
		RunID:    runID,
		CardID:   cardID,
		NodeAddr: strings.TrimSpace(in.NodeAddr),
	})
	if err != nil {
		return nil, cardOut{}, fmt.Errorf("get decision %q: %w", cardID, err)
	}
	if view == nil {
		return nil, cardOut{}, fmt.Errorf("decision %q not found", cardID)
	}
	return nil, h.cardOut(*view), nil
}

// --------------------------------------------------------------------------- sofa_list_vars

type listVarsIn struct {
	Scope     string `json:"scope,omitempty" jsonschema:"global, namespace or run (default namespace)"`
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace scope selector"`
	RunID     string `json:"run_id,omitempty" jsonschema:"run id; when set the three tiers are merged"`
}

// varOut is the MCP projection of one Input Variable. `value` is always present so a sensitive
// variable is an explicit JSON null instead of a missing key a client could misread.
type varOut struct {
	Name      string `json:"name"`
	Scope     string `json:"scope,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	RunID     string `json:"run_id,omitempty"`
	Sensitive bool   `json:"sensitive"`
	IsSet     bool   `json:"is_set"`
	Value     any    `json:"value"`
}

type listVarsOut struct {
	Scope          string   `json:"scope"`
	Namespace      string   `json:"namespace,omitempty"`
	RunID          string   `json:"run_id,omitempty"`
	Count          int      `json:"count"`
	SensitiveCount int      `json:"sensitive_count"`
	Vars           []varOut `json:"vars"`
}

func (h *Handler) listVarsTool(ctx context.Context, _ *mcp.CallToolRequest, in listVarsIn) (*mcp.CallToolResult, listVarsOut, error) {
	if err := h.requireService(); err != nil {
		return nil, listVarsOut{}, err
	}
	scope, err := parseScope(in.Scope)
	if err != nil {
		return nil, listVarsOut{}, err
	}
	runID := strings.TrimSpace(in.RunID)
	if runID != "" {
		// A run-scoped read is the merged Global -> Namespace -> Run view, so the explicit scope is
		// informational only.
		scope = config.ScopeRun
	}
	entries, err := h.svc.MCPListVars(ctx, ScopeVarsQuery{
		Scope:     string(scope),
		Namespace: strings.TrimSpace(in.Namespace),
		RunID:     runID,
	})
	if err != nil {
		return nil, listVarsOut{}, fmt.Errorf("list vars: %w", err)
	}
	out := listVarsOut{
		Scope:     string(scope),
		Namespace: strings.TrimSpace(in.Namespace),
		RunID:     runID,
		Vars:      make([]varOut, 0, len(entries)),
	}
	for _, entry := range entries {
		view := varOut{
			Name:      entry.Name,
			Scope:     string(entry.Scope),
			Namespace: entry.Namespace,
			RunID:     entry.RunID,
			Sensitive: entry.Sensitive,
			IsSet:     entry.IsSet,
		}
		if entry.Sensitive {
			// Never derive the value of a sensitive variable: the null is the contract.
			view.Value = nil
			out.SensitiveCount++
		} else if len(entry.Value) > 0 {
			var decoded any
			if decodeErr := json.Unmarshal(entry.Value, &decoded); decodeErr != nil {
				return nil, listVarsOut{}, fmt.Errorf("decode var %q: %w", entry.Name, decodeErr)
			}
			view.Value = decoded
		}
		out.Vars = append(out.Vars, view)
	}
	out.Count = len(out.Vars)
	return nil, out, nil
}

func parseScope(raw string) (config.Scope, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(config.ScopeNamespace):
		return config.ScopeNamespace, nil
	case string(config.ScopeGlobal):
		return config.ScopeGlobal, nil
	case string(config.ScopeRun):
		return config.ScopeRun, nil
	default:
		return "", fmt.Errorf("invalid scope %q: expected global, namespace or run", raw)
	}
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
