package run

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// mirrorRaceStateManager is a minimal in-memory StateManagerContext that JSON round-trips run
// state exactly like a Dapr state store, so the actor never aliases test fixtures.
type mirrorRaceStateManager struct {
	mu        sync.Mutex
	persisted map[string][]byte
	staged    map[string][]byte
}

func newMirrorRaceStateManager() *mirrorRaceStateManager {
	return &mirrorRaceStateManager{
		persisted: make(map[string][]byte),
		staged:    make(map[string][]byte),
	}
}

func (m *mirrorRaceStateManager) Add(_ context.Context, stateName string, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.persisted[stateName] = raw
	return nil
}

func (m *mirrorRaceStateManager) Get(_ context.Context, stateName string, reply any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, ok := m.staged[stateName]
	if !ok {
		raw, ok = m.persisted[stateName]
	}
	if !ok {
		return fmt.Errorf("state %q not found", stateName)
	}
	return json.Unmarshal(raw, reply)
}

func (m *mirrorRaceStateManager) Set(_ context.Context, stateName string, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.staged[stateName] = raw
	return nil
}

func (m *mirrorRaceStateManager) SetWithTTL(ctx context.Context, stateName string, value any, _ time.Duration) error {
	return m.Set(ctx, stateName, value)
}

func (m *mirrorRaceStateManager) Remove(_ context.Context, stateName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.staged, stateName)
	delete(m.persisted, stateName)
	return nil
}

func (m *mirrorRaceStateManager) Contains(_ context.Context, stateName string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.staged[stateName]; ok {
		return true, nil
	}
	_, ok := m.persisted[stateName]
	return ok, nil
}

func (m *mirrorRaceStateManager) Save(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, raw := range m.staged {
		m.persisted[key] = raw
	}
	m.staged = make(map[string][]byte)
	return nil
}

func (m *mirrorRaceStateManager) Flush(_ context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged = make(map[string][]byte)
}

// mirrorRaceSaveObserver signals every committed state save so tests can synchronize on
// actor-side commits without sleeping.
type mirrorRaceSaveObserver struct {
	*mirrorRaceStateManager
	saved chan struct{}
}

func (m *mirrorRaceSaveObserver) Save(ctx context.Context) error {
	if err := m.mirrorRaceStateManager.Save(ctx); err != nil {
		return err
	}
	select {
	case m.saved <- struct{}{}:
	default:
	}
	return nil
}

func mirrorRaceObserveSaves(a *RunActor) <-chan struct{} {
	sm := a.GetStateManager().(*mirrorRaceStateManager)
	obs := &mirrorRaceSaveObserver{mirrorRaceStateManager: sm, saved: make(chan struct{}, 32)}
	a.SetStateManager(obs)
	return obs.saved
}

const (
	mirrorRaceHost  = "worker.w1"
	mirrorRaceTimer = "trap.timer.bake"
)

// mirrorRaceAfterHooks resolves a two-step action+timer after chain for node-event seeding.
type mirrorRaceAfterHooks struct{ NoopRunHooks }

func (mirrorRaceAfterHooks) BuildEvalContext(context.Context, BuildEvalContextRequest) (*hcl.EvalContext, error) {
	return &hcl.EvalContext{}, nil
}

func (mirrorRaceAfterHooks) EvalAfterChain(context.Context, EvalAfterChainRequest) ([]AfterStepSpec, error) {
	return []AfterStepSpec{
		{Index: 0, Address: "action.tool.publish", Kind: AfterKindAction},
		{Index: 1, Address: mirrorRaceTimer, Kind: AfterKindTrap},
	}, nil
}

func newMirrorRaceActorWithAfterChain(t *testing.T, ctrl *mirrorRaceNodeController, st persistedRunState) *RunActor {
	t.Helper()
	a := newMirrorRaceActor(t, ctrl, st)
	p, err := plan.New(plan.Args{Nodes: []plan.NodeSpec{
		{Address: mirrorRaceHost, CanonicalAddress: mirrorRaceHost, Kind: "worker"},
		{Address: mirrorRaceTimer, CanonicalAddress: mirrorRaceTimer, Kind: "trap", Config: cty.ObjectVal(map[string]cty.Value{
			"type": cty.StringVal("timer"), "duration_nanoseconds": cty.NumberIntVal(int64(10 * time.Minute)),
		})},
	}})
	require.NoError(t, err)
	a.cachedArchive = &plan.LoadedArchive{Plan: p}
	a.opts.Hooks = mirrorRaceAfterHooks{}
	return a
}

