package runner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	runner "github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type archiveEmitFunc func(ctx context.Context, rt executor.Runtime) error

type archiveEmitExecutor struct{ emit archiveEmitFunc }

func (e *archiveEmitExecutor) Execute(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	if err := e.emit(ctx, rt); err != nil {
		return executor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: err.Error()}, err
	}
	return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
}

func runArchiveTask(
	t *testing.T,
	store blob.Store,
	taskStoreResolver func(context.Context, string, string, uint64) (blob.Store, error),
	emit archiveEmitFunc,
) (*matrixLogTasks, runner.NodeExecutionRequest) {
	t.Helper()
	exec := &archiveEmitExecutor{emit: emit}
	registryExec := executor.NewBuiltinExecutor()
	require.NoError(t, registryExec.Register(runner.SofaWorkerExecutorName, exec))
	tasks := newMatrixLogTasks()
	worker, err := nibworker.NewTaskWorker(nibworker.Options{
		ProcessID:       matrixScenario6ProcessID,
		AppID:           "sofa-worker-proc-archive-qc",
		Executors:       registryExec,
		Capacity:        nibworker.Capacity{MaxConcurrency: 1, Arch: runtime.GOOS + "/" + runtime.GOARCH},
		Registry:        &matrixLogRegistry{},
		Tasks:           tasks,
		BlobStore:       store,
		TaskBlobStore:   taskStoreResolver,
		SofaTaskAdapter: true,
		SecretResolver: secrets.NewHostResolver(secrets.HostResolverOptions{
			LookupEnv: func(key string) (string, bool) {
				if key == "SOFA_LOG_REDACT" {
					return matrixScenario6RedactionSecret, true
				}
				return "", false
			},
		}),
	})
	require.NoError(t, err)
	t.Cleanup(worker.Stop)

	req := runner.NodeExecutionRequest{RunID: "run-matrix-log", NodeAddr: "worker.log", Epoch: 1, BaseSHA: strings.Repeat("a", 40)}
	startReq := matrixScenario06TaskWorkerRequest(t, req)
	body, err := json.Marshal(startReq)
	require.NoError(t, err)
	httpReq := httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	worker.Handler().ServeHTTP(rec, httpReq)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	completed := tasks.await(t)
	require.Equal(t, model.TaskStatusSucceeded, completed.Status, completed.ErrorMessage)
	return tasks, req
}

