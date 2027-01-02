package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/require"
)

type restErrorBackend struct {
	*memBackend

	startRunResp  *run.StartRunResp
	startRunErr   error
	startRunCalls []run.StartRunReq

	pauseResp    *run.PauseRunResp
	pauseErr     error
	lastPauseReq *run.PauseRunReq

	resumeResp    *run.ResumeRunResp
	resumeErr     error
	lastResumeReq *run.ResumeRunReq

	deleteResp  *run.DeleteRunResp
	deleteErr   error
	deleteCalls int

	systemPauseResp    *run.SystemPauseResp
	systemPauseErr     error
	lastSystemPauseReq *run.SystemPauseReq

	systemResumeResp    *run.SystemPauseResp
	systemResumeErr     error
	lastSystemResumeReq *run.SystemResumeReq
}

func (b *restErrorBackend) StartRun(ctx context.Context, req *run.StartRunReq) (*run.StartRunResp, error) {
	if req != nil {
		b.startRunCalls = append(b.startRunCalls, *req)
	}
	if b.startRunErr != nil {
		return nil, b.startRunErr
	}
	if b.startRunResp != nil {
		resp := *b.startRunResp
		return &resp, nil
	}
	return b.memBackend.StartRun(ctx, req)
}

func (b *restErrorBackend) PauseRun(ctx context.Context, runID string, req *run.PauseRunReq) (*run.PauseRunResp, error) {
	if req != nil {
		copied := *req
		b.lastPauseReq = &copied
	} else {
		b.lastPauseReq = nil
	}
	if b.pauseErr != nil {
		return nil, b.pauseErr
	}
	if b.pauseResp != nil {
		resp := *b.pauseResp
		return &resp, nil
	}
	return b.memBackend.PauseRun(ctx, runID, req)
}

func (b *restErrorBackend) ResumeRunWithReq(ctx context.Context, runID string, req *run.ResumeRunReq) (*run.ResumeRunResp, error) {
	if req != nil {
		copied := *req
		b.lastResumeReq = &copied
	} else {
		b.lastResumeReq = nil
	}
	if b.resumeErr != nil {
		return nil, b.resumeErr
	}
	if b.resumeResp != nil {
		resp := *b.resumeResp
		return &resp, nil
	}
	return b.memBackend.ResumeRun(ctx, runID)
}

func (b *restErrorBackend) DeleteRun(ctx context.Context, runID string, noWait bool) (*run.DeleteRunResp, error) {
	b.deleteCalls++
	if b.deleteErr != nil {
		return nil, b.deleteErr
	}
	if b.deleteResp != nil {
		resp := *b.deleteResp
		return &resp, nil
	}
	return b.memBackend.DeleteRun(ctx, runID, noWait)
}

func (b *restErrorBackend) SystemPause(ctx context.Context, req *run.SystemPauseReq) (*run.SystemPauseResp, error) {
	if req != nil {
		copied := *req
		b.lastSystemPauseReq = &copied
	} else {
		b.lastSystemPauseReq = nil
	}
	if b.systemPauseErr != nil {
		return nil, b.systemPauseErr
	}
	if b.systemPauseResp != nil {
		resp := *b.systemPauseResp
		return &resp, nil
	}
	return b.memBackend.SystemPause(ctx, req)
}

func (b *restErrorBackend) SystemResume(ctx context.Context, req *run.SystemResumeReq) (*run.SystemPauseResp, error) {
	if req != nil {
		copied := *req
		b.lastSystemResumeReq = &copied
	} else {
		b.lastSystemResumeReq = nil
	}
	if b.systemResumeErr != nil {
		return nil, b.systemResumeErr
	}
	if b.systemResumeResp != nil {
		resp := *b.systemResumeResp
		return &resp, nil
	}
	return b.memBackend.SystemResume(ctx, req)
}

type restErrorBody struct {
	Error              string   `json:"error"`
	Code               string   `json:"code"`
	ErrorCode          string   `json:"error_code"`
	Retryable          *bool    `json:"retryable"`
	ExpectedGeneration *uint64  `json:"expected_generation"`
	ActualGeneration   *uint64  `json:"actual_generation"`
	ExpectedRevision   *uint64  `json:"expected_revision"`
	ActualRevision     *uint64  `json:"actual_revision"`
	ExpectedStatus     string   `json:"expected_status"`
	ActualStatus       string   `json:"actual_status"`
	RunID              string   `json:"run_id"`
	NodeAddr           string   `json:"node_addr"`
	MissingKeys        []string `json:"missing_keys"`
}