// mirrorRaceLockProbe verifies inside RecordAfterSteps that the mirror path holds mirrorMu and
// has released a.mu. It fails deterministically if either lock discipline is bypassed.
type mirrorRaceLockProbe struct {
	mu         sync.Mutex
	calls      int
	mirrorHeld bool
	actorFree  bool
}

func newMirrorRaceLockProbe(ctrl *mirrorRaceNodeController, a *RunActor) *mirrorRaceLockProbe {
	probe := &mirrorRaceLockProbe{mirrorHeld: true, actorFree: true}
	ctrl.recordProbe = func(*RecordAfterStepsReq) { probe.probe(a) }
	return probe
}

func (p *mirrorRaceLockProbe) probe(a *RunActor) {
	mirrorHeld := !a.mirrorMu.TryLock()
	if !mirrorHeld {
		a.mirrorMu.Unlock()
	}
	actorFree := a.mu.TryLock()
	if actorFree {
		a.mu.Unlock()
	}
	p.mu.Lock()
	p.calls++
	p.mirrorHeld = p.mirrorHeld && mirrorHeld
	p.actorFree = p.actorFree && actorFree
	p.mu.Unlock()
}

func (p *mirrorRaceLockProbe) snapshot() (calls int, mirrorHeld, actorFree bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls, p.mirrorHeld, p.actorFree
}

func mirrorRaceWait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func mirrorRaceAwaitSave(t *testing.T, saved <-chan struct{}) {
	t.Helper()
	mirrorRaceWait(t, saved, "actor state save")
}

func mirrorRaceAwaitErr(t *testing.T, done <-chan error, what string) {
	t.Helper()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// mirrorRaceNodeController records the read-model mirror and lets a test hold one in-flight
// RecordAfterSteps call with explicit channels.
type mirrorRaceNodeController struct {
	mu            sync.Mutex
	mirror        []NodeAfterStepRecord
	resetEpoch    uint64
	recordCalls   int
	active        int
	maxActive     int
	resetEntered  chan struct{}
	recordHold    chan struct{}
	recordEntered chan struct{}
	recordProbe   func(req *RecordAfterStepsReq)
}

func (c *mirrorRaceNodeController) StartOrResume(context.Context, string, string, *StartOrResumeReq) (*StartOrResumeResp, error) {
	return &StartOrResumeResp{Accepted: true, Epoch: 1, Status: StatusRunning}, nil
}

func (c *mirrorRaceNodeController) PauseNode(context.Context, string, string, *PauseNodeReq) (*PauseNodeResp, error) {
	return &PauseNodeResp{}, nil
}

func (c *mirrorRaceNodeController) AdvanceForRework(context.Context, string, string, *AdvanceForReworkReq) (*AdvanceForReworkResp, error) {
	return &AdvanceForReworkResp{}, nil
}

func (c *mirrorRaceNodeController) ResetForRerun(context.Context, string, string, *ResetForRerunReq) (*ResetForRerunResp, error) {
	c.mu.Lock()
	c.resetEpoch++
	epoch := c.resetEpoch
	entered := c.resetEntered
	c.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	return &ResetForRerunResp{Epoch: epoch, Status: StatusPending}, nil
}

func (c *mirrorRaceNodeController) SeedReusedNode(context.Context, string, string, *SeedReusedNodeReq) (*SeedReusedNodeResp, error) {
	return &SeedReusedNodeResp{}, nil
}

func (c *mirrorRaceNodeController) GetNodeState(context.Context, string, string) (*GetNodeStateResp, error) {
	return &GetNodeStateResp{}, nil
}

func (c *mirrorRaceNodeController) RecordAfterSteps(_ context.Context, _, _ string, req *RecordAfterStepsReq) (*RecordAfterStepsResp, error) {
	c.mu.Lock()
	c.recordCalls++
	c.active++
	if c.active > c.maxActive {
		c.maxActive = c.active
	}
	hold := c.recordHold
	entered := c.recordEntered
	probe := c.recordProbe
	c.mu.Unlock()

	if probe != nil {
		probe(req)
	}
	if hold != nil && len(req.AfterSteps) > 0 {
		if entered != nil {
			select {
			case entered <- struct{}{}:
			default:
			}
		}
		<-hold
	}

	steps := append([]NodeAfterStepRecord(nil), req.AfterSteps...)
	c.mu.Lock()
	c.mirror = steps
	c.active--
	c.mu.Unlock()
	return &RecordAfterStepsResp{Recorded: len(steps)}, nil
}

func (c *mirrorRaceNodeController) RaiseTrapDecision(context.Context, string, string, *RaiseTrapDecisionReq) (*RaiseTrapDecisionResp, error) {
	return &RaiseTrapDecisionResp{}, nil
}

func (c *mirrorRaceNodeController) EnqueueInterjection(context.Context, string, string, *EnqueueInterjectionReq) (*EnqueueInterjectionResp, error) {
	return &EnqueueInterjectionResp{}, nil
}

func (c *mirrorRaceNodeController) mirrorSnapshot() []NodeAfterStepRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]NodeAfterStepRecord(nil), c.mirror...)
}

