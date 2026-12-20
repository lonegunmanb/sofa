package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
)

type waitFakeTaskClient struct {
	mu    sync.Mutex
	getFn func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error)
}

func (f *waitFakeTaskClient) SubmitTask(context.Context, *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
	return nil, errors.New("unexpected SubmitTask call")
}

func (f *waitFakeTaskClient) GetTask(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	f.mu.Lock()
	fn := f.getFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &task.GetTaskResp{Found: false}, nil
}

func (f *waitFakeTaskClient) PauseTask(context.Context, *task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return nil, errors.New("unexpected PauseTask call")
}

func (f *waitFakeTaskClient) ResumeTask(context.Context, *task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return nil, errors.New("unexpected ResumeTask call")
}

func (f *waitFakeTaskClient) CancelTask(context.Context, *task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return nil, errors.New("unexpected CancelTask call")
}

func (f *waitFakeTaskClient) AckTaskTerminal(context.Context, *task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
	return nil, errors.New("unexpected AckTaskTerminal call")
}

func (f *waitFakeTaskClient) SubmitDecision(context.Context, *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	return nil, errors.New("unexpected SubmitDecision call")
}

func (f *waitFakeTaskClient) WaitHuman(context.Context, *task.WaitHumanReq) (*task.WaitHumanResp, error) {
	return nil, errors.New("unexpected WaitHuman call")
}

func (f *waitFakeTaskClient) BindLease(context.Context, *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return nil, errors.New("unexpected BindLease call")
}

func (f *waitFakeTaskClient) RecordPendingClaim(context.Context, *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error) {
	return nil, errors.New("unexpected RecordPendingClaim call")
}

func (f *waitFakeTaskClient) ClearPendingClaim(context.Context, *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
	return nil, errors.New("unexpected ClearPendingClaim call")
}

func (f *waitFakeTaskClient) WorkerDead(context.Context, string, *task.WorkerDeadReq) (*task.WorkerDeadResp, error) {
	return nil, errors.New("unexpected WorkerDead call")
}

func newWaitTestServer(t *testing.T, tasks server.TaskClient) *server.Server {
	t.Helper()
	srv, err := server.New(server.Config{
		PublicAddr:     "127.0.0.1:0",
		InternalAddr:   "127.0.0.1:0",
		APIToken:       "wait-token",
		BlobSigningKey: []byte("wait-test-signing-key"),
		Tasks:          tasks,
	})
	require.NoError(t, err)
	return srv
}

func TestWaitTaskConfirmsImmediateTerminalSnapshot(t *testing.T) {
	finished := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	terminal := &task.TerminalReceipt{
		TaskID: "task-1", Generation: 2, Status: model.TaskStatusSucceeded, FinishedAt: finished,
	}
	var gets atomic.Int32
	tasks := &waitFakeTaskClient{
		getFn: func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
			gets.Add(1)
			assert.Equal(t, "task-1", req.TaskID)
			assert.Equal(t, uint64(2), req.Generation)
			return &task.GetTaskResp{Found: true, Generation: 2, Terminal: terminal}, nil
		},
	}
	ts := httptest.NewServer(newWaitTestServer(t, tasks).PublicHandler())
	defer ts.Close()

	resp, err := client.New(ts.URL, "wait-token").WaitTask(context.Background(), "task-1", 2)
	require.NoError(t, err)
	require.NotNil(t, resp.Terminal)
	assert.Equal(t, model.TaskStatusSucceeded, resp.Terminal.Status)
	assert.Equal(t, finished, resp.Terminal.FinishedAt)
	assert.Equal(t, int32(1), gets.Load())
}

