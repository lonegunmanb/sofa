package daprhost

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dapr/go-sdk/actor"
	"github.com/dapr/go-sdk/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingClient is a daprclient.Client stub that records actor-state traffic and never
// touches the network. Only the two methods the state manager is allowed to call are
// overridden; the embedded interface panics if anything else is invoked.
type countingClient struct {
	client.Client

	mu           sync.Mutex
	gets         int
	getKeys      []string
	saves        int
	failSave     bool
	commitOnFail bool
	ops          []*client.ActorStateOperation
	data         map[string][]byte
}

func newCountingClient(data map[string][]byte) *countingClient {
	if data == nil {
		data = map[string][]byte{}
	}
	return &countingClient{data: data}
}

func (c *countingClient) GetActorState(_ context.Context, req *client.GetActorStateRequest) (*client.GetActorStateResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gets++
	c.getKeys = append(c.getKeys, req.KeyName)
	return &client.GetActorStateResponse{Data: slices.Clone(c.data[req.KeyName])}, nil
}

func (c *countingClient) SaveStateTransactionally(_ context.Context, actorType, actorID string, operations []*client.ActorStateOperation) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.saves++
	if actorType == "" || actorID == "" {
		return errors.New("actor type and id are required")
	}
	if c.failSave {
		if !c.commitOnFail {
			return errors.New("simulated save failure")
		}
		for _, op := range operations {
			if op.OperationType == "delete" {
				delete(c.data, op.Key)
				continue
			}
			c.data[op.Key] = slices.Clone(op.Value)
		}
		c.failSave = false
		c.commitOnFail = false
		return errors.New("simulated ambiguous save failure after commit")
	}
	c.ops = nil
	for _, op := range operations {
		c.ops = append(c.ops, &client.ActorStateOperation{
			OperationType: op.OperationType,
			Key:           op.Key,
			Value:         slices.Clone(op.Value),
			TTLInSeconds:  op.TTLInSeconds,
		})
	}
	return nil
}

func (c *countingClient) getCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gets
}

func (c *countingClient) saveCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.saves
}

func (c *countingClient) recordedOps() []*client.ActorStateOperation {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.ops)
}

func (c *countingClient) setFailSave(fail bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failSave = fail
	c.commitOnFail = false
}

func (c *countingClient) setAmbiguousSaveFailure() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failSave = true
	c.commitOnFail = true
}

func (c *countingClient) resetOps() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ops = nil
}

func newTestStateManager(t *testing.T, c *countingClient) actor.StateManagerContext {
	t.Helper()
	sm := NewActorStateManager("RunActor", "run-1", c)
	require.NotNil(t, sm)
	return sm
}

// stagedKinds snapshots the internal change kind of every tracked key so add/update/remove
// intent can be asserted even though add and update share the wire-level "upsert" operation.
func stagedKinds(t *testing.T, sm actor.StateManagerContext) map[string]opKind {
	t.Helper()
	impl, ok := sm.(interface {
		stagedSnapshot() map[string]opKind
	})
	require.True(t, ok, "state manager must expose stagedSnapshot for tests")
	return impl.stagedSnapshot()
}

func TestActorStateManagerSingleReadOnContainsThenGet(t *testing.T) {
	payload, err := json.Marshal(map[string]any{"run_id": "run-1", "status": "RUNNING"})
	require.NoError(t, err)
	stub := newCountingClient(map[string][]byte{"run": payload})
	sm := newTestStateManager(t, stub)
	ctx := context.Background()

	ok, err := sm.Contains(ctx, "run")
	require.NoError(t, err)
	require.True(t, ok, "cold Contains must report the key exists")
	assert.Equal(t, 1, stub.getCount(), "cold Contains performs exactly one GetActorState")

	var got map[string]any
	require.NoError(t, sm.Get(ctx, "run", &got))
	assert.Equal(t, 1, stub.getCount(), "Get after Contains must reuse the cached bytes, not re-RPC")

	encoded, err := json.Marshal(got)
	require.NoError(t, err)
	assert.JSONEq(t, string(payload), string(encoded))
}

func TestActorStateManagerAbsentKeyDoesNotPoisonContains(t *testing.T) {
	stub := newCountingClient(nil)
	sm := newTestStateManager(t, stub)
	ctx := context.Background()

	var dst map[string]any
	require.Error(t, sm.Get(ctx, "missing", &dst), "Get on an absent key must fail")
	assert.Equal(t, 1, stub.getCount())

	ok, err := sm.Contains(ctx, "missing")
	require.NoError(t, err)
	assert.False(t, ok, "an absent key must never be cached as present")
	assert.Equal(t, 1, stub.getCount(), "Contains must reuse the absent record without another RPC")

	// The absent record stays authoritative for subsequent reads as well.
	require.Error(t, sm.Get(ctx, "missing", &dst))
	assert.Equal(t, 1, stub.getCount())
}

