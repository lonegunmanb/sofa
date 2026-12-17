package run

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

const substrateTestSHA = "1111111111111111111111111111111111111111"

// substrateHooks is the minimal host stub of the pure substrate tests: it evaluates no HCL, it
// materializes every worker with a fixed, already-pinned upstream. That is enough to exercise the
// generic DAG planner without importing a single sofa-only package.
type substrateHooks struct {
	NoopRunHooks
	afterSteps []AfterStepSpec
}

func (substrateHooks) BuildEvalContext(context.Context, BuildEvalContextRequest) (*hcl.EvalContext, error) {
	return &hcl.EvalContext{}, nil
}

func (substrateHooks) EvalReadyWorker(_ context.Context, req EvalWorkerRequest) (WorkerConfig, error) {
	return substrateWorkerConfig(req.Node.Address), nil
}

func (substrateHooks) EvalDynamicWorkerList(_ context.Context, req EvalDynamicWorkerRequest) ([]DynamicWorkerItem, error) {
	names := []string{"a", "b", "c"}
	out := make([]DynamicWorkerItem, 0, len(names))
	for _, name := range names {
		out = append(out, DynamicWorkerItem{
			Name:   name,
			Config: substrateWorkerConfig(req.Node.Address + "[" + name + "]"),
			Value:  cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal(name)}),
		})
	}
	return out, nil
}

func (substrateHooks) EvalSerializedWorker(_ context.Context, req EvalSerializedWorkerRequest) (SerializedWorkerEval, error) {
	return SerializedWorkerEval{
		Address:   req.Node.Address,
		URL:       "https://example.com/repo.git",
		Ref:       "main",
		CommitSHA: substrateTestSHA,
		Workers: []DynamicWorkerItem{
			{Name: "s0", Config: substrateWorkerConfig(req.Node.Address + "[s0]")},
			{Name: "s1", Config: substrateWorkerConfig(req.Node.Address + "[s1]")},
		},
	}, nil
}

func (substrateHooks) EvalSerializedWorkerSlice(_ context.Context, req EvalSerializedWorkerSliceRequest) (WorkerConfig, bool, error) {
	return substrateWorkerConfig(req.Name), false, nil
}

func (substrateHooks) EvalMergeBase(_ context.Context, req EvalMergeRequest) (MergePolicy, error) {
	return MergePolicy{Name: req.Node.Address, SourceURL: "https://example.com/repo.git", SourcesKnown: true}, nil
}

func (substrateHooks) EvalModuleInputs(context.Context, EvalModuleRequest) (BoundModule, error) {
	return BoundModule{}, nil
}

func (substrateHooks) EvalPlanOutputs(context.Context, EvalPlanOutputsRequest) (map[string]cty.Value, error) {
	return nil, nil
}

func (h substrateHooks) EvalAfterChain(context.Context, EvalAfterChainRequest) ([]AfterStepSpec, error) {
	return h.afterSteps, nil
}

func (substrateHooks) EvalAfterStepConfig(context.Context, EvalAfterStepRequest) (cty.Value, error) {
	return cty.EmptyObjectVal, nil
}

func (substrateHooks) EvalAfterActionTolerations(context.Context, EvalAfterStepRequest) ([]string, error) {
	return nil, nil
}

func (substrateHooks) EvalPollTrapConfig(context.Context, EvalPollTrapRequest) (TrapConfig, error) {
	return TrapConfig{}, nil
}

func (substrateHooks) EvalPollTrapTolerations(context.Context, EvalPollTrapRequest) ([]string, error) {
	return nil, nil
}

func (substrateHooks) OverrideEffectiveEnvKeys(context.Context, EffectiveEnvKeysRequest) []string {
	return nil
}

func substrateWorkerConfig(address string) WorkerConfig {
	raw, _ := json.Marshal(map[string]any{"address": address, "model": "substrate-test"})
	return WorkerConfig{
		Raw:         raw,
		SourceURL:   "https://example.com/repo.git",
		UpstreamRef: "main",
		UpstreamSHA: substrateTestSHA,
	}
}

func substrateActor() *RunActor {
	return substrateActorWith(substrateHooks{})
}

func substrateActorWith(hooks substrateHooks) *RunActor {
	return NewRunActor(RunOptions{
		Clock: func() time.Time { return time.Unix(1700000000, 0).UTC() },
		Hooks: hooks,
	})
}

func substrateState(runID string) *persistedRunState {
	return &persistedRunState{
		RunID:     runID,
		Namespace: "default",
		Status:    RunStatusRunning,
		Nodes:     map[string]*nodeStateRecord{},
		Sources:   map[string]sourceRecord{},
	}
}