func TestWaitTaskSubscribesBeforeFirstSnapshot(t *testing.T) {
	var srvRef atomic.Pointer[server.Server]
	var calls atomic.Int32
	terminal := &task.TerminalReceipt{
		TaskID: "task-2", Generation: 1, Status: model.TaskStatusSucceeded, FinishedAt: time.Now().UTC(),
	}
	tasks := &waitFakeTaskClient{
		getFn: func(_ context.Context, _ *task.GetTaskReq) (*task.GetTaskResp, error) {
			if calls.Add(1) == 1 {
				srvRef.Load().Hub().Publish(client.WSEvent{
					Topic:   server.TopicTaskEvents,
					Type:    "task_terminal",
					Payload: json.RawMessage(`{"task_id":"task-2","generation":1,"status":"SUCCEEDED"}`),
				})
				return &task.GetTaskResp{Found: true, Generation: 1, Status: model.TaskStatusRunning}, nil
			}
			return &task.GetTaskResp{Found: true, Generation: 1, Terminal: terminal}, nil
		},
	}
	srv := newWaitTestServer(t, tasks)
	srvRef.Store(srv)
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.New(ts.URL, "wait-token").WaitTask(ctx, "task-2", 1)
	require.NoError(t, err)
	require.NotNil(t, resp.Terminal)
	assert.Equal(t, int32(2), calls.Load())
}

func TestWaitTaskReconnectsAndReadsTerminalMissedDuringOutage(t *testing.T) {
	terminal := &task.TerminalReceipt{
		TaskID: "task-3", Generation: 4, Status: model.TaskStatusSucceeded, FinishedAt: time.Now().UTC(),
	}
	firstSnapshotDone := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	wsCount, getCount := 0, 0
	terminalReady := false
	var order []string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ws":
			assert.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
			assert.Equal(t, "nib.task.events", r.URL.Query().Get("topics"))
			mu.Lock()
			wsCount++
			n := wsCount
			order = append(order, fmt.Sprintf("ws-%d", n))
			mu.Unlock()
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				Subprotocols: []string{client.WebSocketSubprotocol},
			})
			if err != nil {
				return
			}
			if n == 1 {
				<-firstSnapshotDone
				mu.Lock()
				terminalReady = true
				order = append(order, "outage-commit")
				mu.Unlock()
				_ = conn.Close(websocket.StatusInternalError, "simulated outage")
				return
			}
			_, _, _ = conn.Read(r.Context())
			_ = conn.CloseNow()
		case "/api/v1/tasks/task-3":
			mu.Lock()
			getCount++
			n := getCount
			ready := terminalReady
			order = append(order, fmt.Sprintf("get-%d", n))
			mu.Unlock()
			if n == 1 {
				once.Do(func() { close(firstSnapshotDone) })
				_ = json.NewEncoder(w).Encode(task.GetTaskResp{Found: true, Generation: 4, Status: model.TaskStatusRunning})
				return
			}
			if !ready {
				_ = json.NewEncoder(w).Encode(task.GetTaskResp{Found: true, Generation: 4, Status: model.TaskStatusRunning})
				return
			}
			_ = json.NewEncoder(w).Encode(task.GetTaskResp{Found: true, Generation: 4, Terminal: terminal})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.New(ts.URL, "tok").WaitTaskWithOptions(ctx, "task-3", client.WaitTaskOptions{
		Generation:        4,
		ReconnectDelay:    5 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NotNil(t, resp.Terminal)
	assert.Equal(t, uint64(4), resp.Terminal.Generation)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 2, wsCount)
	assert.Equal(t, 2, getCount)
	assert.Equal(t, []string{"ws-1", "get-1", "outage-commit", "ws-2", "get-2"}, order)
}