func TestActorStateManagerSaveTransactionOperations(t *testing.T) {
	ctx := context.Background()

	t.Run("add update remove", func(t *testing.T) {
		stub := newCountingClient(map[string][]byte{
			"cached": []byte(`{"v":1}`),
			"gone":   []byte(`{"v":9}`),
		})
		sm := newTestStateManager(t, stub)

		require.NoError(t, sm.Set(ctx, "fresh", map[string]string{"a": "b"}))

		var cached map[string]any
		require.NoError(t, sm.Get(ctx, "cached", &cached), "reading a key caches it for a later update")
		require.NoError(t, sm.Set(ctx, "cached", map[string]int{"v": 2}))

		var gone map[string]any
		require.NoError(t, sm.Get(ctx, "gone", &gone))
		require.NoError(t, sm.Remove(ctx, "gone"))

		kinds := stagedKinds(t, sm)
		assert.Equal(t, opAdd, kinds["fresh"], "Set on a fresh key stages an add")
		assert.Equal(t, opUpdate, kinds["cached"], "Set on a cached key stages an update")
		assert.Equal(t, opRemove, kinds["gone"], "Remove on a cached key stages a remove")

		require.NoError(t, sm.Save(ctx))
		assert.Equal(t, 1, stub.saveCount())

		ops := stub.recordedOps()
		require.Len(t, ops, 3)
		byKey := map[string]*client.ActorStateOperation{}
		for _, op := range ops {
			byKey[op.Key] = op
		}

		fresh := byKey["fresh"]
		require.NotNil(t, fresh)
		assert.Equal(t, "upsert", fresh.OperationType)
		assert.JSONEq(t, `{"a":"b"}`, string(fresh.Value))

		updated := byKey["cached"]
		require.NotNil(t, updated)
		assert.Equal(t, "upsert", updated.OperationType)
		assert.JSONEq(t, `{"v":2}`, string(updated.Value), "update must marshal its own value, not reuse the add buffer")

		removed := byKey["gone"]
		require.NotNil(t, removed)
		assert.Equal(t, "delete", removed.OperationType)
		assert.Empty(t, removed.Value)

		after := stagedKinds(t, sm)
		assert.Equal(t, opNone, after["fresh"])
		assert.Equal(t, opNone, after["cached"])
		_, stillTracked := after["gone"]
		assert.False(t, stillTracked, "a saved removal stops being tracked")
	})

	t.Run("no changes issues no transaction", func(t *testing.T) {
		stub := newCountingClient(map[string][]byte{"cached": []byte(`{"v":1}`)})
		sm := newTestStateManager(t, stub)

		var cached map[string]any
		require.NoError(t, sm.Get(ctx, "cached", &cached))

		require.NoError(t, sm.Save(ctx))
		assert.Equal(t, 0, stub.saveCount(), "Save with no staged changes must not call SaveStateTransactionally")
	})

	t.Run("failed save keeps pending state for retry", func(t *testing.T) {
		stub := newCountingClient(nil)
		sm := newTestStateManager(t, stub)
		require.NoError(t, sm.Set(ctx, "fresh", map[string]string{"a": "b"}))

		stub.setFailSave(true)
		require.Error(t, sm.Save(ctx))
		assert.Equal(t, opAdd, stagedKinds(t, sm)["fresh"], "a failed save must keep the add staged")

		stub.setFailSave(false)
		stub.resetOps()
		require.NoError(t, sm.Save(ctx))
		assert.Equal(t, 2, stub.saveCount())

		ops := stub.recordedOps()
		require.Len(t, ops, 1)
		assert.Equal(t, "fresh", ops[0].Key)
		assert.Equal(t, "upsert", ops[0].OperationType)
		assert.JSONEq(t, `{"a":"b"}`, string(ops[0].Value))
	})

	t.Run("ttl is propagated", func(t *testing.T) {
		stub := newCountingClient(nil)
		sm := newTestStateManager(t, stub)
		require.NoError(t, sm.SetWithTTL(ctx, "leasing", map[string]string{"holder": "a"}, 90*time.Second))

		require.NoError(t, sm.Save(ctx))
		ops := stub.recordedOps()
		require.Len(t, ops, 1)
		require.NotNil(t, ops[0].TTLInSeconds)
		assert.Equal(t, int64(90), *ops[0].TTLInSeconds)
	})
}