func restUint64(value uint64) *uint64 {
	return &value
}

func newRestErrorTestServer(t *testing.T, modify func(*restErrorBackend)) (*server.Server, *restErrorBackend) {
	t.Helper()
	backend := &restErrorBackend{memBackend: newMemBackend()}
	if modify != nil {
		modify(backend)
	}
	store, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	srv, err := server.New(server.Config{
		PublicAddr: "127.0.0.1:0",
		APIToken:   testServerToken,
		Backend:    backend,
		BlobStore:  store,
	})
	require.NoError(t, err)
	return srv, backend
}

func restErrorRequest(t *testing.T, srv *server.Server, method, path string, body io.Reader, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("Authorization", "Bearer "+testServerToken)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(rec, req)
	return rec
}

func restErrorJSON(t *testing.T, srv *server.Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	contentType := ""
	if body != "" {
		reader = bytes.NewReader([]byte(body))
		contentType = "application/json"
	}
	return restErrorRequest(t, srv, method, path, reader, contentType)
}

func decodeRESTError(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) restErrorBody {
	t.Helper()
	require.Equal(t, wantStatus, rec.Code, rec.Body.String())
	var body restErrorBody
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	require.NotEmpty(t, body.Error, "legacy error string must always remain present")
	return body
}

func requireRESTRetryable(t *testing.T, body restErrorBody, want bool) {
	t.Helper()
	require.NotNil(t, body.Retryable, "retryable must be present on structured conflicts")
	require.Equal(t, want, *body.Retryable)
}

func restErrorMultipartPlan(t *testing.T, runID string, plan []byte, envs, secrets map[string]string) (io.Reader, string) {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	require.NoError(t, writer.WriteField("run_id", runID))
	if len(envs) > 0 {
		raw, err := json.Marshal(envs)
		require.NoError(t, err)
		require.NoError(t, writer.WriteField("envs", string(raw)))
	}
	if len(secrets) > 0 {
		raw, err := json.Marshal(secrets)
		require.NoError(t, err)
		require.NoError(t, writer.WriteField("secrets", string(raw)))
	}
	part, err := writer.CreateFormFile("plan", "plan.sofaplan")
	require.NoError(t, err)
	_, err = part.Write(plan)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return bytes.NewReader(buf.Bytes()), writer.FormDataContentType()
}

func seedRESTErrorNodeRun(backend *memBackend, runID string, status run.RunStatus) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	backend.runs[runID] = &run.GetRunStateResp{
		RunID:     runID,
		Namespace: "default",
		Status:    status,
		Nodes: []run.NodeRunSummary{{
			Address:          "worker.w1",
			CanonicalAddress: "worker.w1",
			Kind:             "worker",
			Status:           run.StatusFailed,
			CurrentEpoch:     1,
			Generation:       2,
			TaskID:           "task-" + runID + "-w1",
		}},
	}
	backend.runSummaries[runID] = run.RunSummary{RunID: runID, Namespace: "default", Status: status}
	backend.nodes[runID+"\x00worker.w1"] = &run.GetNodeStateResp{
		RunID:        runID,
		NodeAddr:     "worker.w1",
		Status:       run.StatusFailed,
		CurrentEpoch: 1,
	}
}

