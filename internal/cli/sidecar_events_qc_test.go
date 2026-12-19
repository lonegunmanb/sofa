package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

type recordedPubSub struct {
	mu     sync.Mutex
	topic  []string
	events []any
}

func (r *recordedPubSub) add(topic string, data any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.topic = append(r.topic, topic)
	r.events = append(r.events, data)
}

func (r *recordedPubSub) snapshot() ([]string, []any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.topic...), append([]any(nil), r.events...)
}

type recordingDaprClient struct {
	daprclient.Client
	pubsub *recordedPubSub
}

func (c *recordingDaprClient) PublishEvent(_ context.Context, _, topic string, data interface{}, _ ...daprclient.PublishEventOption) error {
	c.pubsub.add(topic, data)
	return nil
}

type cliSidecarOpener struct {
	session *cliSidecarSession
}

func (o *cliSidecarOpener) Open(context.Context, nibworker.SidecarOpenRecord) (nibworker.SidecarSession, error) {
	return o.session, nil
}

type cliSidecarSession struct {
	closed atomic.Int32
}

func (s *cliSidecarSession) ID() string { return "fork-1" }

func (s *cliSidecarSession) RunTurn(_ context.Context, _ string, onEvent func(nibworker.SidecarStreamEvent)) (nibworker.SidecarTurnSummary, error) {
	onEvent(nibworker.SidecarStreamEvent{Kind: nibworker.SidecarEventDelta, Text: "partial "})
	return nibworker.SidecarTurnSummary{TurnID: "sturn-1", FinalContent: "full answer"}, nil
}

func (s *cliSidecarSession) Close(context.Context) error {
	s.closed.Add(1)
	return nil
}

type qcSidecarTaskClient struct{}

func (qcSidecarTaskClient) BindLease(context.Context, *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return &task.BindLeaseResp{Accepted: true}, nil
}

func (qcSidecarTaskClient) StartExecution(context.Context, *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	return &task.StartExecutionResp{Accepted: true, Status: model.TaskStatusRunning}, nil
}

func (qcSidecarTaskClient) Checkpoint(context.Context, *task.CheckpointReq) (*task.CheckpointResp, error) {
	return &task.CheckpointResp{Accepted: true}, nil
}

func (qcSidecarTaskClient) CompleteTask(context.Context, *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	return &task.CompleteTaskResp{Accepted: true}, nil
}

func (qcSidecarTaskClient) WaitForHuman(context.Context, *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	return &task.WaitForHumanResp{Accepted: true}, nil
}

func (qcSidecarTaskClient) SubmitDecision(context.Context, *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	return &task.SubmitDecisionResp{Accepted: true}, nil
}

func (qcSidecarTaskClient) GetTask(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
	return &task.GetTaskResp{}, nil
}

type cliSidecarExec struct {
	registered chan struct{}
	release    chan struct{}
}

func (e *cliSidecarExec) Execute(ctx context.Context, _ nibexecutor.AssignedTask, rt nibexecutor.Runtime) (nibexecutor.Outcome, error) {
	registrar, ok := rt.Sessions().(nibexecutor.SessionRegistrar)
	if !ok {
		return nibexecutor.Outcome{Status: model.TaskStatusFailed}, errors.New("no session registrar")
	}
	if err := registrar.RegisterSession(ctx, nibexecutor.SessionRegistration{
		Role: "work", SessionID: "work-1", SupportsSessionFork: true, HarnessName: "codex",
	}); err != nil {
		return nibexecutor.Outcome{Status: model.TaskStatusFailed}, err
	}
	close(e.registered)
	select {
	case <-e.release:
		return nibexecutor.Outcome{Status: model.TaskStatusSucceeded}, nil
	case <-ctx.Done():
		return nibexecutor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
	}
}

func captureFactoryOptions(t *testing.T, run func() error) workerRuntimeOptions {
	t.Helper()
	var captured workerRuntimeOptions
	original := workerDaemonNew
	workerDaemonNew = func(opts workerRuntimeOptions) (*nibworker.TaskWorker, error) {
		captured = opts
		return nil, errDaemonCaptureStop
	}
	t.Cleanup(func() { workerDaemonNew = original })
	err := run()
	require.ErrorIs(t, err, errDaemonCaptureStop)
	return captured
}

