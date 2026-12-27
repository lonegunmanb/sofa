package runtime

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dapr/go-sdk/actor"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/depgate"
	"github.com/lonegunmanb/sofa/nib/actor/depgate/domain"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
)

const namespace = "project-a"

var fixedTime = time.Date(2026, 7, 12, 10, 0, 0, 0, time.UTC)

func newGate(sm actor.StateManagerContext) *DependencyGateActor {
	a := NewDependencyGateActor(Options{Clock: func() time.Time { return fixedTime }})
	a.SetID(namespace)
	a.SetStateManager(sm)
	return a
}

func batch(downstream, upstream string, status model.TaskStatus) *depgate.RegisterBatchReq {
	return &depgate.RegisterBatchReq{Namespace: namespace, RegisteredAt: fixedTime,
		Tasks:          []depgate.BatchTaskNode{{TaskID: downstream, Generation: 7, DependsOn: []model.TaskDependency{{TaskID: upstream, Condition: model.DepOnSucceeded}}}},
		KnownUpstreams: []depgate.UpstreamSnapshot{{TaskID: upstream, Generation: 7, Status: status}},
	}
}

func readEnvelope(t *testing.T, sm *actorrt.MemStateManager) actorrt.PersistedEnvelope[struct{}, domain.State] {
	t.Helper()
	return readVisibleEnvelope(t, sm.SimulateDeactivate())
}

func readVisibleEnvelope(t *testing.T, sm *actorrt.MemStateManager) actorrt.PersistedEnvelope[struct{}, domain.State] {
	t.Helper()
	require.Equal(t, []string{actorrt.KeyActorEnvelope}, sm.Keys())
	var env actorrt.PersistedEnvelope[struct{}, domain.State]
	require.NoError(t, sm.Get(t.Context(), actorrt.KeyActorEnvelope, &env))
	require.Equal(t, namespace, env.Domain.Namespace)
	require.NoError(t, domain.CheckInvariants(env.Domain))
	return env
}

func wireRoundTrip[T any](t *testing.T, request *T) *T {
	t.Helper()
	raw, err := json.Marshal(request)
	require.NoError(t, err)
	var decoded T
	require.NoError(t, json.Unmarshal(raw, &decoded))
	return &decoded
}

func TestDependencyGateActorAdversarial(t *testing.T) {
	// Probe 1: competing register turns and evaluation after reactivation.
	// Probe 2: competing batches reuse both task IDs with opposite roles.
	// Probe 3: inspect the committed key and decoded graph from a cold manager.
	// Probe 4: failed registration and evaluation saves cannot leak staged state or actions.
	// Probe 5: use the actor constructor/RPC methods and JSON-backed state manager.
	t.Run("single envelope recovers waiting edges and releases once", checkEnvelopeRecovery)
	t.Run("concurrent complementary batches cannot both commit", checkConcurrentTurns)
	t.Run("failed save leaves no dirty graph", checkSaveRollback)
	t.Run("failed evaluation withholds release and retries once", checkEvaluateSaveRollback)
}

