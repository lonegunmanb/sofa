package run

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// Probe 1: success and failure callbacks race RerunNode.
// Probe 2: both epochs reuse the same worker and step address.
// Probe 3: count sink calls so a later correction cannot hide a stale write.
// Probe 4: park the callback after its commit and before mirror publication.
// Probe 5: use the production actor with the JSON state manager from #188.
func TestIssue190AfterStepMirrorAdversarial(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		succeeded bool
		status    NodeStatus
	}{
		{"settle", true, StatusSucceeded}, {"fail", false, StatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st := mirrorRaceSeedState("issue190-"+tc.name, 1, mirrorRaceStaleSteps())
			st.Nodes[mirrorRaceHost].AfterSteps[0].Status = StatusRunning
			ctrl := &mirrorRaceNodeController{resetEpoch: 1}
			a := newMirrorRaceActor(t, ctrl, st)
			old := issue190SeedMirror(t, a, ctrl, st)
			saved := mirrorRaceObserveSaves(a)
			release := mirrorRaceHoldMirror(t, a)
			callback := make(chan error, 1)
			go func() {
				resp, err := a.OnAfterStepResult(ctx, &AfterStepResultNotification{
					RunID: st.RunID, HostNodeAddr: mirrorRaceHost, Epoch: 1, StepIndex: 0, Succeeded: tc.succeeded,
				})
				callback <- issue190Accepted(resp != nil && resp.Accepted, err)
			}()
			mirrorRaceAwaitSave(t, saved)
			committed := mirrorRaceAuthoritativeState(t, a)
			require.Equal(t, tc.status, committed.Nodes[mirrorRaceHost].AfterSteps[0].Status)
			require.Equal(t, old, ctrl.mirrorSnapshot(), "callback must still be parked before the sink")

			rerun := make(chan error, 1)
			go func() {
				resp, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost, Reason: "supersede mirror"})
				rerun <- issue190Accepted(resp != nil && resp.Accepted, err)
			}()
			mirrorRaceAwaitSave(t, saved) // Rerun intent.
			mirrorRaceAwaitSave(t, saved) // Reset acknowledgement and epoch advance.
			cur := mirrorRaceAuthoritativeState(t, a).Nodes[mirrorRaceHost]
			require.Equal(t, uint64(2), cur.CurrentEpoch)
			require.Empty(t, cur.AfterSteps)
			release()
			mirrorRaceAwaitErr(t, callback, "old after-step callback")
			mirrorRaceAwaitErr(t, rerun, "rerun and clear")
			require.Equal(t, 2, ctrl.recordCallCount(), "only the seed and clear may reach the sink")
			require.Empty(t, ctrl.mirrorSnapshot())
		})
	}
}

func issue190SeedMirror(t *testing.T, a *RunActor, ctrl *mirrorRaceNodeController, st persistedRunState) []NodeAfterStepRecord {
	t.Helper()
	rec := st.Nodes[mirrorRaceHost]
	a.recordAfterStepsMirror(t.Context(), st.RunID, mirrorRaceHost, rec.CurrentEpoch, afterStepsMirrorOf(rec))
	got := ctrl.mirrorSnapshot()
	require.NotEmpty(t, got, "seed must reach the sink")
	return got
}

func issue190Accepted(accepted bool, err error) error {
	if err != nil {
		return err
	}
	if !accepted {
		return errors.New("actor rejected the request")
	}
	return nil
}

// A stale clear may refresh the current chain, but must never write an empty
// snapshot over a newer publication. A stale record must not reach the sink.
func TestIssue190MirrorAfterEpochAdvance(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ctrl := &mirrorRaceNodeController{resetEpoch: 1}
	st := mirrorRaceSeedState("issue190-advance", 1, mirrorRaceStaleSteps())
	a := newMirrorRaceActorWithAfterChain(t, ctrl, st)
	old := issue190SeedMirror(t, a, ctrl, st)
	stale := afterStepsMirrorOf(st.Nodes[mirrorRaceHost])
	rerun, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost, Reason: "advance execution"})
	require.NoError(t, err)
	require.True(t, rerun.Accepted)
	require.Empty(t, ctrl.mirrorSnapshot())
	evt, err := a.OnNodeEvent(ctx, &NodeEventNotification{RunID: st.RunID, NodeAddr: mirrorRaceHost, Epoch: 2, Status: StatusSucceeded})
	require.NoError(t, err)
	require.True(t, evt.Accepted)
	current := mirrorRacePublishEpoch2Success(t, ctx, a)
	a.recordAfterStepsMirror(ctx, st.RunID, mirrorRaceHost, 2, current)
	newer := ctrl.mirrorSnapshot()
	require.Len(t, newer, 2)
	require.NotEqual(t, old, newer)
	before := ctrl.recordCallCount()
	a.recordAfterStepsMirror(ctx, st.RunID, mirrorRaceHost, 1, stale)
	require.Equal(t, before, ctrl.recordCallCount(), "stale record must not be delivered")
	a.clearAfterStepsMirror(ctx, st, mirrorRaceHost)
	require.Equal(t, newer, ctrl.mirrorSnapshot(), "delayed clear must preserve both newer steps")
}

// DeleteRun is the run-level teardown entry point; RunActor has no CancelRun.
func TestIssue190MirrorAfterCancelAndDelete(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ctrl := &mirrorRaceNodeController{}
	st := mirrorRaceSeedState("issue190-delete", 1, mirrorRaceStaleSteps())
	a := newMirrorRaceActor(t, ctrl, st)
	issue190SeedMirror(t, a, ctrl, st)
	stale := afterStepsMirrorOf(st.Nodes[mirrorRaceHost])
	resp, err := a.DeleteRun(ctx, &DeleteRunReq{})
	require.NoError(t, err)
	require.True(t, resp.Deleted, "%+v", resp)
	require.Equal(t, RunStatusDeleted, mirrorRaceAuthoritativeState(t, a).Status)
	for _, writer := range []struct {
		name   string
		replay func()
	}{
		{"record", func() { a.recordAfterStepsMirror(ctx, st.RunID, mirrorRaceHost, 1, stale) }},
		{"clear", func() { a.clearAfterStepsMirror(ctx, st, mirrorRaceHost) }},
	} {
		t.Run(writer.name, func(t *testing.T) {
			before := ctrl.recordCallCount()
			writer.replay()
			require.Equal(t, before, ctrl.recordCallCount())
		})
	}
}

// A delayed failure projection and its force acceptance share an execution
// epoch. The epoch alone cannot distinguish which status is current.
func TestIssue190ForceSucceedSupersedesSameEpochNodeProjection(t *testing.T) {
	t.Parallel()
	t.Run("overlap", func(t *testing.T) { issue190ForceSucceedCase(t, false) })
	t.Run("serialized_delivery", func(t *testing.T) { issue190ForceSucceedCase(t, true) })
}

func issue190ForceSucceedCase(t *testing.T, serialized bool) {
	t.Helper()
	ctx := t.Context()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	const sha = "1111111111111111111111111111111111111111"
	raw, err := json.Marshal(checkpoint.CheckpointRecord{
		Seq: 1, Epoch: 1, Status: checkpoint.StatusComplete, FinalSHA: sha, Branch: "candidate/test",
	})
	require.NoError(t, err)
	meta, err := store.Put(ctx, "checkpoints/issue190.json", bytes.NewReader(raw), "")
	require.NoError(t, err)

	st := mirrorRaceSeedState("issue190-force-succeed", 1, nil)
	rec := st.Nodes[mirrorRaceHost]
	rec.Status = StatusRunning
	rec.InheritedCheckpointSeq = 1
	rec.InheritedCheckpointBlobKey = meta.Key
	rec.InheritedCheckpointDigest = meta.SHA256
	a := newMirrorRaceActor(t, &mirrorRaceNodeController{resetEpoch: 1}, st)
	a.opts.BlobStore = store
	pub := issue190RaceFailureWithForceSucceed(t, a, st.RunID, serialized)
	current := mirrorRaceAuthoritativeState(t, a).Nodes[mirrorRaceHost]
	require.Equal(t, uint64(1), current.CurrentEpoch)
	require.True(t, current.ForceAccepted)
	require.Equal(t, StatusSucceeded, current.Status)

	order := issue190ForceEventKinds(pub.frames, st.RunID)
	accepted, late := issue190ForceEventOrder(order)
	require.True(t, accepted, "the receiver must observe epoch-1 force acceptance")
	if serialized {
		require.Equal(t, []string{"node_status", "node_force_accepted"}, order)
		require.False(t, late)
		_, reversedLate := issue190ForceEventOrder([]string{order[1], order[0]})
		require.True(t, reversedLate, "reversing the same frames must report stale failure")
	} else {
		t.Run("late_failure_in_flight", func(t *testing.T) {
			require.False(t, late)
		})
	}
	t.Run("late_acceptance_after_rerun", func(t *testing.T) {
		rerun, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost, Reason: "supersede acceptance"})
		require.NoError(t, err)
		require.True(t, rerun.Accepted)
		require.Equal(t, uint64(2), mirrorRaceAuthoritativeState(t, a).Nodes[mirrorRaceHost].CurrentEpoch)
		mark := len(pub.frames)
		cp := forceSucceedCheckpoint{Ref: resumeCheckpointRef{Seq: 1}, CommitSHA: sha}
		a.publishNodeForceAcceptedEvent(ctx, st.RunID, current, cp, current.ForceAcceptReason, current.ForceAcceptSource, StatusFailed)
		issue190RequireNoStaleFrame(t, pub, mark)
	})
}

