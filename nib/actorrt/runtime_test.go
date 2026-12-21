package actorrt_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/dapr/go-sdk/actor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

type testCtrl struct {
	Phase     string   `json:"phase"`
	LatestSHA string   `json:"latest_sha,omitempty"`
	Seen      []string `json:"seen,omitempty"`
}

type testDom struct {
	Counter int `json:"counter"`
}

type cloneDom struct {
	Counter int  `json:"counter"`
	Cloned  bool `json:"cloned"`
}

func (d cloneDom) Clone() cloneDom {
	return cloneDom{Counter: d.Counter + 100, Cloned: true}
}

// nestedDom has no Clone method, forcing the JSON deep-copy fallback.
type nestedDom struct {
	Counter int               `json:"counter"`
	Tags    []string          `json:"tags"`
	Labels  map[string]string `json:"labels"`
}

func newLock() *sync.Mutex { return &sync.Mutex{} }

// observingStateManager counts the exact persistence calls a runtime makes so a
// duplicated Set/Save or a missing Flush is detected.
type observingStateManager struct {
	actor.StateManagerContext
	setCalls   int
	saveCalls  int
	flushCalls int
}

func (o *observingStateManager) Set(ctx context.Context, stateName string, value any) error {
	o.setCalls++
	return o.StateManagerContext.Set(ctx, stateName, value)
}

func (o *observingStateManager) Save(ctx context.Context) error {
	o.saveCalls++
	return o.StateManagerContext.Save(ctx)
}

func (o *observingStateManager) Flush(ctx context.Context) {
	o.flushCalls++
	o.StateManagerContext.Flush(ctx)
}

// reset zeroes the counters so a test can observe only the operation under test.
func (o *observingStateManager) reset() {
	o.setCalls, o.saveCalls, o.flushCalls = 0, 0, 0
}

func testEnvelope(sha string, ids ...string) actorrt.PersistedEnvelope[testCtrl, testDom] {
	items := make([]protocol.OutboxEnvelope, 0, len(ids))
	for _, id := range ids {
		items = append(items, protocol.OutboxEnvelope{
			MessageID:       id,
			Boundary:        protocol.BoundaryMergeToRun,
			SenderActorType: "MergeActor",
			SenderActorID:   "merge-1",
			TargetActorType: "RunActor",
			TargetActorID:   "run-1",
			TargetMethod:    "AcceptMergeNotification",
			Payload:         json.RawMessage(`{"sha":"` + sha + `"}`),
			CreatedAt:       time.Unix(0, 0).UTC(),
		})
	}
	return actorrt.PersistedEnvelope[testCtrl, testDom]{
		Control: testCtrl{Phase: "PENDING", LatestSHA: sha},
		Domain:  testDom{Counter: 1},
		Outbox:  items,
	}
}

func payloadSHA(t *testing.T, env protocol.OutboxEnvelope) string {
	t.Helper()
	var probe struct {
		SHA string `json:"sha"`
	}
	require.NoError(t, json.Unmarshal(env.Payload, &probe))
	return probe.SHA
}

func TestSaveAtomic_UsesSingleEnvelopeKeyAndRoundTrips(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	sm := &observingStateManager{StateManagerContext: h.StateManager()}
	rt := actorrt.NewRuntime[testCtrl, testDom]("actor-1", actorrt.Config[testCtrl, testDom]{ActorType: "TestActor"})

	env := testEnvelope("sha-1", "m-0")
	require.NoError(t, rt.SaveAtomic(ctx, sm, env))

	assert.Equal(t, []string{actorrt.KeyActorEnvelope}, h.StateManager().Keys(),
		"the whole control/domain/outbox triple must live under one key")
	assert.Equal(t, "sofa:actor:envelope", actorrt.KeyActorEnvelope)
	assert.Equal(t, 1, sm.setCalls, "one commit is exactly one Set")
	assert.Equal(t, 1, sm.saveCalls, "one commit is exactly one Save")
	assert.Equal(t, 0, sm.flushCalls, "a successful commit must not Flush")

	// A second commit must still be exactly one Set plus one Save over the same key.
	require.NoError(t, rt.SaveAtomic(ctx, sm, env))
	assert.Equal(t, 2, sm.setCalls)
	assert.Equal(t, 2, sm.saveCalls)
	assert.Equal(t, 0, sm.flushCalls)
	assert.Equal(t, []string{actorrt.KeyActorEnvelope}, h.StateManager().Keys())

	got, err := rt.LoadEnvelope(ctx, h.StateManager())
	require.NoError(t, err)
	assert.Equal(t, env.Control, got.Control)
	assert.Equal(t, env.Domain, got.Domain)
	require.Len(t, got.Outbox, 1)
	assert.Equal(t, "m-0", got.Outbox[0].MessageID)
}

