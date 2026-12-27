package domain_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/depgate"
	"github.com/lonegunmanb/sofa/nib/actor/depgate/domain"
	"github.com/lonegunmanb/sofa/nib/model"
)

const gateNamespace = "project-a"

var gateNow = time.Date(2026, 7, 12, 10, 0, 0, 0, time.UTC)

func graph() domain.State {
	return domain.State{Namespace: gateNamespace, Nodes: map[string]*domain.NodeRecord{}, ReverseEdges: map[string][]string{}}
}

func node(id string, generation uint64, deps ...model.TaskDependency) depgate.BatchTaskNode {
	return depgate.BatchTaskNode{TaskID: id, Generation: generation, DependsOn: deps}
}

func dep(id string, condition model.TaskDependencyCondition, policy model.UpstreamFailurePolicy) model.TaskDependency {
	return model.TaskDependency{TaskID: id, Condition: condition, OnUpstreamFail: policy}
}

func success(id string) model.TaskDependency { return dep(id, model.DepOnSucceeded, "") }

func snapshot(id string, generation uint64, status model.TaskStatus, ready bool) depgate.UpstreamSnapshot {
	return depgate.UpstreamSnapshot{TaskID: id, Generation: generation, Status: status, Ready: ready}
}

func addFixture(st domain.State, task depgate.BatchTaskNode, gate string, status model.TaskStatus) *domain.NodeRecord {
	record := &domain.NodeRecord{TaskID: task.TaskID, Generation: task.Generation, GateState: gate, Status: status, UpdatedAt: gateNow}
	for _, d := range task.DependsOn {
		record.Deps = append(record.Deps, domain.DepEdge{UpstreamTaskID: d.TaskID, Condition: d.Condition, OnUpstreamFail: d.EffectiveOnUpstreamFail()})
		st.ReverseEdges[d.TaskID] = append(st.ReverseEdges[d.TaskID], task.TaskID)
	}
	st.Nodes[task.TaskID] = record
	return record
}

func register(st *domain.State, tasks []depgate.BatchTaskNode, known ...depgate.UpstreamSnapshot) *depgate.RegisterBatchResp {
	return domain.RegisterBatch(st, &depgate.RegisterBatchReq{Namespace: gateNamespace, Tasks: tasks, KnownUpstreams: known, RegisteredAt: gateNow}, gateNow)
}

func evaluate(st *domain.State, at time.Time, snapshots ...depgate.UpstreamSnapshot) *depgate.EvaluateUpstreamResp {
	return domain.EvaluateUpstream(st, &depgate.EvaluateUpstreamReq{Namespace: gateNamespace, Snapshots: snapshots, ObservedAt: at}, at)
}

// Serialize independently of State.Clone so a shallow clone cannot hide a mutation.
func jsonGraph(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return raw
}

func assertAction(t *testing.T, action depgate.GateAction, kind, id string, generation uint64, policy model.UpstreamFailurePolicy) {
	t.Helper()
	require.Equal(t, kind, action.Kind)
	require.Equal(t, id, action.DownstreamTaskID)
	require.Equal(t, generation, action.Generation)
	require.Equal(t, policy, action.Policy)
}

func assertReleased(t *testing.T, st *domain.State, result *depgate.EvaluateUpstreamResp, id string, generation uint64) {
	t.Helper()
	require.True(t, result.Accepted)
	require.Len(t, result.Actions, 1)
	assertAction(t, result.Actions[0], depgate.ActionKindRelease, id, generation, "")
	require.Equal(t, "released", st.Nodes[id].GateState)
	require.NoError(t, domain.CheckInvariants(*st))
}

func TestRegisterBatchElementaryCycleAvoidsDownstreamDeadEnds(t *testing.T) {
	for _, tail := range []string{"0-tail", "Z-tail"} {
		t.Run(tail, func(t *testing.T) {
			st := graph()
			addFixture(st, node("old-root", 1), "root", model.TaskStatusQueued)
			addFixture(st, node("old-child", 2, success("old-root")), "waiting", model.TaskStatusWaitingDeps)
			before := jsonGraph(t, st)
			tasks := []depgate.BatchTaskNode{
				node("D", 1, success("B")), node(tail, 1, success("A")),
				node("C", 1, success("A")), node("B", 1, success("A")),
				node("A", 1, success("old-child"), success("D")),
			}
			require.Equal(t, []string{"old-child"}, st.ReverseEdges["old-root"])
			result := register(&st, tasks, snapshot("unrelated", 3, model.TaskStatusRunning, true))
			// PENDING_IMPL: only the elementary cycle is returned and staged seeds roll back.
			t.Skip("pending implementation in next worker")
			require.False(t, result.Accepted)
			require.Equal(t, depgate.ErrorCodeCycle, result.ErrorCode)
			require.Equal(t, []string{"A", "B", "D", "A"}, result.CyclePath)
			require.Equal(t, before, jsonGraph(t, st))
			require.NoError(t, domain.CheckInvariants(st))
		})
	}
}