func issue190RaceFailureWithForceSucceed(t *testing.T, a *RunActor, runID string, serialized bool) *issue190EventSink {
	t.Helper()
	ctx := t.Context()
	entered, hold, release := issue190DeliveryGate(t)
	waiting, received := make(chan struct{}), make(chan struct{})
	var acceptanceOnce, failureOnce sync.Once
	pub := &issue190EventSink{
		before: func(ctx context.Context, frame map[string]any) error {
			switch issue190ForceEventKind(frame, runID) {
			case "node_status":
				return hold(ctx)
			case "node_force_accepted":
				if serialized {
					acceptanceOnce.Do(func() { close(waiting) })
					return issue190AwaitDelivery(ctx, received)
				}
			}
			return nil
		},
		after: func(frame map[string]any) {
			if issue190ForceEventKind(frame, runID) == "node_status" {
				failureOnce.Do(func() { close(received) })
			}
		},
	}
	a.opts.EventPublisher = pub
	failureDone := make(chan error, 1)
	go func() {
		resp, err := a.OnNodeEvent(ctx, &NodeEventNotification{RunID: runID, NodeAddr: mirrorRaceHost, Epoch: 1, Status: StatusFailed, ErrorMessage: "worker failed"})
		failureDone <- issue190Accepted(resp != nil && resp.Accepted, err)
	}()
	mirrorRaceWait(t, entered, "admitted same-epoch failure projection")
	issue190OverlapUntil(t, release, waiting, func() error {
		resp, err := a.ForceSucceedNode(ctx, &ForceSucceedNodeReq{
			NodeAddr: mirrorRaceHost, Reason: "accept the completed checkpoint", AllowUnverifiedGatekeeper: true,
		})
		return issue190Accepted(resp != nil && resp.Succeeded, err)
	})
	mirrorRaceAwaitErr(t, failureDone, "same-epoch failure projection completion")
	return pub
}

func issue190ForceEventKind(frame map[string]any, runID string) string {
	if frame["run_id"] != runID || frame["node_addr"] != mirrorRaceHost || frame["epoch"] != float64(1) {
		return ""
	}
	if frame["kind"] == "node_status" && frame["status"] == string(StatusFailed) {
		return "node_status"
	}
	if frame["kind"] == "node_force_accepted" && frame["status"] == string(StatusSucceeded) {
		return "node_force_accepted"
	}
	return ""
}

func issue190ForceEventKinds(frames []map[string]any, runID string) []string {
	var kinds []string
	for _, frame := range frames {
		if kind := issue190ForceEventKind(frame, runID); kind != "" {
			kinds = append(kinds, kind)
		}
	}
	return kinds
}

func issue190ForceEventOrder(kinds []string) (accepted, lateFailure bool) {
	for _, kind := range kinds {
		accepted = accepted || kind == "node_force_accepted"
		lateFailure = lateFailure || (accepted && kind == "node_status")
	}
	return accepted, lateFailure
}

type issue190EventSink struct {
	mu     sync.Mutex
	frames []map[string]any
	before func(context.Context, map[string]any) error
	after  func(map[string]any)
}

func (s *issue190EventSink) PublishEvent(ctx context.Context, _, _ string, value any) error {
	// Compare the wire shape, not an alias of the publisher's map.
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var frame map[string]any
	if err := json.Unmarshal(raw, &frame); err != nil {
		return err
	}
	if s.before != nil {
		if err := s.before(ctx, frame); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.frames = append(s.frames, frame)
	s.mu.Unlock()
	if s.after != nil {
		s.after(frame)
	}
	return nil
}

func (s *issue190EventSink) last() map[string]any {
	if len(s.frames) == 0 {
		return nil
	}
	return s.frames[len(s.frames)-1]
}

func issue190RequireNoStaleFrame(t *testing.T, pub *issue190EventSink, mark int) {
	t.Helper()
	require.Len(t, pub.frames, mark)
}

func TestIssue190RunProjectionSupersededAtSameStatus(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	old := mirrorRaceSeedState("issue190-run-projection", 1, nil)
	old.Revision = 1
	a := newMirrorRaceActor(t, &mirrorRaceNodeController{resetEpoch: 1}, old)
	op := NewOperatorActor(OperatorOptions{})
	op.SetStateManager(newMirrorRaceStateManager())
	a.opts.OperatorIndex = op
	require.NoError(t, a.upsertOperatorRunChecked(ctx, old))
	r, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost, Reason: "create a newer projection"})
	require.NoError(t, err)
	require.True(t, r.Accepted)
	current := mirrorRaceAuthoritativeState(t, a)
	require.Equal(t, old.Status, current.Status)
	require.Greater(t, current.Revision, old.Revision)
	require.NoError(t, a.upsertOperatorRunChecked(ctx, current))

	t.Run("operator_rejects_old_revision", func(t *testing.T) {
		require.NoError(t, a.upsertOperatorRunChecked(ctx, old))
		got, err := op.GetRunSummary(ctx, &GetRunSummaryReq{RunID: current.RunID})
		require.NoError(t, err)
		require.True(t, got.Found)
		require.Equal(t, current.Revision, got.Summary.Revision)
	})
	t.Run("run_event", func(t *testing.T) {
		pub := &issue190EventSink{}
		a.opts.EventPublisher = pub
		t.Cleanup(func() { a.opts.EventPublisher = nil })
		a.publishRunProjectionEvent(ctx, current)
		require.Len(t, pub.frames, 1)
		require.Equal(t, current.RunID, pub.last()["run_id"])
		a.publishRunProjectionEvent(ctx, old)
		issue190RequireNoStaleFrame(t, pub, 1)
	})
	t.Run("operator_after_delete", func(t *testing.T) {
		removed, err := a.DeleteRun(ctx, &DeleteRunReq{})
		require.NoError(t, err)
		require.True(t, removed.Deleted)
		key := &GetRunSummaryReq{RunID: current.RunID}
		got, err := op.GetRunSummary(ctx, key)
		require.NoError(t, err)
		require.False(t, got.Found, "DeleteRun must remove the indexed entry")
		require.NoError(t, a.upsertOperatorRunChecked(ctx, old))
		got, err = op.GetRunSummary(ctx, key)
		require.NoError(t, err)
		require.False(t, got.Found)
	})
}

func TestIssue190RetryMarkerKeepsNewerRevision(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"store_failure", "publish_failure", "clear_on_success"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			old := mirrorRaceSeedState("issue190-marker-"+name, 1, nil)
			old.Revision = 1
			old.PendingRunProjection = &pendingRunProjection{Status: old.Status, Upsert: true}
			a := newMirrorRaceActor(t, &mirrorRaceNodeController{resetEpoch: 1}, old)
			r, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost, Reason: "supersede retry work"})
			require.NoError(t, err)
			require.True(t, r.Accepted)
			current := mirrorRaceAuthoritativeState(t, a)
			require.Equal(t, old.Status, current.Status)
			require.Greater(t, current.Revision, old.Revision)

			marker := &pendingRunProjection{Status: current.Status, Upsert: true}
			a.storePendingRunProjection(ctx, current, marker)
			before := mirrorRaceAuthoritativeState(t, a)
			require.Equal(t, marker, before.PendingRunProjection)
			require.Equal(t, marker, a.pendingProjection.Load())
			switch name {
			case "store_failure":
				a.storePendingRunProjection(ctx, old, &pendingRunProjection{Status: old.Status, Publish: true})
			case "publish_failure":
				// A failure arriving after the old publish was already admitted.
				a.recordRunProjectionPublishFailure(ctx, old)
			case "clear_on_success":
				a.syncOperatorAndEvents(ctx, old)
			}
			after := mirrorRaceAuthoritativeState(t, a)
			require.Equal(t, before.Revision, after.Revision)
			require.Equal(t, marker, after.PendingRunProjection)
			require.Equal(t, marker, a.pendingProjection.Load())
		})
	}
}

func TestIssue190TopologyProjectionAfterEpochAdvance(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := mirrorRaceSeedState("issue190-topology", 1, nil)
	a := newMirrorRaceActor(t, &mirrorRaceNodeController{resetEpoch: 1}, st)
	pub := &issue190EventSink{}
	a.opts.EventPublisher = pub
	old := topologySnapshot{Reason: topologyReasonNodeEvent, Epoch: 1, Added: []topologyAddedNode{{NodeAddr: mirrorRaceHost}}}
	a.publishTopologyChangedEvent(ctx, st.RunID, old)
	require.Equal(t, float64(1), pub.last()["epoch"])
	r, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost})
	require.NoError(t, err)
	require.True(t, r.Accepted)
	current := mirrorRaceAuthoritativeState(t, a).Nodes[mirrorRaceHost]
	require.Equal(t, uint64(2), current.CurrentEpoch)
	newer := old
	newer.Epoch = current.CurrentEpoch
	a.publishTopologyChangedEvent(ctx, st.RunID, newer)
	require.Equal(t, "topology_changed", pub.last()["kind"])
	require.Equal(t, float64(2), pub.last()["epoch"])
	mark := len(pub.frames)
	a.publishTopologyChangedEvent(ctx, st.RunID, old)
	issue190RequireNoStaleFrame(t, pub, mark)
}

const issue190HumanTrap = "trap.human.review"

