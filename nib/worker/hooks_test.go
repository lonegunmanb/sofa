package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

type hooksRecordingSink struct {
	events []executor.Event
}

func (s *hooksRecordingSink) Emit(_ context.Context, event executor.Event) error {
	s.events = append(s.events, event)
	return nil
}

func TestPutMarkerUnconditionalKeyAndSizeGuards(t *testing.T) {
	t.Parallel()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	validatorCalls := 0
	validatorErr := error(nil)
	w := &TaskWorker{opts: Options{
		BlobStore: store,
		CheckpointMarkerValidator: func(string, []byte) error {
			validatorCalls++
			return validatorErr
		},
	}}
	cp := &taskCheckpointStore{worker: w, store: store}
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		key  string
		data []byte
	}{
		{name: "empty key", key: "  ", data: []byte("x")},
		{name: "invalid key", key: "../escape", data: []byte("x")},
		{name: "empty data", key: "runs/r/marker", data: nil},
		{name: "oversized data", key: "runs/r/marker", data: make([]byte, maxCheckpointMarkerBytes+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := cp.PutMarker(ctx, tc.key, tc.data)
			require.ErrorIs(t, err, ErrCheckpointRejected)
			assert.Contains(t, err.Error(), "invalid checkpoint marker")
		})
	}
	assert.Zero(t, validatorCalls, "unconditional guards must run before the custom validator")

	validatorErr = errors.New("custom rejection")
	err = cp.PutMarker(ctx, "runs/r/marker", []byte("payload"))
	require.ErrorIs(t, err, ErrCheckpointRejected)
	assert.Contains(t, err.Error(), "custom rejection")
	assert.Equal(t, 1, validatorCalls)

	validatorErr = nil
	err = cp.PutMarker(ctx, "runs/r/marker", make([]byte, maxCheckpointMarkerBytes))
	require.NoError(t, err)
	assert.Equal(t, 2, validatorCalls)
}

func TestPutMarkerWithoutValidatorPersists(t *testing.T) {
	t.Parallel()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	cp := &taskCheckpointStore{store: store}
	payload := []byte("payload")
	require.NoError(t, cp.PutMarker(context.Background(), "runs/r/marker", payload))
	reader, meta, err := store.Get(context.Background(), "runs/r/marker", "")
	require.NoError(t, err)
	stored, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	assert.Equal(t, "runs/r/marker", meta.Key)
	assert.Equal(t, payload, stored)
}

func TestCheckpointKeyFuncAndDefaultFallback(t *testing.T) {
	t.Parallel()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	tasks := &fakeTasks{}
	w, err := NewTaskWorker(Options{
		ProcessID: "proc-1",
		AppID:     "app",
		Registry:  &fakeRegistry{},
		Tasks:     tasks,
		BlobStore: store,
		CheckpointKeyFunc: func(task executor.AssignedTask, seq uint64) string {
			if seq == 1 {
				return "custom/" + task.TaskID + "/seq-1.json"
			}
			return "   "
		},
	})
	require.NoError(t, err)
	assign := executor.AssignedTask{
		TaskID: "task-1", Generation: 2, Attempt: 3, LeaseID: "lease-1",
		Spec: model.TaskSpec{TaskID: "task-1"},
	}
	rt := newTaskRuntime(w, &activeTask{ctx: context.Background(), assign: assign})
	_, err = rt.Checkpoints().Save(context.Background(), executor.Checkpoint{Data: []byte("first")})
	require.NoError(t, err)
	_, err = rt.Checkpoints().Save(context.Background(), executor.Checkpoint{Data: []byte("second")})
	require.NoError(t, err)
	require.Len(t, tasks.checkpoints, 2)
	assert.Equal(t, "custom/task-1/seq-1.json", tasks.checkpoints[0].BlobKey)
	assert.Equal(t, "task-1/g2-a3/checkpoints/2.json", tasks.checkpoints[1].BlobKey)
}