func TestRESTErrorEnvelope_CreateRunStableCodes(t *testing.T) {
	planBytes := buildTestSofaplanBytes(t, plainTicketPlan)

	t.Run("run already exists preserves error and metadata", func(t *testing.T) {
		srv, backend := newRestErrorTestServer(t, func(b *restErrorBackend) {
			b.startRunResp = &run.StartRunResp{
				Accepted:     false,
				RunID:        "run-dup",
				Status:       run.RunStatusRunning,
				ErrorCode:    run.ErrCodeConflict,
				StableCode:   run.ErrCodeRunAlreadyExists,
				ErrorMessage: "run already exists",
			}
		})
		rec := restErrorRequest(t, srv, http.MethodPost, "/api/v1/runs?run_id=run-dup", bytes.NewReader(planBytes), "application/octet-stream")
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeRunAlreadyExists, body.Code)
		require.Equal(t, run.ErrCodeConflict, body.ErrorCode)
		requireRESTRetryable(t, body, false)
		require.Equal(t, "run-dup", body.RunID)
		require.Equal(t, string(run.RunStatusRunning), body.ActualStatus)
		require.Contains(t, body.Error, "run already exists")
		require.Len(t, backend.startRunCalls, 1)
	})

	t.Run("idempotency conflict preserves legacy error string", func(t *testing.T) {
		injected := fmt.Errorf("custom idempotency refusal: %w", run.ErrIdempotencyConflict)
		srv, _ := newRestErrorTestServer(t, func(b *restErrorBackend) {
			b.startRunErr = injected
		})
		rec := restErrorRequest(t, srv, http.MethodPost, "/api/v1/runs?run_id=run-idem", bytes.NewReader(planBytes), "application/octet-stream")
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, injected.Error(), body.Error)
		require.Equal(t, run.ErrCodeIdempotencyConflict, body.Code)
		requireRESTRetryable(t, body, false)
	})

	t.Run("system paused rejects create before StartRun", func(t *testing.T) {
		srv, backend := newRestErrorTestServer(t, func(b *restErrorBackend) {
			b.systemPause = &run.SystemPauseState{Paused: true, Reason: "maintenance"}
		})
		rec := restErrorRequest(t, srv, http.MethodPost, "/api/v1/runs?run_id=run-paused", bytes.NewReader(planBytes), "application/octet-stream")
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeSystemPaused, body.Code)
		require.Equal(t, run.ErrCodeSystemPaused, body.ErrorCode)
		requireRESTRetryable(t, body, true)
		require.Contains(t, body.Error, "maintenance")
		require.Empty(t, backend.startRunCalls)
	})
}

func TestRESTErrorEnvelope_ConfigConflicts(t *testing.T) {
	planBytes := buildTestSofaplanBytes(t, plainTicketPlan)

	t.Run("duplicate env and secret returns CONFIG_CONFLICT", func(t *testing.T) {
		srv, _ := newRestErrorTestServer(t, nil)
		reader, contentType := restErrorMultipartPlan(t, "run-config", planBytes,
			map[string]string{"TOKEN": "env-value"}, map[string]string{"TOKEN": "secret-value"})
		rec := restErrorRequest(t, srv, http.MethodPost, "/api/v1/runs", reader, contentType)
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeConfigConflict, body.Code)
		requireRESTRetryable(t, body, false)
		require.Contains(t, body.Error, "both envs and secrets")
	})

	t.Run("run scope upsert conflict returns CONFIG_CONFLICT", func(t *testing.T) {
		srv, backend := newRestErrorTestServer(t, func(b *restErrorBackend) {
			b.envs[cfgKey(config.ScopeRun, "", "run-config", "TOKEN")] = config.EnvEntry{
				Name: "TOKEN", Scope: config.ScopeRun, RunID: "run-config", Value: "existing-env",
			}
		})
		reader, contentType := restErrorMultipartPlan(t, "run-config", planBytes, nil, map[string]string{"TOKEN": "secret-value"})
		rec := restErrorRequest(t, srv, http.MethodPost, "/api/v1/runs", reader, contentType)
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeConfigConflict, body.Code)
		requireRESTRetryable(t, body, false)
		require.Contains(t, body.Error, "already exists as env")
		require.Empty(t, backend.startRunCalls)
	})

	t.Run("missing required keys returns CONFIG_CONFLICT", func(t *testing.T) {
		srv, _ := newRestErrorTestServer(t, nil)
		missingKeyPlan := buildTestSofaplanBytes(t, lateRacePausePlanHCL)
		rec := restErrorRequest(t, srv, http.MethodPost, "/api/v1/runs?run_id=run-missing", bytes.NewReader(missingKeyPlan), "application/octet-stream")
		body := decodeRESTError(t, rec, http.StatusUnprocessableEntity)
		require.Equal(t, run.ErrCodeConfigConflict, body.Code)
		requireRESTRetryable(t, body, false)
		require.Contains(t, body.MissingKeys, "GEMINI_API_KEY")
	})
}