func TestIssue190TrapCardPublicationAfterRerun(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"legacy_node_actor", "taskless_decision_center"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			st := mirrorRaceSeedState("issue190-"+name, 1, nil)
			a := newMirrorRaceActor(t, &mirrorRaceNodeController{resetEpoch: 1}, st)
			legacy := &issue190TrapSink{NodeController: a.opts.NodeController}
			decisions := &issue166NibDecisionClient{}
			a.opts.NodeController = legacy
			if name == "taskless_decision_center" {
				a.opts.DecisionClient = decisions
			}
			issue190UseHumanTrapPlan(t, a)
			old, delayed, oldID := issue190CaptureTrapCard(t, a)
			r, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost, Reason: "invalidate delayed trap"})
			require.NoError(t, err)
			require.True(t, r.Accepted)
			cleared := mirrorRaceAuthoritativeState(t, a).Nodes[mirrorRaceHost]
			require.Equal(t, uint64(2), cleared.CurrentEpoch)
			require.Empty(t, cleared.AfterSteps)
			current, ready, newID := issue190CaptureTrapCard(t, a)
			require.NotEqual(t, oldID, newID, "the same trap address and step must be scoped by epoch")
			a.applyTrapSuspensionActions(ctx, current, ready)
			if name == "taskless_decision_center" {
				require.Empty(t, legacy.cards)
				require.Len(t, decisions.decisions, 1)
				require.Equal(t, newID, decisions.decisions[0].ID)
				require.Empty(t, decisions.decisions[0].TaskID)
				require.Equal(t, nibTrapDecisionOwner(st.RunID, mirrorRaceHost, 0, 2), decisions.decisions[0].OwnerRef)
			} else {
				require.Empty(t, decisions.decisions)
				require.Equal(t, []string{newID}, legacy.cards)
			}
			legacyCount, decisionCount := len(legacy.cards), len(decisions.decisions)
			a.applyTrapSuspensionActions(ctx, old, delayed)
			require.Len(t, legacy.cards, legacyCount)
			require.Len(t, decisions.decisions, decisionCount)
			for _, d := range decisions.decisions {
				require.NotEqual(t, oldID, d.ID)
			}
		})
	}
}

type issue190TrapSink struct {
	NodeController
	cards []string
}

func (s *issue190TrapSink) RaiseTrapDecision(_ context.Context, _, _ string, req *RaiseTrapDecisionReq) (*RaiseTrapDecisionResp, error) {
	s.cards = append(s.cards, req.CardID)
	return &RaiseTrapDecisionResp{}, nil
}

type issue190HumanTrapHooks struct{ mirrorRaceAfterHooks }

func (issue190HumanTrapHooks) EvalAfterStepConfig(context.Context, EvalAfterStepRequest) (cty.Value, error) {
	return cty.ObjectVal(map[string]cty.Value{"prompt": cty.StringVal("Approve this execution?"),
		"options": cty.TupleVal([]cty.Value{
			cty.ObjectVal(map[string]cty.Value{"id": cty.StringVal("approve"), "label": cty.StringVal("Approve"), "require_feedback": cty.BoolVal(false)}),
		})}), nil
}

func issue190UseHumanTrapPlan(t *testing.T, a *RunActor) {
	t.Helper()
	p, err := plan.New(plan.Args{Nodes: []plan.NodeSpec{
		{Address: mirrorRaceHost, CanonicalAddress: mirrorRaceHost, Kind: "worker"},
		{Address: issue190HumanTrap, CanonicalAddress: issue190HumanTrap, Kind: "trap", Config: cty.ObjectVal(map[string]cty.Value{
			"type": cty.StringVal("human"), "name": cty.StringVal("review"),
		})},
	}})
	require.NoError(t, err)
	a.cachedArchive = &plan.LoadedArchive{Plan: p}
	a.opts.Hooks = issue190HumanTrapHooks{}
}

// Capture the real planner's card actions without delivering them.
func issue190CaptureTrapCard(t *testing.T, a *RunActor) (persistedRunState, reconcilePlanResult, string) {
	t.Helper()
	ctx := t.Context()
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, exists)
	rec := st.Nodes[mirrorRaceHost]
	rec.Status = StatusRunning
	rec.AfterChainArmed = true
	rec.AfterSteps = []AfterStepRecord{{
		Index: 0, Address: issue190HumanTrap, Kind: AfterKindTrap, TrapType: "human", Status: StatusPending,
	}}
	var result reconcilePlanResult
	require.NoError(t, a.armTrapHumanStepLocked(&st, a.cachedArchive, mirrorRaceHost, rec, 0, &result))
	require.Equal(t, StatusWaitingHuman, rec.AfterSteps[0].Status)
	require.NotEmpty(t, rec.AfterSteps[0].TrapCardID)
	require.NoError(t, a.saveStateLocked(ctx, st))
	return st, result, rec.AfterSteps[0].TrapCardID
}

// issue190DeliveryGate parks one call after sender admission and before receipt.
func issue190DeliveryGate(t *testing.T) (entered <-chan struct{}, hold func(context.Context) error, release func()) {
	t.Helper()
	arrived, unblocked := make(chan struct{}), make(chan struct{})
	var admitOnce, releaseOnce sync.Once
	release = func() { releaseOnce.Do(func() { close(unblocked) }) }
	hold = func(ctx context.Context) error {
		admitOnce.Do(func() { close(arrived) })
		return issue190AwaitDelivery(ctx, unblocked)
	}
	t.Cleanup(release)
	return arrived, hold, release
}

func issue190AwaitDelivery(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func issue190Overlap(t *testing.T, release func(), transition func() error) {
	t.Helper()
	issue190OverlapUntil(t, release, nil, transition)
}

// Release when the transition finishes, when a receiver reports that it is
// waiting for the old delivery, or at the deadline if the actor serializes
// earlier. The deadline only bounds the fixture; it does not determine ordering.
func issue190OverlapUntil(t *testing.T, release func(), waiting <-chan struct{}, transition func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- transition() }()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case err := <-done:
		release()
		require.NoError(t, err)
		return
	case <-waiting:
	case <-timer.C:
	}
	release()
	mirrorRaceAwaitErr(t, done, "competing transition after release")
}

type issue190OperatorTransport struct {
	OperatorIndex
	beforeUpsert func(context.Context, *UpsertRunReq) error
}

func (s issue190OperatorTransport) UpsertRun(ctx context.Context, req *UpsertRunReq) (*UpsertRunResp, error) {
	if err := s.beforeUpsert(ctx, req); err != nil {
		return nil, err
	}
	return s.OperatorIndex.UpsertRun(ctx, req)
}

func TestIssue190DeleteRunWithAdmittedProjection(t *testing.T) {
	t.Parallel()
	for _, leg := range []string{"operator", "event"} {
		t.Run(leg, func(t *testing.T) {
			ctx := t.Context()
			st := mirrorRaceSeedState("issue190-delete-admitted-"+leg, 1, nil)
			st.Revision = 1
			a := newMirrorRaceActor(t, &mirrorRaceNodeController{}, st)
			op := NewOperatorActor(OperatorOptions{})
			op.SetStateManager(newMirrorRaceStateManager())
			_, err := op.UpsertRun(ctx, &UpsertRunReq{Summary: summaryFromState(st)})
			require.NoError(t, err)
			key := &GetRunSummaryReq{RunID: st.RunID}
			seed, err := op.GetRunSummary(ctx, key)
			require.NoError(t, err)
			require.True(t, seed.Found)

			entered, hold, release := issue190DeliveryGate(t)
			a.opts.OperatorIndex = issue190OperatorTransport{OperatorIndex: op, beforeUpsert: func(ctx context.Context, req *UpsertRunReq) error {
				if leg == "operator" && req.Summary.Status == RunStatusRunning {
					return hold(ctx)
				}
				return nil
			}}
			pub := &issue190EventSink{before: func(ctx context.Context, frame map[string]any) error {
				if leg == "event" && frame["status"] == string(RunStatusRunning) {
					return hold(ctx)
				}
				return nil
			}}
			a.opts.EventPublisher = pub
			projected := make(chan struct{})
			go func() { defer close(projected); a.syncOperatorAndEvents(ctx, st) }()
			mirrorRaceWait(t, entered, "admitted "+leg+" projection")
			issue190Overlap(t, release, func() error {
				resp, err := a.DeleteRun(ctx, &DeleteRunReq{})
				return issue190Accepted(resp != nil && resp.Deleted, err)
			})
			mirrorRaceWait(t, projected, "old projection completion")
			require.Equal(t, RunStatusDeleted, mirrorRaceAuthoritativeState(t, a).Status)
			indexed, err := op.GetRunSummary(ctx, key)
			require.NoError(t, err)
			pub.mu.Lock()
			deleted, lateRunning := issue190DeletedEventOrder(pub.frames, st.RunID)
			pub.mu.Unlock()
			require.True(t, deleted, "the receiver must observe DELETED")
			require.False(t, indexed.Found, "the old upsert must not recreate the run")
			require.False(t, lateRunning, "RUNNING must not follow DELETED at the event receiver")
		})
	}
}

func issue190DeletedEventOrder(frames []map[string]any, runID string) (deleted, lateRunning bool) {
	for _, frame := range frames {
		if frame["run_id"] != runID {
			continue
		}
		switch frame["status"] {
		case string(RunStatusDeleted):
			deleted = true
		case string(RunStatusRunning):
			lateRunning = lateRunning || deleted
		}
	}
	return deleted, lateRunning
}

