package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	runnerpkg "github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/session"
)

// This file is the MCP port: it projects the control plane onto the read-only `mcpserver.Service`
// contract. Every method delegates to the very same helpers the REST handlers use, so the MCP view
// can never drift away from the dashboard.

// errMCPBackendUnavailable is returned when the control plane has no Actor backend configured.
var errMCPBackendUnavailable = errors.New("server backend unavailable")

// projectNodeHCL delegates the node HCL projection to the domain hook.
func (s *Server) projectNodeHCL(ctx context.Context, runID, nodeAddr string) (*run.NodeHCLResponse, error) {
	if s.cfg.ProjectNodeHCL == nil {
		return nil, errors.New("node hcl projection unavailable")
	}
	return s.cfg.ProjectNodeHCL(ctx, runID, nodeAddr)
}

// MCPListRuns projects the run list.
func (s *Server) MCPListRuns(ctx context.Context, q mcpserver.RunListQuery) ([]run.RunSummary, error) {
	if s.cfg.Backend == nil {
		return nil, errMCPBackendUnavailable
	}
	resp, err := s.cfg.Backend.ListRuns(ctx, &run.ListRunsReq{
		Namespace: strings.TrimSpace(q.Namespace),
		Status:    run.RunStatus(strings.TrimSpace(q.Status)),
	})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, nil
	}
	return resp.Runs, nil
}