func TestRESTErrorEnvelope_PauseResumeAndSystemConflicts(t *testing.T) {
	t.Run("pause stale expected revision returns STALE_GENERATION metadata", func(t *testing.T) {
		srv, backend := newRestErrorTestServer(t, func(b *restErrorBackend) {
			seedRESTErrorNodeRun(b.memBackend, "run-1", run.RunStatusRunning)
			b.pauseResp = &run.PauseRunResp{
				Paused:       false,
				RunID:        "run-1",
				Status:       run.RunStatusRunning,
				ErrorCode:    run.ErrCodeConflict,
				StableCode:   run.ErrCodeStaleGeneration,
				ErrorMessage: "stale pause revision",
				ErrorMeta: &run.ErrorMeta{
					ExpectedRevision: restUint64(2),
					ActualRevision:   restUint64(7),
				},
			}
		})
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/run-1/pause", `{"expected_revision":2}`)
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeStaleGeneration, body.Code)
		require.Equal(t, run.ErrCodeConflict, body.ErrorCode)
		requireRESTRetryable(t, body, true)
		require.Equal(t, "run-1", body.RunID)
		require.Equal(t, string(run.RunStatusRunning), body.ActualStatus)
		require.NotNil(t, body.ExpectedRevision)
		require.Equal(t, uint64(2), *body.ExpectedRevision)
		require.NotNil(t, body.ActualRevision)
		require.Equal(t, uint64(7), *body.ActualRevision)
		require.NotNil(t, backend.lastPauseReq)
		require.Equal(t, uint64(2), backend.lastPauseReq.ExpectedRevision)
	})

	t.Run("pause terminal run returns INVALID_STATE", func(t *testing.T) {
		srv, _ := newRestErrorTestServer(t, func(b *restErrorBackend) {
			seedRESTErrorNodeRun(b.memBackend, "run-1", run.RunStatusSucceeded)
			b.pauseResp = &run.PauseRunResp{
				Paused:       false,
				RunID:        "run-1",
				Status:       run.RunStatusSucceeded,
				ErrorCode:    run.ErrCodeConflict,
				StableCode:   run.ErrCodeInvalidState,
				ErrorMessage: "cannot pause terminal run",
			}
		})
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/run-1/pause", "")
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeInvalidState, body.Code)
		requireRESTRetryable(t, body, false)
		require.Equal(t, string(run.RunStatusSucceeded), body.ActualStatus)
		require.Contains(t, body.Error, "terminal")
	})

	t.Run("resume stale expected revision returns STALE_GENERATION metadata", func(t *testing.T) {
		srv, backend := newRestErrorTestServer(t, func(b *restErrorBackend) {
			seedRESTErrorNodeRun(b.memBackend, "run-1", run.RunStatusPaused)
			b.resumeResp = &run.ResumeRunResp{
				Resumed:      false,
				RunID:        "run-1",
				Status:       run.RunStatusPaused,
				ErrorCode:    run.ErrCodeConflict,
				StableCode:   run.ErrCodeStaleGeneration,
				ErrorMessage: "stale resume revision",
				ErrorMeta: &run.ErrorMeta{
					ExpectedRevision: restUint64(3),
					ActualRevision:   restUint64(8),
				},
			}
		})
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/run-1/resume", `{"expected_revision":3}`)
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeStaleGeneration, body.Code)
		require.Equal(t, run.ErrCodeConflict, body.ErrorCode)
		requireRESTRetryable(t, body, true)
		require.Equal(t, "run-1", body.RunID)
		require.Equal(t, string(run.RunStatusPaused), body.ActualStatus)
		require.NotNil(t, body.ExpectedRevision)
		require.Equal(t, uint64(3), *body.ExpectedRevision)
		require.NotNil(t, body.ActualRevision)
		require.Equal(t, uint64(8), *body.ActualRevision)
		require.NotNil(t, backend.lastResumeReq)
		require.Equal(t, uint64(3), backend.lastResumeReq.ExpectedRevision)
	})

	t.Run("resume terminal run returns INVALID_STATE", func(t *testing.T) {
		srv, _ := newRestErrorTestServer(t, func(b *restErrorBackend) {
			seedRESTErrorNodeRun(b.memBackend, "run-1", run.RunStatusFailed)
			b.resumeResp = &run.ResumeRunResp{
				Resumed:      false,
				RunID:        "run-1",
				Status:       run.RunStatusFailed,
				ErrorCode:    run.ErrCodeConflict,
				StableCode:   run.ErrCodeInvalidState,
				ErrorMessage: "run is failed",
			}
		})
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/run-1/resume", "")
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeInvalidState, body.Code)
		requireRESTRetryable(t, body, false)
		require.Equal(t, string(run.RunStatusFailed), body.ActualStatus)
		require.Contains(t, body.Error, "failed")
	})

	t.Run("resume while globally paused returns SYSTEM_PAUSED", func(t *testing.T) {
		srv, backend := newRestErrorTestServer(t, func(b *restErrorBackend) {
			b.systemPause = &run.SystemPauseState{Paused: true, Reason: "maintenance"}
		})
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/run-1/resume", "")
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeSystemPaused, body.Code)
		require.Equal(t, run.ErrCodeSystemPaused, body.ErrorCode)
		requireRESTRetryable(t, body, true)
		require.Contains(t, body.Error, "maintenance")
		require.Nil(t, backend.lastResumeReq)
	})

	t.Run("system pause stale expected generation", func(t *testing.T) {
		srv, backend := newRestErrorTestServer(t, func(b *restErrorBackend) {
			b.systemPauseResp = &run.SystemPauseResp{
				Paused:       false,
				Generation:   7,
				ErrorCode:    run.ErrCodeConflict,
				StableCode:   run.ErrCodeStaleGeneration,
				ErrorMessage: "stale system generation",
				ErrorMeta: &run.ErrorMeta{
					ExpectedGeneration: restUint64(3),
					ActualGeneration:   restUint64(7),
				},
			}
		})
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/system/pause", `{"expected_generation":3,"immediate":true}`)
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeStaleGeneration, body.Code)
		require.Equal(t, run.ErrCodeConflict, body.ErrorCode)
		requireRESTRetryable(t, body, true)
		require.NotNil(t, body.ExpectedGeneration)
		require.Equal(t, uint64(3), *body.ExpectedGeneration)
		require.NotNil(t, body.ActualGeneration)
		require.Equal(t, uint64(7), *body.ActualGeneration)
		require.NotNil(t, backend.lastSystemPauseReq)
		require.Equal(t, uint64(3), backend.lastSystemPauseReq.ExpectedGeneration)
	})

	t.Run("system resume stale expected generation", func(t *testing.T) {
		srv, backend := newRestErrorTestServer(t, func(b *restErrorBackend) {
			b.systemResumeResp = &run.SystemPauseResp{
				Paused:       true,
				Generation:   8,
				ErrorCode:    run.ErrCodeConflict,
				StableCode:   run.ErrCodeStaleGeneration,
				ErrorMessage: "stale system generation",
				ErrorMeta: &run.ErrorMeta{
					ExpectedGeneration: restUint64(4),
					ActualGeneration:   restUint64(8),
				},
			}
		})
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/system/resume", `{"expected_generation":4}`)
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeStaleGeneration, body.Code)
		require.Equal(t, run.ErrCodeConflict, body.ErrorCode)
		requireRESTRetryable(t, body, true)
		require.NotNil(t, body.ExpectedGeneration)
		require.Equal(t, uint64(4), *body.ExpectedGeneration)
		require.NotNil(t, body.ActualGeneration)
		require.Equal(t, uint64(8), *body.ActualGeneration)
		require.NotNil(t, backend.lastSystemResumeReq)
		require.Equal(t, uint64(4), backend.lastSystemResumeReq.ExpectedGeneration)
	})
}