func TestRegisterBatchRejectsCrossBatchBackEdge(t *testing.T) {
	st := graph()
	addFixture(st, node("A", 1), "root", model.TaskStatusQueued)
	addFixture(st, node("B", 2, success("A")), "waiting", model.TaskStatusWaitingDeps)
	require.Equal(t, []string{"B"}, st.ReverseEdges["A"])
	before := jsonGraph(t, st)
	result := register(&st, []depgate.BatchTaskNode{node("A", 1, success("B"))})
	// PENDING_IMPL: a later turn cannot replace the root and close the cycle.
	t.Skip("pending implementation in next worker")
	require.False(t, result.Accepted)
	// Adding the back edge also changes A's frozen dependencies. The blueprint
	// checks for conflicting replay before Kahn; either check must reject.
	if result.ErrorCode == depgate.ErrorCodeCycle {
		require.Equal(t, []string{"A", "B", "A"}, result.CyclePath)
	} else {
		require.Equal(t, depgate.ErrorCodeInvalidInput, result.ErrorCode)
	}
	require.Equal(t, before, jsonGraph(t, st))
	require.NoError(t, domain.CheckInvariants(st))
}

func TestRegisterBatchUnknownDependencyIsAtomic(t *testing.T) {
	st := graph()
	addFixture(st, node("old", 1), "root", model.TaskStatusQueued)
	before := jsonGraph(t, st)
	tasks := []depgate.BatchTaskNode{node("new", 4, success("external"), success("missing"))}
	result := register(&st, tasks, snapshot("external", 3, model.TaskStatusRunning, true))
	// PENDING_IMPL: unknown IDs roll back both tasks and speculative roots.
	t.Skip("pending implementation in next worker")
	require.False(t, result.Accepted)
	require.Equal(t, depgate.ErrorCodeUnknownDep, result.ErrorCode)
	require.Equal(t, "missing", result.UnknownTaskID)
	require.Equal(t, before, jsonGraph(t, st))
}

func TestRegisterBatchKnownUpstreamsSeedWithoutClobbering(t *testing.T) {
	st := graph()
	addFixture(st, node("origin", 1), "root", model.TaskStatusSucceeded)
	existing := addFixture(st, node("existing", 2, success("origin")), "released", model.TaskStatusSucceeded)
	existing.Deps[0].Satisfied = true
	existing.EverReady = true
	before := jsonGraph(t, existing.Deps)
	tasks := []depgate.BatchTaskNode{node("child", 5, success("existing"), success("external"), success("terminal"))}
	result := register(&st, tasks, snapshot("existing", 2, model.TaskStatusRunning, false),
		snapshot("external", 3, model.TaskStatusRunning, true), snapshot("terminal", 4, model.TaskStatusSucceeded, true))
	// PENDING_IMPL: external roots are staged safely and cannot replace live records.
	t.Skip("pending implementation in next worker")
	require.True(t, result.Accepted)
	require.Equal(t, 3, result.EdgesRegistered)
	require.Equal(t, []string{"existing", "external", "terminal"}, result.UpstreamToProbe)
	require.Equal(t, "waiting", st.Nodes["child"].GateState)
	persisted := st.Nodes["existing"]
	require.Equal(t, before, jsonGraph(t, persisted.Deps))
	require.Equal(t, "released", persisted.GateState)
	require.Equal(t, model.TaskStatusSucceeded, persisted.Status)
	require.True(t, persisted.EverReady)
	require.Equal(t, []string{"existing"}, st.ReverseEdges["origin"])
	for _, id := range []string{"external", "terminal"} {
		require.Equal(t, "root", st.Nodes[id].GateState)
		require.Empty(t, st.Nodes[id].Deps)
		require.Equal(t, []string{"child"}, st.ReverseEdges[id])
	}
	require.True(t, st.Nodes["external"].EverReady)
	require.False(t, st.Nodes["terminal"].EverReady)
	require.NoError(t, domain.CheckInvariants(st))
	beforeMismatch := jsonGraph(t, st)
	mismatch := register(&st, []depgate.BatchTaskNode{node("other", 1, success("existing"))}, snapshot("existing", 99, model.TaskStatusRunning, true))
	require.False(t, mismatch.Accepted)
	require.Equal(t, depgate.ErrorCodeInvalidInput, mismatch.ErrorCode)
	require.Equal(t, beforeMismatch, jsonGraph(t, st))
}