func TestSaveAtomic_FlushesStagedCacheOnSaveFailure(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	inner := h.StateManager()
	inner.FailNextSave = true
	sm := &observingStateManager{StateManagerContext: inner}

	rt := actorrt.NewRuntime[testCtrl, testDom]("actor-1", actorrt.Config[testCtrl, testDom]{ActorType: "TestActor"})
	require.Error(t, rt.SaveAtomic(ctx, sm, testEnvelope("dirty")))

	assert.Equal(t, 1, sm.flushCalls, "a failed Save must flush exactly once")
	assert.False(t, envelopeVisible(t, inner), "the failed turn's staged bytes must be gone")

	got, err := actorrt.LoadEnvelope[testCtrl, testDom](ctx, inner)
	require.NoError(t, err)
	assert.Empty(t, got.Control.Phase, "a failed save must not leak staged bytes into the next turn")
	assert.Empty(t, got.Outbox, "a failed save must not leak staged outbox rows")
	assert.Equal(t, 0, got.Domain.Counter)
}

func TestSaveAtomic_FlushesWhenSetFails(t *testing.T) {
	ctx := context.Background()
	inner := actorrt.NewMemStateManager()
	sm := &observingStateManager{StateManagerContext: inner}

	// Pre-stage real bytes so the Set-error branch performs an observable Flush.
	require.NoError(t, inner.Set(ctx, actorrt.KeyActorEnvelope, testEnvelope("stale", "m-stale")))
	require.True(t, envelopeVisible(t, inner))

	inner.FailNextSet = true
	rt := actorrt.NewRuntime[testCtrl, testDom]("actor-1", actorrt.Config[testCtrl, testDom]{ActorType: "TestActor"})
	require.Error(t, rt.SaveAtomic(ctx, sm, testEnvelope("never")))

	assert.Equal(t, 1, sm.flushCalls, "a failed Set must flush exactly once")
	assert.False(t, envelopeVisible(t, inner),
		"the Set-error branch must discard the previously staged bytes, not just the failed write")

	got, err := actorrt.LoadEnvelope[testCtrl, testDom](ctx, inner)
	require.NoError(t, err)
	assert.Empty(t, got.Control.Phase)
	assert.Empty(t, got.Outbox)
}

func envelopeVisible(t *testing.T, sm *actorrt.MemStateManager) bool {
	t.Helper()
	present, err := sm.Contains(context.Background(), actorrt.KeyActorEnvelope)
	require.NoError(t, err)
	return present
}

func TestCloneDomain_PrefersCloneMethodThenJSON(t *testing.T) {
	cloned, err := actorrt.CloneDomain(cloneDom{Counter: 1})
	require.NoError(t, err)
	assert.Equal(t, 101, cloned.Counter)
	assert.True(t, cloned.Cloned)

	plain, err := actorrt.CloneDomain(testDom{Counter: 7})
	require.NoError(t, err)
	assert.Equal(t, 7, plain.Counter)
}

func TestCloneDomain_JSONFallbackIsDeepForNestedContainers(t *testing.T) {
	original := nestedDom{
		Counter: 3,
		Tags:    []string{"a", "b"},
		Labels:  map[string]string{"k": "v"},
	}
	cloned, err := actorrt.CloneDomain(original)
	require.NoError(t, err)

	cloned.Tags[0] = "mutated"
	cloned.Labels["k"] = "mutated"
	cloned.Counter = 99

	assert.Equal(t, []string{"a", "b"}, original.Tags, "a shallow copy would leak slice aliasing")
	assert.Equal(t, map[string]string{"k": "v"}, original.Labels, "a shallow copy would leak map aliasing")
	assert.Equal(t, 3, original.Counter)
}

