package domain

import (
	"sort"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/depgate"
	"github.com/lonegunmanb/sofa/nib/model"
)

// RegisterBatch validates and registers one batch of tasks against the graph.
func RegisterBatch(st *State, req *depgate.RegisterBatchReq, now time.Time) *depgate.RegisterBatchResp {
	if st == nil || req == nil {
		return rejectedRegister(depgate.ErrorCodeInvalidInput, "request is nil")
	}
	if code, reason := validateRegisterInput(st, req); code != "" {
		return rejectedRegister(code, reason)
	}
	working := st.Clone()
	ensureStateMaps(&working)
	if working.Namespace == "" {
		working.Namespace = req.Namespace
	}
	if code, reason := seedKnownUpstreams(&working, req.KnownUpstreams, now); code != "" {
		return rejectedRegister(code, reason)
	}
	edgesAdded, code, reason := stageBatchTasks(&working, req.Tasks, now)
	if code != "" {
		return rejectedRegister(code, reason)
	}
	if unknown := firstUnknownDependency(&working, req.Tasks); unknown != "" {
		return &depgate.RegisterBatchResp{
			Accepted:      false,
			ErrorCode:     depgate.ErrorCodeUnknownDep,
			UnknownTaskID: unknown,
		}
	}
	if cycle := detectCycle(&working); len(cycle) > 0 {
		return &depgate.RegisterBatchResp{
			Accepted:  false,
			ErrorCode: depgate.ErrorCodeCycle,
			CyclePath: cycle,
		}
	}
	probes := upstreamProbeIDs(req.Tasks)
	*st = working
	return &depgate.RegisterBatchResp{
		Accepted:        true,
		EdgesRegistered: edgesAdded,
		UpstreamToProbe: probes,
	}
}

func rejectedRegister(code, reason string) *depgate.RegisterBatchResp {
	return &depgate.RegisterBatchResp{Accepted: false, ErrorCode: code, Reason: reason}
}

func validateRegisterInput(st *State, req *depgate.RegisterBatchReq) (string, string) {
	if !validIdentifier(req.Namespace) {
		return depgate.ErrorCodeInvalidInput, "namespace must be non-empty without surrounding whitespace"
	}
	if st.Namespace != "" && st.Namespace != req.Namespace {
		return depgate.ErrorCodeInvalidInput, "namespace does not match the graph"
	}
	if len(req.Tasks) < 1 || len(req.Tasks) > depgate.MaxBatchTasks {
		return depgate.ErrorCodeInvalidInput, "task count is outside the allowed range"
	}
	seenTasks := make(map[string]struct{}, len(req.Tasks))
	for _, task := range req.Tasks {
		if !validIdentifier(task.TaskID) {
			return depgate.ErrorCodeInvalidInput, "task_id must be non-empty without surrounding whitespace"
		}
		if _, duplicate := seenTasks[task.TaskID]; duplicate {
			return depgate.ErrorCodeInvalidInput, "duplicate task_id in batch"
		}
		seenTasks[task.TaskID] = struct{}{}
		if code, reason := validateTaskDependencies(task); code != "" {
			return code, reason
		}
	}
	for _, snapshot := range req.KnownUpstreams {
		if !validIdentifier(snapshot.TaskID) {
			return depgate.ErrorCodeInvalidInput, "known upstream task_id must be non-empty without surrounding whitespace"
		}
	}
	return "", ""
}

func validateTaskDependencies(task depgate.BatchTaskNode) (string, string) {
	if len(task.DependsOn) > 64 {
		return depgate.ErrorCodeInvalidInput, "depends_on exceeds 64 edges"
	}
	seenDeps := make(map[string]struct{}, len(task.DependsOn))
	for _, dep := range task.DependsOn {
		if !validIdentifier(dep.TaskID) {
			return depgate.ErrorCodeInvalidInput, "dependency task_id must be non-empty without surrounding whitespace"
		}
		if dep.TaskID == task.TaskID {
			return depgate.ErrorCodeInvalidInput, "task cannot depend on itself"
		}
		if _, duplicate := seenDeps[dep.TaskID]; duplicate {
			return depgate.ErrorCodeInvalidInput, "duplicate dependency in task"
		}
		seenDeps[dep.TaskID] = struct{}{}
		if !validDependencyCondition(dep.Condition) {
			return depgate.ErrorCodeInvalidInput, "unsupported dependency condition"
		}
		if !validFailurePolicy(dep.OnUpstreamFail) {
			return depgate.ErrorCodeInvalidInput, "unsupported upstream failure policy"
		}
	}
	return "", ""
}