func (c *mirrorRaceNodeController) recordCallCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.recordCalls
}

func (c *mirrorRaceNodeController) maxConcurrentRecords() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.maxActive
}

func mirrorRaceSeedState(runID string, epoch uint64, steps []AfterStepRecord) persistedRunState {
	return persistedRunState{
		RunID:        runID,
		Status:       RunStatusRunning,
		SeedsApplied: true,
		Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				Address:          "worker.w1",
				CanonicalAddress: "worker.w1",
				Kind:             "worker",
				Status:           StatusSucceeded,
				CurrentEpoch:     epoch,
				AfterSteps:       steps,
			},
		},
	}
}

func newMirrorRaceActor(t *testing.T, ctrl *mirrorRaceNodeController, st persistedRunState) *RunActor {
	t.Helper()
	sm := newMirrorRaceStateManager()
	require.NoError(t, sm.Add(context.Background(), runStateKey, st))
	emptyPlan, err := plan.New(plan.Args{})
	require.NoError(t, err)
	a := NewRunActor(RunOptions{NodeController: ctrl})
	a.SetID(st.RunID)
	a.SetStateManager(sm)
	a.cachedArchive = &plan.LoadedArchive{Plan: emptyPlan}
	// Reconcile is out of scope here; short-circuit it so RerunNode stops after the reset and
	// mirror clear instead of planning a fresh worker dispatch.
	a.reconciling = true
	return a
}

func mirrorRaceStaleSteps() []AfterStepRecord {
	return []AfterStepRecord{{
		Index:   0,
		Address: "action.tool.publish",
		Kind:    "action",
		Status:  StatusSucceeded,
	}}
}

func mirrorRaceAuthoritativeState(t *testing.T, a *RunActor) persistedRunState {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(context.Background())
	require.NoError(t, err)
	require.True(t, exists)
	return st
}

// TestRunActor_StaleAfterStepsMirrorWriteSkippedAfterRerunClear holds a stale mirror write from
// the pre-rerun epoch until RerunNode has cleared the chain and mirror, then releases it and
// proves the stale write is fenced by the authoritative epoch/chain re-check.
func TestRunActor_StaleAfterStepsMirrorWriteSkippedAfterRerunClear(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ctrl := &mirrorRaceNodeController{resetEpoch: 1}
	st := mirrorRaceSeedState("run-mirror-stale", 1, mirrorRaceStaleSteps())
	a := newMirrorRaceActor(t, ctrl, st)

	staleReq := afterStepsMirrorOf(st.Nodes[mirrorRaceHost])
	require.NotNil(t, staleReq)

	releaseStale := make(chan struct{})
	staleDone := make(chan struct{})
	go func() {
		defer close(staleDone)
		<-releaseStale
		a.recordAfterStepsMirror(ctx, st.RunID, mirrorRaceHost, 1, staleReq)
	}()

	resp, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost, Reason: "test"})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Accepted)

	after := mirrorRaceAuthoritativeState(t, a)
	require.NotNil(t, after.Nodes[mirrorRaceHost])
	assert.Greater(t, after.Nodes[mirrorRaceHost].CurrentEpoch, uint64(1))
	assert.Empty(t, after.Nodes[mirrorRaceHost].AfterSteps)
	assert.Empty(t, ctrl.mirrorSnapshot())

	close(releaseStale)
	mirrorRaceWait(t, staleDone, "stale mirror write completion")

	assert.Empty(t, ctrl.mirrorSnapshot(), "a stale mirror write must not resurrect the pre-rerun chain")
	assert.Equal(t, 1, ctrl.recordCallCount(), "only the rerun clear may reach NodeActor")
}

