// Package domain defines the dependency gate graph and its pure operations.
package domain

import (
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/lonegunmanb/sofa/nib/model"
)

type State struct {
	Namespace    string
	Nodes        map[string]*NodeRecord
	ReverseEdges map[string][]string
}

type NodeRecord struct {
	TaskID     string
	Generation uint64
	Status     model.TaskStatus
	Ready      bool
	EverReady  bool
	GateState  string
	Deps       []DepEdge
	UpdatedAt  time.Time
}

type DepEdge struct {
	UpstreamTaskID string
	Condition      model.TaskDependencyCondition
	OnUpstreamFail model.UpstreamFailurePolicy
	Satisfied      bool
}

const (
	gateRoot     = "root"
	gateWaiting  = "waiting"
	gateReleased = "released"
	gateFailed   = "failed"
)

// Clone returns a deep copy of the graph so an abandoned turn cannot mutate
// the committed state through aliased maps or slices.
func (s State) Clone() State {
	out := State{Namespace: s.Namespace}
	if s.Nodes != nil {
		out.Nodes = make(map[string]*NodeRecord, len(s.Nodes))
		for id, node := range s.Nodes {
			if node == nil {
				out.Nodes[id] = nil
				continue
			}
			copied := *node
			copied.Deps = slices.Clone(node.Deps)
			out.Nodes[id] = &copied
		}
	}
	if s.ReverseEdges != nil {
		out.ReverseEdges = make(map[string][]string, len(s.ReverseEdges))
		for upstream, downs := range s.ReverseEdges {
			out.ReverseEdges[upstream] = slices.Clone(downs)
		}
	}
	return out
}

// CheckInvariants validates the full persisted graph before it is committed.
func CheckInvariants(st State) error {
	if err := checkReverseEdges(st); err != nil {
		return err
	}
	for _, id := range sortedNodeIDs(st.Nodes) {
		node := st.Nodes[id]
		if node == nil {
			return fmt.Errorf("depgate: node %q is nil", id)
		}
		if err := checkNodeInvariants(st, id, node); err != nil {
			return err
		}
	}
	return nil
}

func checkNodeInvariants(st State, id string, node *NodeRecord) error {
	if node.Ready && !node.EverReady {
		return fmt.Errorf("depgate: node %q is ready without the readiness latch", id)
	}
	if node.Status.IsTerminal() && node.GateState == gateWaiting {
		return fmt.Errorf("depgate: terminal node %q cannot remain waiting", id)
	}
	if node.GateState == gateFailed && !node.Status.IsTerminal() {
		return fmt.Errorf("depgate: failed node %q must carry a terminal status", id)
	}
	if node.GateState == gateRoot && len(node.Deps) > 0 {
		return fmt.Errorf("depgate: root node %q cannot carry dependencies", id)
	}
	if node.GateState == gateReleased {
		if err := checkReleasedNode(st, id, node); err != nil {
			return err
		}
	}
	return checkReadyDepLatch(st, id, node)
}

func checkReleasedNode(st State, id string, node *NodeRecord) error {
	for _, dep := range node.Deps {
		if node.Status != model.TaskStatusSucceeded && !dep.Satisfied {
			return fmt.Errorf("depgate: node %q released before dependency %q was satisfied", id, dep.UpstreamTaskID)
		}
		if !dep.Satisfied {
			continue
		}
		upstream := st.Nodes[dep.UpstreamTaskID]
		if upstream == nil {
			continue
		}
		if err := checkSatisfiedCondition(dep, upstream); err != nil {
			return fmt.Errorf("depgate: node %q: %w", id, err)
		}
	}
	return nil
}

func checkSatisfiedCondition(dep DepEdge, upstream *NodeRecord) error {
	switch dep.Condition {
	case model.DepOnSucceeded:
		if upstream.Status != model.TaskStatusSucceeded {
			return fmt.Errorf("premature on_succeeded release on upstream %q", dep.UpstreamTaskID)
		}
	case model.DepOnReady:
		if !upstream.Ready && !upstream.EverReady {
			return fmt.Errorf("premature on_ready release on upstream %q", dep.UpstreamTaskID)
		}
	case model.DepOnCompleted:
		if !upstream.Status.IsTerminal() {
			return fmt.Errorf("premature on_completed release on upstream %q", dep.UpstreamTaskID)
		}
	default:
		return fmt.Errorf("unsupported dependency condition %q", dep.Condition)
	}
	return nil
}