// MCPRunDetail projects one run with every sensitive output masked.
//
// RevealSensitive is deliberately ignored: the MCP surface has no path that can reveal a sensitive
// value, so a caller cannot opt into one.
func (s *Server) MCPRunDetail(ctx context.Context, q mcpserver.RunDetailQuery) (*mcpserver.RunProjection, error) {
	if s.cfg.Backend == nil {
		return nil, errMCPBackendUnavailable
	}
	st, err := s.cfg.Backend.GetRunState(ctx, strings.TrimSpace(q.RunID))
	if err != nil {
		if errors.Is(err, run.ErrRunNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if st == nil {
		return nil, nil
	}
	outputs, err := formatRunOutputs(st.Outputs, false)
	if err != nil {
		return nil, err
	}
	projection := &mcpserver.RunProjection{
		RunID:           st.RunID,
		Namespace:       st.Namespace,
		Status:          st.Status,
		ManualPaused:    st.ManualPaused,
		PlanSHA256:      st.PlanSHA256,
		ErrorMessage:    st.ErrorMessage,
		MCPLineageDepth: st.MCPLineageDepth,
		Outputs:         make([]mcpserver.OutputView, 0, len(outputs)),
		Nodes:           append([]run.NodeRunSummary(nil), st.Nodes...),
		ManagedBranches: append([]gitx.BranchEntry(nil), st.Ledger.Entries...),
		CreatedAt:       st.CreatedAt,
		UpdatedAt:       st.UpdatedAt,
	}
	names := make([]string, 0, len(outputs))
	for name := range outputs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		view := outputs[name]
		projection.Outputs = append(projection.Outputs, mcpserver.OutputView{
			Name:        view.Name,
			Description: view.Description,
			Sensitive:   view.Sensitive,
			Unknown:     view.Unknown,
			Value:       maskedOutputValue(view),
		})
	}
	return projection, nil
}

// maskedOutputValue force-masks a sensitive output and leaves every other value untouched.
func maskedOutputValue(view RunOutputView) any {
	if view.Sensitive {
		return sensitiveMaskLiteral
	}
	return view.Value
}

// MCPNodeDetail projects one node. Widget HTML and the worker session transcripts are never copied
// into the projection: the MCP surface is text-only.
func (s *Server) MCPNodeDetail(ctx context.Context, q mcpserver.NodeDetailQuery) (*mcpserver.NodeProjection, error) {
	if s.cfg.Backend == nil {
		return nil, errMCPBackendUnavailable
	}
	runID := strings.TrimSpace(q.RunID)
	nodeAddr := strings.TrimSpace(q.NodeAddr)
	state, err := s.cfg.Backend.GetRunState(ctx, runID)
	if err != nil {
		if errors.Is(err, run.ErrRunNotFound) {
			return nil, nil
		}
		return nil, err
	}
	summary := findNodeSummary(state, nodeAddr)
	if summary == nil {
		return nil, nil
	}
	canonical := strings.TrimSpace(summary.CanonicalAddress)
	if canonical == "" {
		canonical = strings.TrimSpace(summary.Address)
	}

	projection := &mcpserver.NodeProjection{
		RunID:        runID,
		NodeAddr:     canonical,
		Kind:         summary.Kind,
		Status:       summary.Status,
		CurrentEpoch: summary.CurrentEpoch,
		LastError:    summary.ErrorMessage,
		Artifacts:    append([]artifact.PublishedArtifact(nil), summary.Artifacts...),
	}
	if ns, nsErr := s.cfg.Backend.GetNodeState(ctx, runID, canonical); nsErr == nil && ns != nil {
		projection.Conversation = ns.Conversation
		projection.PendingUnrepliedHumanCount = ns.PendingUnrepliedHumanCount
		if summary.Kind == "worker" {
			projection.CurrentEpoch = ns.CurrentEpoch
			projection.Status = ns.Status
			projection.ManualPaused = ns.ManualPaused
			projection.WorkerProcessID = ns.WorkerProcessID
			projection.WorkerAppID = ns.WorkerAppID
			if ns.LastError != "" {
				projection.LastError = ns.LastError
			}
			projection.Checkpoints = publicCheckpointRecords(ns.Checkpoints)
			projection.DecisionCards = sanitizeMCPCards(ns.DecisionCards)
			projection.WorkerConfig = ns.WorkerConfig
			if len(projection.Artifacts) == 0 && ns.Outcome != nil {
				projection.Artifacts = append([]artifact.PublishedArtifact(nil), ns.Outcome.Artifacts...)
			}
		}
	}
	s.applyRetainedTaskWorkerConfig(ctx, summary, projection)
	// An undispatched node has no authoritative DispatchSpec yet, so the control plane projects the
	// compiled plan instead — the same fallback the REST node detail view uses.
	if projection.WorkerConfig == nil && (summary.Kind == "worker" || strings.TrimSpace(summary.ParentDynamicAddr) != "") {
		if projected, _, _ := s.resolveStaticWorkerConfig(ctx, state, summary, canonical); projected != nil {
			projection.WorkerConfig = projected
		}
	}
	if q.IncludeHCL {
		exported, exportErr := s.projectNodeHCL(ctx, runID, canonical)
		if exportErr != nil {
			// A node that cannot be exported must not fail the whole read: the diagnostic is the
			// useful half of the answer.
			projection.HCLError = redactText(exportErr.Error(), nil)
		} else {
			projection.HCL = exported
		}
	}
	return projection, nil
}

// applyRetainedTaskWorkerConfig projects the dispatched worker config carried by a retained nib
// task when no legacy NodeActor DispatchSpec is available.
func (s *Server) applyRetainedTaskWorkerConfig(ctx context.Context, summary *run.NodeRunSummary, projection *mcpserver.NodeProjection) {
	if summary == nil || projection == nil || projection.WorkerConfig != nil {
		return
	}
	if summary.Kind != "worker" && strings.TrimSpace(summary.ParentDynamicAddr) == "" {
		return
	}
	if strings.TrimSpace(summary.TaskID) == "" || !s.nibProxy().hasClient() {
		return
	}
	resp, apiErr := s.nibProxy().getTask(ctx, summary.TaskID, summary.Generation)
	if apiErr != nil || resp == nil || !resp.Found {
		return
	}
	projection.WorkerConfig = dispatchedWorkerConfigFromTask(resp)
	if projection.WorkerProcessID == "" {
		projection.WorkerProcessID = strings.TrimSpace(resp.ProcessID)
	}
}

// sanitizeMCPCards strips the agent-authored widget payload from a card projection.
func sanitizeMCPCards(cards []run.DecisionCard) []run.DecisionCard {
	if len(cards) == 0 {
		return nil
	}
	out := make([]run.DecisionCard, len(cards))
	copy(out, cards)
	for i := range out {
		out[i].WidgetHTML = ""
		out[i].WidgetBlobKey = ""
		out[i].WidgetSHA256 = ""
		if len(out[i].Artifacts) > 0 {
			out[i].Artifacts = append([]artifact.PublishedArtifact(nil), out[i].Artifacts...)
		}
	}
	return out
}

// MCPNodeLogs projects a bounded newest-lines window of one node's cross-epoch log archive.
func (s *Server) MCPNodeLogs(ctx context.Context, q mcpserver.NodeLogsQuery) (*mcpserver.NodeLogsPage, error) {
	if s.cfg.Backend == nil {
		return nil, errMCPBackendUnavailable
	}
	runID := strings.TrimSpace(q.RunID)
	state, err := s.cfg.Backend.GetRunState(ctx, runID)
	if err != nil {
		if errors.Is(err, run.ErrRunNotFound) {
			return nil, nil
		}
		return nil, err
	}
	summary := findNodeSummary(state, q.NodeAddr)
	if summary == nil {
		return nil, fmt.Errorf("node %q not found in run %q", q.NodeAddr, runID)
	}
	canonical := strings.TrimSpace(summary.CanonicalAddress)
	if canonical == "" {
		canonical = strings.TrimSpace(summary.Address)
	}

	// The tool layer clamps the window; clamping again here keeps a direct port call from asking
	// a shard for an unbounded number of retained records.
	tailLines := q.TailLines
	if tailLines <= 0 {
		tailLines = mcpserver.DefaultTailLines
	}
	if tailLines > mcpserver.MaxTailLines {
		tailLines = mcpserver.MaxTailLines
	}
	if page, found, nimErr := s.projectNibNodeLogs(ctx, runID, canonical, strings.TrimSpace(q.NodeAddr), summary, q.Epoch, tailLines); nimErr != nil {
		return nil, nimErr
	} else if found {
		if q.Epoch > 0 && !page.HasEpoch {
			return nil, blob.ErrNotFound
		}
		return &mcpserver.NodeLogsPage{
			NodeAddr:  canonical,
			Epoch:     page.Epoch,
			Lines:     page.Lines,
			Truncated: page.Truncated,
		}, nil
	}
	if s.cfg.BlobStore == nil {
		return nil, errors.New("blob store unavailable")
	}

	if q.Epoch > 0 {
		lines, shardRecords, clipped, readErr := s.tailNodeLogShard(ctx, runID, canonical, q.Epoch, tailLines)
		if readErr != nil {
			return nil, readErr
		}
		return &mcpserver.NodeLogsPage{
			NodeAddr:  canonical,
			Epoch:     q.Epoch,
			Lines:     lines,
			Truncated: shardRecords > len(lines) || clipped,
		}, nil
	}

	currentEpoch := summary.CurrentEpoch
	if ns, nsErr := s.cfg.Backend.GetNodeState(ctx, runID, canonical); nsErr == nil && ns != nil && ns.CurrentEpoch > 0 {
		currentEpoch = ns.CurrentEpoch
	}
	if currentEpoch == 0 {
		currentEpoch = 1
	}
	lines, newestEpoch, truncated, err := s.nodeLogTailWindow(ctx, runID, canonical, currentEpoch, tailLines)
	if err != nil {
		return nil, err
	}
	if newestEpoch == 0 {
		newestEpoch = currentEpoch
	}
	return &mcpserver.NodeLogsPage{
		NodeAddr:  canonical,
		Epoch:     newestEpoch,
		Lines:     lines,
		Truncated: truncated,
	}, nil
}

// MCPDecisions projects the decision board with the same blast-radius ordering as the dashboard.
func (s *Server) MCPDecisions(ctx context.Context, q mcpserver.DecisionsQuery) ([]mcpserver.DecisionView, error) {
	views, err := s.buildDecisionViews(ctx, decisionQuery{
		RunID:          strings.TrimSpace(q.RunID),
		Status:         run.DecisionCardStatus(strings.ToUpper(strings.TrimSpace(q.Status))),
		Namespace:      strings.TrimSpace(q.Namespace),
		Category:       session.DecisionCategory(strings.TrimSpace(q.Category)),
		Tag:            strings.TrimSpace(q.Tag),
		Priority:       strings.ToUpper(strings.TrimSpace(q.Priority)),
		ExcludeWidgets: true,
	})
	if err != nil {
		if errors.Is(err, run.ErrRunNotFound) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]mcpserver.DecisionView, 0, len(views))
	for _, view := range views {
		out = append(out, toMCPDecisionView(view))
	}
	return out, nil
}