func TestRESTErrorEnvelope_DeleteConflictFallback(t *testing.T) {
	srv, backend := newRestErrorTestServer(t, func(b *restErrorBackend) {
		seedRESTErrorNodeRun(b.memBackend, "run-1", run.RunStatusRunning)
		b.deleteResp = &run.DeleteRunResp{
			Deleted:      false,
			Status:       run.RunStatusRunning,
			ErrorCode:    run.ErrCodeConflict,
			ErrorMessage: "remote branch deletion conflict",
		}
	})
	rec := restErrorRequest(t, srv, http.MethodDelete, "/api/v1/runs/run-1?no_wait=false", nil, "")
	body := decodeRESTError(t, rec, http.StatusConflict)
	require.Equal(t, "run: state conflict: remote branch deletion conflict", body.Error)
	require.Equal(t, run.ErrCodeInvalidState, body.Code)
	require.Equal(t, run.ErrCodeConflict, body.ErrorCode)
	requireRESTRetryable(t, body, false)
	require.Equal(t, string(run.RunStatusRunning), body.ActualStatus)
	require.Equal(t, 1, backend.deleteCalls)
}

func TestRESTErrorEnvelope_NodeResumeAndForceSucceedCodes(t *testing.T) {
	t.Run("resume node no checkpoint", func(t *testing.T) {
		injected := fmt.Errorf("node worker.w1 has no valid checkpoint: %w", run.ErrNoCheckpoint)
		srv, _ := newRestErrorTestServer(t, func(b *restErrorBackend) {
			seedRESTErrorNodeRun(b.memBackend, "run-1", run.RunStatusFailed)
			b.failedResumeErr = map[string]error{"run-1": injected}
		})
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/run-1/nodes/worker.w1/resume", "")
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, injected.Error(), body.Error)
		require.Equal(t, run.ErrCodeCheckpointUnavailable, body.Code)
		require.Equal(t, run.ErrCodeNoCheckpoint, body.ErrorCode)
		requireRESTRetryable(t, body, false)
	})

	t.Run("resume node transient lookup", func(t *testing.T) {
		injected := fmt.Errorf("checkpoint lookup unavailable: %w", run.ErrResumeLookupTransient)
		srv, _ := newRestErrorTestServer(t, func(b *restErrorBackend) {
			seedRESTErrorNodeRun(b.memBackend, "run-1", run.RunStatusFailed)
			b.failedResumeErr = map[string]error{"run-1": injected}
		})
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/run-1/nodes/worker.w1/resume", "")
		body := decodeRESTError(t, rec, http.StatusServiceUnavailable)
		require.Equal(t, injected.Error(), body.Error)
		require.Equal(t, run.ErrCodeCheckpointUnavailable, body.Code)
		require.Equal(t, run.ErrCodeResumeTransient, body.ErrorCode)
		requireRESTRetryable(t, body, true)
	})

	t.Run("force succeed no checkpoint", func(t *testing.T) {
		injected := fmt.Errorf("node worker.w1 has no checkpoint: %w", run.ErrNoCheckpoint)
		srv, _ := newRestErrorTestServer(t, func(b *restErrorBackend) {
			seedRESTErrorNodeRun(b.memBackend, "run-1", run.RunStatusFailed)
			b.forceSucceedErr = map[string]error{"run-1": injected}
		})
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/run-1/nodes/worker.w1/force-succeed", `{"reason":"operator override"}`)
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, injected.Error(), body.Error)
		require.Equal(t, run.ErrCodeCheckpointUnavailable, body.Code)
		require.Equal(t, run.ErrCodeNoCheckpoint, body.ErrorCode)
		requireRESTRetryable(t, body, false)
	})

	t.Run("force succeed transient lookup", func(t *testing.T) {
		injected := fmt.Errorf("task lookup unavailable: %w", run.ErrForceSucceedLookupTransient)
		srv, _ := newRestErrorTestServer(t, func(b *restErrorBackend) {
			seedRESTErrorNodeRun(b.memBackend, "run-1", run.RunStatusFailed)
			b.forceSucceedErr = map[string]error{"run-1": injected}
		})
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/run-1/nodes/worker.w1/force-succeed", `{"reason":"operator override"}`)
		body := decodeRESTError(t, rec, http.StatusServiceUnavailable)
		require.Equal(t, injected.Error(), body.Error)
		require.Equal(t, run.ErrCodeCheckpointUnavailable, body.Code)
		require.Equal(t, run.ErrCodeForceSucceedTransient, body.ErrorCode)
		requireRESTRetryable(t, body, true)
	})

	t.Run("resume node stale generation metadata", func(t *testing.T) {
		srv, backend := newRestErrorTestServer(t, func(b *restErrorBackend) {
			seedRESTErrorNodeRun(b.memBackend, "run-1", run.RunStatusFailed)
			meta := run.ErrorMeta{
				ExpectedGeneration: restUint64(2),
				ActualGeneration:   restUint64(4),
				RunID:              "run-1",
				NodeAddr:           "worker.w1",
			}
			b.failedResumeErr = map[string]error{
				"run-1": run.NewRunCodedError(run.ErrCodeStaleGeneration, run.ErrCodeConflict, true, meta,
					fmt.Errorf("node generation moved: %w", run.ErrStaleGeneration)),
			}
		})
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/run-1/nodes/worker.w1/resume", `{"expected_generation":2}`)
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeStaleGeneration, body.Code)
		require.Equal(t, run.ErrCodeConflict, body.ErrorCode)
		requireRESTRetryable(t, body, true)
		require.NotNil(t, body.ExpectedGeneration)
		require.Equal(t, uint64(2), *body.ExpectedGeneration)
		require.NotNil(t, body.ActualGeneration)
		require.Equal(t, uint64(4), *body.ActualGeneration)
		require.Equal(t, "run-1", body.RunID)
		require.Equal(t, "worker.w1", body.NodeAddr)
		require.Len(t, backend.failedResumeCalls, 1)
		require.Equal(t, uint64(2), backend.failedResumeCalls[0].ExpectedGeneration)
	})

	t.Run("force succeed stale generation metadata", func(t *testing.T) {
		srv, backend := newRestErrorTestServer(t, func(b *restErrorBackend) {
			seedRESTErrorNodeRun(b.memBackend, "run-1", run.RunStatusFailed)
			b.forceSucceedResp = &run.ForceSucceedNodeResp{
				Succeeded:    false,
				RunID:        "run-1",
				NodeAddr:     "worker.w1",
				Status:       run.StatusFailed,
				RunStatus:    run.RunStatusFailed,
				ErrorCode:    run.ErrCodeConflict,
				StableCode:   run.ErrCodeStaleGeneration,
				ErrorMessage: "stale node generation",
				ErrorMeta: &run.ErrorMeta{
					ExpectedGeneration: restUint64(3),
					ActualGeneration:   restUint64(5),
					RunID:              "run-1",
					NodeAddr:           "worker.w1",
				},
			}
		})
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/run-1/nodes/worker.w1/force-succeed", `{"reason":"operator override","expected_generation":3}`)
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeStaleGeneration, body.Code)
		require.Equal(t, run.ErrCodeConflict, body.ErrorCode)
		requireRESTRetryable(t, body, true)
		require.NotNil(t, body.ExpectedGeneration)
		require.Equal(t, uint64(3), *body.ExpectedGeneration)
		require.NotNil(t, body.ActualGeneration)
		require.Equal(t, uint64(5), *body.ActualGeneration)
		require.Equal(t, "run-1", body.RunID)
		require.Equal(t, "worker.w1", body.NodeAddr)
		require.Len(t, backend.forceSucceedCalls, 1)
		require.Equal(t, uint64(3), backend.forceSucceedCalls[0].ExpectedGeneration)
	})

	t.Run("rerun while globally paused returns SYSTEM_PAUSED", func(t *testing.T) {
		srv, _ := newRestErrorTestServer(t, func(b *restErrorBackend) {
			seedRESTErrorNodeRun(b.memBackend, "run-1", run.RunStatusPaused)
			b.rerunResp = &run.RerunNodeResp{
				Accepted:     false,
				ErrorCode:    run.ErrCodeSystemPaused,
				ErrorMessage: "system is globally paused",
			}
		})
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/run-1/nodes/worker.w1/rerun", `{}`)
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeSystemPaused, body.Code)
		require.Equal(t, run.ErrCodeSystemPaused, body.ErrorCode)
		requireRESTRetryable(t, body, true)
		require.Contains(t, body.Error, "globally paused")
	})
}