func TestContainerPrimitives_ArePureAndDeterministic(t *testing.T) {
	// SetInsert must not append into the caller's spare capacity, and the result
	// must not alias the input backing array.
	set := make([]string, 2, 8)
	set[0], set[1] = "a", "b"
	inserted := actorrt.SetInsert(set, "c")
	insertedDuplicate := actorrt.SetInsert(set, "a")
	assert.Equal(t, []string{"a", "b"}, set, "SetInsert must not mutate its input")
	assert.Equal(t, []string{"a", "b", "c"}, inserted)
	assert.Equal(t, []string{"a", "b"}, insertedDuplicate)
	inserted[0] = "mutated"
	assert.Equal(t, "a", set[0], "SetInsert must not share the input backing array")

	removedSet := actorrt.SetRemove(set, "a")
	assert.Equal(t, []string{"a", "b"}, set, "SetRemove must not mutate its input")
	assert.Equal(t, []string{"b"}, removedSet)
	removedSet[0] = "mutated"
	assert.Equal(t, "b", set[1], "SetRemove must not share the input backing array")

	seq := make([]string, 2, 8)
	seq[0], seq[1] = "x", "y"
	assert.True(t, actorrt.SeqHas(seq, "y"))
	assert.Equal(t, 2, actorrt.SeqLen(seq))
	assert.Equal(t, "x", actorrt.SeqHead(seq))

	tail := actorrt.SeqTail(seq)
	assert.Equal(t, []string{"y"}, tail)
	assert.NotSame(t, &seq[1], &tail[0], "SeqTail must return an independent backing array")
	tail[0] = "mutated"
	assert.Equal(t, "y", seq[1], "SeqTail must not alias its input")

	appended := actorrt.SeqAppend(seq, "z")
	assert.Equal(t, []string{"x", "y"}, seq, "SeqAppend must not mutate its input")
	assert.Equal(t, []string{"x", "y", "z"}, appended)
	appended[0] = "mutated"
	assert.Equal(t, "x", seq[0], "SeqAppend must not share the input backing array")

	prepended := actorrt.SeqPrepend("w", seq)
	assert.Equal(t, []string{"x", "y"}, seq, "SeqPrepend must not mutate its input")
	assert.Equal(t, []string{"w", "x", "y"}, prepended)
	prepended[1] = "mutated"
	assert.Equal(t, "x", seq[0], "SeqPrepend must not share the input backing array")

	shrunk := actorrt.SeqRemove(seq, "x")
	assert.Equal(t, []string{"x", "y"}, seq, "SeqRemove must not mutate its input")
	assert.Equal(t, []string{"y"}, shrunk)
	shrunk[0] = "mutated"
	assert.Equal(t, "y", seq[1], "SeqRemove must not share the input backing array")

	// MapSet must copy, not mutate in place.
	m := map[string]int{"k": 1, "j": 2}
	assert.Equal(t, 1, actorrt.MapGet(m, "k"))
	extended := actorrt.MapSet(m, "x", 3)
	overridden := actorrt.MapSet(m, "k", 9)
	assert.Equal(t, map[string]int{"k": 1, "j": 2}, m, "MapSet must not mutate its input")
	assert.Equal(t, map[string]int{"k": 1, "j": 2, "x": 3}, extended)
	assert.Equal(t, map[string]int{"k": 9, "j": 2}, overridden)
	extended["sneaky"] = 4
	delete(extended, "k")
	assert.Equal(t, map[string]int{"k": 1, "j": 2}, m, "MapSet must not share the input map")
	empty := actorrt.MapReset(m)
	assert.NotNil(t, empty, "MapReset must return a usable empty map")
	assert.Empty(t, empty)
	assert.Equal(t, map[string]int{"k": 1, "j": 2}, m, "MapReset must not mutate its input")
	empty["fresh"] = 7
	assert.Equal(t, map[string]int{"k": 1, "j": 2}, m, "MapReset must not share the input map")
	assert.NotNil(t, actorrt.MapReset[string, int](nil), "MapReset must keep empty maps non-nil")
	assert.Equal(t, []string{"j", "k"}, actorrt.SortedKeys(m))
}