// MCPDecisionBrief resolves exactly one card without sweeping every run.
func (s *Server) MCPDecisionBrief(ctx context.Context, q mcpserver.DecisionBriefQuery) (*mcpserver.DecisionView, error) {
	view, found, err := s.lookupDecisionCard(ctx, strings.TrimSpace(q.CardID),
		strings.TrimSpace(q.RunID), strings.TrimSpace(q.NodeAddr))
	if err != nil {
		return nil, err
	}
	if !found || view == nil {
		return nil, nil
	}
	converted := toMCPDecisionView(*view)
	return &converted, nil
}

func toMCPDecisionView(view decisionCardView) mcpserver.DecisionView {
	card := view.DecisionCard
	card.WidgetHTML = ""
	card.WidgetBlobKey = ""
	card.WidgetSHA256 = ""
	return mcpserver.DecisionView{
		Card:          card,
		Namespace:     view.Namespace,
		Priority:      view.Priority,
		BlockingCount: view.BlockingCount,
		BlockingNodes: view.BlockingNodes,
		RunID:         view.RunID,
	}
}

// MCPListVars projects one variable scope. Sensitive values are stripped again here so no future
// actor regression can leak a plaintext value through the MCP surface.
func (s *Server) MCPListVars(ctx context.Context, q mcpserver.ScopeVarsQuery) ([]config.VarEntryView, error) {
	if s.cfg.Backend == nil {
		return nil, errMCPBackendUnavailable
	}
	scope, err := parseVarsScope(q.Scope)
	if err != nil {
		return nil, err
	}
	resp, err := s.cfg.Backend.ListVars(ctx, &config.ListVarsReq{
		Scope:     scope,
		Namespace: strings.TrimSpace(q.Namespace),
		RunID:     strings.TrimSpace(q.RunID),
	})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, errors.New("config actor returned no response")
	}
	vars := make([]config.VarEntryView, 0, len(resp.Vars))
	for _, entry := range resp.Vars {
		if entry.Sensitive {
			entry.Value = nil
		}
		vars = append(vars, entry)
	}
	return vars, nil
}