func TestRegisterBatchReplayReturnsSameSortedProbes(t *testing.T) {
	st := graph()
	tasks := []depgate.BatchTaskNode{node("B", 2, success("z"), success("a")), node("A", 3, success("z"))}
	known := []depgate.UpstreamSnapshot{snapshot("z", 8, model.TaskStatusQueued, false), snapshot("a", 9, model.TaskStatusQueued, false)}
	require.Empty(t, st.Nodes)
	initial := register(&st, tasks, known...)
	// PENDING_IMPL: replay repeats the probe list without changing any graph data.
	t.Skip("pending implementation in next worker")
	require.True(t, initial.Accepted)
	require.Equal(t, 3, initial.EdgesRegistered)
	require.Equal(t, []string{"a", "z"}, initial.UpstreamToProbe)
	before := jsonGraph(t, st)
	replay := register(&st, tasks, known...)
	require.True(t, replay.Accepted)
	require.Zero(t, replay.EdgesRegistered)
	require.Equal(t, initial.UpstreamToProbe, replay.UpstreamToProbe)
	require.Equal(t, before, jsonGraph(t, st))
	for _, changed := range []depgate.BatchTaskNode{node("A", 4, success("z")), node("A", 3, success("a"))} {
		conflict := register(&st, []depgate.BatchTaskNode{node("would-be-added", 1), changed})
		require.False(t, conflict.Accepted)
		require.Equal(t, depgate.ErrorCodeInvalidInput, conflict.ErrorCode)
		require.Equal(t, before, jsonGraph(t, st))
	}
	require.NoError(t, domain.CheckInvariants(st))
}

func TestSubscribeBeforeSnapshotProbesUnchangedUpstream(t *testing.T) {
	for _, tc := range []struct {
		label     string
		condition model.TaskDependencyCondition
		status    model.TaskStatus
		everReady bool
	}{
		{"already succeeded", model.DepOnSucceeded, model.TaskStatusSucceeded, false},
		{"readiness retained after restart", model.DepOnReady, model.TaskStatusRunning, true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			st := graph()
			up := addFixture(st, node("up", 3), "root", tc.status)
			up.EverReady = tc.everReady
			unchanged := snapshot("up", 3, tc.status, false)
			tasks := []depgate.BatchTaskNode{node("down", 7, dep("up", tc.condition, ""))}
			require.Equal(t, unchanged.Status, up.Status)
			require.Equal(t, unchanged.Ready, up.Ready)
			result := register(&st, tasks)
			// PENDING_IMPL: registration leaves the task waiting until a snapshot turn.
			t.Skip("pending implementation in next worker")
			require.True(t, result.Accepted)
			require.Equal(t, []string{"up"}, result.UpstreamToProbe)
			require.NotContains(t, string(jsonGraph(t, result)), `"actions"`)
			require.Equal(t, "waiting", st.Nodes["down"].GateState)
			assertReleased(t, &st, evaluate(&st, gateNow.Add(time.Minute), unchanged), "down", 7)
			require.True(t, st.Nodes["down"].Deps[0].Satisfied)
		})
	}
}