func TestDefaultOutcomeEventTypeAndCustomPayloadScrubber(t *testing.T) {
	t.Parallel()
	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_HOOK_SECRET" {
				return "worker", true
			}
			return "", false
		},
	}).Resolve(context.Background(), model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "hooks"},
		[]model.SecretRef{{Name: "hook", Scope: model.SecretScopeRedactOnly, Source: "SOFA_HOOK_SECRET"}})
	require.NoError(t, err)
	defer resolved.Clear()

	t.Run("default outcome event type", func(t *testing.T) {
		sink := &hooksRecordingSink{}
		scrubbing := newScrubbingEventSink(sink, resolved)
		payload := json.RawMessage(`{"status":"SUCCEEDED","result_json":{"worker_label":"worker"}}`)
		require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{
			Type:    "nib.worker.outcome",
			Payload: payload,
		}))
		require.Len(t, sink.events, 1)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(sink.events[0].Payload, &decoded))
		resultJSON, ok := decoded["result_json"].(map[string]any)
		require.True(t, ok, "result_json must stay a JSON object: %s", sink.events[0].Payload)
		assert.NotEqual(t, "worker", resultJSON["worker_label"])
	})

	t.Run("custom scrubber handles payload", func(t *testing.T) {
		sink := &hooksRecordingSink{}
		calls := 0
		scrubbing := newScrubbingEventSinkWithOptions(sink, resolved, "", func(
			originalType string, raw json.RawMessage, scrubStrict func(string) string,
		) (json.RawMessage, bool) {
			calls++
			if originalType != "custom.event" {
				return raw, false
			}
			scrubbed := strings.ReplaceAll(string(raw), "worker", scrubStrict("worker"))
			return json.RawMessage(scrubbed), true
		})
		require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{
			Type:    "custom.event",
			Payload: json.RawMessage(`{"message":"worker"}`),
		}))
		require.Len(t, sink.events, 1)
		assert.Equal(t, 1, calls)
		assert.NotContains(t, string(sink.events[0].Payload), "worker")
	})
}

func TestEventTypeAllowlistPreservesExactTypeAndScrubsPayload(t *testing.T) {
	t.Parallel()
	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_HARNESS_REDACT" {
				return "harness", true
			}
			return "", false
		},
	}).Resolve(context.Background(), model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "hooks"},
		[]model.SecretRef{{Name: "harness", Scope: model.SecretScopeRedactOnly, Source: "SOFA_HARNESS_REDACT"}})
	require.NoError(t, err)
	defer resolved.Clear()

	payload := json.RawMessage(`{"kind":"qc_verdict_summary","result":{"decision":"pass","summary":"harness is ready","issues":[]}}`)
	sink := &hooksRecordingSink{}
	scrubbing := newScrubbingEventSinkWithOptions(
		sink, resolved, "", nil, "harness.qc_verdict_summary", "qc_verdict_summary",
	)
	require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{
		Type:    "harness.qc_verdict_summary",
		Payload: payload,
	}))
	require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{
		Type:    "harness.custom_verdict_claim",
		Payload: payload,
	}))
	require.Len(t, sink.events, 2)
	assert.Equal(t, "harness.qc_verdict_summary", sink.events[0].Type)
	assert.Contains(t, string(sink.events[0].Payload), `"decision":"pass"`)
	assert.NotContains(t, string(sink.events[0].Payload), "harness is ready")
	assert.Equal(t, "[redacted].custom_verdict_claim", sink.events[1].Type)
	assert.NotContains(t, sink.events[1].Type, "harness")
}

func TestPutMarkerScrubsNothingAndRespectsStoreKey(t *testing.T) {
	t.Parallel()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	w := &TaskWorker{opts: Options{BlobStore: store}}
	cp := &taskCheckpointStore{worker: w, store: store}
	require.NoError(t, cp.PutMarker(context.Background(), "runs/r/marker", []byte("x")))
	_, meta, err := store.Get(context.Background(), "runs/r/marker", "")
	require.NoError(t, err)
	assert.Equal(t, "runs/r/marker", meta.Key)
}