// MCPFindArtifact locates one published artifact and the node that published it.
func (s *Server) MCPFindArtifact(ctx context.Context, q mcpserver.ArtifactQuery) (*mcpserver.ArtifactProjection, error) {
	if s.cfg.Backend == nil {
		return nil, errMCPBackendUnavailable
	}
	runID := strings.TrimSpace(q.RunID)
	artifactID := strings.TrimSpace(q.ArtifactID)
	state, err := s.cfg.Backend.GetRunState(ctx, runID)
	if err != nil {
		if errors.Is(err, run.ErrRunNotFound) {
			return nil, nil
		}
		return nil, err
	}
	for _, summary := range state.Nodes {
		for _, art := range summary.Artifacts {
			if art.ID == artifactID {
				return &mcpserver.ArtifactProjection{
					RunID:    runID,
					NodeAddr: summary.CanonicalAddress,
					Artifact: art,
				}, nil
			}
		}
	}
	// A trap card can publish an artifact of its own, so the card projection is the second source.
	if decResp, dErr := s.cfg.Backend.ListDecisions(ctx, runID, nil); dErr == nil && decResp != nil {
		for _, card := range decResp.Decisions {
			for _, art := range card.Artifacts {
				if art.ID == artifactID {
					return &mcpserver.ArtifactProjection{
						RunID:    runID,
						NodeAddr: card.NodeAddr,
						Artifact: art,
					}, nil
				}
			}
		}
	}
	return nil, nil
}

// MCPSensitiveValues resolves the plaintext values that must be scrubbed from every MCP payload.
func (s *Server) MCPSensitiveValues(ctx context.Context, runID string) ([]string, error) {
	if s.cfg.Backend == nil {
		return nil, errMCPBackendUnavailable
	}
	trimmed := strings.TrimSpace(runID)
	namespace := ""
	if st, err := s.cfg.Backend.GetRunState(ctx, trimmed); err == nil && st != nil {
		namespace = st.Namespace
	} else if err != nil && !errors.Is(err, run.ErrRunNotFound) {
		return nil, err
	}
	resolved, err := s.cfg.Backend.ResolveVarsForPlan(ctx, &config.ResolveVarsForPlanReq{
		Namespace: namespace,
		RunID:     trimmed,
	})
	if err != nil {
		return nil, err
	}
	if resolved == nil {
		return nil, nil
	}
	values := make([]string, 0, len(resolved.SensitiveNames))
	for _, name := range resolved.SensitiveNames {
		raw, ok := resolved.Values[name]
		if !ok {
			continue
		}
		parsed, parseErr := parseJSONValue(raw)
		if parseErr != nil {
			continue
		}
		values = append(values, collectStringLeaves(parsed)...)
	}
	return values, nil
}

