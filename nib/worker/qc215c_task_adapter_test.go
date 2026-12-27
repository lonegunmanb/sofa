package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type qcRecordingBlobStore struct {
	blob.Store
	mu   sync.Mutex
	puts []string
}

func (s *qcRecordingBlobStore) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	s.mu.Lock()
	s.puts = append(s.puts, key)
	s.mu.Unlock()
	return s.Store.Put(ctx, key, r, expectedSHA256)
}

func (s *qcRecordingBlobStore) putKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.puts...)
}

type qcRecordingEventSink struct {
	mu     sync.Mutex
	events []executor.Event
}

func (s *qcRecordingEventSink) Emit(_ context.Context, event executor.Event) error {
	s.mu.Lock()
	s.events = append(s.events, event)
	s.mu.Unlock()
	return nil
}

func (s *qcRecordingEventSink) snapshot() []executor.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]executor.Event(nil), s.events...)
}

// QC-005: a generic nib worker with a stock executor must keep its existing
// event delivery and must not create Sofa-shaped log archive objects.
func TestQC215cGenericNibWorkerDoesNotArchiveSofaObject(t *testing.T) {
	base, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	store := &qcRecordingBlobStore{Store: base}
	events := &qcRecordingEventSink{}
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		if err := rt.Events().Emit(ctx, executor.Event{
			Type:      "harness.assistant_message",
			Payload:   json.RawMessage(`{"kind":"assistant_message","text":"generic completion"}`),
			CreatedAt: time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC),
		}); err != nil {
			return executor.Outcome{}, err
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("test.exec", exec))
	tasks := &fakeTasks{}
	w, err := NewTaskWorker(Options{
		ProcessID: "proc-1",
		AppID:     "generic-app",
		Executors: builtin,
		Capacity: Capacity{
			MaxConcurrency:         1,
			Arch:                   "amd64",
			TotalMilliCPU:          4000,
			AllocatableMilliCPU:    3000,
			TotalMemoryBytes:       8 << 30,
			AllocatableMemoryBytes: 6 << 30,
			AllowHostSandbox:       true,
		},
		Registry:  &fakeRegistry{},
		Tasks:     tasks,
		BlobStore: store,
		EventSink: events,
	})
	require.NoError(t, err)
	req := startTaskRequest("proc-1", "generic-task", "generic-lease")
	req.Spec.Owner = model.OwnerRef{Namespace: "other", Kind: "widget", ID: "r", SubID: "worker.a"}
	req.Spec.Payload = nil
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, 2*time.Second, 10*time.Millisecond)

	evs := events.snapshot()
	require.Len(t, evs, 1)
	assert.Equal(t, "harness.assistant_message", evs[0].Type)
	assert.Empty(t, store.putKeys(), "generic nib worker must not write Sofa archive objects")
	completes := tasks.completes
	require.Len(t, completes, 1)
	assert.Equal(t, model.TaskStatusSucceeded, completes[0].Status)
}

// QC-003: a task-scoped store configured through TaskBlobStoreForTask (without
// a global BlobStore) must persist nonempty checkpoints under the configured
// key and report the matching digest.
func TestQC215cRuntimeCheckpointUsesConfiguredScopedTaskStore(t *testing.T) {
	base, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	scoped := &qcRecordingBlobStore{Store: base}
	tasks := &fakeTasks{}
	w, err := NewTaskWorker(Options{
		ProcessID: "proc-1",
		AppID:     "app",
		Registry:  &fakeRegistry{},
		Tasks:     tasks,
		TaskBlobStoreForTask: func(context.Context, executor.AssignedTask) (blob.Store, error) {
			return scoped, nil
		},
		CheckpointKeyFunc: func(executor.AssignedTask, uint64) string {
			return "runs/r/checkpoints/worker.a/seq-000001.json"
		},
	})
	require.NoError(t, err)
	require.Nil(t, w.opts.BlobStore)
	assign := executor.AssignedTask{
		TaskID:     "task-cp",
		Generation: 1,
		Attempt:    1,
		LeaseID:    "lease-cp",
		Spec: model.TaskSpec{
			TaskID:  "task-cp",
			Owner:   model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "r", SubID: "worker.a"},
			Payload: json.RawMessage(`{"run_id":"r","node_addr":"worker.a","epoch":2}`),
		},
	}
	act := &activeTask{ctx: context.Background(), assign: assign}
	rt := newTaskRuntime(w, act)
	payload := []byte(`{"step":1}`)
	seq, err := rt.Checkpoints().Save(context.Background(), executor.Checkpoint{Data: payload})
	require.NoError(t, err)
	assert.Equal(t, uint64(1), seq)
	require.Len(t, tasks.checkpoints, 1)
	cp := tasks.checkpoints[0]
	assert.Equal(t, "runs/r/checkpoints/worker.a/seq-000001.json", cp.BlobKey)
	wantDigest := sha256.Sum256(payload)
	assert.Equal(t, hex.EncodeToString(wantDigest[:]), cp.OutcomeDigest)
	assert.Equal(t, []string{cp.BlobKey}, scoped.putKeys())
	rc, meta, err := base.Get(context.Background(), cp.BlobKey, cp.OutcomeDigest)
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()
	assert.Equal(t, cp.OutcomeDigest, meta.SHA256)

	differentKey := "runs/r/checkpoints/worker.a/seq-000002.json"
	_, err = rt.Checkpoints().Save(context.Background(), executor.Checkpoint{Data: []byte("second"), BlobKey: differentKey})
	require.NoError(t, err)
	assert.Equal(t, []string{cp.BlobKey, differentKey}, scoped.putKeys())
	assert.True(t, strings.HasSuffix(tasks.checkpoints[1].BlobKey, differentKey))
}