func validIdentifier(value string) bool {
	return value != "" && strings.TrimSpace(value) == value
}

func validDependencyCondition(condition model.TaskDependencyCondition) bool {
	switch condition {
	case model.DepOnSucceeded, model.DepOnReady, model.DepOnCompleted:
		return true
	default:
		return false
	}
}

func validFailurePolicy(policy model.UpstreamFailurePolicy) bool {
	switch policy {
	case "", model.UpstreamFailCancel, model.UpstreamFailFail:
		return true
	default:
		return false
	}
}

func seedKnownUpstreams(st *State, snapshots []depgate.UpstreamSnapshot, now time.Time) (string, string) {
	ordered := append([]depgate.UpstreamSnapshot(nil), snapshots...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].TaskID != ordered[j].TaskID {
			return ordered[i].TaskID < ordered[j].TaskID
		}
		return ordered[i].Generation < ordered[j].Generation
	})
	seenGen := make(map[string]uint64, len(ordered))
	for _, snapshot := range ordered {
		if existing, ok := st.Nodes[snapshot.TaskID]; ok {
			if existing.Generation != snapshot.Generation {
				return depgate.ErrorCodeInvalidInput, "known upstream generation conflicts with the graph"
			}
			continue
		}
		if previous, ok := seenGen[snapshot.TaskID]; ok && previous != snapshot.Generation {
			return depgate.ErrorCodeInvalidInput, "known upstream appears with conflicting generations"
		}
		seenGen[snapshot.TaskID] = snapshot.Generation
		ready := snapshot.Ready && !snapshot.Status.IsTerminal()
		st.Nodes[snapshot.TaskID] = &NodeRecord{
			TaskID:     snapshot.TaskID,
			Generation: snapshot.Generation,
			Status:     snapshot.Status,
			Ready:      ready,
			EverReady:  ready,
			GateState:  gateRoot,
			UpdatedAt:  now,
		}
	}
	return "", ""
}

func stageBatchTasks(st *State, tasks []depgate.BatchTaskNode, now time.Time) (int, string, string) {
	edgesAdded := 0
	for _, task := range tasks {
		if existing, ok := st.Nodes[task.TaskID]; ok {
			if existing.Generation != task.Generation || !sameDeps(existing.Deps, task.DependsOn) {
				return 0, depgate.ErrorCodeInvalidInput, "task conflicts with the existing graph record"
			}
			continue
		}
		record := buildNodeRecord(task, now)
		st.Nodes[task.TaskID] = record
		for _, dep := range record.Deps {
			addReverseEdge(st, dep.UpstreamTaskID, task.TaskID)
			edgesAdded++
		}
	}
	return edgesAdded, "", ""
}

func buildNodeRecord(task depgate.BatchTaskNode, now time.Time) *NodeRecord {
	record := &NodeRecord{
		TaskID:     task.TaskID,
		Generation: task.Generation,
		GateState:  gateRoot,
		Status:     model.TaskStatusQueued,
		UpdatedAt:  now,
	}
	if len(task.DependsOn) > 0 {
		record.GateState = gateWaiting
		record.Status = model.TaskStatusWaitingDeps
		record.Deps = make([]DepEdge, 0, len(task.DependsOn))
		for _, dep := range task.DependsOn {
			record.Deps = append(record.Deps, DepEdge{
				UpstreamTaskID: dep.TaskID,
				Condition:      dep.Condition,
				OnUpstreamFail: dep.EffectiveOnUpstreamFail(),
			})
		}
	}
	return record
}