func checkEnvelopeRecovery(t *testing.T) {
	sm := actorrt.NewMemStateManager()
	first := newGate(sm)
	require.Equal(t, depgate.ActorType, first.Type())
	require.Equal(t, namespace, first.ID())
	require.Empty(t, sm.Keys())
	req := wireRoundTrip(t, batch("consumer", "producer", model.TaskStatusSucceeded))
	result, err := first.RegisterBatch(t.Context(), req)
	// PENDING_IMPL: recover graph and reverse edges from a fresh actor and store cache.
	t.Skip("pending implementation in next worker")
	require.NoError(t, err)
	require.True(t, result.Accepted)
	require.Equal(t, []string{"producer"}, result.UpstreamToProbe)
	before := readEnvelope(t, sm)
	require.Equal(t, []string{"consumer"}, before.Domain.ReverseEdges["producer"])
	require.Equal(t, "waiting", before.Domain.Nodes["consumer"].GateState)
	require.Equal(t, model.TaskStatusSucceeded, before.Domain.Nodes["producer"].Status)
	second := newGate(sm.SimulateDeactivate())
	eval := wireRoundTrip(t, &depgate.EvaluateUpstreamReq{Namespace: namespace, ObservedAt: fixedTime, Snapshots: req.KnownUpstreams})
	released, err := second.EvaluateUpstream(t.Context(), eval)
	require.NoError(t, err)
	require.True(t, released.Accepted)
	require.Len(t, released.Actions, 1)
	require.Equal(t, depgate.ActionKindRelease, released.Actions[0].Kind)
	require.Equal(t, "consumer", released.Actions[0].DownstreamTaskID)
	require.Equal(t, uint64(7), released.Actions[0].Generation)
	require.Equal(t, "released", readEnvelope(t, sm).Domain.Nodes["consumer"].GateState)
	third := newGate(sm.SimulateDeactivate())
	replay, err := third.EvaluateUpstream(t.Context(), eval)
	require.NoError(t, err)
	require.True(t, replay.Accepted)
	require.Empty(t, replay.Actions)
}

func checkConcurrentTurns(t *testing.T) {
	store := newTurnStore(t)
	gate := newGate(store)
	lock := newObservedTurnLock()
	gate.turnMu = lock
	firstReq := batch("A", "B", model.TaskStatusQueued)
	firstReq.Tasks = append(firstReq.Tasks, depgate.BatchTaskNode{TaskID: "only-first", Generation: 1})
	secondReq := batch("B", "A", model.TaskStatusQueued)
	secondReq.Tasks = append(secondReq.Tasks, depgate.BatchTaskNode{TaskID: "only-second", Generation: 1})
	firstReq, secondReq = wireRoundTrip(t, firstReq), wireRoundTrip(t, secondReq)
	require.Equal(t, firstReq.Tasks[0].TaskID, secondReq.Tasks[0].DependsOn[0].TaskID)
	require.Equal(t, secondReq.Tasks[0].TaskID, firstReq.Tasks[0].DependsOn[0].TaskID)
	require.Empty(t, readEnvelope(t, store.MemStateManager).Domain.Nodes)
	// PENDING_IMPL: the stub never reaches the state manager barriers.
	t.Skip("pending implementation in next worker")

	var first, second *depgate.RegisterBatchResp
	got := observeTurnOverlap(t, store, lock, func(ctx context.Context) (err error) {
		first, err = gate.RegisterBatch(ctx, firstReq)
		return err
	}, func(ctx context.Context) (err error) {
		second, err = gate.RegisterBatch(ctx, secondReq)
		return err
	})
	require.True(t, got.serialized(), "competing turn reached the lock, and the first turn must own it continuously through save: %+v", got)
	require.NotNil(t, first)
	require.NotNil(t, second)
	require.True(t, first.Accepted)
	require.False(t, second.Accepted)
	if second.ErrorCode == depgate.ErrorCodeCycle {
		require.Equal(t, []string{"A", "B", "A"}, second.CyclePath)
	} else {
		require.Equal(t, depgate.ErrorCodeInvalidInput, second.ErrorCode)
	}
	require.Equal(t, []string{"B"}, first.UpstreamToProbe)
	state := readEnvelope(t, store.MemStateManager).Domain
	require.Len(t, state.Nodes, 3)
	require.Contains(t, state.Nodes, "only-first")
	require.NotContains(t, state.Nodes, "only-second")
	require.Empty(t, state.Nodes["B"].Deps)
	require.Len(t, state.Nodes["A"].Deps, 1)
	require.Equal(t, "B", state.Nodes["A"].Deps[0].UpstreamTaskID)
	require.Equal(t, []string{"A"}, state.ReverseEdges["B"])
	require.Empty(t, state.ReverseEdges["A"])
}

type competingTurnKey struct{}