// MCPWorkerCapacity projects scheduler capacity. The projection degrades to an explicit
// "unavailable" payload instead of failing the resource, because an MCP client must be able to tell
// "nothing is running" from "the registry is not configured".
func (s *Server) MCPWorkerCapacity(ctx context.Context) (json.RawMessage, error) {
	if s.cfg.Workers == nil {
		return degradedWorkerCapacity("process registry is not configured"), nil
	}
	snapshot, err := s.cfg.Workers.ListProcesses(ctx, &registry.ListProcessesReq{})
	if err != nil {
		return degradedWorkerCapacity(err.Error()), nil
	}
	raw, marshalErr := json.Marshal(buildWorkersResponse(snapshot, false))
	if marshalErr != nil {
		return nil, marshalErr
	}
	return raw, nil
}

func degradedWorkerCapacity(reason string) json.RawMessage {
	payload, err := json.Marshal(map[string]any{
		"workers":        []any{},
		"pending_claims": []any{},
		"unavailable":    true,
		"reason":         reason,
	})
	if err != nil {
		return json.RawMessage(`{"workers":[],"pending_claims":[],"unavailable":true}`)
	}
	return payload
}

// --------------------------------------------------------------------------- sidecar ports

// MCPSidecarAsk opens one read-only sidecar turn on the worker that owns the node.
//
// Question and LLMQuestion stay separate end to end: the raw question is what the REST GET and
// sofa_sidecar_get display, while LLMQuestion is the fenced prompt the worker hands to RunTurn. A
// sidecar fork can never mutate main-line node state, so no MCP fuse gates this call.
func (s *Server) MCPSidecarAsk(ctx context.Context, q mcpserver.SidecarAskQuery) (*mcpserver.SidecarAskResult, error) {
	question := strings.TrimSpace(q.Question)
	if question == "" {
		return nil, invalidParamsError("question is required")
	}
	role := strings.ToLower(strings.TrimSpace(q.SessionRole))
	if role != "" && role != runnerpkg.SidecarRoleWork && role != runnerpkg.SidecarRoleQC {
		return nil, invalidParamsError(fmt.Sprintf("session_role must be empty, %q or %q", runnerpkg.SidecarRoleWork, runnerpkg.SidecarRoleQC))
	}
	if s.cfg.Backend == nil {
		return nil, mcpSidecarError(codeWorkerUnavailable, errMCPBackendUnavailable.Error())
	}

	res := s.resolveSidecarTarget(ctx, q.RunID, q.NodeAddr)
	if res.code != "" {
		return nil, mcpSidecarError(res.code, res.msg)
	}
	if !res.servable {
		if res.nonWorker {
			return nil, mcpSidecarError(codeUnsupportedCapability, "sidecar ask is only available on a worker node")
		}
		return nil, mcpSidecarError(codeNodeNotRunning,
			"node is not running with a live worker lease, so it cannot serve a sidecar turn")
	}

	resp, err := s.cfg.Backend.SidecarAsk(ctx, res.target.workerAppID, runnerpkg.SidecarAskRequest{
		RunID:       res.target.runID,
		NodeAddr:    res.target.nodeAddr,
		Epoch:       res.target.epoch,
		Question:    question,
		LLMQuestion: strings.TrimSpace(q.LLMQuestion),
		SessionRole: role,
		Reset:       q.Reset,
	})
	if err != nil {
		return nil, mcpSidecarBackendError(err)
	}
	return &mcpserver.SidecarAskResult{
		TurnID:           resp.TurnID,
		SidecarSessionID: resp.SidecarSessionID,
		SourceRole:       resp.SourceRole,
		SourceSessionID:  resp.SourceSessionID,
	}, nil
}

// MCPSidecarGet projects the live capability and in-memory history of one node's sidecar. A node
// that exists but cannot serve a sidecar answers the optimistic-empty projection, exactly like the
// REST GET, so a caller learns the capability is absent instead of receiving an error.
func (s *Server) MCPSidecarGet(ctx context.Context, q mcpserver.SidecarGetQuery) (*mcpserver.SidecarStatusView, error) {
	if s.cfg.Backend == nil {
		return nil, mcpSidecarError(codeWorkerUnavailable, errMCPBackendUnavailable.Error())
	}
	res := s.resolveSidecarTarget(ctx, q.RunID, q.NodeAddr)
	if res.code != "" {
		return nil, mcpSidecarError(res.code, res.msg)
	}
	if !res.servable {
		return &mcpserver.SidecarStatusView{
			RunID:    strings.TrimSpace(q.RunID),
			NodeAddr: strings.TrimSpace(q.NodeAddr),
			Roles:    []mcpserver.SidecarRoleView{},
			Turns:    []mcpserver.SidecarTurnView{},
		}, nil
	}

	resp, err := s.cfg.Backend.SidecarGet(ctx, res.target.workerAppID, runnerpkg.SidecarGetRequest{
		RunID:    res.target.runID,
		NodeAddr: res.target.nodeAddr,
		Epoch:    res.target.epoch,
	})
	if err != nil {
		return nil, mcpSidecarBackendError(err)
	}
	return toMCPSidecarStatusView(res.target, resp), nil
}

