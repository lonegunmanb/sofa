package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

const (
	defaultRunListLimit = 100
	maxRunListLimit     = 500
	runForbiddenMessage = "principal cannot access the requested namespace"
)

var errRunStoreUnavailable = errors.New("run store is not configured")

type runListQuery struct {
	namespace string
	service   string
	runKind   string
	status    string
	limit     int
}

type runGraph struct {
	run   client.RunSummary
	nodes []client.TopologyNode
	edges []client.TopologyEdge
}

type realRunTask struct {
	taskID string
	snap   *task.GetTaskResp
}

func (s *Server) handleUpsertRun(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutateRole(w, r) {
		return
	}
	req, ok := decodeUpsertRunRequest(w, r)
	if !ok {
		return
	}
	if !s.requireNamespace(w, r, req.Namespace) {
		return
	}
	if s.cfg.Runs == nil {
		s.writeRunStoreError(w, principalFromContext(r.Context()), nil)
		return
	}
	record, err := s.cfg.Runs.Upsert(r.Context(), req, true)
	if err != nil {
		s.writeRunStoreError(w, principalFromContext(r.Context()), err)
		return
	}
	writeJSON(w, http.StatusOK, record)
}

func decodeUpsertRunRequest(w http.ResponseWriter, r *http.Request) (client.UpsertRunRequest, bool) {
	var req client.UpsertRunRequest
	if r.Body == nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "request body is required")
		return req, false
	}
	body := http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	if trailing, err := decodeStrictJSONStream(body, &req); err != nil || trailing {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "invalid run request body")
		return req, false
	}
	return req, true
}

func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	principal := principalFromContext(r.Context())
	if principal == nil {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication is required")
		return
	}
	query, ok := parseRunListQuery(w, r)
	if !ok {
		return
	}
	if query.namespace != "" && !principal.AllowsNamespace(query.namespace) {
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN_NAMESPACE", runForbiddenMessage)
		return
	}
	if s.cfg.Runs == nil {
		s.writeRunStoreError(w, principal, nil)
		return
	}
	records, err := s.cfg.Runs.List(r.Context())
	if err != nil {
		s.writeRunStoreError(w, principal, err)
		return
	}
	filtered := filterRunRecords(records, principal, query)
	summaries, err := s.hydrateRunList(r.Context(), filtered, query)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", "task lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, client.ListRunsResponse{Runs: summaries})
}

func parseRunListQuery(w http.ResponseWriter, r *http.Request) (runListQuery, bool) {
	values, ok := parseRequestQuery(w, r)
	if !ok {
		return runListQuery{}, false
	}
	query := runListQuery{
		namespace: strings.TrimSpace(values.Get("namespace")),
		service:   strings.TrimSpace(values.Get("service")),
		runKind:   strings.TrimSpace(values.Get("run_kind")),
		status:    strings.TrimSpace(values.Get("status")),
		limit:     defaultRunListLimit,
	}
	rawLimit := strings.TrimSpace(values.Get("limit"))
	if rawLimit == "" {
		return query, true
	}
	limit, err := strconv.Atoi(rawLimit)
	if err != nil || limit < 0 || limit > maxRunListLimit {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "limit must be between 1 and 500")
		return runListQuery{}, false
	}
	if limit > 0 {
		query.limit = limit
	}
	return query, true
}

func filterRunRecords(records []client.RunRecord, principal *AuthPrincipal, query runListQuery) []client.RunRecord {
	filtered := make([]client.RunRecord, 0, len(records))
	for _, record := range records {
		if !principal.AllowsNamespace(record.Namespace) {
			continue
		}
		if query.namespace != "" && record.Namespace != query.namespace {
			continue
		}
		if query.service != "" && record.Service != query.service {
			continue
		}
		if query.runKind != "" && record.RunKind != query.runKind {
			continue
		}
		filtered = append(filtered, record)
	}
	return filtered
}