// QC-005: generic nib workers using a per-task store must keep neutral
// storage keys and never receive Sofa archive/checkpoint naming unless the
// Sofa adapter is explicitly enabled.
func TestQC215cGenericCheckpointUsesNeutralKey(t *testing.T) {
	base, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	scoped := &qcRecordingBlobStore{Store: base}
	events := &qcRecordingEventSink{}
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		if err := rt.Events().Emit(ctx, executor.Event{
			Type:      "harness.assistant_message",
			Payload:   json.RawMessage(`{"kind":"assistant_message","text":"generic checkpoint"}`),
			CreatedAt: time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC),
		}); err != nil {
			return executor.Outcome{}, err
		}
		if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{Data: []byte("generic checkpoint data")}); err != nil {
			return executor.Outcome{}, err
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("test.exec", exec))
	tasks := &fakeTasks{}
	w, err := NewTaskWorker(Options{
		ProcessID: "proc-1",
		AppID:     "generic-app",
		Executors: builtin,
		Capacity: Capacity{
			MaxConcurrency:   1,
			Arch:             "amd64",
			AllowHostSandbox: true,
		},
		Registry: &fakeRegistry{},
		Tasks:    tasks,
		TaskBlobStoreForTask: func(context.Context, executor.AssignedTask) (blob.Store, error) {
			return scoped, nil
		},
		EventSink: events,
	})
	require.NoError(t, err)
	req := startTaskRequest("proc-1", "generic-task", "generic-lease")
	req.Generation = 1
	req.Attempt = 1
	req.Spec.TaskID = "generic-task"
	req.Spec.Owner = model.OwnerRef{Namespace: "other", Kind: "widget", ID: "r", SubID: "worker.a"}
	req.Spec.Payload = nil
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, 2*time.Second, 10*time.Millisecond)

	require.Len(t, tasks.checkpoints, 1)
	cp := tasks.checkpoints[0]
	assert.Equal(t, "generic-task/g1-a1/checkpoints/1.json", cp.BlobKey)
	wantDigest := sha256.Sum256([]byte("generic checkpoint data"))
	assert.Equal(t, hex.EncodeToString(wantDigest[:]), cp.OutcomeDigest)
	assert.Equal(t, []string{cp.BlobKey}, scoped.putKeys())
	for _, key := range scoped.putKeys() {
		assert.False(t, strings.HasPrefix(key, "runs/"), "generic worker must not write Sofa archive objects: %s", key)
	}
	require.Len(t, events.snapshot(), 1)
}

// QC-005: even a payload shaped like a Sofa node assignment must not trigger
// Sofa archive/checkpoint naming without the explicit Sofa adapter opt-in.
func TestQC215cSofaShapedPayloadWithoutAdapterStaysGeneric(t *testing.T) {
	base, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	store := &qcRecordingBlobStore{Store: base}
	events := &qcRecordingEventSink{}
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		if err := rt.Events().Emit(ctx, executor.Event{
			Type:      "harness.assistant_message",
			Payload:   json.RawMessage(`{"kind":"assistant_message","text":"plain sofа-shaped"}`),
			CreatedAt: time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC),
		}); err != nil {
			return executor.Outcome{}, err
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("test.exec", exec))
	tasks := &fakeTasks{}
	w, err := NewTaskWorker(Options{
		ProcessID: "proc-1",
		AppID:     "plain-app",
		Executors: builtin,
		Capacity: Capacity{
			MaxConcurrency:   1,
			Arch:             "amd64",
			AllowHostSandbox: true,
		},
		Registry:  &fakeRegistry{},
		Tasks:     tasks,
		BlobStore: store,
		EventSink: events,
	})
	require.NoError(t, err)
	req := startTaskRequest("proc-1", "sofa-plain-task", "plain-lease")
	req.Spec.Owner = model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "r", SubID: "worker.a"}
	req.Spec.Payload = json.RawMessage(`{"run_id":"r","node_addr":"worker.a","epoch":2}`)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, 2*time.Second, 10*time.Millisecond)

	require.Len(t, events.snapshot(), 1)
	assert.Empty(t, store.putKeys(), "plain TaskWorker must not write implicit Sofa archive objects")
}