func TestActorStateManagerNoErrorAfterSave(t *testing.T) {
	stub := newCountingClient(nil)
	sm := newTestStateManager(t, stub)
	ctx := context.Background()

	require.NoError(t, sm.Set(ctx, "counter", map[string]int{"n": 7}))
	require.NoError(t, sm.Save(ctx))
	require.Equal(t, 0, stub.getCount(), "a staged Set never reads from the store")

	var got map[string]int
	require.NoError(t, sm.Get(ctx, "counter", &got))
	assert.Equal(t, 0, stub.getCount(), "Get after Save must serve the saved value from cache")
	assert.Equal(t, map[string]int{"n": 7}, got)
}

// TestCachedStateManager_ColdOpAddSaveFailureFlushDoesNotWedgeGet reproduces the latent cold-key
// flush defect: a never-fetched key staged with Set becomes opAdd with no raw bytes. If Flush
// coerces it to opNone instead of dropping it, Contains reports the key as present forever and Get
// fails with "state is not loaded".
func TestCachedStateManager_ColdOpAddSaveFailureFlushDoesNotWedgeGet(t *testing.T) {
	stub := newCountingClient(nil)
	stub.failSave = true
	sm := newTestStateManager(t, stub)
	ctx := context.Background()

	require.NoError(t, sm.Set(ctx, "fresh", map[string]string{"a": "b"}))
	require.Error(t, sm.Save(ctx), "the injected save failure must surface")

	sm.Flush(ctx)

	present, err := sm.Contains(ctx, "fresh")
	require.NoError(t, err)
	require.False(t, present, "a flushed cold key must not masquerade as present")

	var dst map[string]string
	err = sm.Get(ctx, "fresh", &dst)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "state is not loaded",
		"the flushed key must fall back to a real remote read instead of a poisoned cache entry")
}

// TestCachedStateManager_ColdOpAddFlushRefetchesExistingRemoteValue proves a flushed cold key is
// neither cached as empty nor recorded as absent: a pre-existing remote value must be fetched again
// and returned, discarding the failed staged write.
func TestCachedStateManager_ColdOpAddFlushRefetchesExistingRemoteValue(t *testing.T) {
	remote, err := json.Marshal(map[string]string{"a": "remote"})
	require.NoError(t, err)
	stub := newCountingClient(map[string][]byte{"fresh": remote})
	stub.setFailSave(true)
	sm := newTestStateManager(t, stub)
	ctx := context.Background()

	require.NoError(t, sm.Set(ctx, "fresh", map[string]string{"a": "staged"}))
	require.Error(t, sm.Save(ctx), "the injected save failure must surface")
	sm.Flush(ctx)

	before := stub.getCount()
	present, err := sm.Contains(ctx, "fresh")
	require.NoError(t, err)
	require.True(t, present, "the key exists remotely, so a flushed cold key must not be marked absent")
	require.Greater(t, stub.getCount(), before, "Contains must refetch remote state after Flush")

	var got map[string]string
	require.NoError(t, sm.Get(ctx, "fresh", &got))
	assert.Equal(t, map[string]string{"a": "remote"}, got,
		"the failed staged write must be discarded in favour of the durable remote value")
}

func TestCachedStateManager_FlushRefetchesAmbiguousCommittedValue(t *testing.T) {
	oldRaw, err := json.Marshal(map[string]string{"state": "old"})
	require.NoError(t, err)
	stub := newCountingClient(map[string][]byte{"cached": oldRaw})
	sm := newTestStateManager(t, stub)
	ctx := context.Background()

	var got map[string]string
	require.NoError(t, sm.Get(ctx, "cached", &got))
	require.Equal(t, map[string]string{"state": "old"}, got)

	require.NoError(t, sm.Set(ctx, "cached", map[string]string{"state": "committed"}))
	stub.setAmbiguousSaveFailure()
	require.Error(t, sm.Save(ctx), "the ambiguous transaction surfaces an error")

	sm.Flush(ctx)

	before := stub.getCount()
	got = nil
	require.NoError(t, sm.Get(ctx, "cached", &got))
	require.Greater(t, stub.getCount(), before, "Flush must force a remote read after an ambiguous commit")
	assert.Equal(t, map[string]string{"state": "committed"}, got)
}