// TestRunActor_AfterStepsMirrorSerializesInFlightWriteWithRerunClear keeps a stale mirror write
// in flight inside NodeController.RecordAfterSteps while RerunNode resets the node and advances
// the epoch, then releases it and proves the rerun clear still lands last with no overlapping
// NodeActor calls while both RPCs hold mirrorMu and run outside a.mu.
func TestRunActor_AfterStepsMirrorSerializesInFlightWriteWithRerunClear(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ctrl := &mirrorRaceNodeController{
		resetEpoch:    1,
		resetEntered:  make(chan struct{}, 1),
		recordEntered: make(chan struct{}, 1),
		recordHold:    make(chan struct{}),
	}
	st := mirrorRaceSeedState("run-mirror-inflight", 1, mirrorRaceStaleSteps())
	a := newMirrorRaceActor(t, ctrl, st)
	saved := mirrorRaceObserveSaves(a)
	probe := newMirrorRaceLockProbe(ctrl, a)

	staleReq := afterStepsMirrorOf(st.Nodes[mirrorRaceHost])
	require.NotNil(t, staleReq)

	staleDone := make(chan struct{})
	go func() {
		defer close(staleDone)
		a.recordAfterStepsMirror(ctx, st.RunID, mirrorRaceHost, 1, staleReq)
	}()
	mirrorRaceWait(t, ctrl.recordEntered, "in-flight stale mirror write")

	rerunDone := make(chan error, 1)
	go func() {
		_, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost, Reason: "test"})
		rerunDone <- err
	}()
	mirrorRaceWait(t, ctrl.resetEntered, "rerun node reset")
	mirrorRaceAwaitSave(t, saved) // Run-side rerun state commit.
	mirrorRaceAwaitSave(t, saved) // Node reset acknowledgement and epoch update.

	close(ctrl.recordHold)
	mirrorRaceWait(t, staleDone, "stale mirror write completion")
	mirrorRaceAwaitErr(t, rerunDone, "rerun completion")

	calls, mirrorHeld, actorFree := probe.snapshot()
	require.Equal(t, 2, calls, "the stale write and the rerun clear must both reach NodeActor")
	require.True(t, mirrorHeld, "both mirror RPCs must run while holding mirrorMu")
	require.True(t, actorFree, "both mirror RPCs must run outside a.mu")
	assert.Empty(t, ctrl.mirrorSnapshot(), "the rerun clear must land after the in-flight stale write")
	assert.Equal(t, 1, ctrl.maxConcurrentRecords(), "RecordAfterSteps calls must never overlap")
}

// TestRunActor_AfterStepsMirrorRecordProbesSerializationAndActorLock drives OnAfterStepResult for
// a running step and proves the mirror RPC holds mirrorMu while a.mu is released.
func TestRunActor_AfterStepsMirrorRecordProbesSerializationAndActorLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ctrl := &mirrorRaceNodeController{resetEpoch: 1}
	st := mirrorRaceSeedState("run-mirror-probe-record", 1, []AfterStepRecord{
		{Index: 0, Address: "action.tool.publish", Kind: AfterKindAction, Status: StatusRunning},
		{Index: 1, Address: mirrorRaceTimer, Kind: AfterKindTrap, Status: StatusPending},
	})
	st.Nodes[mirrorRaceHost].AfterChainArmed = true
	st.Nodes[mirrorRaceHost].AfterChainResolved = true
	st.Nodes[mirrorRaceHost].Status = StatusRunning
	a := newMirrorRaceActor(t, ctrl, st)
	probe := newMirrorRaceLockProbe(ctrl, a)

	resp, err := a.OnAfterStepResult(ctx, &AfterStepResultNotification{
		RunID: st.RunID, HostNodeAddr: mirrorRaceHost, Epoch: 1, StepIndex: 0, Succeeded: true,
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	calls, mirrorHeld, actorFree := probe.snapshot()
	require.Equal(t, 1, calls, "the committed step must publish exactly one mirror update")
	require.True(t, mirrorHeld, "RecordAfterSteps must run while holding mirrorMu")
	require.True(t, actorFree, "RecordAfterSteps must run outside a.mu")
	mirror := ctrl.mirrorSnapshot()
	require.Len(t, mirror, 2)
	require.Equal(t, StatusSucceeded, mirror[0].Status)
	require.Equal(t, StatusPending, mirror[1].Status)
}

// TestRunActor_AfterStepsMirrorClearProbesSerializationAndActorLock drives RerunNode for a worker
// and proves the clear RPC holds mirrorMu while a.mu is released.
func TestRunActor_AfterStepsMirrorClearProbesSerializationAndActorLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ctrl := &mirrorRaceNodeController{resetEpoch: 1}
	st := mirrorRaceSeedState("run-mirror-probe-clear", 1, mirrorRaceStaleSteps())
	a := newMirrorRaceActor(t, ctrl, st)
	a.recordAfterStepsMirror(ctx, st.RunID, mirrorRaceHost, 1, afterStepsMirrorOf(st.Nodes[mirrorRaceHost]))
	require.Len(t, ctrl.mirrorSnapshot(), 1)
	probe := newMirrorRaceLockProbe(ctrl, a)

	resp, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost, Reason: "test"})
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	calls, mirrorHeld, actorFree := probe.snapshot()
	require.Equal(t, 1, calls, "the rerun clear must publish exactly one mirror update")
	require.True(t, mirrorHeld, "the rerun clear must run while holding mirrorMu")
	require.True(t, actorFree, "the rerun clear must run outside a.mu")
	assert.Empty(t, ctrl.mirrorSnapshot())
}

