package testutil_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/dapr/go-sdk/client"

	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/testutil"
)

func TestCountingStateManager_AccountingAndRollbackPurity(t *testing.T) {
	ctx := context.Background()
	mem := actorrt.NewMemStateManager()
	spy := testutil.NewCountingStateManager(mem)

	// Commit initial raw string state v1.
	if err := spy.Set(ctx, "k", "v1-payload"); err != nil {
		t.Fatalf("Set v1: %v", err)
	}
	if spy.Writes.Load() != 0 {
		t.Fatalf("Writes before Save = %d, want 0", spy.Writes.Load())
	}
	if err := spy.Save(ctx); err != nil {
		t.Fatalf("Save v1: %v", err)
	}
	if spy.Writes.Load() != 1 || spy.BytesWritten.Load() != int64(len("v1-payload")) {
		t.Fatalf("after Save v1: Writes=%d BytesWritten=%d", spy.Writes.Load(), spy.BytesWritten.Load())
	}
	bytesAfterV1 := spy.BytesWritten.Load()

	// Inject Save failure for v2: underlying durable store must stay at v1.
	errSaveBoom := errors.New("disk full")
	spy.FailNextSave(errSaveBoom)
	if err := spy.Set(ctx, "k", "v2-uncommitted"); err != nil {
		t.Fatalf("Set v2: %v", err)
	}
	if err := spy.Save(ctx); !errors.Is(err, errSaveBoom) {
		t.Fatalf("Save v2: got %v, want %v", err, errSaveBoom)
	}
	// Rollback purity: Writes and BytesWritten did not advance.
	if spy.Writes.Load() != 1 || spy.BytesWritten.Load() != bytesAfterV1 {
		t.Fatalf("failed Save mutated counters: Writes=%d BytesWritten=%d", spy.Writes.Load(), spy.BytesWritten.Load())
	}
	// Simulate actor deactivation (durable store check) to prove v2 was NOT committed.
	reloaded := mem.SimulateDeactivate()
	var got string
	if err := reloaded.Get(ctx, "k", &got); err != nil {
		t.Fatalf("reloaded Get: %v", err)
	}
	if got != "v1-payload" {
		t.Fatalf("durable store corrupted after failed Save: %q", got)
	}

	// Flush discards staged v2 and resets staged byte accounting.
	spy.Flush(ctx)

	// Inject Load failure: returns error without incrementing Reads.
	errLoadBoom := errors.New("store timeout")
	spy.FailNextLoad(errLoadBoom)
	var ignored string
	if err := spy.Get(ctx, "k", &ignored); !errors.Is(err, errLoadBoom) {
		t.Fatalf("Get with FailNextLoad: got %v, want %v", err, errLoadBoom)
	}
	if spy.Reads.Load() != 0 {
		t.Fatalf("Reads after injected load failure = %d, want 0", spy.Reads.Load())
	}

	// Successful Get increments Reads and BytesRead.
	var loaded string
	if err := spy.Get(ctx, "k", &loaded); err != nil {
		t.Fatalf("Get v1: %v", err)
	}
	if loaded != "v1-payload" || spy.Reads.Load() != 1 || spy.BytesRead.Load() != int64(len("v1-payload")) {
		t.Fatalf("after Get v1: loaded=%q Reads=%d BytesRead=%d", loaded, spy.Reads.Load(), spy.BytesRead.Load())
	}

	// Inject Delete failure: Remove returns error without deleting key or incrementing Deletes.
	errDelBoom := errors.New("delete denied")
	spy.FailNextDelete(errDelBoom)
	if err := spy.Remove(ctx, "k"); !errors.Is(err, errDelBoom) {
		t.Fatalf("Remove with FailNextDelete: got %v, want %v", err, errDelBoom)
	}
	if spy.Deletes.Load() != 0 {
		t.Fatalf("Deletes after injected failure = %d, want 0", spy.Deletes.Load())
	}
	present, err := spy.Contains(ctx, "k")
	if err != nil || !present {
		t.Fatalf("key vanished after failed Remove: present=%v err=%v", present, err)
	}

	// Successful Remove + Save.
	if err := spy.Remove(ctx, "k"); err != nil {
		t.Fatalf("Remove k: %v", err)
	}
	if spy.Deletes.Load() != 1 {
		t.Fatalf("Deletes = %d, want 1", spy.Deletes.Load())
	}
	if err := spy.Save(ctx); err != nil {
		t.Fatalf("Save delete: %v", err)
	}
	present, err = mem.SimulateDeactivate().Contains(ctx, "k")
	if err != nil || present {
		t.Fatalf("key still present after committed delete: present=%v err=%v", present, err)
	}
}