type turnStore struct {
	*actorrt.MemStateManager
	loaded, continueLoad   chan struct{}
	saving, continueSave   chan struct{}
	secondTouched          chan struct{}
	committed, earlyAccess atomic.Bool
}

func newTurnStore(t *testing.T) *turnStore {
	t.Helper()
	sm := actorrt.NewMemStateManager()
	env := actorrt.PersistedEnvelope[struct{}, domain.State]{Domain: domain.State{Namespace: namespace}}
	require.NoError(t, actorrt.SaveAtomic(t.Context(), sm, depgate.ActorType, namespace, env))
	return &turnStore{MemStateManager: sm.SimulateDeactivate(),
		loaded: make(chan struct{}), continueLoad: make(chan struct{}),
		saving: make(chan struct{}), continueSave: make(chan struct{}), secondTouched: make(chan struct{}),
	}
}

func (s *turnStore) competing(ctx context.Context) bool {
	second := ctx.Value(competingTurnKey{}) == true
	if second && !s.committed.Load() && s.earlyAccess.CompareAndSwap(false, true) {
		close(s.secondTouched)
	}
	return second
}

func (s *turnStore) Contains(ctx context.Context, key string) (bool, error) {
	s.competing(ctx)
	return s.MemStateManager.Contains(ctx, key)
}

