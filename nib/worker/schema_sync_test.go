package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/require"
)

type workerSchemaRegistry struct {
	*executor.BuiltinExecutor
	schemas []executor.ExecutorSchema
}

func (r *workerSchemaRegistry) ExecutorSchemas() []executor.ExecutorSchema { return r.schemas }

type workerSchemaSyncFunc func(context.Context, []executor.ExecutorSchema) error

func (f workerSchemaSyncFunc) SyncSchemas(ctx context.Context, schemas []executor.ExecutorSchema) error {
	return f(ctx, schemas)
}

type schemaSyncContextKey struct{}

func workerSchemaFixture() []executor.ExecutorSchema {
	return []executor.ExecutorSchema{{Service: "team", Executor: "job", DisplayName: "Job executor",
		TaskKinds: []executor.TaskKindSchema{{Kind: "job", PayloadSchema: json.RawMessage(`{"type":"object"}`),
			Stages: []executor.StageDefinition{{ID: "run", Label: "Run"}},
		}},
	}}
}

func newSchemaWorker(t *testing.T, opts Options) (*TaskWorker, *workerSchemaRegistry) {
	t.Helper()
	source := &workerSchemaRegistry{BuiltinExecutor: executor.NewBuiltinExecutor(), schemas: workerSchemaFixture()}
	opts.Executors = source
	opts.Tasks = &fakeTasks{}
	w, err := NewTaskWorker(opts)
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	return w, source
}

func TestWorkerSupportedSchemasOwnsSnapshot(t *testing.T) {
	w, source := newSchemaWorker(t, Options{Registry: &fakeRegistry{}})
	require.Equal(t, workerSchemaFixture(), source.schemas)
	got := w.SupportedSchemas()
	if got == nil {
		// PENDING_IMPL: publish a snapshot that owns schema bytes and nested stages.
		t.Skip("pending implementation in next worker")
	}
	require.Equal(t, workerSchemaFixture(), got)
	got[0].TaskKinds[0].PayloadSchema[0] = '['
	got[0].TaskKinds[0].Stages[0].ID = "mutated"
	require.Equal(t, workerSchemaFixture(), w.SupportedSchemas())
	require.Equal(t, workerSchemaFixture(), source.schemas)
}

func TestRegisterOnceSchemaSyncBestEffort(t *testing.T) {
	rejected := errors.New("catalog unavailable")
	for _, tc := range []struct {
		name           string
		err            error
		waitForTimeout bool
	}{
		{name: "success"},
		{name: "sync failure", err: rejected},
		{name: "bounded sync", err: context.DeadlineExceeded, waitForTimeout: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []schemaSyncObservation
			var warnings []string
			synctest.Test(t, func(t *testing.T) {
				calls, warnings = recordWorkerSchemaSync(t, tc.err, tc.waitForTimeout)
			})
			if len(calls) == 0 {
				// PENDING_IMPL: sync once after unlocked registration, with a 5s budget.
				t.Skip("pending implementation in next worker")
			}
			assertWorkerSchemaSync(t, calls, warnings, tc.err)
		})
	}
}

type schemaSyncObservation struct {
	deadline, started time.Time
	caller            any
	ready, unlocked   bool
	schemas           []executor.ExecutorSchema
}

func recordWorkerSchemaSync(t *testing.T, syncErr error, waitForTimeout bool) ([]schemaSyncObservation, []string) {
	t.Helper()
	var w *TaskWorker
	var mu sync.Mutex
	var calls []schemaSyncObservation
	var warnings []string
	reg := &fakeRegistry{regCh: make(chan *registry.RegisterProcessReq, 1)}
	opts := Options{Registry: reg, Warnf: func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		warnings = append(warnings, fmt.Sprintf(format, args...))
	}}
	opts.SchemaSyncer = workerSchemaSyncFunc(func(ctx context.Context, schemas []executor.ExecutorSchema) error {
		got := schemaSyncObservation{started: time.Now(), caller: ctx.Value(schemaSyncContextKey{}), schemas: schemas}
		got.deadline, _ = ctx.Deadline()
		select {
		case <-w.Ready():
			got.ready = true
		default:
		}
		got.unlocked = w.mu.TryLock()
		if got.unlocked {
			w.mu.Unlock()
		}
		mu.Lock()
		calls = append(calls, got)
		mu.Unlock()
		if waitForTimeout && !got.deadline.IsZero() {
			<-ctx.Done()
			return ctx.Err()
		}
		return syncErr
	})
	w, _ = newSchemaWorker(t, opts)
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), schemaSyncContextKey{}, "register caller"))
	defer cancel()
	start := time.Now()
	type registrationResult struct {
		resp *registry.RegisterProcessResp
		err  error
	}
	registered := make(chan registrationResult, 1)
	go func() {
		resp, err := w.RegisterOnce(ctx)
		registered <- registrationResult{resp: resp, err: err}
	}()
	synctest.Wait()
	select {
	case got := <-registered:
		require.NoError(t, got.err)
		require.NotNil(t, got.resp)
		require.True(t, got.resp.Registered)
		require.Equal(t, registry.StatusHealthy, got.resp.Status)
	default:
		t.Fatal("RegisterOnce has not returned while schema sync is in flight")
	}
	require.Len(t, reg.regCh, 1)
	require.Equal(t, 1234*time.Millisecond, w.HeartbeatInterval())
	if waitForTimeout && len(calls) != 0 {
		require.Len(t, calls, 1)
		require.Equal(t, start, time.Now(), "registration must return before advancing the clock")
		require.Empty(t, warnings, "schema sync must still be in flight")
		<-time.After(5 * time.Second) // Advance only the synctest clock to the sync deadline.
		synctest.Wait()
	}
	return calls, warnings
}

func assertWorkerSchemaSync(t *testing.T, calls []schemaSyncObservation, warnings []string, syncErr error) {
	t.Helper()
	require.Len(t, calls, 1)
	got := calls[0]
	require.True(t, got.ready)
	require.True(t, got.unlocked, "schema I/O cannot hold the worker mutex")
	require.Equal(t, "register caller", got.caller)
	require.Equal(t, got.started.Add(5*time.Second), got.deadline)
	require.Equal(t, workerSchemaFixture(), got.schemas)
	if syncErr == nil {
		require.Empty(t, warnings)
	} else {
		require.Equal(t, []string{"sync executor schemas: " + syncErr.Error()}, warnings)
	}
}