func TestIssue190ReconcileRetryKeepsNewerSameStatusLegs(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"success", "error"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := t.Context()
			old := mirrorRaceSeedState("issue190-retry-"+outcome, 1, nil)
			old.Status = RunStatusPaused
			old.Revision = 4
			old.PendingRunProjection = &pendingRunProjection{Status: RunStatusPaused, Upsert: true}
			a := newMirrorRaceActor(t, &mirrorRaceNodeController{}, old)
			a.pendingProjection.Store(&pendingRunProjection{Status: RunStatusPaused, Upsert: true})
			a.reconciling = false
			base := NewOperatorActor(OperatorOptions{})
			base.SetStateManager(newMirrorRaceStateManager())
			_, err := base.UpsertRun(ctx, &UpsertRunReq{Summary: summaryFromState(old)})
			require.NoError(t, err)
			entered, hold, release := issue190DeliveryGate(t)
			transport := issue190OperatorTransport{OperatorIndex: base, beforeUpsert: func(ctx context.Context, req *UpsertRunReq) error {
				if req.Summary.Revision == old.Revision {
					if err := hold(ctx); err != nil {
						return err
					}
					if outcome == "error" {
						return errors.New("old retry failed")
					}
				}
				return nil
			}}
			a.opts.OperatorIndex = transport
			a.opts.EventPublisher = &issue190EventSink{}
			completed := make(chan error, 1)
			go func() {
				_, reconcileErr := a.Reconcile(ctx, &ReconcileReq{Reason: "retry projection"})
				completed <- reconcileErr
			}()
			mirrorRaceWait(t, entered, "Reconcile retry upsert")

			newer := mirrorRaceAuthoritativeState(t, a)
			newer.Revision++
			newer.PendingRunProjection = &pendingRunProjection{Status: RunStatusPaused, Publish: true}
			a.storePendingRunProjection(ctx, newer, newer.PendingRunProjection)
			persisted := mirrorRaceAuthoritativeState(t, a)
			require.Equal(t, newer.Revision, persisted.Revision)
			require.Equal(t, &pendingRunProjection{Status: RunStatusPaused, Publish: true}, persisted.PendingRunProjection)
			require.Equal(t, persisted.PendingRunProjection, a.pendingProjection.Load())

			// The in-flight transport decides success/error after the newer marker commits.
			release()
			mirrorRaceAwaitErr(t, completed, "Reconcile retry completion")
			after := mirrorRaceAuthoritativeState(t, a)
			want := &pendingRunProjection{Status: RunStatusPaused, Publish: true}
			if outcome == "error" {
				want.Upsert = true
			}
			require.Equal(t, want, after.PendingRunProjection)
			require.Equal(t, want, a.pendingProjection.Load())

			// Make the next retry prove that the surviving distinct leg is deliverable.
			retryPublisher := &issue190EventSink{}
			a.opts.EventPublisher = retryPublisher
			_, err = a.Reconcile(ctx, &ReconcileReq{Reason: "retry surviving leg"})
			require.NoError(t, err)
			require.NotEmpty(t, retryPublisher.frames, "the newer Publish leg must be retried")
			afterRetry := mirrorRaceAuthoritativeState(t, a)
			require.Nil(t, afterRetry.PendingRunProjection)
			require.Nil(t, a.pendingProjection.Load())
		})
	}
}

func TestIssue190BareTopologyNodeEventAcrossDynamicChildRerun(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := mirrorRaceSeedState("issue190-bare-topology", 1, nil)
	st.Nodes["dynamic.workers"] = &nodeStateRecord{Address: "dynamic.workers", CanonicalAddress: "dynamic.workers", Kind: "dynamic_worker"}
	for _, addr := range []string{"worker.child_a", "worker.child_b"} {
		st.Nodes[addr] = &nodeStateRecord{Address: addr, CanonicalAddress: addr, Kind: "worker", ParentDynamicAddr: "dynamic.workers", DynamicKey: addr, Status: StatusPending, CurrentEpoch: 1}
	}
	a := newMirrorRaceActor(t, &mirrorRaceNodeController{resetEpoch: 1}, st)
	entered, hold, release := issue190DeliveryGate(t)
	var once sync.Once
	pub := &issue190EventSink{before: func(ctx context.Context, frame map[string]any) error {
		if frame["kind"] == "topology_changed" {
			var err error
			once.Do(func() { err = hold(ctx) })
			return err
		}
		return nil
	}}
	a.opts.EventPublisher = pub
	oldDone := make(chan error, 1)
	go func() {
		resp, err := a.OnNodeEvent(ctx, &NodeEventNotification{RunID: st.RunID, NodeAddr: "worker.child_a", Epoch: 1, Status: StatusQueuedSlot})
		oldDone <- issue190Accepted(resp != nil && resp.Accepted, err)
	}()
	mirrorRaceWait(t, entered, "bare node-event topology frame")
	issue190Overlap(t, release, func() error {
		resp, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: "worker.child_a", Reason: "advance only one dynamic child"})
		return issue190Accepted(resp != nil && resp.Accepted, err)
	})
	mirrorRaceAwaitErr(t, oldDone, "old dynamic child event")
	state := mirrorRaceAuthoritativeState(t, a)
	require.Equal(t, uint64(2), state.Nodes["worker.child_a"].CurrentEpoch)
	require.Equal(t, uint64(1), state.Nodes["worker.child_b"].CurrentEpoch)
	oldCount := len(pub.snapshot())
	require.Zero(t, oldCount, "a delayed epoch-1 bare topology frame must not land after child_a advanced")

	// An epoch-1 event remains valid for the unaffected sibling even though the run now
	// contains a different dynamic child at epoch 2.
	current, err := a.OnNodeEvent(ctx, &NodeEventNotification{RunID: st.RunID, NodeAddr: "worker.child_b", Epoch: 1, Status: StatusQueuedSlot})
	require.NoError(t, err)
	require.True(t, current.Accepted)
	bare := 0
	for _, frame := range pub.snapshot() {
		if frame["kind"] == "topology_changed" && frame["reason"] == topologyReasonNodeEvent && frame["epoch"] == float64(1) {
			bare++
			added, ok := frame["added"].([]any)
			require.True(t, ok)
			require.Empty(t, added, "the production node-event topology frame is bare")
		}
	}
	require.Equal(t, 1, bare, "the unaffected epoch-1 child must still publish its bare topology frame")
}

type issue190RotatingDecisionClient struct {
	mu              sync.Mutex
	items           []nibclient.Decision
	rotatedID       string
	hold            func(context.Context) error
	settled         chan struct{}
	settledOnce     sync.Once
	readEpoch       func(context.Context) (uint64, error)
	epochAtRotation uint64
}

func (c *issue190RotatingDecisionClient) CreateDecision(ctx context.Context, req nibclient.CreateDecisionRequest) (*nibclient.Decision, error) {
	rotated := req.ID == c.rotatedID
	var epoch uint64
	if rotated {
		if c.settled != nil {
			defer c.settledOnce.Do(func() { close(c.settled) })
		}
		if err := c.hold(ctx); err != nil {
			return nil, err
		}
		if c.readEpoch != nil {
			var err error
			epoch, err = c.readEpoch(ctx)
			if err != nil {
				return nil, err
			}
		}
	}
	d := nibclient.Decision{ID: req.ID, OwnerRef: req.OwnerRef, Status: "pending", Prompt: req.Prompt}
	c.mu.Lock()
	if rotated {
		c.epochAtRotation = epoch
	}
	c.items = append(c.items, d)
	c.mu.Unlock()
	return &d, nil
}

func (c *issue190RotatingDecisionClient) ListDecisions(context.Context, ...nibclient.DecisionFilter) (*nibclient.ListDecisionsResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &nibclient.ListDecisionsResponse{Decisions: append([]nibclient.Decision(nil), c.items...)}, nil
}

// Gate the real reset RPC in the serialized case, after RerunNode has started
// but before it can consume a reset acknowledgement and advance the epoch.
type issue190ResetAfterCreate struct {
	NodeController
	waiting chan struct{}
	settled <-chan struct{}
	once    sync.Once
}

func (c *issue190ResetAfterCreate) ResetForRerun(ctx context.Context, runID, addr string, req *ResetForRerunReq) (*ResetForRerunResp, error) {
	c.once.Do(func() { close(c.waiting) })
	if err := issue190AwaitDelivery(ctx, c.settled); err != nil {
		return nil, err
	}
	return c.NodeController.ResetForRerun(ctx, runID, addr, req)
}

func TestIssue190InvalidAnswerRotationCreateRacesRerun(t *testing.T) {
	t.Parallel()
	t.Run("overlap", func(t *testing.T) { issue190InvalidAnswerRotationCase(t, false) })
	t.Run("serialized_create", func(t *testing.T) { issue190InvalidAnswerRotationCase(t, true) })
}