func TestCountingStateManager_ActorRTSaveAtomicAndLoadEnvelope(t *testing.T) {
	ctx := context.Background()
	mem := actorrt.NewMemStateManager()
	spy := testutil.NewCountingStateManager(mem)

	type ctrl struct{ Step int }
	type dom struct{ Note string }

	// FailNextLoad triggers even on an empty store via Contains inside LoadEnvelope.
	errLoad := errors.New("load unavailable")
	spy.FailNextLoad(errLoad)
	if _, err := actorrt.LoadEnvelope[ctrl, dom](ctx, spy); !errors.Is(err, errLoad) {
		t.Fatalf("LoadEnvelope with FailNextLoad: got %v, want %v", err, errLoad)
	}

	// SaveAtomic with FailNextSave must flush staged cache and leave durable state empty.
	errSave := errors.New("save unavailable")
	spy.FailNextSave(errSave)
	err := actorrt.SaveAtomic(ctx, spy, "TestActor", "id-1", actorrt.PersistedEnvelope[ctrl, dom]{
		Control: ctrl{Step: 1},
		Domain:  dom{Note: "uncommitted"},
	})
	if !errors.Is(err, errSave) {
		t.Fatalf("SaveAtomic with FailNextSave: got %v, want %v", err, errSave)
	}
	env, err := actorrt.LoadEnvelope[ctrl, dom](ctx, spy)
	if err != nil {
		t.Fatalf("LoadEnvelope after rolled-back SaveAtomic: %v", err)
	}
	if env.Control.Step != 0 || env.Domain.Note != "" {
		t.Fatalf("dirty read leaked after rolled-back SaveAtomic: %+v", env)
	}

	// Subsequent SaveAtomic succeeds and commits cleanly.
	if err := actorrt.SaveAtomic(ctx, spy, "TestActor", "id-1", actorrt.PersistedEnvelope[ctrl, dom]{
		Control: ctrl{Step: 2},
		Domain:  dom{Note: "committed"},
	}); err != nil {
		t.Fatalf("SaveAtomic commit: %v", err)
	}
	if spy.Writes.Load() != 1 {
		t.Fatalf("expected 1 write after SaveAtomic: Writes=%d", spy.Writes.Load())
	}
}

type recordingActorClient struct {
	client.Client
	mu    sync.Mutex
	gets  int64
	saves int64
	bytes int64
	store map[string][]byte
}

func newRecordingActorClient() *recordingActorClient {
	return &recordingActorClient{store: map[string][]byte{}}
}

func (r *recordingActorClient) GetActorState(_ context.Context, req *client.GetActorStateRequest) (*client.GetActorStateResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gets++
	raw := r.store[req.KeyName]
	if len(raw) == 0 {
		return &client.GetActorStateResponse{}, nil
	}
	cp := append([]byte(nil), raw...)
	return &client.GetActorStateResponse{Data: cp}, nil
}

func (r *recordingActorClient) SaveStateTransactionally(_ context.Context, _, _ string, ops []*client.ActorStateOperation) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.saves++
	for _, op := range ops {
		if op.OperationType == "delete" {
			delete(r.store, op.Key)
			continue
		}
		r.bytes += int64(len(op.Value))
		r.store[op.Key] = append([]byte(nil), op.Value...)
	}
	return nil
}

type revisionMarshaler struct {
	marshalCalls int
	value        int
}

func (r *revisionMarshaler) MarshalJSON() ([]byte, error) {
	r.marshalCalls++
	return strconv.AppendInt(nil, int64(r.marshalCalls), 10), nil
}

func (r *revisionMarshaler) UnmarshalJSON(data []byte) error {
	v, err := strconv.Atoi(string(data))
	if err != nil {
		return err
	}
	r.value = v
	return nil
}