func (s *Server) hydrateRunList(ctx context.Context, records []client.RunRecord, query runListQuery) ([]client.RunSummary, error) {
	out := make([]client.RunSummary, 0, len(records))
	if query.status == "" {
		if len(records) > query.limit {
			records = records[:query.limit]
		}
		for _, record := range records {
			summary, err := s.buildRunSummary(ctx, record)
			if err != nil {
				return nil, err
			}
			out = append(out, summary)
		}
		return out, nil
	}
	for _, record := range records {
		summary, err := s.buildRunSummary(ctx, record)
		if err != nil {
			return nil, err
		}
		if summary.Status != query.status {
			continue
		}
		out = append(out, summary)
		if len(out) >= query.limit {
			break
		}
	}
	return out, nil
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	record, ok := s.loadAuthorizedRun(w, r)
	if !ok {
		return
	}
	summary, err := s.buildRunSummary(r.Context(), record)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", "task lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (s *Server) handleGetRunTopology(w http.ResponseWriter, r *http.Request) {
	record, ok := s.loadAuthorizedRun(w, r)
	if !ok {
		return
	}
	graph, err := s.buildRunGraph(r.Context(), record, true)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", "task lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, client.RunTopologyResponse{Run: graph.run, Nodes: graph.nodes, Edges: graph.edges})
}

func (s *Server) loadAuthorizedRun(w http.ResponseWriter, r *http.Request) (client.RunRecord, bool) {
	principal := principalFromContext(r.Context())
	if principal == nil {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication is required")
		return client.RunRecord{}, false
	}
	runID := strings.TrimSpace(chi.URLParam(r, "run_id"))
	if runID == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_RUN_ID", "run_id is required")
		return client.RunRecord{}, false
	}
	if s.cfg.Runs == nil {
		s.writeRunStoreError(w, principal, nil)
		return client.RunRecord{}, false
	}
	record, found, err := s.cfg.Runs.Get(r.Context(), runID)
	if err != nil {
		s.writeRunStoreError(w, principal, err)
		return client.RunRecord{}, false
	}
	if !found {
		writeAPIError(w, http.StatusNotFound, "RUN_NOT_FOUND", "run not found")
		return client.RunRecord{}, false
	}
	if !s.requireNamespace(w, r, record.Namespace) {
		return client.RunRecord{}, false
	}
	return record, true
}

func (s *Server) buildRunSummary(ctx context.Context, record client.RunRecord) (client.RunSummary, error) {
	graph, err := s.buildRunGraph(ctx, record, false)
	if err != nil {
		return client.RunSummary{}, err
	}
	return graph.run, nil
}

func (s *Server) buildRunGraph(ctx context.Context, record client.RunRecord, includeTopology bool) (runGraph, error) {
	planned := make(map[string]client.PlannedNode, len(record.PlannedNodes))
	nodesByID := make(map[string]client.TopologyNode, len(record.PlannedNodes)+len(record.TaskIDs))
	for _, node := range record.PlannedNodes {
		planned[node.TaskID] = node
		nodesByID[node.TaskID] = plannedTopologyNode(record.Service, node)
	}
	realTasks, err := s.collectRealRunTasks(ctx, record, planned, nodesByID, includeTopology)
	if err != nil {
		return runGraph{}, err
	}
	nodes := sortedRunNodes(nodesByID)
	edges := []client.TopologyEdge{}
	if includeTopology {
		edges = buildRunEdges(realTasks, record.PlannedNodes)
	}
	status, counts := deriveRunStatus(nodes)
	return runGraph{
		run:   client.RunSummary{RunRecord: record, Status: status, TaskCounts: counts},
		nodes: nodes,
		edges: edges,
	}, nil
}

func plannedTopologyNode(service string, node client.PlannedNode) client.TopologyNode {
	return client.TopologyNode{
		TaskID:      node.TaskID,
		Planned:     true,
		Executor:    node.Executor,
		TaskKind:    node.TaskKind,
		DisplayName: node.DisplayName,
		Status:      client.RunNodeStatusPlanned,
		SchemaRef:   schemaRef(service, node.Executor),
	}
}