func newDivergeRESTErrorServer(t *testing.T) (*server.Server, *restErrorBackend, *countingBlobStore) {
	t.Helper()
	backend := &restErrorBackend{memBackend: newMemBackend()}
	inner, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	store := newCountingBlobStore(inner)
	srv, err := server.New(server.Config{
		PublicAddr:     "127.0.0.1:0",
		APIToken:       testToken,
		Backend:        backend,
		BlobStore:      store,
		BranchAnchorer: &fakeBranchAnchorer{},
	})
	require.NoError(t, err)
	return srv, backend, store
}

func seedDivergeRESTErrorSource(t *testing.T, store *countingBlobStore, backend *restErrorBackend, withCredentials bool) {
	t.Helper()
	archive := buildTestSofaplanBytes(t, divergeServerPlan)
	seedDivergeSourceRun(t, store, backend.memBackend, archive)
	if !withCredentials {
		return
	}
	backend.mu.Lock()
	backend.envs[cfgKey(config.ScopeNamespace, "default", "", "COPILOT_TOKEN")] = config.EnvEntry{
		Name: "COPILOT_TOKEN", Scope: config.ScopeNamespace, Namespace: "default", Value: "fixture",
	}
	backend.envs[cfgKey(config.ScopeNamespace, "default", "", "GEMINI_API_KEY")] = config.EnvEntry{
		Name: "GEMINI_API_KEY", Scope: config.ScopeNamespace, Namespace: "default", Value: "fixture",
	}
	backend.mu.Unlock()
}