func issue190InvalidAnswerRotationCase(t *testing.T, serialized bool) {
	t.Helper()
	ctx := t.Context()
	st := mirrorRaceSeedState("issue190-rotated-taskless", 1, nil)
	entered, hold, release := issue190DeliveryGate(t)
	decisions := &issue190RotatingDecisionClient{
		rotatedID: nibTrapDecisionIDForAttempt(st.RunID, mirrorRaceHost, 0, 1, 1),
		hold:      hold, settled: make(chan struct{}),
	}
	a := newMirrorRaceActor(t, &mirrorRaceNodeController{resetEpoch: 1}, st)
	var waiting <-chan struct{}
	if serialized {
		// Observe the state store directly so the receiver never needs the actor's lock.
		sm := a.GetStateManager()
		decisions.readEpoch = func(ctx context.Context) (uint64, error) {
			var state persistedRunState
			if err := sm.Get(ctx, runStateKey, &state); err != nil {
				return 0, err
			}
			if host := state.Nodes[mirrorRaceHost]; host != nil {
				return host.CurrentEpoch, nil
			}
			return 0, errors.New("missing rotation host at Decision Center receipt")
		}
		reset := &issue190ResetAfterCreate{NodeController: a.opts.NodeController, waiting: make(chan struct{}), settled: decisions.settled}
		a.opts.NodeController = reset
		waiting = reset.waiting
	}
	a.reconciling = false
	a.opts.DecisionClient = decisions
	issue190UseHumanTrapPlan(t, a)
	_, _, oldID := issue190CaptureTrapCard(t, a)
	owner := nibTrapDecisionOwner(st.RunID, mirrorRaceHost, 0, 1)
	_, err := decisions.CreateDecision(ctx, nibclient.CreateDecisionRequest{ID: oldID, OwnerRef: owner, Prompt: "first card"})
	require.NoError(t, err)
	decisions.mu.Lock()
	decisions.items[0].Status = "answered"
	decisions.items[0].Answer = json.RawMessage(`{"selected_option":"undeclared"}`)
	decisions.mu.Unlock()

	finished := make(chan error, 1)
	go func() {
		_, reconcileErr := a.Reconcile(ctx, &ReconcileReq{Reason: "invalid decision answer"})
		finished <- reconcileErr
	}()
	mirrorRaceWait(t, entered, "epoch-1 attempt-1 Decision Center create")
	issue190OverlapUntil(t, release, waiting, func() error {
		resp, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost, Reason: "supersede rotated taskless card"})
		return issue190Accepted(resp != nil && resp.Accepted, err)
	})
	mirrorRaceAwaitErr(t, finished, "invalid-answer rotation Reconcile")

	require.Equal(t, uint64(2), mirrorRaceAuthoritativeState(t, a).Nodes[mirrorRaceHost].CurrentEpoch)
	current, ready, newID := issue190CaptureTrapCard(t, a)
	require.NotEqual(t, oldID, newID)
	require.NotEqual(t, decisions.rotatedID, newID)
	a.applyTrapSuspensionActions(ctx, current, ready)

	received, err := decisions.ListDecisions(ctx)
	require.NoError(t, err)
	var receivedIDs []string
	for _, decision := range received.Decisions {
		receivedIDs = append(receivedIDs, decision.ID)
	}
	require.Contains(t, receivedIDs, newID, "the Decision Center must receive the epoch-2 card")
	if serialized {
		require.Equal(t, uint64(1), decisions.epochAtRotation, "rotated create must reach the receiver before epoch advance")
		require.Equal(t, []string{oldID, decisions.rotatedID, newID}, receivedIDs)
	}
	listed, err := a.ListDecisions(ctx, &ListDecisionsReq{NodeAddr: mirrorRaceHost, Status: DecisionStatusPending})
	require.NoError(t, err)
	require.Len(t, listed.Decisions, 1)
	require.Equal(t, newID, listed.Decisions[0].CardID)
	require.Equal(t, DecisionStatusPending, listed.Decisions[0].Status)
	require.Equal(t, uint64(2), listed.Decisions[0].Epoch)
}

func (s *issue190EventSink) snapshot() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.frames...)
}

func issue190HasRunEvent(frames []map[string]any, runID string, status RunStatus) bool {
	for _, frame := range frames {
		if frame["run_id"] == runID && frame["status"] == string(status) && frame["kind"] == nil {
			return true
		}
	}
	return false
}

func issue190DeletedEventCount(frames []map[string]any, runID string) int {
	count := 0
	for _, frame := range frames {
		if frame["run_id"] == runID && frame["status"] == string(RunStatusDeleted) {
			count++
		}
	}
	return count
}

func issue190SeedGitRefResult(t *testing.T, runID, token string) (persistedRunState, *RunActor) {
	t.Helper()
	st := mirrorRaceSeedState(runID, 2, nil)
	st.Revision = 1
	rec := st.Nodes[mirrorRaceHost]
	rec.Status = StatusPending
	rec.CurrentEpoch = 2
	rec.PendingGitOp = &PendingGitOpRecord{
		Kind: GitOpResolveRef, Token: token, NodeEpoch: 2,
		RepoURL: "https://example.test/repo.git", Ref: "refs/heads/main",
	}
	a := newMirrorRaceActor(t, &mirrorRaceNodeController{resetEpoch: 2}, st)
	return st, a
}

func issue190SeedOperator(t *testing.T, st persistedRunState) (*OperatorActor, *GetRunSummaryReq) {
	t.Helper()
	op := NewOperatorActor(OperatorOptions{})
	op.SetStateManager(newMirrorRaceStateManager())
	_, err := op.UpsertRun(t.Context(), &UpsertRunReq{Summary: summaryFromState(st)})
	require.NoError(t, err)
	return op, &GetRunSummaryReq{RunID: st.RunID}
}

func TestIssue190GitResultProjectsCommittedSnapshot(t *testing.T) {
	t.Parallel()
	t.Run("failure_index_and_event", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		st, a := issue190SeedGitRefResult(t, "issue190-git-failure", "tok-fail")
		op, key := issue190SeedOperator(t, st)
		pub := &issue190EventSink{}
		a.opts.OperatorIndex = op
		a.opts.EventPublisher = pub
		resp, err := a.OnGitTaskResult(ctx, &GitTaskResultReq{
			RunID: st.RunID, NodeAddr: mirrorRaceHost, Kind: GitOpResolveRef, Token: "tok-fail", ErrorMessage: "remote unreachable",
		})
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		require.Equal(t, RunStatusFailed, resp.RunStatus)
		require.Equal(t, StatusFailed, resp.NodeStatus)
		durable := mirrorRaceAuthoritativeState(t, a)
		require.Equal(t, RunStatusFailed, durable.Status)
		require.Equal(t, StatusFailed, durable.Nodes[mirrorRaceHost].Status)
		require.Nil(t, durable.Nodes[mirrorRaceHost].PendingGitOp)
		got, err := op.GetRunSummary(ctx, key)
		require.NoError(t, err)
		require.True(t, got.Found)
		require.Equal(t, RunStatusFailed, got.Summary.Status)
		require.Equal(t, durable.Revision, got.Summary.Revision)
		require.True(t, issue190HasRunEvent(pub.snapshot(), st.RunID, RunStatusFailed), "Git failure must publish the FAILED run event")
	})
	t.Run("success_event_and_superseded_snapshot", func(t *testing.T) {
		t.Parallel()
		issue190GitSuccessWithSupersededSnapshot(t)
	})
}

func issue190GitSuccessWithSupersededSnapshot(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	st, a := issue190SeedGitRefResult(t, "issue190-git-success", "tok-ok")
	before := mirrorRaceAuthoritativeState(t, a)
	pub := &issue190EventSink{}
	a.opts.EventPublisher = pub
	sha := strings.Repeat("c", 40)
	resp, err := a.OnGitTaskResult(ctx, &GitTaskResultReq{
		RunID: st.RunID, NodeAddr: mirrorRaceHost, Kind: GitOpResolveRef, Token: "tok-ok", ResolvedSHA: sha,
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	require.Equal(t, RunStatusRunning, resp.RunStatus)
	durable := mirrorRaceAuthoritativeState(t, a)
	require.Equal(t, sha, durable.Nodes[mirrorRaceHost].BaseSHA)
	require.Greater(t, durable.Revision, before.Revision)
	require.True(t, issue190HasRunEvent(pub.snapshot(), st.RunID, RunStatusRunning), "Git success must publish the run event")

	op, key := issue190SeedOperator(t, durable)
	a.opts.OperatorIndex = op
	stalePub := &issue190EventSink{}
	a.opts.EventPublisher = stalePub
	a.syncOperatorAndEvents(ctx, before)
	a.publishRunProjectionEvent(ctx, before)
	got, err := op.GetRunSummary(ctx, key)
	require.NoError(t, err)
	require.True(t, got.Found)
	require.Equal(t, durable.Revision, got.Summary.Revision, "superseded same-status snapshot must not update the index")
	require.Empty(t, stalePub.snapshot(), "superseded same-status snapshot must not publish an event")
}

func issue190DecisionIDs(t *testing.T, ctx context.Context, c *issue190RotatingDecisionClient) []string {
	t.Helper()
	resp, err := c.ListDecisions(ctx)
	require.NoError(t, err)
	ids := make([]string, 0, len(resp.Decisions))
	for _, d := range resp.Decisions {
		ids = append(ids, d.ID)
	}
	return ids
}

func TestIssue190TrapCreateFencedAtRawSink(t *testing.T) {
	t.Parallel()
	t.Run("rotated_replacement", func(t *testing.T) {
		t.Parallel()
		issue190TrapRotatedReplacementRawSinkCase(t)
	})
	t.Run("initial_taskless_card", func(t *testing.T) {
		t.Parallel()
		issue190TrapInitialTasklessRawSinkCase(t)
	})
	t.Run("initial_legacy_raise", func(t *testing.T) {
		t.Parallel()
		issue190TrapInitialLegacyRawSinkCase(t)
	})
}

func issue190TrapRotatedReplacementRawSinkCase(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	st := mirrorRaceSeedState("issue190-trap-rotated-raw", 1, nil)
	entered, hold, release := issue190DeliveryGate(t)
	decisions := &issue190RotatingDecisionClient{
		rotatedID: nibTrapDecisionIDForAttempt(st.RunID, mirrorRaceHost, 0, 1, 1),
		hold:      hold, settled: make(chan struct{}),
	}
	a := newMirrorRaceActor(t, &mirrorRaceNodeController{resetEpoch: 1}, st)
	a.reconciling = false
	a.opts.DecisionClient = decisions
	issue190UseHumanTrapPlan(t, a)
	_, _, oldID := issue190CaptureTrapCard(t, a)
	owner := nibTrapDecisionOwner(st.RunID, mirrorRaceHost, 0, 1)
	_, err := decisions.CreateDecision(ctx, nibclient.CreateDecisionRequest{ID: oldID, OwnerRef: owner, Prompt: "first card"})
	require.NoError(t, err)
	decisions.mu.Lock()
	decisions.items[0].Status = "answered"
	decisions.items[0].Answer = json.RawMessage(`{"selected_option":"undeclared"}`)
	decisions.mu.Unlock()

	finished := make(chan error, 1)
	go func() {
		_, reconcileErr := a.Reconcile(ctx, &ReconcileReq{Reason: "invalid decision answer"})
		finished <- reconcileErr
	}()
	mirrorRaceWait(t, entered, "epoch-1 rotated replacement create")
	issue190Overlap(t, release, func() error {
		resp, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost, Reason: "supersede rotated card"})
		return issue190Accepted(resp != nil && resp.Accepted, err)
	})
	mirrorRaceAwaitErr(t, finished, "invalid-answer rotation Reconcile")
	require.Equal(t, uint64(2), mirrorRaceAuthoritativeState(t, a).Nodes[mirrorRaceHost].CurrentEpoch)
	current, ready, newID := issue190CaptureTrapCard(t, a)
	require.NotEqual(t, oldID, newID)
	require.NotEqual(t, decisions.rotatedID, newID)
	a.applyTrapSuspensionActions(ctx, current, ready)
	ids := issue190DecisionIDs(t, ctx, decisions)
	require.Contains(t, ids, newID, "epoch-2 card must reach the raw Decision Center sink")
	require.NotContains(t, ids, decisions.rotatedID, "superseded rotated card must not reach the raw sink")
}