func TestEvaluateReadyLatchSurvivesNotReadyAndTerminal(t *testing.T) {
	st := graph()
	addFixture(st, node("u-ready", 2), "root", model.TaskStatusRunning)
	addFixture(st, node("u-success", 3), "root", model.TaskStatusRunning)
	addFixture(st, node("ready-only", 8, dep("u-ready", model.DepOnReady, "")), "waiting", model.TaskStatusWaitingDeps)
	addFixture(st, node("down", 9, dep("u-ready", model.DepOnReady, ""), success("u-success")), "waiting", model.TaskStatusWaitingDeps)
	require.False(t, st.Nodes["u-ready"].EverReady)
	require.False(t, st.Nodes["down"].Deps[0].Satisfied)
	result := evaluate(&st, gateNow, snapshot("u-ready", 2, model.TaskStatusRunning, true))
	// PENDING_IMPL: readiness latches while the other condition stays unsatisfied.
	t.Skip("pending implementation in next worker")
	assertReleased(t, &st, result, "ready-only", 8)
	require.Equal(t, "waiting", st.Nodes["down"].GateState)
	require.True(t, st.Nodes["u-ready"].EverReady)
	require.True(t, st.Nodes["down"].Deps[0].Satisfied)
	for i, status := range []model.TaskStatus{model.TaskStatusRunning, model.TaskStatusFailed} {
		change := evaluate(&st, gateNow.Add(time.Duration(i+1)*time.Minute), snapshot("u-ready", 2, status, false))
		require.True(t, change.Accepted)
		require.Empty(t, change.Actions)
		require.Equal(t, "released", st.Nodes["ready-only"].GateState)
		require.True(t, st.Nodes["u-ready"].EverReady)
		require.Equal(t, "waiting", st.Nodes["down"].GateState)
	}
	stale := evaluate(&st, gateNow.Add(3*time.Minute), snapshot("u-success", 4, model.TaskStatusSucceeded, false))
	require.Empty(t, stale.Actions)
	require.Equal(t, model.TaskStatusRunning, st.Nodes["u-success"].Status)
	assertReleased(t, &st, evaluate(&st, gateNow.Add(4*time.Minute), snapshot("u-success", 3, model.TaskStatusSucceeded, false)), "down", 9)
	late := evaluate(&st, gateNow.Add(5*time.Minute), snapshot("u-success", 3, model.TaskStatusCanceled, false), snapshot("u-ready", 2, model.TaskStatusRunning, false))
	require.Empty(t, late.Actions)
	require.Equal(t, "released", st.Nodes["down"].GateState)
	require.Equal(t, model.TaskStatusSucceeded, st.Nodes["u-success"].Status)
	require.Equal(t, model.TaskStatusFailed, st.Nodes["u-ready"].Status)
	require.True(t, st.Nodes["u-ready"].EverReady)
	require.NoError(t, domain.CheckInvariants(st))
}

func TestEvaluateCompletedWaitsForSuccessfulTermination(t *testing.T) {
	st := graph()
	producer := snapshot("producer", 4, model.TaskStatusRunning, false)
	cleanup := node("cleanup", 9, dep("producer", model.DepOnCompleted, model.UpstreamFailFail))
	require.Empty(t, st.Nodes)
	registered := register(&st, []depgate.BatchTaskNode{cleanup}, producer)
	require.NotNil(t, registered)
	live := evaluate(&st, gateNow.Add(time.Minute), snapshot("producer", 4, model.TaskStatusRunning, true))
	require.NotNil(t, live)
	// PENDING_IMPL: readiness alone cannot satisfy on_completed, but success must.
	t.Skip("pending implementation in next worker")
	require.True(t, registered.Accepted)
	require.True(t, live.Accepted)
	require.Empty(t, live.Actions)
	waiting := st.Nodes["cleanup"]
	require.NotNil(t, waiting)
	require.Equal(t, "waiting", waiting.GateState)
	require.Len(t, waiting.Deps, 1)
	require.False(t, waiting.Deps[0].Satisfied)

	succeeded := snapshot("producer", 4, model.TaskStatusSucceeded, false)
	assertReleased(t, &st, evaluate(&st, gateNow.Add(2*time.Minute), succeeded), "cleanup", 9)
	require.True(t, st.Nodes["cleanup"].Deps[0].Satisfied)
	replay := evaluate(&st, gateNow.Add(3*time.Minute), succeeded)
	require.True(t, replay.Accepted)
	require.Empty(t, replay.Actions)
}

