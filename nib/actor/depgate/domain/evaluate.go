package domain

import (
	"sort"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/depgate"
	"github.com/lonegunmanb/sofa/nib/model"
)

// EvaluateUpstream absorbs upstream snapshots and propagates dependency gate
// transitions in one deterministic turn.
func EvaluateUpstream(st *State, req *depgate.EvaluateUpstreamReq, now time.Time) *depgate.EvaluateUpstreamResp {
	if st == nil || req == nil || !validEvaluateRequest(*st, *req) {
		return &depgate.EvaluateUpstreamResp{Accepted: false}
	}
	working := st.Clone()
	ensureStateMaps(&working)
	if working.Namespace == "" {
		working.Namespace = req.Namespace
	}
	seeds := applySnapshots(&working, req.Snapshots, now)
	actions := propagateCascade(&working, seeds, now)
	pruneTerminals(&working, now)
	*st = working
	return &depgate.EvaluateUpstreamResp{Accepted: true, Actions: actions}
}

func validEvaluateRequest(st State, req depgate.EvaluateUpstreamReq) bool {
	if req.Namespace == "" || strings.TrimSpace(req.Namespace) != req.Namespace {
		return false
	}
	return st.Namespace == "" || st.Namespace == req.Namespace
}

func applySnapshots(st *State, snapshots []depgate.UpstreamSnapshot, now time.Time) []string {
	matched := make(map[string]struct{}, len(snapshots))
	for _, snapshot := range snapshots {
		node, ok := st.Nodes[snapshot.TaskID]
		if !ok || node.Generation != snapshot.Generation {
			continue
		}
		matched[snapshot.TaskID] = struct{}{}
		applyOneSnapshot(node, snapshot, now)
	}
	return sortedSetKeys(matched)
}

func applyOneSnapshot(node *NodeRecord, snapshot depgate.UpstreamSnapshot, now time.Time) {
	if node.Status.IsTerminal() {
		return
	}
	if snapshot.Status.IsTerminal() {
		applyTerminalSnapshot(node, snapshot, now)
		return
	}
	changed := node.Status != snapshot.Status || node.Ready != snapshot.Ready
	node.Status = snapshot.Status
	node.Ready = snapshot.Ready
	if snapshot.Ready && !node.EverReady {
		node.EverReady = true
		changed = true
	}
	if changed {
		node.UpdatedAt = now
	}
}

func applyTerminalSnapshot(node *NodeRecord, snapshot depgate.UpstreamSnapshot, now time.Time) {
	node.Status = snapshot.Status
	node.Ready = false
	node.UpdatedAt = now
	if node.GateState != gateWaiting {
		return
	}
	if snapshot.Status == model.TaskStatusSucceeded {
		node.GateState = gateReleased
		return
	}
	node.GateState = gateFailed
}

func propagateCascade(st *State, seeds []string, now time.Time) []depgate.GateAction {
	frontier := sortedUniqueStrings(seeds)
	actions := make([]depgate.GateAction, 0)
	for len(frontier) > 0 {
		next := make(map[string]struct{})
		for _, upstreamID := range frontier {
			propagateFromUpstream(st, upstreamID, now, next, &actions)
		}
		frontier = sortedSetKeys(next)
	}
	return actions
}

func propagateFromUpstream(
	st *State,
	upstreamID string,
	now time.Time,
	next map[string]struct{},
	actions *[]depgate.GateAction,
) {
	for _, downstreamID := range sortedUniqueStrings(st.ReverseEdges[upstreamID]) {
		downstream := st.Nodes[downstreamID]
		if downstream == nil || downstream.GateState != gateWaiting {
			continue
		}
		action, transitioned := evaluateDependent(st, downstream, now)
		if !transitioned {
			continue
		}
		next[downstreamID] = struct{}{}
		if action != nil {
			*actions = append(*actions, *action)
		}
	}
}

func evaluateDependent(st *State, node *NodeRecord, now time.Time) (*depgate.GateAction, bool) {
	allSatisfied := true
	failPolicy := model.UpstreamFailurePolicy("")
	for i := range node.Deps {
		edge := &node.Deps[i]
		upstream := st.Nodes[edge.UpstreamTaskID]
		if upstream == nil {
			allSatisfied = false
			continue
		}
		satisfied, failed, policy := evaluateEdge(edge, upstream)
		if failed {
			allSatisfied = false
			if failPolicy == "" || policy == model.UpstreamFailFail {
				failPolicy = policy
			}
			continue
		}
		if satisfied {
			edge.Satisfied = true
			continue
		}
		allSatisfied = false
	}
	if failPolicy != "" {
		return failDependent(node, failPolicy, now), true
	}
	if !allSatisfied {
		return nil, false
	}
	node.GateState = gateReleased
	node.UpdatedAt = now
	return &depgate.GateAction{
		Kind:             depgate.ActionKindRelease,
		DownstreamTaskID: node.TaskID,
		Generation:       node.Generation,
	}, true
}