func substratePlan(t *testing.T, nodes ...plan.NodeSpec) *plan.Plan {
	t.Helper()
	p, err := plan.New(plan.Args{Nodes: nodes})
	require.NoError(t, err)
	return p
}

func substrateWorkerNode(address string, deps ...string) plan.NodeSpec {
	return plan.NodeSpec{Address: address, Kind: "worker", Dependencies: deps}
}

// TestSubstrateStaticDAGAdvancesInDependencyOrder pins the generic static DAG: only the ready node
// consumes a slot, and its dependent becomes dispatchable strictly after it succeeds.
func TestSubstrateStaticDAGAdvancesInDependencyOrder(t *testing.T) {
	t.Parallel()
	p := substratePlan(t,
		substrateWorkerNode("worker.first"),
		substrateWorkerNode("worker.second", "worker.first"),
	)
	st := substrateState("run-static-dag")
	a := substrateActor()
	loaded := &plan.LoadedArchive{Plan: p}

	res, err := a.planReconcileActionsLocked(context.Background(), st, loaded)
	require.NoError(t, err)
	require.Len(t, res.dispatches, 1, "only the root node is ready")
	assert.Equal(t, "worker.first", res.dispatches[0].canonAddr)
	assert.Equal(t, node.StatusQueuedSlot, st.Nodes["worker.first"].Status)
	assert.Equal(t, node.StatusPending, st.Nodes["worker.second"].Status)

	st.Nodes["worker.first"].Status = node.StatusSucceeded
	res, err = a.planReconcileActionsLocked(context.Background(), st, loaded)
	require.NoError(t, err)
	require.Len(t, res.dispatches, 1, "the dependent becomes ready after its upstream succeeds")
	assert.Equal(t, "worker.second", res.dispatches[0].canonAddr)
	assert.Equal(t, node.StatusQueuedSlot, st.Nodes["worker.second"].Status)
}

// TestSubstrateDynamicExpansionHonoursParallelismLimit pins the generic dynamic expansion: every
// instance is materialized once, but a declared parallelism of one dispatches exactly one slot.
func TestSubstrateDynamicExpansionHonoursParallelismLimit(t *testing.T) {
	t.Parallel()
	p := substratePlan(t, plan.NodeSpec{
		Address: "dynamic_worker.fanout",
		Kind:    "dynamic_worker",
		Config:  cty.ObjectVal(map[string]cty.Value{"parallelism": cty.NumberIntVal(1)}),
	})
	st := substrateState("run-dynamic-limit")
	a := substrateActor()
	loaded := &plan.LoadedArchive{Plan: p}

	res, err := a.planReconcileActionsLocked(context.Background(), st, loaded)
	require.NoError(t, err)

	parent := st.Nodes["dynamic_worker.fanout"]
	require.NotNil(t, parent)
	assert.True(t, parent.DynamicExpanded)
	assert.Equal(t, []string{"a", "b", "c"}, parent.DynamicKeys)
	assert.Len(t, res.dispatches, 1, "parallelism=1 dispatches one instance per pass")
	assert.Equal(t, "dynamic_worker.fanout[a]", res.dispatches[0].canonAddr)
	assert.Equal(t, node.StatusQueuedSlot, st.Nodes["dynamic_worker.fanout[a]"].Status)
	assert.Equal(t, node.StatusPending, st.Nodes["dynamic_worker.fanout[b]"].Status)
}

// TestSubstrateWaitingHumanPropagatesAndClears pins the generic WAITING_HUMAN projection: a waiting
// node lifts the Run status, and cancelling that wait lets the DAG advance again.
func TestSubstrateWaitingHumanPropagatesAndClears(t *testing.T) {
	t.Parallel()
	p := substratePlan(t,
		substrateWorkerNode("worker.first"),
		substrateWorkerNode("worker.second", "worker.first"),
	)
	st := substrateState("run-waiting-human")
	a := substrateActor()
	loaded := &plan.LoadedArchive{Plan: p}

	_, err := a.planReconcileActionsLocked(context.Background(), st, loaded)
	require.NoError(t, err)
	st.Nodes["worker.first"].Status = node.StatusWaitingHuman
	_, err = a.planReconcileActionsLocked(context.Background(), st, loaded)
	require.NoError(t, err)
	assert.Equal(t, RunStatusWaitingHuman, st.Status)

	st.Nodes["worker.first"].Status = node.StatusSucceeded
	res, err := a.planReconcileActionsLocked(context.Background(), st, loaded)
	require.NoError(t, err)
	assert.Equal(t, RunStatusRunning, st.Status)
	require.Len(t, res.dispatches, 1)
	assert.Equal(t, "worker.second", res.dispatches[0].canonAddr)
}