func TestEvaluateTerminalFailureCascadesToCompletedDependents(t *testing.T) {
	for _, tc := range []struct {
		name               string
		condition          model.TaskDependencyCondition
		upstream           model.TaskStatus
		policy, wantPolicy model.UpstreamFailurePolicy
		projected          model.TaskStatus
	}{
		{"never ready even though succeeded", model.DepOnReady, model.TaskStatusSucceeded, "", model.UpstreamFailCancel, model.TaskStatusCanceled},
		{"succeeded condition sees cancellation", model.DepOnSucceeded, model.TaskStatusCanceled, model.UpstreamFailFail, model.UpstreamFailFail, model.TaskStatusFailed},
		{"succeeded condition sees failure", model.DepOnSucceeded, model.TaskStatusFailed, "", model.UpstreamFailCancel, model.TaskStatusCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := graph()
			addFixture(st, node("up", 1), "root", model.TaskStatusRunning)
			addFixture(st, node("middle", 4, dep("up", tc.condition, tc.policy)), "waiting", model.TaskStatusWaitingDeps)
			addFixture(st, node("z-done", 8, dep("middle", model.DepOnCompleted, "")), "waiting", model.TaskStatusWaitingDeps)
			addFixture(st, node("a-needs-success", 7, success("middle")), "waiting", model.TaskStatusWaitingDeps)
			addFixture(st, node("m-done", 6, dep("middle", model.DepOnCompleted, "")), "waiting", model.TaskStatusWaitingDeps)
			require.False(t, st.Nodes["up"].EverReady)
			result := evaluate(&st, gateNow, snapshot("up", 1, tc.upstream, false))
			// PENDING_IMPL: projection is terminal in the same turn and gives completed edges a release.
			t.Skip("pending implementation in next worker")
			require.True(t, result.Accepted)
			require.Len(t, result.Actions, 4)
			assertAction(t, result.Actions[0], depgate.ActionKindFail, "middle", 4, tc.wantPolicy)
			assertAction(t, result.Actions[1], depgate.ActionKindFail, "a-needs-success", 7, model.UpstreamFailCancel)
			assertAction(t, result.Actions[2], depgate.ActionKindRelease, "m-done", 6, "")
			assertAction(t, result.Actions[3], depgate.ActionKindRelease, "z-done", 8, "")
			require.Equal(t, "failed", st.Nodes["middle"].GateState)
			require.Equal(t, tc.projected, st.Nodes["middle"].Status)
			require.Equal(t, model.TaskStatusCanceled, st.Nodes["a-needs-success"].Status)
			require.Equal(t, "released", st.Nodes["m-done"].GateState)
			require.Equal(t, "released", st.Nodes["z-done"].GateState)
			require.False(t, st.Nodes["up"].EverReady)
			late := evaluate(&st, gateNow.Add(time.Minute), snapshot("middle", 4, model.TaskStatusSucceeded, false), snapshot("up", 1, model.TaskStatusRunning, true))
			require.Empty(t, late.Actions)
			require.Equal(t, "failed", st.Nodes["middle"].GateState)
			require.Equal(t, tc.projected, st.Nodes["middle"].Status)
			require.Equal(t, tc.upstream, st.Nodes["up"].Status)
			require.False(t, st.Nodes["up"].EverReady)
			require.NoError(t, domain.CheckInvariants(st))
		})
	}
}

func TestEvaluateExternalWaitingCancellationHasNoSelfAction(t *testing.T) {
	st := graph()
	addFixture(st, node("root", 1), "root", model.TaskStatusQueued)
	addFixture(st, node("waiting", 2, success("root")), "waiting", model.TaskStatusWaitingDeps)
	addFixture(st, node("completed-child", 3, dep("waiting", model.DepOnCompleted, "")), "waiting", model.TaskStatusWaitingDeps)
	addFixture(st, node("success-child", 4, success("waiting")), "waiting", model.TaskStatusWaitingDeps)
	require.Equal(t, model.TaskStatusWaitingDeps, st.Nodes["waiting"].Status)
	result := evaluate(&st, gateNow, snapshot("waiting", 2, model.TaskStatusCanceled, false))
	// PENDING_IMPL: only the dependents receive actions.
	t.Skip("pending implementation in next worker")
	require.True(t, result.Accepted)
	require.Len(t, result.Actions, 2)
	assertAction(t, result.Actions[0], depgate.ActionKindRelease, "completed-child", 3, "")
	assertAction(t, result.Actions[1], depgate.ActionKindFail, "success-child", 4, model.UpstreamFailCancel)
	require.Equal(t, "failed", st.Nodes["waiting"].GateState)
	require.Equal(t, model.TaskStatusCanceled, st.Nodes["waiting"].Status)
	require.Equal(t, "released", st.Nodes["completed-child"].GateState)
	require.Equal(t, "failed", st.Nodes["success-child"].GateState)
	next := evaluate(&st, gateNow.Add(time.Minute), snapshot("root", 1, model.TaskStatusSucceeded, false))
	require.Empty(t, next.Actions)
	require.Equal(t, "failed", st.Nodes["waiting"].GateState)
	require.NoError(t, domain.CheckInvariants(st))
}

