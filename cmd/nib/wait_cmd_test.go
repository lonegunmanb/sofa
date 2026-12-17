package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestWaitCommandPrintsConfirmedTerminalReceipt(t *testing.T) {
	finished := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	terminal := &task.TerminalReceipt{
		TaskID:        "task-1",
		Generation:    2,
		Status:        model.TaskStatusSucceeded,
		OutcomeDigest: "sha256:digest",
		FinishedAt:    finished,
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ws":
			assert.Equal(t, "Bearer cli-token", r.Header.Get("Authorization"))
			assert.Equal(t, "nib.task.events", r.URL.Query().Get("topics"))
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				Subprotocols: []string{client.WebSocketSubprotocol},
			})
			if err != nil {
				return
			}
			_, _, _ = conn.Read(r.Context())
			_ = conn.CloseNow()
		case "/api/v1/tasks/task-1":
			assert.Equal(t, "Bearer cli-token", r.Header.Get("Authorization"))
			assert.Equal(t, "2", r.URL.Query().Get("generation"))
			_ = json.NewEncoder(w).Encode(task.GetTaskResp{Found: true, Generation: 2, Terminal: terminal})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	cmd := newWaitCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(context.Background())
	cmd.SetArgs([]string{"task-1", "--server", ts.URL, "--token", "cli-token", "--generation", "2"})
	require.NoError(t, cmd.Execute())

	var got task.TerminalReceipt
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	assert.Equal(t, "task-1", got.TaskID)
	assert.Equal(t, uint64(2), got.Generation)
	assert.Equal(t, model.TaskStatusSucceeded, got.Status)
	assert.Equal(t, "sha256:digest", got.OutcomeDigest)
	assert.Equal(t, finished, got.FinishedAt)
}

func TestWaitCommandTimeoutReturnsDeadlineExceeded(t *testing.T) {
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
		case "/api/v1/tasks/task-1":
			_ = json.NewEncoder(w).Encode(task.GetTaskResp{Found: true, Generation: 1, Status: model.TaskStatusRunning})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	cmd := newWaitCommand()
	cmd.SetOut(io.Discard)
	cmd.SetContext(context.Background())
	cmd.SetArgs([]string{"task-1", "--server", ts.URL, "--timeout", "80ms"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "nib wait:")
}

func TestWaitCommandRejectsEmptyTaskID(t *testing.T) {
	cmd := newWaitCommand()
	err := runWaitCommand(cmd, "   ", waitConfig{server: "http://127.0.0.1:1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "task_id is required")
}

func TestWaitCommandUsesEnvironmentDefaults(t *testing.T) {
	t.Setenv("NIB_ENDPOINT", "http://nib.example:9090")
	t.Setenv("NIB_API_TOKEN", "env-token")
	cmd := newWaitCommand()
	assert.Equal(t, "http://nib.example:9090", cmd.Flags().Lookup("server").DefValue)
	assert.Equal(t, "env-token", cmd.Flags().Lookup("token").DefValue)
}