func checkReadyDepLatch(st State, id string, node *NodeRecord) error {
	for _, dep := range node.Deps {
		if dep.Condition != model.DepOnReady || !dep.Satisfied {
			continue
		}
		upstream := st.Nodes[dep.UpstreamTaskID]
		if upstream != nil && !upstream.Ready && !upstream.EverReady {
			return fmt.Errorf("depgate: node %q latched on_ready without upstream %q readiness", id, dep.UpstreamTaskID)
		}
	}
	return nil
}

func checkReverseEdges(st State) error {
	for _, upstream := range sortedReverseKeys(st.ReverseEdges) {
		downs := st.ReverseEdges[upstream]
		seen := make(map[string]struct{}, len(downs))
		for _, downstream := range downs {
			if _, duplicate := seen[downstream]; duplicate {
				return fmt.Errorf("depgate: duplicate reverse edge %q -> %q", upstream, downstream)
			}
			seen[downstream] = struct{}{}
			downNode := st.Nodes[downstream]
			if downNode == nil {
				return fmt.Errorf("depgate: reverse edge %q names missing downstream %q", upstream, downstream)
			}
			if _, ok := st.Nodes[upstream]; !ok {
				return fmt.Errorf("depgate: reverse edge names missing upstream %q", upstream)
			}
			if !hasUpstreamDep(downNode, upstream) {
				return fmt.Errorf("depgate: spurious reverse edge %q -> %q", upstream, downstream)
			}
		}
	}
	for _, id := range sortedNodeIDs(st.Nodes) {
		node := st.Nodes[id]
		for _, dep := range node.Deps {
			if _, ok := st.Nodes[dep.UpstreamTaskID]; !ok {
				continue
			}
			if !containsString(st.ReverseEdges[dep.UpstreamTaskID], id) {
				return fmt.Errorf("depgate: node %q is missing reverse edge from upstream %q", id, dep.UpstreamTaskID)
			}
		}
	}
	return nil
}

func hasUpstreamDep(node *NodeRecord, upstream string) bool {
	for _, dep := range node.Deps {
		if dep.UpstreamTaskID == upstream {
			return true
		}
	}
	return false
}

func sortedNodeIDs(nodes map[string]*NodeRecord) []string {
	ids := make([]string, 0, len(nodes))
	for id := range nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func sortedReverseKeys(edges map[string][]string) []string {
	keys := make([]string, 0, len(edges))
	for key := range edges {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedUniqueStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, value := range in {
		if !containsString(out, value) {
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

func containsString(list []string, target string) bool {
	for _, value := range list {
		if value == target {
			return true
		}
	}
	return false
}

func ensureStateMaps(st *State) {
	if st.Nodes == nil {
		st.Nodes = make(map[string]*NodeRecord)
	}
	if st.ReverseEdges == nil {
		st.ReverseEdges = make(map[string][]string)
	}
}

func addReverseEdge(st *State, upstream, downstream string) {
	ensureStateMaps(st)
	if containsString(st.ReverseEdges[upstream], downstream) {
		return
	}
	list := append([]string(nil), st.ReverseEdges[upstream]...)
	list = append(list, downstream)
	sort.Strings(list)
	st.ReverseEdges[upstream] = list
}

func removeReverseEdge(st *State, upstream, downstream string) {
	list, ok := st.ReverseEdges[upstream]
	if !ok {
		return
	}
	filtered := make([]string, 0, len(list))
	for _, value := range list {
		if value != downstream {
			filtered = append(filtered, value)
		}
	}
	if len(filtered) == 0 {
		delete(st.ReverseEdges, upstream)
		return
	}
	st.ReverseEdges[upstream] = filtered
}

func removeNodeFromState(st *State, id string) {
	node := st.Nodes[id]
	if node == nil {
		return
	}
	for _, dep := range node.Deps {
		removeReverseEdge(st, dep.UpstreamTaskID, id)
	}
	delete(st.Nodes, id)
	delete(st.ReverseEdges, id)
}

func sameDeps(existing []DepEdge, requested []model.TaskDependency) bool {
	if len(existing) != len(requested) {
		return false
	}
	left := make([]string, 0, len(existing))
	for _, dep := range existing {
		left = append(left, depSignature(dep.UpstreamTaskID, dep.Condition, dep.OnUpstreamFail))
	}
	right := make([]string, 0, len(requested))
	for _, dep := range requested {
		right = append(right, depSignature(dep.TaskID, dep.Condition, dep.EffectiveOnUpstreamFail()))
	}
	sort.Strings(left)
	sort.Strings(right)
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func depSignature(taskID string, condition model.TaskDependencyCondition, policy model.UpstreamFailurePolicy) string {
	return taskID + "\x00" + string(condition) + "\x00" + string(policy)
}