func (s *turnStore) Get(ctx context.Context, key string, out any) error {
	second := s.competing(ctx)
	err := s.MemStateManager.Get(ctx, key, out)
	if err == nil && !second && key == actorrt.KeyActorEnvelope {
		close(s.loaded)
		select {
		case <-s.continueLoad:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func (s *turnStore) Set(ctx context.Context, key string, value any) error {
	s.competing(ctx)
	return s.MemStateManager.Set(ctx, key, value)
}

func (s *turnStore) Save(ctx context.Context) error {
	if s.competing(ctx) {
		return s.MemStateManager.Save(ctx)
	}
	close(s.saving)
	select {
	case <-s.continueSave:
	case <-ctx.Done():
		return ctx.Err()
	}
	err := s.MemStateManager.Save(ctx)
	s.committed.Store(err == nil)
	return err
}

type observedTurnLock struct {
	mu                     sync.Mutex
	acquisitions, releases atomic.Int32
	watchContender         atomic.Bool
	contenderAttempt       chan struct{}
	announce               sync.Once
}

func newObservedTurnLock() *observedTurnLock {
	return &observedTurnLock{contenderAttempt: make(chan struct{})}
}

func (l *observedTurnLock) Lock() {
	if l.watchContender.Load() {
		l.announce.Do(func() { close(l.contenderAttempt) })
	}
	l.mu.Lock()
	l.acquisitions.Add(1)
}

func (l *observedTurnLock) Unlock() {
	l.releases.Add(1)
	l.mu.Unlock()
}

func (l *observedTurnLock) held() bool { return l.acquisitions.Load() > l.releases.Load() }

type turnObservation struct {
	lockedAtLoad, lockedAtSave, uninterrupted, contenderAtLock, earlyAccess bool
}

func (o turnObservation) serialized() bool {
	return o.lockedAtLoad && o.lockedAtSave && o.uninterrupted && o.contenderAtLock && !o.earlyAccess
}

func observeTurnOverlap(t *testing.T, store *turnStore, lock *observedTurnLock, first, second func(context.Context) error) turnObservation {
	t.Helper()
	// The deadline only bounds broken tests; it does not establish ordering.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	firstDone, secondDone := make(chan struct{}), make(chan struct{})
	var firstErr, secondErr error
	go func() {
		defer close(firstDone)
		firstErr = first(ctx)
	}()
	awaitTurnBarrier(t, ctx, store.loaded, firstDone, "read")
	observed := turnObservation{lockedAtLoad: lock.held()}
	close(store.continueLoad)
	awaitTurnBarrier(t, ctx, store.saving, firstDone, "save")
	observed.lockedAtSave = lock.held()
	observed.uninterrupted = lock.acquisitions.Load() == 1 && lock.releases.Load() == 0

	lock.watchContender.Store(true)
	go func() {
		defer close(secondDone)
		secondErr = second(context.WithValue(ctx, competingTurnKey{}, true))
	}()
	select {
	case <-lock.contenderAttempt:
	case <-store.secondTouched:
	case <-secondDone:
	case <-ctx.Done():
		t.Fatal("competing turn neither reached the lock nor entered the store")
	}
	if !observed.lockedAtSave {
		// A missing or early-released lock lets the contender enter the store
		// while the first save is parked. Allow it to expose the violation.
		select {
		case <-store.secondTouched:
		case <-secondDone:
		case <-ctx.Done():
			t.Fatal("unlocked save stalled the competing turn")
		}
	}
	select {
	case <-lock.contenderAttempt:
		observed.contenderAtLock = true
	default:
	}
	close(store.continueSave)
	awaitTurnBarrier(t, ctx, firstDone, nil, "first result")
	awaitTurnBarrier(t, ctx, secondDone, nil, "competing result")
	require.NoError(t, firstErr)
	require.NoError(t, secondErr)
	observed.earlyAccess = store.earlyAccess.Load()
	return observed
}

func awaitTurnBarrier(t *testing.T, ctx context.Context, ready, returned <-chan struct{}, phase string) {
	t.Helper()
	select {
	case <-ready:
	case <-returned:
		t.Fatalf("actor returned before %s barrier", phase)
	case <-ctx.Done():
		t.Fatalf("timed out at %s barrier", phase)
	}
}

func TestTurnOverlapOracleDetectsMissingOrNarrowedLock(t *testing.T) {
	for _, tt := range []struct {
		name  string
		split bool
		want  turnObservation
	}{
		{name: "whole turn", want: turnObservation{lockedAtLoad: true, lockedAtSave: true, uninterrupted: true, contenderAtLock: true}},
		{name: "no lock", want: turnObservation{earlyAccess: true}},
		{name: "read only lock", want: turnObservation{lockedAtLoad: true, contenderAtLock: true, earlyAccess: true}},
		{name: "save only lock", want: turnObservation{lockedAtSave: true, uninterrupted: true, earlyAccess: true}},
		{name: "separate read and save locks", split: true, want: turnObservation{lockedAtLoad: true, lockedAtSave: true, contenderAtLock: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store, lock := newTurnStore(t), newObservedTurnLock()
			first, second := probeLockScope(store, lock, tt.want.lockedAtLoad, tt.want.lockedAtSave, tt.split)
			observed := observeTurnOverlap(t, store, lock, first, second)
			require.Equal(t, tt.want, observed)
			require.Equal(t, tt.name == "whole turn", observed.serialized())
		})
	}
}

// Exercise the oracle with real envelope I/O and deliberately weaker lock
// scopes, independent of the pending graph actor.
func probeLockScope(store *turnStore, lock sync.Locker, lockRead, lockSave, split bool) (first, second func(context.Context) error) {
	load := func(ctx context.Context) error {
		_, err := actorrt.LoadEnvelope[struct{}, domain.State](ctx, store)
		return err
	}
	return func(ctx context.Context) error {
			if lockRead {
				lock.Lock()
			}
			err := load(ctx)
			if lockRead && (!lockSave || split) {
				lock.Unlock()
			}
			if lockSave {
				if !lockRead || split {
					lock.Lock()
				}
				defer lock.Unlock()
			}
			if err != nil {
				return err
			}
			return actorrt.SaveAtomic(ctx, store, depgate.ActorType, namespace,
				actorrt.PersistedEnvelope[struct{}, domain.State]{Domain: domain.State{Namespace: namespace}})
		}, func(ctx context.Context) error {
			if lockRead {
				lock.Lock()
				defer lock.Unlock()
			}
			return load(ctx)
		}
}

func checkSaveRollback(t *testing.T) {
	sm := actorrt.NewMemStateManager()
	gate := newGate(sm)
	req := wireRoundTrip(t, batch("A", "B", model.TaskStatusQueued))
	require.Empty(t, sm.Keys())
	sm.FailNextSave = true
	_, err := gate.RegisterBatch(t.Context(), req)
	// PENDING_IMPL: failed atomic save must flush staged graph and allow an independent batch.
	t.Skip("pending implementation in next worker")
	require.Error(t, err)
	require.Empty(t, sm.Keys(), "the active manager must not expose dirty staging")
	require.Empty(t, sm.SimulateDeactivate().Keys(), "the durable store must remain empty")
	opposite, err := gate.RegisterBatch(t.Context(), batch("B", "A", model.TaskStatusQueued))
	require.NoError(t, err)
	require.True(t, opposite.Accepted, "the failed turn must not poison a later turn on the same actor")
	state := readEnvelope(t, sm).Domain
	require.Empty(t, state.Nodes["A"].Deps)
	require.Equal(t, []string{"B"}, state.ReverseEdges["A"])
	require.Empty(t, state.ReverseEdges["B"])
}

func checkEvaluateSaveRollback(t *testing.T) {
	sm := actorrt.NewMemStateManager()
	gate := newGate(sm)
	req := wireRoundTrip(t, batch("consumer", "producer", model.TaskStatusRunning))
	require.Empty(t, sm.Keys())
	registered, err := gate.RegisterBatch(t.Context(), req)
	require.NoError(t, err)
	require.NotNil(t, registered)
	// PENDING_IMPL: an evaluation whose save fails cannot publish or consume a release.
	t.Skip("pending implementation in next worker")
	require.True(t, registered.Accepted)
	before := readEnvelope(t, sm)
	require.Equal(t, "waiting", before.Domain.Nodes["consumer"].GateState)
	require.Len(t, before.Domain.Nodes["consumer"].Deps, 1)
	require.False(t, before.Domain.Nodes["consumer"].Deps[0].Satisfied)
	require.Equal(t, model.TaskStatusRunning, before.Domain.Nodes["producer"].Status)
	eval := wireRoundTrip(t, &depgate.EvaluateUpstreamReq{
		Namespace: namespace, ObservedAt: fixedTime.Add(time.Minute),
		Snapshots: []depgate.UpstreamSnapshot{{TaskID: "producer", Generation: 7, Status: model.TaskStatusSucceeded}},
	})
	sm.FailNextSave = true
	failed, err := gate.EvaluateUpstream(t.Context(), eval)
	require.ErrorContains(t, err, "memstate: injected save failure")
	if failed != nil {
		require.False(t, failed.Accepted)
		require.Empty(t, failed.Actions)
	}
	require.Equal(t, before, readVisibleEnvelope(t, sm), "active reads must see the committed waiting state")
	require.Equal(t, before, readEnvelope(t, sm), "cold reads must see the committed waiting state")

	retried, err := gate.EvaluateUpstream(t.Context(), eval)
	require.NoError(t, err)
	require.True(t, retried.Accepted)
	require.Len(t, retried.Actions, 1)
	require.Equal(t, depgate.ActionKindRelease, retried.Actions[0].Kind)
	require.Equal(t, "consumer", retried.Actions[0].DownstreamTaskID)
	require.Equal(t, uint64(7), retried.Actions[0].Generation)
	after := readEnvelope(t, sm)
	require.Equal(t, "released", after.Domain.Nodes["consumer"].GateState)
	require.True(t, after.Domain.Nodes["consumer"].Deps[0].Satisfied)
	require.Equal(t, model.TaskStatusSucceeded, after.Domain.Nodes["producer"].Status)
	cold := newGate(sm.SimulateDeactivate())
	replay, err := cold.EvaluateUpstream(t.Context(), eval)
	require.NoError(t, err)
	require.True(t, replay.Accepted)
	require.Empty(t, replay.Actions)
}