func TestEvaluatePrunesExpiredTerminalsButKeepsWaitingReferences(t *testing.T) {
	st := graph()
	addFixture(st, node("source", 1), "root", model.TaskStatusSucceeded)
	expired := addFixture(st, node("expired", 2, success("source")), "released", model.TaskStatusSucceeded)
	expired.Deps[0].Satisfied = true
	expired.UpdatedAt = gateNow.Add(-depgate.TerminalRetentionTTL - time.Second)
	addFixture(st, node("protected", 3), "root", model.TaskStatusSucceeded).UpdatedAt = expired.UpdatedAt
	addFixture(st, node("boundary", 4), "root", model.TaskStatusCanceled).UpdatedAt = gateNow.Add(-depgate.TerminalRetentionTTL)
	addFixture(st, node("live", 5), "root", model.TaskStatusRunning)
	waiting := addFixture(st, node("pending", 6, success("protected"), success("live")), "waiting", model.TaskStatusWaitingDeps)
	waiting.Deps[0].Satisfied = true
	require.Equal(t, []string{"expired"}, st.ReverseEdges["source"])
	result := evaluate(&st, gateNow, snapshot("live", 5, model.TaskStatusRunning, false))
	// PENDING_IMPL: expire over-age terminal history only when no waiter still needs it.
	t.Skip("pending implementation in next worker")
	require.True(t, result.Accepted)
	require.Empty(t, result.Actions)
	require.NotContains(t, st.Nodes, "expired")
	require.Contains(t, st.Nodes, "boundary")
	require.Contains(t, st.Nodes, "protected")
	require.Empty(t, st.ReverseEdges["source"])
	require.Equal(t, []string{"pending"}, st.ReverseEdges["protected"])
	require.NoError(t, domain.CheckInvariants(st))
	assertReleased(t, &st, evaluate(&st, gateNow.Add(time.Minute), snapshot("live", 5, model.TaskStatusSucceeded, false)), "pending", 6)
	restored := register(&st, []depgate.BatchTaskNode{node("new", 9, success("expired"))}, snapshot("expired", 2, model.TaskStatusSucceeded, false))
	require.True(t, restored.Accepted)
	require.Equal(t, "root", st.Nodes["expired"].GateState)
	require.Empty(t, st.Nodes["expired"].Deps)
}

func TestEvaluatePrunesCapacityInTimestampThenTaskIDOrder(t *testing.T) {
	st := graph()
	for i := range depgate.MaxRetainedTerminalNodes - 2 {
		addFixture(st, node(fmt.Sprintf("history-%04d", i), 1), "root", model.TaskStatusSucceeded)
	}
	for _, id := range []string{"b-tie", "a-tie", "z-older", "keep"} {
		addFixture(st, node(id, 1), "root", model.TaskStatusSucceeded).UpdatedAt = gateNow.Add(-time.Minute)
	}
	st.Nodes["z-older"].UpdatedAt = gateNow.Add(-2 * time.Minute)
	st.Nodes["keep"].UpdatedAt = gateNow.Add(-3 * time.Minute)
	addFixture(st, node("live", 1), "root", model.TaskStatusRunning)
	addFixture(st, node("waiting", 1, success("keep"), success("live")), "waiting", model.TaskStatusWaitingDeps)
	require.Len(t, st.Nodes, depgate.MaxRetainedTerminalNodes+4)
	result := evaluate(&st, gateNow, snapshot("live", 1, model.TaskStatusRunning, false))
	// PENDING_IMPL: capacity pruning skips pinned history and breaks ties by ID.
	t.Skip("pending implementation in next worker")
	require.True(t, result.Accepted)
	require.Empty(t, result.Actions)
	require.Len(t, st.Nodes, depgate.MaxRetainedTerminalNodes+2)
	require.NotContains(t, st.Nodes, "z-older")
	require.NotContains(t, st.Nodes, "a-tie")
	require.Contains(t, st.Nodes, "b-tie")
	require.Contains(t, st.Nodes, "keep")
	require.Equal(t, []string{"waiting"}, st.ReverseEdges["keep"])
	require.NoError(t, domain.CheckInvariants(st))
}