func failDependent(node *NodeRecord, policy model.UpstreamFailurePolicy, now time.Time) *depgate.GateAction {
	node.GateState = gateFailed
	node.Ready = false
	if policy == model.UpstreamFailFail {
		node.Status = model.TaskStatusFailed
	} else {
		node.Status = model.TaskStatusCanceled
	}
	node.UpdatedAt = now
	return &depgate.GateAction{
		Kind:             depgate.ActionKindFail,
		DownstreamTaskID: node.TaskID,
		Generation:       node.Generation,
		Policy:           policy,
	}
}

func evaluateEdge(edge *DepEdge, upstream *NodeRecord) (satisfied, failed bool, policy model.UpstreamFailurePolicy) {
	if edge.Satisfied {
		return true, false, ""
	}
	policy = edge.OnUpstreamFail
	if policy == "" {
		policy = model.UpstreamFailCancel
	}
	switch edge.Condition {
	case model.DepOnSucceeded:
		return evaluateSucceededEdge(upstream, policy)
	case model.DepOnReady:
		return evaluateReadyEdge(upstream, policy)
	case model.DepOnCompleted:
		return upstream.Status.IsTerminal(), false, ""
	default:
		return false, false, ""
	}
}

func evaluateSucceededEdge(upstream *NodeRecord, policy model.UpstreamFailurePolicy) (bool, bool, model.UpstreamFailurePolicy) {
	switch upstream.Status {
	case model.TaskStatusSucceeded:
		return true, false, ""
	case model.TaskStatusFailed, model.TaskStatusCanceled:
		return false, true, policy
	default:
		return false, false, ""
	}
}

func evaluateReadyEdge(upstream *NodeRecord, policy model.UpstreamFailurePolicy) (bool, bool, model.UpstreamFailurePolicy) {
	if upstream.Ready || upstream.EverReady {
		return true, false, ""
	}
	if upstream.Status.IsTerminal() {
		return false, true, policy
	}
	return false, false, ""
}

func pruneTerminals(st *State, now time.Time) {
	pinned := pinnedUpstreams(st)
	threshold := now.Add(-depgate.TerminalRetentionTTL)
	expired := make([]string, 0)
	for _, id := range sortedNodeIDs(st.Nodes) {
		node := st.Nodes[id]
		if !prunableTerminal(node) || pinned[id] {
			continue
		}
		if node.UpdatedAt.Before(threshold) {
			expired = append(expired, id)
		}
	}
	for _, id := range expired {
		removeNodeFromState(st, id)
	}
	pruneTerminalCapacity(st, pinned)
}

func pinnedUpstreams(st *State) map[string]bool {
	pinned := make(map[string]bool)
	for _, id := range sortedNodeIDs(st.Nodes) {
		node := st.Nodes[id]
		if node == nil || node.GateState != gateWaiting {
			continue
		}
		for _, dep := range node.Deps {
			pinned[dep.UpstreamTaskID] = true
		}
	}
	return pinned
}

func prunableTerminal(node *NodeRecord) bool {
	return node != nil && node.Status.IsTerminal() && node.GateState != gateWaiting
}

type pruneCandidate struct {
	id      string
	updated time.Time
}

func pruneTerminalCapacity(st *State, pinned map[string]bool) {
	terminalCount := 0
	for _, node := range st.Nodes {
		if node != nil && node.Status.IsTerminal() {
			terminalCount++
		}
	}
	if terminalCount <= depgate.MaxRetainedTerminalNodes {
		return
	}
	candidates := make([]pruneCandidate, 0)
	for _, id := range sortedNodeIDs(st.Nodes) {
		node := st.Nodes[id]
		if !prunableTerminal(node) || pinned[id] {
			continue
		}
		candidates = append(candidates, pruneCandidate{id: id, updated: node.UpdatedAt})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].updated.Equal(candidates[j].updated) {
			return candidates[i].updated.Before(candidates[j].updated)
		}
		return candidates[i].id < candidates[j].id
	})
	for _, candidate := range candidates {
		if terminalCount <= depgate.MaxRetainedTerminalNodes {
			break
		}
		removeNodeFromState(st, candidate.id)
		terminalCount--
	}
}

func sortedSetKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
