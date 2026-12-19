package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

func startSidecarTask(t *testing.T, regs []executor.SessionRegistration) (*TaskWorker, func()) {
	t.Helper()
	registered := make(chan struct{})
	release := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		registrar, ok := rt.Sessions().(executor.SessionRegistrar)
		if !ok {
			return executor.Outcome{Status: model.TaskStatusFailed}, errors.New("missing session registrar")
		}
		for _, reg := range regs {
			if err := registrar.RegisterSession(ctx, reg); err != nil {
				return executor.Outcome{Status: model.TaskStatusFailed}, err
			}
		}
		close(registered)
		select {
		case <-release:
			return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
	})
	w := newTestWorker(t, &fakeRegistry{}, &fakeTasks{}, exec)
	req := startTaskRequest("proc-1", "task-sidecar", "lease-sidecar")
	req.Spec.Owner = model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "worker.a"}
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code)
	select {
	case <-registered:
	case <-time.After(2 * time.Second):
		t.Fatal("executor did not register sessions")
	}
	stop := func() {
		select {
		case <-release:
		default:
			close(release)
		}
		w.Stop()
	}
	t.Cleanup(stop)
	return w, stop
}

func decodeSidecar(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

func postJSONRaw(t *testing.T, h http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSidecarHandlersProjectSessionsAndForkCapability(t *testing.T) {
	w, _ := startSidecarTask(t, []executor.SessionRegistration{
		{Role: "qc", SessionID: "src-qc", SupportsSessionFork: false, HarnessName: "claude"},
		{Role: "work", SessionID: "src-work", SupportsSessionFork: true, HarnessName: "codex"},
	})

	getRec := postJSON(t, w.Handler(), "/sidecar_get", map[string]any{
		"run_id": "run-1", "node_addr": "worker.a", "epoch": 1,
	})
	require.Equal(t, http.StatusOK, getRec.Code)
	body := decodeSidecar(t, getRec)
	assert.Equal(t, true, body["running"])
	assert.Equal(t, true, body["supported"])
	assert.Equal(t, "src-work", body["session_id"])
	assert.Equal(t, "work", body["active_role"])
	roles, ok := body["roles"].([]any)
	require.True(t, ok)
	require.Len(t, roles, 2)

	askRec := postJSON(t, w.Handler(), "/sidecar_ask", map[string]any{
		"run_id": "run-1", "node_addr": "worker.a", "epoch": 1, "question": "what changed?",
	})
	require.Equal(t, http.StatusOK, askRec.Code)
	askBody := decodeSidecar(t, askRec)
	assert.NotEmpty(t, askBody["turn_id"])
	assert.NotEmpty(t, askBody["sidecar_session_id"])
	assert.Equal(t, "work", askBody["source_role"])
	assert.Equal(t, "src-work", askBody["source_session_id"])
	assert.Empty(t, askBody["error_code"])

	resetRec := postJSON(t, w.Handler(), "/sidecar_reset", map[string]any{
		"run_id": "run-1", "node_addr": "worker.a", "epoch": 1,
	})
	require.Equal(t, http.StatusOK, resetRec.Code)
	assert.Equal(t, true, decodeSidecar(t, resetRec)["closed"])
}

func TestIssue113_SidecarHandlers_Adversarial(t *testing.T) {
	w, _ := startSidecarTask(t, []executor.SessionRegistration{
		{Role: "work", SessionID: "src-work-no-fork", SupportsSessionFork: false, HarnessName: "copilot"},
	})
	cases := []struct {
		name     string
		path     string
		body     map[string]any
		code     int
		errCode  string
		absent   bool
		wantBody func(t *testing.T, body map[string]any)
	}{
		{
			name:    "blank question is invalid argument",
			path:    "/sidecar_ask",
			body:    map[string]any{"run_id": "run-1", "node_addr": "worker.a", "question": "  "},
			code:    http.StatusOK,
			errCode: "INVALID_ARGUMENT",
		},
		{
			name:    "unknown run is node not running",
			path:    "/sidecar_ask",
			body:    map[string]any{"run_id": "run-other", "node_addr": "worker.a", "question": "hi"},
			code:    http.StatusOK,
			errCode: "NODE_NOT_RUNNING",
		},
		{
			name: "wrong epoch reports node not running",
			path: "/sidecar_get",
			body: map[string]any{"run_id": "run-1", "node_addr": "worker.a", "epoch": 99},
			code: http.StatusOK,
			wantBody: func(t *testing.T, body map[string]any) {
				assert.Equal(t, false, body["running"])
				roles, ok := body["roles"].([]any)
				require.True(t, ok)
				assert.Empty(t, roles)
			},
		},
		{
			name:    "missing role is session not found",
			path:    "/sidecar_ask",
			body:    map[string]any{"run_id": "run-1", "node_addr": "worker.a", "question": "hi", "session_role": "ghost"},
			code:    http.StatusOK,
			errCode: "SESSION_NOT_FOUND",
		},
		{
			name:    "no fork support is unsupported",
			path:    "/sidecar_ask",
			body:    map[string]any{"run_id": "run-1", "node_addr": "worker.a", "question": "hi"},
			code:    http.StatusOK,
			errCode: "UNSUPPORTED_CAPABILITY",
		},
		{
			name: "get unknown node reports not running with empty roles",
			path: "/sidecar_get",
			body: map[string]any{"run_id": "run-1", "node_addr": "worker.missing"},
			code: http.StatusOK,
			wantBody: func(t *testing.T, body map[string]any) {
				assert.Equal(t, false, body["running"])
				assert.Equal(t, false, body["supported"])
				roles, ok := body["roles"].([]any)
				require.True(t, ok)
				assert.Empty(t, roles)
			},
		},
		{
			name: "reset unknown node reports not closed",
			path: "/sidecar_reset",
			body: map[string]any{"run_id": "run-1", "node_addr": "worker.missing"},
			code: http.StatusOK,
			wantBody: func(t *testing.T, body map[string]any) {
				assert.Equal(t, false, body["closed"])
			},
		},
		{
			name:    "reset invalid argument",
			path:    "/sidecar_reset",
			body:    map[string]any{"run_id": "", "node_addr": "worker.a"},
			code:    http.StatusOK,
			errCode: "INVALID_ARGUMENT",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postJSON(t, w.Handler(), tc.path, tc.body)
			require.Equal(t, tc.code, rec.Code)
			body := decodeSidecar(t, rec)
			if tc.errCode != "" {
				assert.Equal(t, tc.errCode, body["error_code"])
				assert.NotEmpty(t, body["error"])
			}
			if tc.wantBody != nil {
				tc.wantBody(t, body)
			}
		})
	}

	t.Run("malformed json is 400", func(t *testing.T) {
		rec := postJSONRaw(t, w.Handler(), "/sidecar_ask", "{")
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("qc suffix owner matches node", func(t *testing.T) {
		sessions, ok := w.sidecarRegistryFor("run-1", "worker.a", 1)
		require.True(t, ok)
		require.NotNil(t, sessions)
	})
}