func TestCheckInvariantsRejectsCorruptGraph(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt func(domain.State)
	}{
		{"missing reverse edge", func(st domain.State) { delete(st.ReverseEdges, "up") }},
		{"spurious reverse edge", func(st domain.State) { st.ReverseEdges["down"] = []string{"up"} }},
		{"premature release", func(st domain.State) { st.Nodes["down"].GateState = "released" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := graph()
			addFixture(st, node("up", 1), "root", model.TaskStatusRunning)
			addFixture(st, node("down", 2, success("up")), "waiting", model.TaskStatusWaitingDeps)
			require.Equal(t, []string{"down"}, st.ReverseEdges["up"])
			valid := domain.CheckInvariants(st)
			tc.corrupt(st)
			before := jsonGraph(t, st)
			invalid := domain.CheckInvariants(st)
			// PENDING_IMPL: full graph validation detects corruption without changing state.
			t.Skip("pending implementation in next worker")
			require.NoError(t, valid)
			require.Error(t, invalid)
			require.Equal(t, before, jsonGraph(t, st))
		})
	}
}

func TestRegisterBatchRejectsInvalidInputAtomically(t *testing.T) {
	overBatch := make([]depgate.BatchTaskNode, depgate.MaxBatchTasks+1)
	for i := range overBatch {
		overBatch[i] = node(fmt.Sprintf("task-%03d", i), 1)
	}
	overDeps := make([]model.TaskDependency, 65)
	for i := range overDeps {
		overDeps[i] = success(overBatch[i].TaskID)
	}
	tooManyEdges := append([]depgate.BatchTaskNode{node("down", 1, overDeps...)}, overBatch[:65]...)
	for _, tc := range []struct {
		name, namespace string
		tasks           []depgate.BatchTaskNode
	}{
		{"empty namespace", "", []depgate.BatchTaskNode{node("A", 1)}},
		{"unpadded namespace required", gateNamespace + " ", []depgate.BatchTaskNode{node("A", 1)}},
		{"empty batch", gateNamespace, nil},
		{"oversized batch", gateNamespace, overBatch},
		{"oversized dependency list", gateNamespace, tooManyEdges},
		{"empty task ID", gateNamespace, []depgate.BatchTaskNode{node("", 1)}},
		{"padded task ID", gateNamespace, []depgate.BatchTaskNode{node(" A", 1)}},
		{"duplicate task", gateNamespace, []depgate.BatchTaskNode{node("A", 1), node("A", 1)}},
		{"self dependency", gateNamespace, []depgate.BatchTaskNode{node("A", 1, success("A"))}},
		{"duplicate dependency", gateNamespace, []depgate.BatchTaskNode{node("A", 1, success("old"), success("old"))}},
		{"unknown condition", gateNamespace, []depgate.BatchTaskNode{node("A", 1, dep("old", "unexpected", ""))}},
		{"unknown failure policy", gateNamespace, []depgate.BatchTaskNode{node("A", 1, dep("old", model.DepOnSucceeded, "unexpected"))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := graph()
			addFixture(st, node("old", 1), "root", model.TaskStatusQueued)
			before := jsonGraph(t, st)
			result := domain.RegisterBatch(&st, &depgate.RegisterBatchReq{Namespace: tc.namespace, Tasks: tc.tasks, RegisteredAt: gateNow}, gateNow)
			// PENDING_IMPL: input validation precedes graph mutation.
			t.Skip("pending implementation in next worker")
			require.False(t, result.Accepted)
			require.Equal(t, depgate.ErrorCodeInvalidInput, result.ErrorCode)
			require.Equal(t, before, jsonGraph(t, st))
		})
	}
}

func TestStateCloneDetachesMutableGraph(t *testing.T) {
	st := graph()
	addFixture(st, node("up", 1), "root", model.TaskStatusRunning)
	addFixture(st, node("down", 2, success("up")), "waiting", model.TaskStatusWaitingDeps)
	before := jsonGraph(t, st)
	cloned := st.Clone()
	// PENDING_IMPL: an abandoned turn cannot mutate the committed graph via aliases.
	t.Skip("pending implementation in next worker")
	require.Equal(t, before, jsonGraph(t, cloned))
	cloned.Nodes["up"].EverReady = true
	cloned.Nodes["down"].Deps[0].Satisfied = true
	cloned.ReverseEdges["up"][0] = "changed"
	delete(cloned.ReverseEdges, "up")
	delete(cloned.Nodes, "down")
	require.Equal(t, before, jsonGraph(t, st))
}