// TestCountingStateManager_NoExtraMarshalJSON is the regression test for QC-002:
// wrapping daprhost.NewActorStateManager must never invoke user MarshalJSON
// during Set staging or Get reads, and must persist the exact revision emitted
// by the single real serialization at Save.
func TestCountingStateManager_NoExtraMarshalJSON(t *testing.T) {
	ctx := context.Background()
	backend := newRecordingActorClient()
	clientSpy := testutil.NewCountingActorStateClient(backend)
	sm := testutil.NewCountingStateManager(daprhost.NewActorStateManager("Revision", "one", clientSpy))

	src := new(revisionMarshaler)
	if err := sm.Set(ctx, "k", src); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if src.marshalCalls != 0 {
		t.Fatalf("staging Set invoked MarshalJSON %d time(s), want 0", src.marshalCalls)
	}
	if err := sm.Save(ctx); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if src.marshalCalls != 1 {
		t.Fatalf("after Save MarshalJSON calls = %d, want 1", src.marshalCalls)
	}
	if got := string(backend.store["k"]); got != "1" {
		t.Fatalf("persisted backend payload = %q, want \"1\"", got)
	}
	if clientSpy.Writes.Load() != 1 || clientSpy.BytesWritten.Load() != 1 {
		t.Fatalf("clientSpy after Save: Writes=%d BytesWritten=%d, want 1 and 1", clientSpy.Writes.Load(), clientSpy.BytesWritten.Load())
	}

	// Reading into a reply implementing MarshalJSON must add zero MarshalJSON calls.
	var reply revisionMarshaler
	if err := sm.Get(ctx, "k", &reply); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if reply.value != 1 {
		t.Fatalf("reply.value = %d, want 1", reply.value)
	}
	if reply.marshalCalls != 0 {
		t.Fatalf("Get invoked reply.MarshalJSON %d time(s), want 0", reply.marshalCalls)
	}

	// Reading through a cold state manager also adds zero MarshalJSON calls and records exact bytes.
	coldSM := testutil.NewCountingStateManager(daprhost.NewActorStateManager("Revision", "one", clientSpy))
	var coldReply revisionMarshaler
	if err := coldSM.Get(ctx, "k", &coldReply); err != nil {
		t.Fatalf("cold Get: %v", err)
	}
	if coldReply.value != 1 || coldReply.marshalCalls != 0 {
		t.Fatalf("cold Get: value=%d marshalCalls=%d, want 1 and 0", coldReply.value, coldReply.marshalCalls)
	}
	if clientSpy.Reads.Load() != 1 || clientSpy.BytesRead.Load() != 1 {
		t.Fatalf("clientSpy after cold Get: Reads=%d BytesRead=%d, want 1 and 1", clientSpy.Reads.Load(), clientSpy.BytesRead.Load())
	}
}

// TestCountingActorStateClient_ExactPhysicalIO verifies that
// CountingActorStateClient matches actual backend reads (cold vs warm Contains),
// transactions (no-op Save), and final serialized JSON bytes (superseded Set).
func TestCountingActorStateClient_ExactPhysicalIO(t *testing.T) {
	ctx := context.Background()
	backend := newRecordingActorClient()
	oracle := testutil.NewCountingActorStateClient(backend)
	sm := daprhost.NewActorStateManager("Budget", "one", oracle)

	// Cold Contains on missing key costs 1 backend read; warm Contains costs 0.
	present, err := sm.Contains(ctx, "missing")
	if err != nil || present {
		t.Fatalf("cold Contains: present=%v err=%v", present, err)
	}
	present, err = sm.Contains(ctx, "missing")
	if err != nil || present {
		t.Fatalf("warm Contains: present=%v err=%v", present, err)
	}

	// No-op Save costs 0 backend writes.
	if err := sm.Save(ctx); err != nil {
		t.Fatalf("no-op Save: %v", err)
	}

	// Overwriting staged key before Save persists only the final 7-byte JSON value `"final"`.
	if err := sm.Set(ctx, "k", "superseded"); err != nil {
		t.Fatalf("Set superseded: %v", err)
	}
	if err := sm.Set(ctx, "k", "final"); err != nil {
		t.Fatalf("Set final: %v", err)
	}
	if err := sm.Save(ctx); err != nil {
		t.Fatalf("Save final: %v", err)
	}

	if backend.gets != 1 || oracle.Reads.Load() != 1 {
		t.Fatalf("reads mismatch: backend=%d oracle=%d, want 1", backend.gets, oracle.Reads.Load())
	}
	if backend.saves != 1 || oracle.Writes.Load() != 1 {
		t.Fatalf("writes mismatch: backend=%d oracle=%d, want 1", backend.saves, oracle.Writes.Load())
	}
	if backend.bytes != 7 || oracle.BytesWritten.Load() != 7 {
		t.Fatalf("bytes mismatch: backend=%d oracle=%d, want 7", backend.bytes, oracle.BytesWritten.Load())
	}

	// Injected backend save fault does not mutate backend or increment Writes.
	errBoom := errors.New("backend down")
	oracle.FailNextSave(errBoom)
	if err := sm.Set(ctx, "k", "uncommitted"); err != nil {
		t.Fatalf("Set uncommitted: %v", err)
	}
	if err := sm.Save(ctx); !errors.Is(err, errBoom) {
		t.Fatalf("Save with FailNextSave: got %v, want %v", err, errBoom)
	}
	if string(backend.store["k"]) != `"final"` || oracle.Writes.Load() != 1 {
		t.Fatalf("failed backend Save leaked mutation: store=%q Writes=%d", string(backend.store["k"]), oracle.Writes.Load())
	}

	// Nil inner client returns ErrNilDaprClient cleanly.
	nilClient := testutil.NewCountingActorStateClient(nil)
	if _, err := nilClient.GetActorState(ctx, &client.GetActorStateRequest{}); !errors.Is(err, testutil.ErrNilDaprClient) {
		t.Fatalf("GetActorState on nil client: %v", err)
	}
	if err := nilClient.SaveStateTransactionally(ctx, "T", "1", nil); !errors.Is(err, testutil.ErrNilDaprClient) {
		t.Fatalf("SaveStateTransactionally on nil client: %v", err)
	}
}