// TestSubstrateCooperativePauseAndResume pins the generic pause reducer: a cooperative PAUSING run
// re-asks its in-flight worker, forces it once the grace window expires, and a resume rewinds the
// parked node so the DAG dispatches again.
func TestSubstrateCooperativePauseAndResume(t *testing.T) {
	t.Parallel()
	p := substratePlan(t, substrateWorkerNode("worker.first"))
	st := substrateState("run-pause-resume")
	st.Nodes["worker.first"] = &nodeStateRecord{
		Address:          "worker.first",
		CanonicalAddress: "worker.first",
		Kind:             "worker",
		Status:           node.StatusQueuedSlot,
		CurrentEpoch:     1,
	}
	st.ManualPaused = true
	st.Status = RunStatusPausing
	st.PauseGraceDeadline = time.Unix(1700000060, 0).UTC()
	a := substrateActor()
	loaded := &plan.LoadedArchive{Plan: p}

	res, err := a.planReconcileActionsLocked(context.Background(), st, loaded)
	require.NoError(t, err)
	assert.Empty(t, res.dispatches, "a pausing run must not dispatch new work")
	assert.Equal(t, []string{"worker.first"}, res.pausingTick.resendNodes)
	assert.Equal(t, RunStatusPausing, st.Status)

	st.PauseGraceDeadline = time.Unix(1700000000, 0).UTC()
	res, err = a.planReconcileActionsLocked(context.Background(), st, loaded)
	require.NoError(t, err)
	assert.True(t, res.pausingTick.force, "an expired grace window forces the straggler")
	assert.Equal(t, []string{"worker.first"}, res.pausingTick.forceNodes)
	assert.Equal(t, RunStatusPausing, st.Status,
		"grace expiry must remain PAUSING until cancellation is confirmed")
	assert.True(t, st.ForcePause)

	// Confirming the forced cancellation settles the run; the resume reducer rewinds the worker.
	st.Nodes["worker.first"].Status = node.StatusPaused
	assert.False(t, a.settlePausedRunLocked(context.Background(), st))
	assert.Equal(t, RunStatusPaused, st.Status)
	assert.False(t, st.ForcePause)
	require.Empty(t, a.applyResumeReducerLocked(st))
	assert.False(t, st.ManualPaused)
	assert.Equal(t, RunStatusRunning, st.Status)
	assert.Equal(t, node.StatusPending, st.Nodes["worker.first"].Status)

	res, err = a.planReconcileActionsLocked(context.Background(), st, loaded)
	require.NoError(t, err)
	require.Len(t, res.dispatches, 1)
	assert.Equal(t, "worker.first", res.dispatches[0].canonAddr)
}

// TestSubstrateAfterChainDispatchesAfterHostCompletes pins the generic serial `after` chain: a
// completed host arms its chain and the first action step leaves the planning pass as work.
func TestSubstrateAfterChainDispatchesAfterHostCompletes(t *testing.T) {
	t.Parallel()
	p := substratePlan(t,
		substrateWorkerNode("worker.first"),
		plan.NodeSpec{Address: "action.publish", Kind: "action"},
	)
	st := substrateState("run-after-chain")
	a := substrateActorWith(substrateHooks{
		afterSteps: []AfterStepSpec{{Index: 0, Address: "action.publish", Kind: AfterKindAction}},
	})
	loaded := &plan.LoadedArchive{Plan: p}

	res, err := a.planReconcileActionsLocked(context.Background(), st, loaded)
	require.NoError(t, err)
	require.Len(t, res.dispatches, 1)
	assert.Equal(t, "worker.first", res.dispatches[0].canonAddr)

	st.Nodes["worker.first"].Status = node.StatusSucceeded
	res, err = a.planReconcileActionsLocked(context.Background(), st, loaded)
	require.NoError(t, err)
	host := st.Nodes["worker.first"]
	require.NotNil(t, host)
	assert.True(t, host.AfterChainArmed)
	assert.Equal(t, node.StatusRunning, host.Status, "an armed chain keeps the host gating its downstream")
	require.Len(t, res.afterDispatches, 1)
	assert.Equal(t, "worker.first", res.afterDispatches[0].hostCanon)
	assert.Equal(t, "publish", res.afterDispatches[0].req.Action.Name)
	assert.Equal(t, node.StatusRunning, host.AfterSteps[0].Status)
}