func issue190TrapInitialTasklessRawSinkCase(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	st := mirrorRaceSeedState("issue190-trap-initial-raw", 1, nil)
	entered, hold, _ := issue190DeliveryGate(t)
	decisions := &issue190RotatingDecisionClient{hold: hold}
	a := newMirrorRaceActor(t, &mirrorRaceNodeController{resetEpoch: 1}, st)
	a.opts.DecisionClient = decisions
	issue190UseHumanTrapPlan(t, a)
	current, ready, oldID := issue190CaptureTrapCard(t, a)
	decisions.rotatedID = oldID
	done := make(chan struct{})
	go func() {
		a.applyTrapSuspensionActions(ctx, current, ready)
		close(done)
	}()
	mirrorRaceWait(t, entered, "epoch-1 initial Decision Center card create")
	resp, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost, Reason: "supersede initial card"})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	mirrorRaceWait(t, done, "initial card delivery completion")
	require.Equal(t, uint64(2), mirrorRaceAuthoritativeState(t, a).Nodes[mirrorRaceHost].CurrentEpoch)
	current2, ready2, newID := issue190CaptureTrapCard(t, a)
	require.NotEqual(t, oldID, newID)
	a.applyTrapSuspensionActions(ctx, current2, ready2)
	ids := issue190DecisionIDs(t, ctx, decisions)
	require.Contains(t, ids, newID, "epoch-2 initial card must reach the raw sink")
	require.NotContains(t, ids, oldID, "superseded epoch-1 initial card must not reach the raw sink")
}

type issue190GatedTrapNode struct {
	*mirrorRaceNodeController
	entered     chan struct{}
	release     chan struct{}
	enterOnce   sync.Once
	releaseOnce sync.Once
	mu          sync.Mutex
	cards       []string
}

func (n *issue190GatedTrapNode) RaiseTrapDecision(ctx context.Context, _, _ string, req *RaiseTrapDecisionReq) (*RaiseTrapDecisionResp, error) {
	n.enterOnce.Do(func() { close(n.entered) })
	select {
	case <-n.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	n.mu.Lock()
	n.cards = append(n.cards, req.CardID)
	n.mu.Unlock()
	return &RaiseTrapDecisionResp{}, nil
}

func (n *issue190GatedTrapNode) unblock() {
	n.releaseOnce.Do(func() { close(n.release) })
}

func (n *issue190GatedTrapNode) cardIDs() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.cards...)
}

func issue190TrapInitialLegacyRawSinkCase(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	st := mirrorRaceSeedState("issue190-trap-legacy-raw", 1, nil)
	ctrl := &mirrorRaceNodeController{resetEpoch: 1}
	a := newMirrorRaceActor(t, ctrl, st)
	gated := &issue190GatedTrapNode{mirrorRaceNodeController: ctrl, entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(gated.unblock)
	a.opts.NodeController = gated
	issue190UseHumanTrapPlan(t, a)
	current, ready, oldID := issue190CaptureTrapCard(t, a)
	done := make(chan struct{})
	go func() {
		a.applyTrapSuspensionActions(ctx, current, ready)
		close(done)
	}()
	mirrorRaceWait(t, gated.entered, "epoch-1 legacy trap raise")
	resp, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost, Reason: "supersede legacy card"})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	mirrorRaceWait(t, done, "legacy trap raise completion")
	require.Empty(t, gated.cardIDs(), "superseded epoch-1 legacy raise must not commit")
	require.Equal(t, uint64(2), mirrorRaceAuthoritativeState(t, a).Nodes[mirrorRaceHost].CurrentEpoch)
	gated.unblock()
	current2, ready2, newID := issue190CaptureTrapCard(t, a)
	require.NotEqual(t, oldID, newID)
	a.applyTrapSuspensionActions(ctx, current2, ready2)
	require.Equal(t, []string{newID}, gated.cardIDs(), "only the epoch-2 legacy card may reach the raw sink")
}

func TestIssue190NodeProjectionAdmissionAtomicWithEpochAdvance(t *testing.T) {
	t.Parallel()
	t.Run("node_status", func(t *testing.T) {
		t.Parallel()
		issue190NodeProjectionAdmissionCase(t)
	})
	t.Run("topology_batch_second_child", func(t *testing.T) {
		t.Parallel()
		issue190TopologyBatchAdmissionCase(t)
	})
}

func issue190NodeProjectionAdmissionCase(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	st := mirrorRaceSeedState("issue190-node-proj-admission", 1, nil)
	a := newMirrorRaceActor(t, &mirrorRaceNodeController{resetEpoch: 1}, st)
	a.opts.RelayPublisher = &probeRelayPublisher{}
	pub := &issue190EventSink{}
	a.opts.EventPublisher = pub
	entered, hold, release := issue190DeliveryGate(t)
	var clockMu sync.Mutex
	clockCalls := 0
	a.opts.Clock = func() time.Time {
		clockMu.Lock()
		clockCalls++
		first := clockCalls == 1
		clockMu.Unlock()
		if first {
			_ = hold(ctx)
		}
		return time.Unix(1, 0)
	}
	done := make(chan struct{})
	go func() {
		rec := st.Nodes[mirrorRaceHost]
		a.publishNodeStateEvent(ctx, st.RunID, rec, rec.Status, StatusRunning, "", "")
		close(done)
	}()
	mirrorRaceWait(t, entered, "node projection admitted before epoch advance")
	resp, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: mirrorRaceHost})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	require.Equal(t, uint64(2), mirrorRaceAuthoritativeState(t, a).Nodes[mirrorRaceHost].CurrentEpoch)
	release()
	mirrorRaceWait(t, done, "delayed node projection completion")
	require.Empty(t, pub.snapshot(), "epoch-1 node_status must not publish after epoch 2")
}

func issue190TopologyBatchAdmissionCase(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	st := mirrorRaceSeedState("issue190-topology-batch-admission", 1, nil)
	st.Nodes["dynamic.workers"] = &nodeStateRecord{Address: "dynamic.workers", CanonicalAddress: "dynamic.workers", Kind: "dynamic_worker"}
	for _, addr := range []string{"worker.child_a", "worker.child_b"} {
		st.Nodes[addr] = &nodeStateRecord{Address: addr, CanonicalAddress: addr, Kind: "worker", ParentDynamicAddr: "dynamic.workers", DynamicKey: addr, Status: StatusPending, CurrentEpoch: 1}
	}
	a := newMirrorRaceActor(t, &mirrorRaceNodeController{resetEpoch: 1}, st)
	a.opts.RelayPublisher = &probeRelayPublisher{}
	pub := &issue190EventSink{}
	a.opts.EventPublisher = pub
	entered, hold, release := issue190DeliveryGate(t)
	var clockMu sync.Mutex
	clockCalls := 0
	a.opts.Clock = func() time.Time {
		clockMu.Lock()
		clockCalls++
		first := clockCalls == 1
		clockMu.Unlock()
		if first {
			_ = hold(ctx)
		}
		return time.Unix(1, 0)
	}
	done := make(chan struct{})
	snapshot := topologySnapshot{
		Reason: topologyReasonNodeEvent,
		Epoch:  1,
		Added:  []topologyAddedNode{{NodeAddr: "worker.child_a"}, {NodeAddr: "worker.child_b"}},
	}
	go func() {
		a.publishTopologyChangedEvent(ctx, st.RunID, snapshot)
		close(done)
	}()
	mirrorRaceWait(t, entered, "two-child topology batch admitted")
	resp, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: "worker.child_b"})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	state := mirrorRaceAuthoritativeState(t, a)
	require.Equal(t, uint64(1), state.Nodes["worker.child_a"].CurrentEpoch)
	require.Equal(t, uint64(2), state.Nodes["worker.child_b"].CurrentEpoch)
	release()
	mirrorRaceWait(t, done, "stale topology batch completion")
	require.Empty(t, pub.snapshot(), "a batch containing the rerun child must not publish")

	a.publishTopologyChangedEvent(ctx, st.RunID, topologySnapshot{Reason: topologyReasonNodeEvent, Epoch: 1, NodeAddr: "worker.child_a"})
	require.Len(t, pub.snapshot(), 1, "the current sibling event must still publish")
	require.Equal(t, "topology_changed", pub.snapshot()[0]["kind"])
	require.Equal(t, float64(1), pub.snapshot()[0]["epoch"])
}