func TestRESTErrorEnvelope_DivergeConflicts(t *testing.T) {
	t.Run("unfinished upstream returns INVALID_STATE", func(t *testing.T) {
		srv, backend, store := newDivergeRESTErrorServer(t)
		seedDivergeRESTErrorSource(t, store, backend, false)
		backend.mu.Lock()
		backend.runs[divergeSourceRunID].Nodes[0].Status = run.StatusRunning
		backend.mu.Unlock()
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/diverge", `{"base_mode":"current"}`)
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeInvalidState, body.Code)
		requireRESTRetryable(t, body, false)
		require.Contains(t, body.Error, "worker.plan")
	})

	t.Run("work_head without committed work returns INVALID_STATE", func(t *testing.T) {
		srv, backend, store := newDivergeRESTErrorServer(t)
		seedDivergeRESTErrorSource(t, store, backend, false)
		backend.mu.Lock()
		summary := &backend.runs[divergeSourceRunID].Nodes[1]
		summary.CommitSHA = summary.BaseSHA
		if nodeState := backend.nodes[divergeSourceRunID+"\x00worker.impl"]; nodeState != nil {
			nodeState.Checkpoints = nil
		}
		backend.mu.Unlock()
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/diverge", `{"base_mode":"work_head"}`)
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeInvalidState, body.Code)
		requireRESTRetryable(t, body, false)
		require.Contains(t, body.Error, "has not committed any work")
	})

	t.Run("missing required credentials returns CONFIG_CONFLICT", func(t *testing.T) {
		srv, backend, store := newDivergeRESTErrorServer(t)
		seedDivergeRESTErrorSource(t, store, backend, false)
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/diverge", `{"base_mode":"base"}`)
		body := decodeRESTError(t, rec, http.StatusUnprocessableEntity)
		require.Equal(t, run.ErrCodeConfigConflict, body.Code)
		requireRESTRetryable(t, body, false)
		require.Contains(t, body.MissingKeys, "COPILOT_TOKEN")
		require.Contains(t, body.MissingKeys, "GEMINI_API_KEY")
	})

	t.Run("StartRun idempotency rejection preserves stable conflict", func(t *testing.T) {
		srv, backend, store := newDivergeRESTErrorServer(t)
		seedDivergeRESTErrorSource(t, store, backend, true)
		backend.startRunResp = &run.StartRunResp{
			Accepted:     false,
			ErrorCode:    run.ErrCodeConflict,
			StableCode:   run.ErrCodeIdempotencyConflict,
			ErrorMessage: "idempotent replay conflict",
		}
		rec := restErrorJSON(t, srv, http.MethodPost, "/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/diverge", `{"base_mode":"base"}`)
		body := decodeRESTError(t, rec, http.StatusConflict)
		require.Equal(t, run.ErrCodeIdempotencyConflict, body.Code)
		require.Equal(t, run.ErrCodeConflict, body.ErrorCode)
		requireRESTRetryable(t, body, false)
		require.Contains(t, body.Error, "idempotent replay conflict")
		require.Len(t, backend.startRunCalls, 1)
		require.NotEqual(t, divergeSourceRunID, backend.startRunCalls[0].RunID)
	})
}