func (s *Server) collectRealRunTasks(
	ctx context.Context,
	record client.RunRecord,
	planned map[string]client.PlannedNode,
	nodesByID map[string]client.TopologyNode,
	includeTopology bool,
) ([]realRunTask, error) {
	if s.cfg.Tasks == nil {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(record.TaskIDs))
	realTasks := make([]realRunTask, 0, len(record.TaskIDs))
	for _, taskID := range record.TaskIDs {
		if taskID == "" {
			continue
		}
		if _, duplicate := seen[taskID]; duplicate {
			continue
		}
		seen[taskID] = struct{}{}
		snap, err := s.cfg.Tasks.GetTask(ctx, &task.GetTaskReq{TaskID: taskID})
		if err != nil {
			return nil, err
		}
		if snap == nil || !snap.Found || snap.Spec.Owner.Namespace != record.Namespace {
			continue
		}
		node, realTaskID := s.realTopologyNode(record, planned[taskID], taskID, snap, includeTopology)
		nodesByID[realTaskID] = node
		realTasks = append(realTasks, realRunTask{taskID: realTaskID, snap: snap})
	}
	return realTasks, nil
}

func (s *Server) realTopologyNode(
	record client.RunRecord,
	plan client.PlannedNode,
	taskID string,
	snap *task.GetTaskResp,
	includeTopology bool,
) (client.TopologyNode, string) {
	executor := firstNonEmpty(snap.Spec.Executor, plan.Executor)
	nodeID := firstNonEmpty(snap.Spec.TaskID, taskID)
	node := client.TopologyNode{
		TaskID:            nodeID,
		Generation:        snap.Generation,
		Attempt:           snap.Attempt,
		Executor:          executor,
		TaskKind:          firstNonEmpty(snap.Spec.TaskKind, plan.TaskKind),
		DisplayName:       firstNonEmpty(snap.Spec.DisplayName, plan.DisplayName),
		Status:            string(snap.Status),
		Ready:             snap.Ready,
		ReadinessMessage:  snap.ReadinessMessage,
		LastAttemptReason: snap.LastAttemptReason,
		StatusAnnotations: cloneStringMap(snap.StatusAnnotations),
		SchemaRef:         schemaRef(firstNonEmpty(runService(snap.Spec.Run), record.Service), executor),
		CreatedAt:         snap.IssuedAt,
		UpdatedAt:         snap.UpdatedAt,
	}
	if snap.Terminal != nil {
		node.TerminationReason = snap.Terminal.TerminationReason
	}
	if includeTopology && s.cfg.StageSnapshotProvider != nil {
		node.StageSnapshot = sanitizeStageSnapshot(s.cfg.StageSnapshotProvider(taskID, snap.Generation))
	}
	return node, nodeID
}

func runService(ref *model.RunRef) string {
	if ref == nil {
		return ""
	}
	return ref.Service
}

func schemaRef(service, executor string) string {
	service = strings.TrimSpace(service)
	executor = strings.TrimSpace(executor)
	if service == "" || executor == "" {
		return ""
	}
	return service + "/" + executor
}

func sanitizeStageSnapshot(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil
	}
	return append(json.RawMessage(nil), trimmed...)
}

func sortedRunNodes(nodesByID map[string]client.TopologyNode) []client.TopologyNode {
	nodes := make([]client.TopologyNode, 0, len(nodesByID))
	for _, node := range nodesByID {
		nodes = append(nodes, node)
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].TaskID < nodes[j].TaskID })
	return nodes
}

type runEdgeKey struct {
	from string
	to   string
}

func buildRunEdges(realTasks []realRunTask, planned []client.PlannedNode) []client.TopologyEdge {
	edges := make(map[runEdgeKey]client.TopologyEdge)
	for _, realTask := range realTasks {
		for _, dep := range realTask.snap.Spec.DependsOn {
			addRunEdge(edges, client.TopologyEdge{
				From:      dep.TaskID,
				To:        realTask.taskID,
				EdgeKind:  client.TopologyEdgeScheduling,
				Condition: string(dep.Condition),
			})
		}
		for _, parent := range realTask.snap.Spec.ParentTaskIDs {
			addRunEdge(edges, client.TopologyEdge{
				From:     parent,
				To:       realTask.taskID,
				EdgeKind: client.TopologyEdgeLogical,
			})
		}
	}
	for _, node := range planned {
		for _, dep := range node.DependsOn {
			addRunEdge(edges, client.TopologyEdge{From: dep, To: node.TaskID, EdgeKind: client.TopologyEdgeLogical})
		}
		for _, parent := range node.ParentTaskIDs {
			addRunEdge(edges, client.TopologyEdge{From: parent, To: node.TaskID, EdgeKind: client.TopologyEdgeLogical})
		}
	}
	out := make([]client.TopologyEdge, 0, len(edges))
	for _, edge := range edges {
		out = append(out, edge)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].From != out[j].From {
			return out[i].From < out[j].From
		}
		if out[i].To != out[j].To {
			return out[i].To < out[j].To
		}
		return out[i].EdgeKind < out[j].EdgeKind
	})
	return out
}