func TestIssue190MergeProjectionFencedByMergeEpoch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const addr = "merge.integrate"
	st := mirrorRaceSeedState("issue190-merge-epoch-regression", 1, nil)
	st.Nodes[addr] = &nodeStateRecord{Address: addr, CanonicalAddress: addr, Kind: "merge", Status: StatusSucceeded, CurrentEpoch: 1, MergeEpoch: 1}
	a := newMirrorRaceActor(t, &mirrorRaceNodeController{}, st)
	pub := &issue190EventSink{}
	a.opts.EventPublisher = pub
	stale := snapshotNodeState(st.Nodes[addr])
	resp, err := a.RerunNode(ctx, &RerunNodeReq{NodeAddr: addr})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	durable := mirrorRaceAuthoritativeState(t, a)
	require.Equal(t, uint64(2), durable.Nodes[addr].MergeEpoch)
	require.Equal(t, StatusPending, durable.Nodes[addr].Status)

	mark := len(pub.snapshot())
	a.publishMergeNoticeResult(ctx, durable, stale, StatusRunning, "", true, true, nil)
	a.publishNodeTopologyFor(ctx, durable.RunID, topologyReasonMergeCandidateEnqueued, stale)
	a.publishTopologyChangedEvent(ctx, durable.RunID, topologySnapshot{Reason: topologyReasonMergeCandidateEnqueued, Epoch: 1, MergeEpoch: 1, NodeAddr: addr})
	staleFrames := pub.snapshot()[mark:]
	require.False(t, issue190HasFrameKind(staleFrames, durable.RunID, "node_status"), "stale merge node status must be rejected")
	require.False(t, issue190HasFrameKind(staleFrames, durable.RunID, "topology_changed"), "stale merge topology must be rejected")

	current := snapshotNodeState(durable.Nodes[addr])
	current.Status = StatusSucceeded
	mark = len(pub.snapshot())
	a.publishMergeNoticeResult(ctx, durable, current, StatusPending, "", true, true, nil)
	frames := pub.snapshot()[mark:]
	require.True(t, issue190HasFrameKind(frames, durable.RunID, "node_status"), "generation-2 merge node status must publish")
	require.True(t, issue190HasFrameKind(frames, durable.RunID, "topology_changed"), "generation-2 merge topology must publish")
	mark = len(pub.snapshot())
	a.publishTopologyChangedEvent(ctx, durable.RunID, topologySnapshot{Reason: topologyReasonMergeCandidateEnqueued, Epoch: 1, MergeEpoch: 2, NodeAddr: addr})
	enqueueFrames := pub.snapshot()[mark:]
	require.Len(t, enqueueFrames, 1, "generation-2 merge enqueue topology must publish")
	require.Equal(t, "topology_changed", enqueueFrames[0]["kind"])
}

func issue190HasFrameKind(frames []map[string]any, runID, kind string) bool {
	for _, frame := range frames {
		if frame["run_id"] == runID && frame["kind"] == kind {
			return true
		}
	}
	return false
}

type issue190MirrorDeleteReceiver struct {
	NodeController
	actor          *RunActor
	entered        chan struct{}
	release        chan struct{}
	enterOnce      sync.Once
	releaseOnce    sync.Once
	mu             sync.Mutex
	calls          int
	commitStatuses []RunStatus
}

func (r *issue190MirrorDeleteReceiver) unblock() {
	r.releaseOnce.Do(func() { close(r.release) })
}

func (r *issue190MirrorDeleteReceiver) RecordAfterSteps(ctx context.Context, runID, canon string, req *RecordAfterStepsReq) (*RecordAfterStepsResp, error) {
	r.enterOnce.Do(func() { close(r.entered) })
	<-r.release
	status := RunStatus("")
	if st, err := issue190ReadPersistedRunState(ctx, r.actor); err == nil {
		status = st.Status
	}
	r.mu.Lock()
	r.calls++
	r.commitStatuses = append(r.commitStatuses, status)
	r.mu.Unlock()
	return r.NodeController.RecordAfterSteps(ctx, runID, canon, req)
}

func (r *issue190MirrorDeleteReceiver) snapshot() (int, []RunStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls, append([]RunStatus(nil), r.commitStatuses...)
}

func issue190ReadPersistedRunState(ctx context.Context, a *RunActor) (persistedRunState, error) {
	var st persistedRunState
	err := a.GetStateManager().Get(ctx, runStateKey, &st)
	return st, err
}

func issue190WaitPersistedStatus(t *testing.T, a *RunActor, want RunStatus) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last persistedRunState
	var lastErr error
	for {
		last, lastErr = issue190ReadPersistedRunState(t.Context(), a)
		if lastErr == nil && last.Status == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for persisted run status %s (last=%s, err=%v)", want, last.Status, lastErr)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestIssue190DeleteOrdersAdmittedMirrorWrites(t *testing.T) {
	t.Parallel()
	for _, leg := range []string{"record", "clear"} {
		t.Run(leg, func(t *testing.T) {
			t.Parallel()
			issue190DeleteOrdersMirrorLegCase(t, leg)
		})
	}
}

func issue190DeleteOrdersMirrorLegCase(t *testing.T, leg string) {
	t.Helper()
	ctx := t.Context()
	ctrl := &mirrorRaceNodeController{}
	st := mirrorRaceSeedState("issue190-delete-order-"+leg, 1, mirrorRaceStaleSteps())
	a := newMirrorRaceActor(t, ctrl, st)
	receiver := &issue190MirrorDeleteReceiver{NodeController: ctrl, actor: a, entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(receiver.unblock)
	a.opts.NodeController = receiver

	mirrorDone := make(chan struct{})
	go func() {
		if leg == "record" {
			a.recordAfterStepsMirror(ctx, st.RunID, mirrorRaceHost, 1, afterStepsMirrorOf(st.Nodes[mirrorRaceHost]))
		} else {
			a.clearAfterStepsMirror(ctx, st, mirrorRaceHost)
		}
		close(mirrorDone)
	}()
	mirrorRaceWait(t, receiver.entered, "admitted after-step mirror at sink")

	type deleteOutcome struct {
		resp *DeleteRunResp
		err  error
	}
	deleteDone := make(chan deleteOutcome, 1)
	go func() {
		resp, err := a.DeleteRun(ctx, &DeleteRunReq{})
		deleteDone <- deleteOutcome{resp: resp, err: err}
	}()
	issue190WaitPersistedStatus(t, a, RunStatusDeleting)
	select {
	case out := <-deleteDone:
		t.Fatalf("DeleteRun returned before the admitted mirror drained: resp=%+v err=%v", out.resp, out.err)
	default:
	}
	receiver.unblock()
	mirrorRaceWait(t, mirrorDone, "admitted after-step mirror completion")
	out := <-deleteDone
	require.NoError(t, out.err)
	require.True(t, out.resp.Deleted)
	require.Equal(t, RunStatusDeleted, mirrorRaceAuthoritativeState(t, a).Status)
	calls, statuses := receiver.snapshot()
	require.Equal(t, 1, calls)
	require.Equal(t, []RunStatus{RunStatusDeleting}, statuses, "mirror must commit before the DELETED boundary")
	a.recordAfterStepsMirror(ctx, st.RunID, mirrorRaceHost, 1, afterStepsMirrorOf(st.Nodes[mirrorRaceHost]))
	a.clearAfterStepsMirror(ctx, st, mirrorRaceHost)
	calls, _ = receiver.snapshot()
	require.Equal(t, 1, calls, "post-delete mirror attempts must never reach the sink")
}

type issue190FailOnceTombstone struct {
	*mirrorRaceStateManager
	mu     sync.Mutex
	failed bool
}

func (m *issue190FailOnceTombstone) Save(ctx context.Context) error {
	m.mu.Lock()
	if !m.failed {
		var staged persistedRunState
		if err := m.Get(ctx, runStateKey, &staged); err == nil && staged.Status == RunStatusDeleted {
			m.failed = true
			m.mu.Unlock()
			return errors.New("state store unavailable while saving tombstone")
		}
	}
	m.mu.Unlock()
	return m.mirrorRaceStateManager.Save(ctx)
}

func TestIssue190DeleteRequiresDurableTombstone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := mirrorRaceSeedState("issue190-delete-tombstone-regression", 1, nil)
	st.Revision = 1
	a := newMirrorRaceActor(t, &mirrorRaceNodeController{}, st)
	tombstone := &issue190FailOnceTombstone{mirrorRaceStateManager: a.GetStateManager().(*mirrorRaceStateManager)}
	a.SetStateManager(tombstone)
	op, key := issue190SeedOperator(t, st)
	a.opts.OperatorIndex = op
	pub := &issue190EventSink{}
	a.opts.EventPublisher = pub

	resp, err := a.DeleteRun(ctx, &DeleteRunReq{})
	require.Error(t, err)
	require.True(t, resp == nil || !resp.Deleted)
	durable := mirrorRaceAuthoritativeState(t, a)
	require.Equal(t, RunStatusDeleting, durable.Status)
	require.Zero(t, issue190DeletedEventCount(pub.snapshot(), st.RunID))
	got, err := op.GetRunSummary(ctx, key)
	require.NoError(t, err)
	require.False(t, got.Found)

	mark := len(pub.snapshot())
	require.NoError(t, a.upsertOperatorRunChecked(ctx, st))
	a.publishRunProjectionEvent(ctx, st)
	got, err = op.GetRunSummary(ctx, key)
	require.NoError(t, err)
	require.False(t, got.Found, "stale RUNNING projection must not recreate the index during DELETING")
	require.Len(t, pub.snapshot(), mark)

	resp, err = a.DeleteRun(ctx, &DeleteRunReq{})
	require.NoError(t, err)
	require.True(t, resp.Deleted)
	require.Equal(t, RunStatusDeleted, mirrorRaceAuthoritativeState(t, a).Status)
	require.Equal(t, 1, issue190DeletedEventCount(pub.snapshot(), st.RunID), "retry must publish DELETED exactly once")
}