func firstUnknownDependency(st *State, tasks []depgate.BatchTaskNode) string {
	smallest := ""
	for _, task := range tasks {
		for _, dep := range task.DependsOn {
			if _, ok := st.Nodes[dep.TaskID]; ok {
				continue
			}
			if smallest == "" || dep.TaskID < smallest {
				smallest = dep.TaskID
			}
		}
	}
	return smallest
}

func detectCycle(st *State) []string {
	ids := sortedNodeIDs(st.Nodes)
	indegree := make(map[string]int, len(ids))
	adjacency := make(map[string][]string, len(ids))
	for _, id := range ids {
		node := st.Nodes[id]
		if node == nil {
			continue
		}
		for _, dep := range node.Deps {
			if _, ok := st.Nodes[dep.UpstreamTaskID]; !ok {
				continue
			}
			indegree[id]++
			adjacency[dep.UpstreamTaskID] = append(adjacency[dep.UpstreamTaskID], id)
		}
	}
	for upstream := range adjacency {
		sort.Strings(adjacency[upstream])
	}
	queue := make([]string, 0, len(ids))
	for _, id := range ids {
		if indegree[id] == 0 {
			queue = append(queue, id)
		}
	}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, downstream := range adjacency[current] {
			indegree[downstream]--
			if indegree[downstream] == 0 {
				queue = insertSorted(queue, downstream)
			}
		}
	}
	residualIDs := make([]string, 0)
	residual := make(map[string]bool)
	for _, id := range ids {
		if indegree[id] > 0 {
			residualIDs = append(residualIDs, id)
			residual[id] = true
		}
	}
	if len(residualIDs) == 0 {
		return nil
	}
	return extractElementaryCycle(st, residualIDs[0], residual)
}

func insertSorted(sorted []string, value string) []string {
	index := sort.SearchStrings(sorted, value)
	sorted = append(sorted, "")
	copy(sorted[index+1:], sorted[index:])
	sorted[index] = value
	return sorted
}

func extractElementaryCycle(st *State, start string, residual map[string]bool) []string {
	seen := make(map[string]int, len(residual))
	path := make([]string, 0, len(residual))
	current := start
	for steps := 0; steps <= len(residual); steps++ {
		if index, ok := seen[current]; ok {
			cycle := append(append([]string{}, path[index:]...), current)
			reverseStrings(cycle)
			return cycle
		}
		seen[current] = len(path)
		path = append(path, current)
		next, ok := smallestResidualUpstream(st.Nodes[current], residual)
		if !ok {
			return nil
		}
		current = next
	}
	return nil
}

func smallestResidualUpstream(node *NodeRecord, residual map[string]bool) (string, bool) {
	smallest := ""
	if node == nil {
		return "", false
	}
	for _, dep := range node.Deps {
		if !residual[dep.UpstreamTaskID] {
			continue
		}
		if smallest == "" || dep.UpstreamTaskID < smallest {
			smallest = dep.UpstreamTaskID
		}
	}
	return smallest, smallest != ""
}

func reverseStrings(values []string) {
	for left, right := 0, len(values)-1; left < right; left, right = left+1, right-1 {
		values[left], values[right] = values[right], values[left]
	}
}

func upstreamProbeIDs(tasks []depgate.BatchTaskNode) []string {
	batchIDs := make(map[string]struct{}, len(tasks))
	for _, task := range tasks {
		batchIDs[task.TaskID] = struct{}{}
	}
	seen := make(map[string]struct{})
	probes := make([]string, 0)
	for _, task := range tasks {
		for _, dep := range task.DependsOn {
			if _, internal := batchIDs[dep.TaskID]; internal {
				continue
			}
			if _, duplicate := seen[dep.TaskID]; duplicate {
				continue
			}
			seen[dep.TaskID] = struct{}{}
			probes = append(probes, dep.TaskID)
		}
	}
	sort.Strings(probes)
	return probes
}