func TestCountingStateManager_NilInnerAndTTL(t *testing.T) {
	ctx := context.Background()
	nilSpy := testutil.NewCountingStateManager(nil)
	if err := nilSpy.Add(ctx, "k", "v"); !errors.Is(err, testutil.ErrNilStateManager) {
		t.Fatalf("Add on nil inner: %v", err)
	}
	if err := nilSpy.Set(ctx, "k", "v"); !errors.Is(err, testutil.ErrNilStateManager) {
		t.Fatalf("Set on nil inner: %v", err)
	}
	if err := nilSpy.SetWithTTL(ctx, "k", "v", time.Second); !errors.Is(err, testutil.ErrNilStateManager) {
		t.Fatalf("SetWithTTL on nil inner: %v", err)
	}
	if err := nilSpy.Get(ctx, "k", new(string)); !errors.Is(err, testutil.ErrNilStateManager) {
		t.Fatalf("Get on nil inner: %v", err)
	}
	if _, err := nilSpy.Contains(ctx, "k"); !errors.Is(err, testutil.ErrNilStateManager) {
		t.Fatalf("Contains on nil inner: %v", err)
	}
	if err := nilSpy.Remove(ctx, "k"); !errors.Is(err, testutil.ErrNilStateManager) {
		t.Fatalf("Remove on nil inner: %v", err)
	}
	if err := nilSpy.Save(ctx); !errors.Is(err, testutil.ErrNilStateManager) {
		t.Fatalf("Save on nil inner: %v", err)
	}
	nilSpy.Flush(ctx) // must not panic

	mem := actorrt.NewMemStateManager()
	spy := testutil.NewCountingStateManager(mem)
	if err := spy.Add(ctx, "a", "hello"); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := spy.SetWithTTL(ctx, "b", json.RawMessage(`"world"`), time.Minute); err != nil {
		t.Fatalf("SetWithTTL: %v", err)
	}
	if err := spy.Save(ctx); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if spy.BytesWritten.Load() != int64(len("hello")+len(`"world"`)) {
		t.Fatalf("BytesWritten = %d, want %d", spy.BytesWritten.Load(), len("hello")+len(`"world"`))
	}
}

func TestCallSpyAndCounter_DeterministicConcurrency(t *testing.T) {
	var ctr testutil.Counter
	spy := testutil.NewCallSpy[int]()

	if _, ok := spy.Last(); ok {
		t.Fatalf("expected Last()=false on empty CallSpy")
	}

	const total = 32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- spy.WaitForCount(ctx, total)
	}()

	var wg sync.WaitGroup
	for i := range total {
		wg.Add(1)
		go func(v int) {
			defer wg.Done()
			ctr.Inc()
			spy.Record(v)
		}(i)
	}
	wg.Wait()

	if err := <-waitDone; err != nil {
		t.Fatalf("WaitForCount: %v", err)
	}
	if spy.Count() != total || ctr.Load() != total {
		t.Fatalf("Count=%d Counter=%d, want %d", spy.Count(), ctr.Load(), total)
	}

	// Defensive copy check: mutating returned slice must not affect spy.
	got := spy.Calls()
	got[0] = -999
	if spy.Calls()[0] == -999 {
		t.Fatalf("Calls() exposed internal backing slice")
	}

	// WaitForCount returns ctx.Err() on canceled context without sleeping.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if err := spy.WaitForCount(canceledCtx, total+10); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitForCount on canceled ctx: got %v, want context.Canceled", err)
	}

	spy.Reset()
	ctr.Reset()
	if spy.Count() != 0 || ctr.Load() != 0 {
		t.Fatalf("after Reset: Count=%d Counter=%d", spy.Count(), ctr.Load())
	}
}