func addRunEdge(edges map[runEdgeKey]client.TopologyEdge, edge client.TopologyEdge) {
	if edge.From == "" || edge.To == "" || edge.From == edge.To {
		return
	}
	key := runEdgeKey{from: edge.From, to: edge.To}
	existing, exists := edges[key]
	if !exists {
		edges[key] = edge
		return
	}
	if existing.EdgeKind == client.TopologyEdgeScheduling {
		return
	}
	if edge.EdgeKind == client.TopologyEdgeScheduling {
		edges[key] = edge
	}
}

func deriveRunStatus(nodes []client.TopologyNode) (string, map[string]int) {
	counts := make(map[string]int, len(nodes))
	allPlanned := len(nodes) > 0
	for _, node := range nodes {
		counts[node.Status]++
		if node.Status != client.RunNodeStatusPlanned {
			allPlanned = false
		}
	}
	if len(nodes) == 0 || allPlanned {
		return "PLANNED", counts
	}
	if counts["WAITING_HUMAN"] > 0 {
		return "WAITING_HUMAN", counts
	}
	for _, active := range []string{"RUNNING", "LAUNCHING", "CLAIMING", "QUEUED", "DECISION_ANSWERED", "WAITING_DEPS", "PAUSING"} {
		if counts[active] > 0 {
			return "RUNNING", counts
		}
	}
	for _, status := range []string{"PAUSED", "FAILED", "CANCELED"} {
		if counts[status] > 0 {
			return status, counts
		}
	}
	if counts[client.RunNodeStatusPlanned] > 0 {
		return "RUNNING", counts
	}
	return "SUCCEEDED", counts
}

func (s *Server) writeRunStoreError(w http.ResponseWriter, principal *AuthPrincipal, err error) {
	if s.cfg.Runs == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "RUN_STORE_UNAVAILABLE", "run store is not configured")
		return
	}
	switch {
	case errors.Is(err, ErrInvalidRunRecord):
		writeAPIError(w, http.StatusBadRequest, "INVALID_RUN", "run record is invalid")
	case errors.Is(err, ErrRunPayloadTooLarge):
		writeAPIError(w, http.StatusRequestEntityTooLarge, "RUN_PAYLOAD_TOO_LARGE", "run record is too large")
	case errors.Is(err, ErrRunNamespaceConflict):
		if principal != nil && principal.IsWildcard() {
			writeAPIError(w, http.StatusConflict, "RUN_NAMESPACE_CONFLICT", "run namespace conflict")
			return
		}
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN_NAMESPACE", runForbiddenMessage)
	default:
		writeAPIError(w, http.StatusBadGateway, "RUN_STORE_ERROR", "run store operation failed")
	}
}

func (s *Server) preflightTaskRun(w http.ResponseWriter, r *http.Request, spec *model.TaskSpec) bool {
	if spec == nil || spec.Run == nil {
		return true
	}
	principal := principalFromContext(r.Context())
	if validateRunNamespace(spec.Owner.Namespace) != nil || spec.Run.Validate() != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_RUN", "run metadata is invalid")
		return false
	}
	if s.cfg.Runs == nil {
		s.writeRunStoreError(w, principal, nil)
		return false
	}
	existing, found, err := s.cfg.Runs.Get(r.Context(), spec.Run.RunID)
	if err != nil {
		s.writeRunStoreError(w, principal, err)
		return false
	}
	if found && existing.Namespace != spec.Owner.Namespace {
		s.writeRunStoreError(w, principal, ErrRunNamespaceConflict)
		return false
	}
	return true
}

func (s *Server) attachAcceptedTaskRun(ctx context.Context, spec *model.TaskSpec, taskID string) error {
	if spec == nil || spec.Run == nil {
		return nil
	}
	if s.cfg.Runs == nil {
		return errRunStoreUnavailable
	}
	_, err := s.cfg.Runs.AttachTasks(ctx, *spec.Run, spec.Owner.Namespace, []string{taskID})
	return err
}