func TestSlice215cSidecarProductionFactoriesPublishEvents(t *testing.T) {
	for _, tc := range []struct {
		name    string
		factory func(*testing.T, func() daprclient.Client) workerRuntimeOptions
	}{
		{
			name: "standalone",
			factory: func(t *testing.T, provider func() daprclient.Client) workerRuntimeOptions {
				t.Helper()
				return captureFactoryOptions(t, func() error {
					return startStandaloneWorker(context.Background(), &cobra.Command{},
						&workerCommandConfig{runtimeBin: "/nonexistent-podman-qc"},
						&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir()}, nil, provider)
				})
			},
		},
		{
			name: "embedded",
			factory: func(t *testing.T, provider func() daprclient.Client) workerRuntimeOptions {
				t.Helper()
				return captureFactoryOptions(t, func() error {
					_, _, err := newEmbeddedNibWorkerWithRoutes(devServerConfig{AllowHostSandbox: true},
						&devEnvironment{maxConc: 2, tempDir: t.TempDir()}, provider, newWorkerStartupSignal())
					return err
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pubsub := &recordedPubSub{}
			client := &recordingDaprClient{pubsub: pubsub}
			provider := func() daprclient.Client { return client }
			opts := tc.factory(t, provider)
			require.NotNil(t, opts.SidecarEventSink, "production startup must wire the sidecar event publisher")

			session := &cliSidecarSession{}
			exec := &cliSidecarExec{registered: make(chan struct{}), release: make(chan struct{})}
			builtin := nibexecutor.NewBuiltinExecutor()
			require.NoError(t, builtin.Register("test.exec", exec))
			opts.ProcessID = "qc-worker"
			opts.Executors = builtin
			opts.SidecarOpener = &cliSidecarOpener{session: session}
			opts.Registry = &qcMatrixRegistry{}
			opts.Tasks = qcSidecarTaskClient{}
			opts.BlobStore = nil
			wd, err := newTaskWorkerFromRuntimeOptions(opts)
			require.NoError(t, err)
			t.Cleanup(wd.Stop)

			mux := wd.MuxWithAppToken("local-fixture-token")
			post := func(path string, body any) *httptest.ResponseRecorder {
				t.Helper()
				raw, err := json.Marshal(body)
				require.NoError(t, err)
				req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set(common.APITokenKey, "local-fixture-token")
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				return rec
			}
			startRec := post("/start_task", nibworker.StartTaskReq{
				TaskID: "task-sidecar", Generation: 1, Attempt: 1, LeaseID: "lease-1", LeaseKey: "claim-1",
				ProcessID: "qc-worker", Spec: model.TaskSpec{TaskID: "task-sidecar", Executor: "test.exec", Generation: 1, Payload: json.RawMessage(`{"run_id":"r","node_addr":"worker.a","epoch":1}`)},
			})
			require.Equal(t, http.StatusOK, startRec.Code, startRec.Body.String())
			select {
			case <-exec.registered:
			case <-time.After(2 * time.Second):
				t.Fatal("executor did not register its live session")
			}

			getBystander := post("/sidecar_get", map[string]any{"run_id": "r", "node_addr": "worker.b", "epoch": 1})
			require.Equal(t, http.StatusOK, getBystander.Code, getBystander.Body.String())
			var bystanderResp nibworker.SidecarGetResponse
			require.NoError(t, json.Unmarshal(getBystander.Body.Bytes(), &bystanderResp))
			assert.False(t, bystanderResp.Running)

			resetBeforeAsk := post("/sidecar_reset", map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1})
			require.Equal(t, http.StatusOK, resetBeforeAsk.Code, resetBeforeAsk.Body.String())
			var resetBeforeResp nibworker.SidecarResetResponse
			require.NoError(t, json.Unmarshal(resetBeforeAsk.Body.Bytes(), &resetBeforeResp))
			assert.False(t, resetBeforeResp.Closed)

			askRec := post("/sidecar_ask", map[string]any{
				"run_id": "r", "node_addr": "worker.a", "epoch": 1, "question": "status?",
			})
			require.Equal(t, http.StatusOK, askRec.Code, askRec.Body.String())
			var askResp nibworker.SidecarAskResponse
			require.NoError(t, json.Unmarshal(askRec.Body.Bytes(), &askResp))
			require.Empty(t, askResp.ErrorCode, askRec.Body.String())
			require.NotEmpty(t, askResp.TurnID)

			require.Eventually(t, func() bool {
				_, events := pubsub.snapshot()
				for _, raw := range events {
					wire, ok := raw.(nibworker.SidecarEvent)
					if ok && wire.Kind == nibworker.SidecarEventTurnCompleted {
						return true
					}
				}
				return false
			}, 2*time.Second, 5*time.Millisecond)

			resetRec := post("/sidecar_reset", map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1})
			require.Equal(t, http.StatusOK, resetRec.Code, resetRec.Body.String())
			var resetResp nibworker.SidecarResetResponse
			require.NoError(t, json.Unmarshal(resetRec.Body.Bytes(), &resetResp))
			assert.True(t, resetResp.Closed)

			repeatReset := post("/sidecar_reset", map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1})
			require.Equal(t, http.StatusOK, repeatReset.Code, repeatReset.Body.String())
			var repeatResp nibworker.SidecarResetResponse
			require.NoError(t, json.Unmarshal(repeatReset.Body.Bytes(), &repeatResp))
			assert.False(t, repeatResp.Closed)

			topics, events := pubsub.snapshot()
			require.NotEmpty(t, events)
			kinds := map[string]runner.SidecarEvent{}
			for i, raw := range events {
				assert.Equal(t, "sofa.node.sidecar", topics[i])
				rawJSON, err := json.Marshal(raw)
				require.NoError(t, err)
				var wire runner.SidecarEvent
				require.NoError(t, json.Unmarshal(rawJSON, &wire))
				assert.Equal(t, "r", wire.RunID)
				assert.Equal(t, "worker.a", wire.NodeAddr)
				assert.Equal(t, int64(1), wire.Epoch)
				assert.False(t, wire.Timestamp.IsZero())
				assert.Equal(t, "work", wire.SourceRole)
				assert.Equal(t, "work-1", wire.SourceSessionID)
				assert.Equal(t, "fork-1", wire.SidecarSessionID)
				if wire.Kind != nibworker.SidecarEventSessionClosed {
					assert.Equal(t, askResp.TurnID, wire.TurnID)
				}
				kinds[wire.Kind] = wire
			}
			require.Contains(t, kinds, nibworker.SidecarEventTurnStarted)
			require.Contains(t, kinds, nibworker.SidecarEventDelta)
			require.Contains(t, kinds, nibworker.SidecarEventTurnCompleted)
			require.Contains(t, kinds, nibworker.SidecarEventSessionClosed)
			assert.Equal(t, "full answer", kinds[nibworker.SidecarEventTurnCompleted].Text)
			assert.Contains(t, kinds[nibworker.SidecarEventDelta].Text, "partial")
			assert.Equal(t, int32(1), session.closed.Load())
			close(exec.release)
		})
	}
}