// TestRunActor_SameEpochReconcilePublishesCommittedStepAndAdvancedStep pauses mirror publication
// after OnAfterStepResult commits the action, runs the reconcile planner to arm the timer in the
// same epoch, then resumes and asserts both steps reach the sink.
func TestRunActor_SameEpochReconcilePublishesCommittedStepAndAdvancedStep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := mirrorRaceSeedState("run-mirror-same-epoch", 1, []AfterStepRecord{
		{Index: 0, Address: "action.tool.publish", Kind: AfterKindAction, Status: StatusRunning},
		{Index: 1, Address: mirrorRaceTimer, Kind: AfterKindTrap, Status: StatusPending},
	})
	st.Nodes[mirrorRaceHost].AfterChainArmed = true
	st.Nodes[mirrorRaceHost].AfterChainResolved = true
	st.Nodes[mirrorRaceHost].Status = StatusRunning
	ctrl := &mirrorRaceNodeController{resetEpoch: 1}
	a := newMirrorRaceActorWithAfterChain(t, ctrl, st)
	saved := mirrorRaceObserveSaves(a)
	release := mirrorRaceHoldMirror(t, a)

	done := make(chan error, 1)
	go func() {
		_, err := a.OnAfterStepResult(ctx, &AfterStepResultNotification{
			RunID: st.RunID, HostNodeAddr: mirrorRaceHost, Epoch: 1, StepIndex: 0, Succeeded: true,
		})
		done <- err
	}()
	mirrorRaceAwaitSave(t, saved)
	runSameEpochReconcileCommit(t, ctx, a)
	release()
	mirrorRaceAwaitErr(t, done, "after-step result completion")

	mirror := ctrl.mirrorSnapshot()
	require.Len(t, mirror, 2, "same-epoch planning must not drop a committed completion")
	require.Equal(t, StatusSucceeded, mirror[0].Status)
	require.Equal(t, StatusArmed, mirror[1].Status)
}

func mirrorRaceHoldMirror(t *testing.T, a *RunActor) func() {
	t.Helper()
	a.mirrorMu.Lock()
	held := true
	release := func() {
		if held {
			held = false
			a.mirrorMu.Unlock()
		}
	}
	t.Cleanup(release)
	return release
}

func runSameEpochReconcileCommit(t *testing.T, ctx context.Context, a *RunActor) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, StatusSucceeded, cur.Nodes[mirrorRaceHost].AfterSteps[0].Status)
	var res reconcilePlanResult
	require.NoError(t, a.planAfterStepDispatchesLocked(&cur, a.cachedArchive, &res))
	require.Equal(t, StatusArmed, cur.Nodes[mirrorRaceHost].AfterSteps[1].Status)
	require.True(t, res.persist)
	require.NoError(t, a.saveStateLocked(ctx, cur))
}