type archiveEventPayload struct {
	EventID     string `json:"event_id,omitempty"`
	Kind        string `json:"kind"`
	ToolCallID  string `json:"tool_call_id,omitempty"`
	ToolName    string `json:"tool_name,omitempty"`
	Text        string `json:"text,omitempty"`
	SessionRole string `json:"session_role,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
}

func emitArchiveEvent(ctx context.Context, rt executor.Runtime, eventType string, payload archiveEventPayload) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return rt.Events().Emit(ctx, executor.Event{Type: eventType, Payload: raw, CreatedAt: time.Now().UTC()})
}

func TestSlice215cArchiveCapAndStructuralFrames(t *testing.T) {
	ctx := context.Background()
	blobDir := t.TempDir()
	store, err := blob.NewLocalStore(blobDir)
	require.NoError(t, err)
	_, req := runArchiveTask(t, store, nil, func(ctx context.Context, rt executor.Runtime) error {
		for i := 0; i < 20480; i++ {
			if err := emitArchiveEvent(ctx, rt, "harness.assistant_message_delta", archiveEventPayload{
				EventID: "d", Kind: "assistant_message_delta", Text: strings.Repeat("x", 1024),
			}); err != nil {
				return err
			}
		}
		frames := []struct {
			eventType string
			payload   archiveEventPayload
		}{
			{"harness.tool_execution_start", archiveEventPayload{EventID: "start", Kind: "tool_execution_start", ToolCallID: "tc", ToolName: "shell"}},
			{"harness.tool_shell_output", archiveEventPayload{EventID: "output", Kind: "tool_shell_output", ToolCallID: "tc", ToolName: "shell", Text: "ok"}},
			{"harness.tool_execution_complete", archiveEventPayload{EventID: "complete", Kind: "tool_execution_complete", ToolCallID: "tc", ToolName: "shell", Text: "done"}},
			{"harness.assistant_message", archiveEventPayload{EventID: "final", Kind: "assistant_message", Text: "final answer", SessionRole: "worker", SessionID: "cap"}},
		}
		for _, frame := range frames {
			if err := emitArchiveEvent(ctx, rt, frame.eventType, frame.payload); err != nil {
				return err
			}
		}
		return nil
	})

	fresh, err := blob.NewLocalStore(blobDir)
	require.NoError(t, err)
	events := matrixArchivedEvents(t, ctx, fresh, req.RunID, req.NodeAddr, req.Epoch)
	counts := map[string]int{}
	truncated := false
	for _, ev := range events {
		counts[ev.Kind]++
		if ev.Kind == "log_truncated" && strings.Contains(ev.Text, "truncated") {
			truncated = true
		}
	}
	assert.True(t, truncated, "a bounded archive must emit a log_truncated marker")
	assert.Equal(t, 1, counts["tool_execution_start"])
	assert.Equal(t, 1, counts["tool_shell_output"])
	assert.Equal(t, 1, counts["tool_execution_complete"])
	assert.Equal(t, 1, counts["assistant_message"])
	key := runner.NodeLogBlobKey(req.RunID, req.NodeAddr, req.Epoch)
	rc, _, err := fresh.Get(ctx, key, "")
	require.NoError(t, err)
	raw, err := io.ReadAll(rc)
	require.NoError(t, err)
	_ = rc.Close()
	assert.LessOrEqual(t, len(raw), 16<<20+1<<20+4096, "archive must stay within the primary and metadata budgets")
}

type flakyArchiveStore struct {
	blob.Store
	puts     atomic.Int32
	failOnce atomic.Bool
}

func (s *flakyArchiveStore) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	if strings.HasPrefix(key, "runs/") && strings.Contains(key, "/logs/") {
		s.puts.Add(1)
		if s.failOnce.CompareAndSwap(true, false) {
			_, _ = io.Copy(io.Discard, r)
			return blob.ObjectMeta{}, os.ErrPermission
		}
	}
	return s.Store.Put(ctx, key, r, expectedSHA256)
}

func TestSlice215cArchiveRetriesTransientPut(t *testing.T) {
	ctx := context.Background()
	blobDir := t.TempDir()
	local, err := blob.NewLocalStore(blobDir)
	require.NoError(t, err)
	flaky := &flakyArchiveStore{Store: local}
	flaky.failOnce.Store(true)
	_, req := runArchiveTask(t, flaky, nil, func(ctx context.Context, rt executor.Runtime) error {
		return emitArchiveEvent(ctx, rt, "harness.assistant_message", archiveEventPayload{
			EventID: "final", Kind: "assistant_message", Text: "archive after retry", SessionRole: "worker", SessionID: "retry",
		})
	})
	assert.GreaterOrEqual(t, flaky.puts.Load(), int32(2), "transient os.ErrPermission PUT must be retried")
	fresh, err := blob.NewLocalStore(blobDir)
	require.NoError(t, err)
	events := matrixArchivedEvents(t, ctx, fresh, req.RunID, req.NodeAddr, req.Epoch)
	require.NotEmpty(t, events)
	assert.Equal(t, "archive after retry", events[len(events)-1].Text)
}

func TestSlice215cArchiveUsesTaskScopedStoreWithoutGlobal(t *testing.T) {
	ctx := context.Background()
	blobDir := t.TempDir()
	local, err := blob.NewLocalStore(blobDir)
	require.NoError(t, err)
	var mu sync.Mutex
	var resolved []string
	resolver := func(_ context.Context, runID, nodeAddr string, epoch uint64) (blob.Store, error) {
		mu.Lock()
		resolved = append(resolved, runner.NodeLogBlobKey(runID, nodeAddr, epoch))
		mu.Unlock()
		return local, nil
	}
	_, req := runArchiveTask(t, nil, resolver, func(ctx context.Context, rt executor.Runtime) error {
		require.NotNil(t, rt.Artifacts(), "task-scoped store must back executor artifacts")
		return emitArchiveEvent(ctx, rt, "harness.assistant_message", archiveEventPayload{
			EventID: "final", Kind: "assistant_message", Text: "task scoped archive", SessionRole: "worker", SessionID: "task-scope",
		})
	})
	mu.Lock()
	assert.Equal(t, []string{runner.NodeLogBlobKey(req.RunID, req.NodeAddr, req.Epoch)}, resolved)
	mu.Unlock()
	fresh, err := blob.NewLocalStore(blobDir)
	require.NoError(t, err)
	events := matrixArchivedEvents(t, ctx, fresh, req.RunID, req.NodeAddr, req.Epoch)
	require.NotEmpty(t, events)
	assert.Equal(t, "task scoped archive", events[len(events)-1].Text)
}

func TestSlice215cArchiveSurfacesExhaustedFailure(t *testing.T) {
	blobDir := t.TempDir()
	local, err := blob.NewLocalStore(blobDir)
	require.NoError(t, err)
	failing := &alwaysFailArchiveStore{Store: local}
	var warnings []string
	var warnMu sync.Mutex
	exec := &archiveEmitExecutor{emit: func(ctx context.Context, rt executor.Runtime) error {
		return emitArchiveEvent(ctx, rt, "harness.assistant_message", archiveEventPayload{
			EventID: "final", Kind: "assistant_message", Text: "cannot persist",
		})
	}}
	registryExec := executor.NewBuiltinExecutor()
	require.NoError(t, registryExec.Register(runner.SofaWorkerExecutorName, exec))
	tasks := newMatrixLogTasks()
	worker, err := nibworker.NewTaskWorker(nibworker.Options{
		ProcessID:       matrixScenario6ProcessID,
		AppID:           "sofa-worker-proc-archive-fail",
		Executors:       registryExec,
		Capacity:        nibworker.Capacity{MaxConcurrency: 1, Arch: runtime.GOOS + "/" + runtime.GOARCH},
		Registry:        &matrixLogRegistry{},
		Tasks:           tasks,
		BlobStore:       failing,
		SofaTaskAdapter: true,
		SecretResolver: secrets.NewHostResolver(secrets.HostResolverOptions{
			LookupEnv: func(key string) (string, bool) {
				if key == "SOFA_LOG_REDACT" {
					return matrixScenario6RedactionSecret, true
				}
				return "", false
			},
		}),
		Warnf: func(format string, args ...any) {
			warnMu.Lock()
			warnings = append(warnings, format)
			warnMu.Unlock()
		},
	})
	require.NoError(t, err)
	t.Cleanup(worker.Stop)
	req := runner.NodeExecutionRequest{RunID: "run-archive-fail", NodeAddr: "worker.log", Epoch: 1}
	body, err := json.Marshal(matrixScenario06TaskWorkerRequest(t, req))
	require.NoError(t, err)
	httpReq := httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	worker.Handler().ServeHTTP(rec, httpReq)
	require.Equal(t, http.StatusOK, rec.Code)
	completed := tasks.await(t)
	require.Equal(t, model.TaskStatusSucceeded, completed.Status)
	warnMu.Lock()
	defer warnMu.Unlock()
	assert.NotEmpty(t, warnings, "exhausted archive retries must surface a warning")
}

type alwaysFailArchiveStore struct{ blob.Store }

func (s *alwaysFailArchiveStore) Put(context.Context, string, io.Reader, string) (blob.ObjectMeta, error) {
	return blob.ObjectMeta{}, errors.New("archive write permanently unavailable")
}