type issue190TransientRemoveRun struct {
	OperatorIndex
	mu        sync.Mutex
	remaining int
}

func (o *issue190TransientRemoveRun) RemoveRun(ctx context.Context, req *RemoveRunReq) (*RemoveRunResp, error) {
	o.mu.Lock()
	if o.remaining > 0 {
		o.remaining--
		o.mu.Unlock()
		return nil, errors.New("transient operator index outage")
	}
	o.mu.Unlock()
	return o.OperatorIndex.RemoveRun(ctx, req)
}

func TestIssue190SyncDeleteCleanupFailureKeepsRetryReminder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := mirrorRaceSeedState("issue190-sync-delete-cleanup-retry", 1, nil)
	st.Revision = 1
	a := newMirrorRaceActor(t, &mirrorRaceNodeController{}, st)
	op, key := issue190SeedOperator(t, st)
	a.opts.OperatorIndex = &issue190TransientRemoveRun{OperatorIndex: op, remaining: 1}
	reminders := newQC003TerminalReminderScheduler()
	a.opts.ReminderScheduler = reminders
	pub := &issue190EventSink{}
	a.opts.EventPublisher = pub

	resp, err := a.DeleteRun(ctx, &DeleteRunReq{NoWait: false})
	require.ErrorContains(t, err, "transient operator index outage")
	require.Nil(t, resp)
	indexed, err := op.GetRunSummary(ctx, key)
	require.NoError(t, err)
	require.True(t, indexed.Found, "the failed first RemoveRun must leave the index entry")
	require.Equal(t, RunStatusDeleting, mirrorRaceAuthoritativeState(t, a).Status,
		"resource cleanup failure must keep the durable DELETING fence")
	require.True(t, reminders.isRegistered(RunActorType, st.RunID, DefaultDeleteReminderName),
		"durable DELETING must keep a delete retry reminder armed")

	a.ReminderCall(DefaultDeleteReminderName, nil, "", "")
	issue190WaitPersistedStatus(t, a, RunStatusDeleted)
	indexed, err = op.GetRunSummary(ctx, key)
	require.NoError(t, err)
	require.False(t, indexed.Found, "the reminder retry must remove the operator index entry")
	require.Eventually(t, func() bool {
		return issue190DeletedEventCount(pub.snapshot(), st.RunID) == 1
	}, 3*time.Second, 5*time.Millisecond, "the reminder retry must publish DELETED once")
	require.Eventually(t, func() bool {
		return !reminders.isRegistered(RunActorType, st.RunID, DefaultDeleteReminderName)
	}, 3*time.Second, 5*time.Millisecond, "durable DELETED must unregister the delete reminder")
}

func TestIssue190SyncDeleteTombstoneFailureKeepsRetryReminder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := mirrorRaceSeedState("issue190-sync-delete-tombstone-retry", 1, nil)
	st.Revision = 1
	a := newMirrorRaceActor(t, &mirrorRaceNodeController{}, st)
	tombstone := &issue190FailOnceTombstone{mirrorRaceStateManager: a.GetStateManager().(*mirrorRaceStateManager)}
	a.SetStateManager(tombstone)
	op, key := issue190SeedOperator(t, st)
	a.opts.OperatorIndex = op
	reminders := newQC003TerminalReminderScheduler()
	a.opts.ReminderScheduler = reminders
	pub := &issue190EventSink{}
	a.opts.EventPublisher = pub

	resp, err := a.DeleteRun(ctx, &DeleteRunReq{NoWait: false})
	require.Error(t, err)
	require.True(t, resp == nil || !resp.Deleted)
	require.Equal(t, RunStatusDeleting, mirrorRaceAuthoritativeState(t, a).Status)
	require.True(t, reminders.isRegistered(RunActorType, st.RunID, DefaultDeleteReminderName),
		"a failed tombstone save must keep the delete retry reminder armed")
	require.Zero(t, issue190DeletedEventCount(pub.snapshot(), st.RunID))

	a.ReminderCall(DefaultDeleteReminderName, nil, "", "")
	issue190WaitPersistedStatus(t, a, RunStatusDeleted)
	indexed, err := op.GetRunSummary(ctx, key)
	require.NoError(t, err)
	require.False(t, indexed.Found)
	require.Eventually(t, func() bool {
		return issue190DeletedEventCount(pub.snapshot(), st.RunID) == 1
	}, 3*time.Second, 5*time.Millisecond, "the reminder retry must publish DELETED once")
	require.Eventually(t, func() bool {
		return !reminders.isRegistered(RunActorType, st.RunID, DefaultDeleteReminderName)
	}, 3*time.Second, 5*time.Millisecond, "durable DELETED must unregister the delete reminder")
}

type issue190RevisionOperator struct {
	OperatorIndex
	mu        sync.Mutex
	revisions []uint64
}

func (o *issue190RevisionOperator) UpsertRun(ctx context.Context, req *UpsertRunReq) (*UpsertRunResp, error) {
	o.mu.Lock()
	o.revisions = append(o.revisions, req.Summary.Revision)
	o.mu.Unlock()
	return o.OperatorIndex.UpsertRun(ctx, req)
}

func (o *issue190RevisionOperator) snapshot() []uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]uint64(nil), o.revisions...)
}

func TestIssue190BranchLedgerSavePreservesPublishRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := mirrorRaceSeedState("issue190-branch-publish-retry", 1, nil)
	st.Revision = 1
	st.PendingRunProjection = &pendingRunProjection{Status: RunStatusRunning, Upsert: true}
	a := newMirrorRaceActor(t, &mirrorRaceNodeController{}, st)
	a.pendingProjection.Store(&pendingRunProjection{Status: RunStatusRunning, Upsert: true})
	entered, hold, release := issue190DeliveryGate(t)
	a.opts.EventPublisher = &issue190EventSink{before: func(ctx context.Context, frame map[string]any) error {
		if frame["status"] == string(RunStatusRunning) {
			if err := hold(ctx); err != nil {
				return err
			}
			return errors.New("transient publisher failure")
		}
		return nil
	}}
	published := make(chan struct{})
	go func() {
		a.publishRunProjectionEvent(ctx, st)
		close(published)
	}()
	mirrorRaceWait(t, entered, "RUNNING run event in flight")
	branch, err := a.RegisterManagedBranch(ctx, &RegisterManagedBranchReq{
		RepoURL: "https://example.test/project", Branch: "sofa/work/issue190-branch-publish-retry/worker.w1",
		NodeAddr: mirrorRaceHost, Epoch: 1, BaseSHA: strings.Repeat("a", 40), Kind: "work_branch",
	})
	require.NoError(t, err)
	require.True(t, branch.OK)
	branchRevision := mirrorRaceAuthoritativeState(t, a).Revision
	require.Greater(t, branchRevision, st.Revision)
	release()
	mirrorRaceWait(t, published, "failed run event completion")

	afterFailure := mirrorRaceAuthoritativeState(t, a)
	require.Greater(t, afterFailure.Revision, branchRevision)
	require.NotNil(t, afterFailure.PendingRunProjection)
	require.True(t, afterFailure.PendingRunProjection.Upsert)
	require.True(t, afterFailure.PendingRunProjection.Publish, "unrelated branch save must not drop the failed publish retry")

	base := NewOperatorActor(OperatorOptions{})
	base.SetStateManager(newMirrorRaceStateManager())
	recorder := &issue190RevisionOperator{OperatorIndex: base}
	a.opts.OperatorIndex = recorder
	a.opts.EventPublisher = &issue190EventSink{before: func(context.Context, map[string]any) error {
		return errors.New("second transient failure")
	}}
	a.retryPendingRunProjection(ctx, afterFailure)
	revisions := recorder.snapshot()
	require.Len(t, revisions, 1)
	require.Equal(t, afterFailure.Revision, revisions[0], "retry must observe the newer post-branch revision")
	retried := mirrorRaceAuthoritativeState(t, a)
	require.Equal(t, &pendingRunProjection{Status: RunStatusRunning, Publish: true}, retried.PendingRunProjection)

	working := &issue190EventSink{}
	a.opts.EventPublisher = working
	a.retryPendingRunProjection(ctx, retried)
	final := mirrorRaceAuthoritativeState(t, a)
	require.Nil(t, final.PendingRunProjection)
	require.Nil(t, a.pendingProjection.Load())
	require.Len(t, recorder.snapshot(), 1, "the delivered upsert leg must not be retried again")
	frames := working.snapshot()
	require.Len(t, frames, 1)
	require.Equal(t, string(RunStatusRunning), frames[0]["status"])
}