// MCPSidecarReset tears one node's live sidecar session down. It is idempotent: a dead node, a
// non-worker node and a node without a live sidecar all answer {closed: false}.
func (s *Server) MCPSidecarReset(ctx context.Context, q mcpserver.SidecarResetQuery) (*mcpserver.SidecarResetResult, error) {
	if s.cfg.Backend == nil {
		return nil, mcpSidecarError(codeWorkerUnavailable, errMCPBackendUnavailable.Error())
	}
	res := s.resolveSidecarTarget(ctx, q.RunID, q.NodeAddr)
	if res.code != "" {
		return nil, mcpSidecarError(res.code, res.msg)
	}
	if !res.servable {
		return &mcpserver.SidecarResetResult{Closed: false}, nil
	}

	resp, err := s.cfg.Backend.SidecarReset(ctx, res.target.workerAppID, runnerpkg.SidecarResetRequest{
		RunID:    res.target.runID,
		NodeAddr: res.target.nodeAddr,
		Epoch:    res.target.epoch,
	})
	if err != nil {
		return nil, mcpSidecarBackendError(err)
	}
	return &mcpserver.SidecarResetResult{Closed: resp.Closed}, nil
}

// toMCPSidecarStatusView converts the worker DTO into the package-local MCP projection. Slices are
// normalized to non-nil so an MCP client can always iterate them.
func toMCPSidecarStatusView(target *sidecarTarget, resp runnerpkg.SidecarGetResponse) *mcpserver.SidecarStatusView {
	view := &mcpserver.SidecarStatusView{
		RunID:      target.runID,
		NodeAddr:   target.nodeAddr,
		Running:    resp.Running,
		Supported:  resp.Supported,
		SessionID:  resp.SessionID,
		ActiveRole: resp.ActiveRole,
		Roles:      make([]mcpserver.SidecarRoleView, 0, len(resp.Roles)),
		Turns:      make([]mcpserver.SidecarTurnView, 0, len(resp.Turns)),
	}
	for _, role := range resp.Roles {
		view.Roles = append(view.Roles, mcpserver.SidecarRoleView{
			SessionID:           role.SessionID,
			Role:                role.Role,
			SupportsSessionFork: role.SupportsSessionFork,
			Active:              role.Active,
		})
	}
	for _, turn := range resp.Turns {
		view.Turns = append(view.Turns, mcpserver.SidecarTurnView{
			TurnID:           turn.TurnID,
			SidecarSessionID: turn.SidecarSessionID,
			SourceRole:       turn.SourceRole,
			SourceSessionID:  turn.SourceSessionID,
			Question:         turn.Question,
			Answer:           turn.Answer,
			Status:           turn.Status,
			Error:            turn.Error,
		})
	}
	return view
}

// mcpSidecarError wraps a frozen REST sidecar code into the structured MCP rejection the tool layer
// converts into JSON-RPC -32026 with the code in `data.code`.
func mcpSidecarError(code, message string) error {
	return mcpserver.NewSidecarError(code, message)
}

// mcpSidecarBackendError maps a worker rejection onto the frozen REST codes. A *SidecarRPCError is a
// business rejection carried inside a successful RPC; anything else is a transport failure.
func mcpSidecarBackendError(err error) error {
	if err == nil {
		return nil
	}
	var rpcErr *runnerpkg.SidecarRPCError
	if !errors.As(err, &rpcErr) {
		return mcpSidecarError(codeWorkerUnavailable, err.Error())
	}
	msg := strings.TrimSpace(rpcErr.Message)
	if msg == "" {
		msg = rpcErr.Error()
	}
	code := codeWorkerUnavailable
	switch rpcErr.Code {
	case runnerpkg.SidecarErrorInvalidArgument:
		code = codeInvalidArgument
	case runnerpkg.SidecarErrorSessionNotFound:
		code = codeSessionNotFound
	case runnerpkg.SidecarErrorNodeNotRunning:
		code = codeNodeNotRunning
	case runnerpkg.SidecarErrorBusy:
		code = codeSidecarBusy
	case runnerpkg.SidecarErrorUnsupported:
		code = codeUnsupportedCapability
	}
	return mcpSidecarError(code, msg)
}