func TestWaitTaskRetriesTransientRecoverySnapshotAfterDisconnect(t *testing.T) {
	terminal := &task.TerminalReceipt{
		TaskID: "task-transient", Generation: 4, Status: model.TaskStatusSucceeded, FinishedAt: time.Now().UTC(),
	}
	firstSnapshotDone := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	wsCount, getCount := 0, 0
	var order []string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ws":
			mu.Lock()
			wsCount++
			n := wsCount
			order = append(order, fmt.Sprintf("ws-%d", n))
			mu.Unlock()
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				Subprotocols: []string{client.WebSocketSubprotocol},
			})
			if err != nil {
				return
			}
			if n == 1 {
				<-firstSnapshotDone
				_ = conn.Close(websocket.StatusInternalError, "simulated outage")
				return
			}
			_, _, _ = conn.Read(r.Context())
			_ = conn.CloseNow()
		case "/api/v1/tasks/task-transient":
			mu.Lock()
			getCount++
			n := getCount
			order = append(order, fmt.Sprintf("get-%d", n))
			mu.Unlock()
			switch n {
			case 1:
				once.Do(func() { close(firstSnapshotDone) })
				_ = json.NewEncoder(w).Encode(task.GetTaskResp{Found: true, Generation: 4, Status: model.TaskStatusRunning})
			case 2:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"code":"TASK_SERVICE_ERROR","message":"task actor temporarily unavailable"}`))
			default:
				_ = json.NewEncoder(w).Encode(task.GetTaskResp{Found: true, Generation: 4, Terminal: terminal})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.New(ts.URL, "tok").WaitTaskWithOptions(ctx, "task-transient", client.WaitTaskOptions{
		Generation:        4,
		ReconnectDelay:    5 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NotNil(t, resp.Terminal)
	assert.Equal(t, uint64(4), resp.Terminal.Generation)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 3, wsCount)
	assert.Equal(t, 3, getCount)
	assert.Equal(t, []string{"ws-1", "get-1", "ws-2", "get-2", "ws-3", "get-3"}, order)
}

func TestWaitTaskDoesNotRetryPermanentSnapshotError(t *testing.T) {
	var wsCount, getCount atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ws":
			wsCount.Add(1)
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				Subprotocols: []string{client.WebSocketSubprotocol},
			})
			if err != nil {
				return
			}
			_, _, _ = conn.Read(r.Context())
			_ = conn.CloseNow()
		case "/api/v1/tasks/task-forbidden":
			getCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":"FORBIDDEN","message":"insufficient scope"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := client.New(ts.URL, "tok").WaitTaskWithOptions(ctx, "task-forbidden", client.WaitTaskOptions{
		ReconnectDelay:    5 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
	})
	require.Error(t, err)
	var apiErr *client.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
	assert.Equal(t, int32(1), wsCount.Load())
	assert.Equal(t, int32(1), getCount.Load())
}

func TestWaitTaskRetriesAfterWatchEventsFailure(t *testing.T) {
	terminal := &task.TerminalReceipt{
		TaskID: "task-4", Generation: 1, Status: model.TaskStatusFailed, FinishedAt: time.Now().UTC(),
	}
	var wsAttempts atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ws":
			if wsAttempts.Add(1) == 1 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				Subprotocols: []string{client.WebSocketSubprotocol},
			})
			if err != nil {
				return
			}
			_, _, _ = conn.Read(r.Context())
			_ = conn.CloseNow()
		case "/api/v1/tasks/task-4":
			_ = json.NewEncoder(w).Encode(task.GetTaskResp{Found: true, Generation: 1, Terminal: terminal})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.New(ts.URL, "tok").WaitTaskWithOptions(ctx, "task-4", client.WaitTaskOptions{
		ReconnectDelay:    5 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NotNil(t, resp.Terminal)
	assert.Equal(t, int32(2), wsAttempts.Load())
}

func TestWaitTaskHonorsContextCancellation(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ws":
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				Subprotocols: []string{client.WebSocketSubprotocol},
			})
			if err != nil {
				return
			}
			_, _, _ = conn.Read(r.Context())
			_ = conn.CloseNow()
		case "/api/v1/tasks/task-5":
			_ = json.NewEncoder(w).Encode(task.GetTaskResp{Found: true, Generation: 1, Status: model.TaskStatusRunning})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	_, err := client.New(ts.URL, "tok").WaitTask(ctx, "task-5", 1)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestWaitTaskRejectsEmptyTaskID(t *testing.T) {
	_, err := client.New("http://127.0.0.1:1", "").WaitTask(context.Background(), "   ", 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "task id is required")
}