// TestRunActor_DelayedRerunClearPublishesCurrentPendingChain prepopulates the sink with an
// epoch-1 success, delays the rerun clear until epoch-2 success seeds a pending chain, then
// asserts the old success is gone when the clear returns.
func TestRunActor_DelayedRerunClearPublishesCurrentPendingChain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := mirrorRaceSeedState("run-mirror-delayed-pending", 1, mirrorRaceStaleSteps())
	ctrl := &mirrorRaceNodeController{resetEpoch: 1}
	a := newMirrorRaceActorWithAfterChain(t, ctrl, st)
	a.recordAfterStepsMirror(ctx, st.RunID, mirrorRaceHost, 1, afterStepsMirrorOf(st.Nodes[mirrorRaceHost]))
	require.Len(t, ctrl.mirrorSnapshot(), 1)
	saved := mirrorRaceObserveSaves(a)
	release := mirrorRaceHoldMirror(t, a)

	done := make(chan error, 1)
	go func() {
		_, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost, Reason: "test"})
		done <- err
	}()
	mirrorRaceAwaitSave(t, saved) // Run-side rerun state commit.
	mirrorRaceAwaitSave(t, saved) // Node reset acknowledgement and epoch update.
	resp, err := a.OnNodeEvent(ctx, &NodeEventNotification{
		RunID: st.RunID, NodeAddr: mirrorRaceHost, Epoch: 2, Status: StatusSucceeded,
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	cur := mirrorRaceAuthoritativeState(t, a).Nodes[mirrorRaceHost]
	require.Equal(t, uint64(2), cur.CurrentEpoch)
	require.Len(t, cur.AfterSteps, 2)
	require.Equal(t, StatusPending, cur.AfterSteps[0].Status)
	release()
	mirrorRaceAwaitErr(t, done, "rerun completion")

	mirror := ctrl.mirrorSnapshot()
	require.Len(t, mirror, 2, "the delayed clear must publish the current epoch chain")
	require.Equal(t, StatusPending, mirror[0].Status, "must not retain the epoch-1 completed action")
}

// TestRunActor_DelayedRerunClearPreservesPublishedCurrentChain delays a clear until after a
// successful epoch-2 mirror write reached the sink and asserts the new write survives.
func TestRunActor_DelayedRerunClearPreservesPublishedCurrentChain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := mirrorRaceSeedState("run-mirror-delayed-published", 1, mirrorRaceStaleSteps())
	ctrl := &mirrorRaceNodeController{resetEpoch: 1}
	a := newMirrorRaceActorWithAfterChain(t, ctrl, st)
	a.recordAfterStepsMirror(ctx, st.RunID, mirrorRaceHost, 1, afterStepsMirrorOf(st.Nodes[mirrorRaceHost]))
	require.Len(t, ctrl.mirrorSnapshot(), 1)
	staleSt := mirrorRaceAuthoritativeState(t, a)
	resp, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost, Reason: "test"})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	assert.Empty(t, ctrl.mirrorSnapshot())
	evResp, err := a.OnNodeEvent(ctx, &NodeEventNotification{
		RunID: st.RunID, NodeAddr: mirrorRaceHost, Epoch: 2, Status: StatusSucceeded,
	})
	require.NoError(t, err)
	require.True(t, evResp.Accepted)
	epoch2Req := mirrorRacePublishEpoch2Success(t, ctx, a)
	a.recordAfterStepsMirror(ctx, st.RunID, mirrorRaceHost, 2, epoch2Req)
	mirror := ctrl.mirrorSnapshot()
	require.Len(t, mirror, 2)
	require.Equal(t, StatusSucceeded, mirror[0].Status)
	require.Equal(t, StatusArmed, mirror[1].Status)
	a.clearAfterStepsMirror(ctx, staleSt, mirrorRaceHost)
	mirror = ctrl.mirrorSnapshot()
	require.Len(t, mirror, 2, "a delayed clear must preserve a published current-epoch chain")
	require.Equal(t, StatusSucceeded, mirror[0].Status)
	require.Equal(t, StatusArmed, mirror[1].Status)
}

func mirrorRacePublishEpoch2Success(t *testing.T, ctx context.Context, a *RunActor) *RecordAfterStepsReq {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, cur.Nodes[mirrorRaceHost].AfterSteps, 2)
	cur.Nodes[mirrorRaceHost].AfterSteps[0].Status = StatusSucceeded
	cur.Nodes[mirrorRaceHost].AfterSteps[1].Status = StatusArmed
	require.NoError(t, a.saveStateLocked(ctx, cur))
	return afterStepsMirrorOf(cur.Nodes[mirrorRaceHost])
}
