package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func issue212Serve(t *testing.T, srv *server.Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+issue157APIToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(rec, req)
	return rec
}

func issue212JSON(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	return body
}

func issue212NewServerWithBackend(t *testing.T, backend server.Backend) *server.Server {
	t.Helper()
	srv, err := server.New(server.Config{
		PublicAddr: "127.0.0.1:0",
		APIToken:   issue157APIToken,
		Backend:    backend,
	})
	require.NoError(t, err)
	return srv
}

func TestIssue212RunResumePreconditionsAPI(t *testing.T) {
	t.Run("stale revision is a non-retryable conflict", func(t *testing.T) {
		backend := newMemBackend()
		backend.runs["run-212"] = &run.GetRunStateResp{
			RunID: "run-212", Status: run.RunStatusPaused, Revision: 7, ManualPaused: true,
		}
		backend.runSummaries["run-212"] = run.RunSummary{RunID: "run-212", Status: run.RunStatusPaused}
		srv := issue212NewServerWithBackend(t, backend)

		rec := issue212Serve(t, srv, http.MethodPost, "/api/v1/runs/run-212/resume", `{"expected_revision":11}`)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		body := issue212JSON(t, rec)
		assert.Equal(t, run.ErrCodeStaleGeneration, body["code"])
		assert.Equal(t, false, body["retryable"])
		assert.Equal(t, float64(11), body["expected_revision"])
		assert.Equal(t, float64(7), body["actual_revision"])
		assert.Equal(t, run.RunStatusPaused, backend.runs["run-212"].Status)
		assert.Equal(t, uint64(7), backend.runs["run-212"].Revision,
			"stale precondition must not transition the run")
	})

	t.Run("unexpected status is a non-retryable conflict", func(t *testing.T) {
		backend := newMemBackend()
		backend.runs["run-212"] = &run.GetRunStateResp{
			RunID: "run-212", Status: run.RunStatusPaused, Revision: 7, ManualPaused: true,
		}
		srv := issue212NewServerWithBackend(t, backend)

		rec := issue212Serve(t, srv, http.MethodPost, "/api/v1/runs/run-212/resume", `{"expected_status":"FAILED"}`)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		body := issue212JSON(t, rec)
		assert.Equal(t, run.ErrCodeInvalidState, body["code"])
		assert.Equal(t, false, body["retryable"])
		assert.Equal(t, "FAILED", body["expected_status"])
		assert.Equal(t, string(run.RunStatusPaused), body["actual_status"])
		assert.Equal(t, run.RunStatusPaused, backend.runs["run-212"].Status)
		assert.Equal(t, uint64(7), backend.runs["run-212"].Revision)
	})

	t.Run("matching preconditions and omitted fields remain compatible", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{name: "matching", body: `{"expected_revision":7,"expected_status":"PAUSED"}`},
			{name: "omitted", body: `{}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				backend := newMemBackend()
				backend.runs["run-212"] = &run.GetRunStateResp{
					RunID: "run-212", Status: run.RunStatusPaused, Revision: 7, ManualPaused: true,
				}
				backend.runSummaries["run-212"] = run.RunSummary{RunID: "run-212", Status: run.RunStatusPaused}
				srv := issue212NewServerWithBackend(t, backend)

				rec := issue212Serve(t, srv, http.MethodPost, "/api/v1/runs/run-212/resume", tc.body)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				body := issue212JSON(t, rec)
				assert.Equal(t, true, body["resumed"])
				assert.Equal(t, string(run.RunStatusRunning), body["status"])
				assert.Len(t, backend.resumeCalls, 1)
			})
		}
	})
}

func TestIssue212NodeResumePreconditionsAPI(t *testing.T) {
	newNodeServer := func(t *testing.T) (*memBackend, *server.Server) {
		t.Helper()
		base, store, _ := newIssue157ResumeServer(t)
		srv, err := server.New(server.Config{
			PublicAddr: "127.0.0.1:0",
			APIToken:   issue157APIToken,
			Backend:    base,
			BlobStore:  store,
			NibClient:  issue157NibClientStub{},
		})
		require.NoError(t, err)
		return base, srv
	}

	t.Run("stale generation returns metadata without mutating the node", func(t *testing.T) {
		base, srv := newNodeServer(t)
		rec := issue212Serve(t, srv, http.MethodPost, "/api/v1/runs/run-157/nodes/worker.w1/resume",
			`{"expected_generation":7,"guidance_id":"guidance-stale"}`)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		body := issue212JSON(t, rec)
		assert.Equal(t, run.ErrCodeStaleGeneration, body["code"])
		assert.Equal(t, false, body["retryable"])
		assert.Equal(t, float64(7), body["expected_generation"])
		assert.Equal(t, float64(1), body["actual_generation"])
		assert.Equal(t, "worker.w1", body["node_addr"])
		assert.Equal(t, run.StatusFailed, base.nodes["run-157\x00worker.w1"].Status)
		assert.Empty(t, base.nodes["run-157\x00worker.w1"].Conversation)
	})

	t.Run("unexpected status and stale control version return structured conflicts", func(t *testing.T) {
		_, srv := newNodeServer(t)
		rec := issue212Serve(t, srv, http.MethodPost, "/api/v1/runs/run-157/nodes/worker.w1/resume",
			`{"expected_status":"RUNNING"}`)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		body := issue212JSON(t, rec)
		assert.Equal(t, run.ErrCodeInvalidState, body["code"])
		assert.Equal(t, false, body["retryable"])
		assert.Equal(t, "RUNNING", body["expected_status"])
		assert.Equal(t, string(run.StatusFailed), body["actual_status"])

		rec = issue212Serve(t, srv, http.MethodPost, "/api/v1/runs/run-157/nodes/worker.w1/resume",
			`{"expected_control_version":9}`)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		body = issue212JSON(t, rec)
		assert.Equal(t, run.ErrCodeStaleGeneration, body["code"])
		assert.Equal(t, false, body["retryable"])
		assert.Equal(t, float64(9), body["expected_control_version"])
		assert.Equal(t, float64(0), body["actual_control_version"])
	})

	t.Run("stale revision is rejected", func(t *testing.T) {
		base, srv := newNodeServer(t)
		base.mu.Lock()
		actual := base.runs["run-157"].Revision
		base.mu.Unlock()
		rec := issue212Serve(t, srv, http.MethodPost, "/api/v1/runs/run-157/nodes/worker.w1/resume",
			`{"expected_revision":999999}`)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		body := issue212JSON(t, rec)
		assert.Equal(t, run.ErrCodeStaleGeneration, body["code"])
		assert.Equal(t, false, body["retryable"])
		assert.Equal(t, float64(999999), body["expected_revision"])
		assert.Equal(t, float64(actual), body["actual_revision"])
	})

	t.Run("matching preconditions and guidance id retry stay idempotent", func(t *testing.T) {
		base, srv := newNodeServer(t)
		base.mu.Lock()
		revision := base.runs["run-157"].Revision
		base.mu.Unlock()
		payload := `{"expected_status":"FAILED","expected_generation":1,"expected_revision":` +
			itoa(revision) + `,"message":"continue carefully","guidance_id":"guidance-retry-api"}`
		rec := issue212Serve(t, srv, http.MethodPost, "/api/v1/runs/run-157/nodes/worker.w1/resume", payload)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		first := issue212JSON(t, rec)
		assert.Equal(t, true, first["resumed"])
		assert.Equal(t, "guidance-retry-api", first["guidance_id"])

		retry := issue212Serve(t, srv, http.MethodPost, "/api/v1/runs/run-157/nodes/worker.w1/resume", payload)
		require.Equal(t, http.StatusOK, retry.Code, retry.Body.String())
		second := issue212JSON(t, retry)
		assert.Equal(t, true, second["resumed"])
		assert.Equal(t, first["generation"], second["generation"])
		assert.Equal(t, "guidance-retry-api", second["guidance_id"])
		assert.Len(t, base.nodes["run-157\x00worker.w1"].Conversation, 1,
			"retry must not inject the guidance message a second time")
	})
}

func itoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

// issue212BarrierDivergeBackend parks a diverged child's StartRun at a barrier so a test can
// advance the source RunActor after the diverge admission Begin has succeeded and before the
// child admission commits the fence.
type issue212BarrierDivergeBackend struct {
	*memBackend
	mu           sync.Mutex
	beginCalls   int
	releaseCalls int
	startCalls   int
	childRunID   string
	startEntered chan struct{}
	releaseStart chan struct{}
}

func (b *issue212BarrierDivergeBackend) BeginDivergeAdmission(
	ctx context.Context,
	runID string,
	req *run.DivergeAdmissionReq,
) (*run.DivergeAdmissionResp, error) {
	b.mu.Lock()
	b.beginCalls++
	if req != nil {
		b.childRunID = req.ChildRunID
	}
	b.mu.Unlock()
	return b.memBackend.BeginDivergeAdmission(ctx, runID, req)
}

func (b *issue212BarrierDivergeBackend) StartRun(ctx context.Context, req *run.StartRunReq) (*run.StartRunResp, error) {
	b.mu.Lock()
	b.startCalls++
	entered, release := b.startEntered, b.releaseStart
	b.startEntered = nil
	b.mu.Unlock()
	if entered != nil && release != nil {
		close(entered)
		<-release
	}
	return b.memBackend.StartRun(ctx, req)
}

func (b *issue212BarrierDivergeBackend) ReleaseDivergeAdmission(
	ctx context.Context,
	runID string,
	req *run.DivergeAdmissionReq,
) (*run.DivergeAdmissionResp, error) {
	b.mu.Lock()
	b.releaseCalls++
	b.mu.Unlock()
	return b.memBackend.ReleaseDivergeAdmission(ctx, runID, req)
}

func TestIssue212DivergePreconditionsAPI(t *testing.T) {
	t.Run("stale generation status control version and revision are rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			body     string
			wantCode string
			wantKey  string
			wantVal  float64
		}{
			{name: "generation", body: `{"base_mode":"base","expected_generation":7,"envs":{"COPILOT_TOKEN":"x","GEMINI_API_KEY":"y"}}`, wantCode: run.ErrCodeStaleGeneration, wantKey: "expected_generation", wantVal: 7},
			{name: "status", body: `{"base_mode":"base","expected_status":"SUCCEEDED","envs":{"COPILOT_TOKEN":"x","GEMINI_API_KEY":"y"}}`, wantCode: run.ErrCodeInvalidState},
			{name: "control version", body: `{"base_mode":"base","expected_control_version":5,"envs":{"COPILOT_TOKEN":"x","GEMINI_API_KEY":"y"}}`, wantCode: run.ErrCodeStaleGeneration, wantKey: "expected_control_version", wantVal: 5},
			{name: "revision", body: `{"base_mode":"base","expected_revision":999999,"envs":{"COPILOT_TOKEN":"x","GEMINI_API_KEY":"y"}}`, wantCode: run.ErrCodeStaleGeneration, wantKey: "expected_revision", wantVal: 999999},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv, backend, store, _ := newDivergeTestServer(t, nil)
				seedDivergeSourceRun(t, store, backend, buildTestSofaplanBytes(t, divergeServerPlan))
				rec := issue185DivergeHTTP(srv, http.MethodPost,
					"/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/diverge", tc.body)
				require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
				body := issue212JSON(t, rec)
				assert.Equal(t, tc.wantCode, body["code"])
				assert.Equal(t, false, body["retryable"])
				if tc.wantKey != "" {
					assert.Equal(t, tc.wantVal, body[tc.wantKey])
				}
				if tc.name == "status" {
					assert.Equal(t, "SUCCEEDED", body["expected_status"])
					assert.Equal(t, string(run.StatusFailed), body["actual_status"])
				}
				assert.Empty(t, backend.startCalls, "rejected diverge must not create a child run")
			})
		}
	})

	t.Run("barrier after final source check rejects concurrent source advance and cleans staging", func(t *testing.T) {
		startEntered := make(chan struct{})
		releaseStart := make(chan struct{})
		var barrier *issue212BarrierDivergeBackend
		srv, backend, store, _ := newDivergeTestServer(t, func(cfg *server.Config) {
			base := cfg.Backend.(*memBackend)
			barrier = &issue212BarrierDivergeBackend{
				memBackend:   base,
				startEntered: startEntered,
				releaseStart: releaseStart,
			}
			cfg.Backend = barrier
		})
		sourcePlanKey := seedDivergeSourceRun(t, store, backend, buildTestSofaplanBytes(t, divergeServerPlan))
		backend.mu.Lock()
		backend.nextGeneration = 1
		for i := range backend.runs[divergeSourceRunID].Nodes {
			if backend.runs[divergeSourceRunID].Nodes[i].CanonicalAddress == "worker.impl" {
				backend.runs[divergeSourceRunID].Nodes[i].Generation = 1
			}
		}
		backend.mu.Unlock()

		body := `{"base_mode":"base","expected_generation":1,"envs":{"COPILOT_TOKEN":"x","GEMINI_API_KEY":"y"},"secrets":{"STAGED_CHILD_SECRET":"staged"}}`
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- issue185DivergeHTTP(srv, http.MethodPost,
				"/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/diverge", body)
		}()

		select {
		case <-startEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("diverge never reached the child StartRun admission")
		}

		// A concurrent control operation advances the source generation, status and revision while
		// the diverge reservation is parked between the final source check and the child admission.
		backend.mu.Lock()
		beforeRevision := backend.runs[divergeSourceRunID].Revision
		backend.mu.Unlock()
		resumed, err := backend.ResumeFailedNode(context.Background(), divergeSourceRunID, &run.ResumeFailedNodeReq{
			NodeAddr: "worker.impl",
			Message:  "concurrent human resume",
		})
		require.NoError(t, err)
		require.True(t, resumed.Accepted, resumed.ErrorMessage)
		assert.Equal(t, uint64(2), resumed.Generation)
		backend.mu.Lock()
		assert.Greater(t, backend.runs[divergeSourceRunID].Revision, beforeRevision,
			"concurrent control op must advance the source revision")
		assert.Equal(t, run.RunStatusRunning, backend.runs[divergeSourceRunID].Status)
		backend.mu.Unlock()

		close(releaseStart)
		rec := <-done
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		resp := issue212JSON(t, rec)
		assert.Equal(t, run.ErrCodeStaleGeneration, resp["code"])
		assert.Equal(t, false, resp["retryable"])
		assert.Equal(t, float64(1), resp["expected_generation"])
		assert.Equal(t, float64(2), resp["actual_generation"])
		assert.Empty(t, backend.startCalls, "stale diverge must never admit a child run")

		barrier.mu.Lock()
		childRunID := barrier.childRunID
		beginCalls := barrier.beginCalls
		startCalls := barrier.startCalls
		releaseCalls := barrier.releaseCalls
		barrier.mu.Unlock()
		require.NotEmpty(t, childRunID)
		assert.Equal(t, 1, beginCalls)
		assert.Equal(t, 1, startCalls, "StartRun must be attempted so the fence commit can reject it")
		assert.Equal(t, 1, releaseCalls, "the admission fence must be released on rejection")

		backend.mu.Lock()
		_, childExists := backend.runs[childRunID]
		_, childSummaryExists := backend.runSummaries[childRunID]
		admissionCount := len(backend.divergeAdmissions)
		stagedSecrets := 0
		sourceSecretStillPresent := false
		for key := range backend.secrets {
			if strings.Contains(key, childRunID) {
				stagedSecrets++
			}
			if strings.Contains(key, divergeSourceRunID) && strings.Contains(key, "COPILOT_TOKEN") {
				sourceSecretStillPresent = true
			}
		}
		backend.mu.Unlock()
		assert.False(t, childExists, "rejected diverge must not create child run state")
		assert.False(t, childSummaryExists)
		assert.Zero(t, admissionCount, "the diverge admission fence must be released")
		assert.Zero(t, stagedSecrets, "rejected diverge must delete child-scoped staged secrets")
		assert.True(t, sourceSecretStillPresent, "cleanup must not touch source run secrets")

		keys, err := store.List(context.Background(), "runs/")
		require.NoError(t, err)
		var planKeys []string
		for _, key := range keys {
			if strings.HasSuffix(key, "/plan/plan.sofaplan") {
				planKeys = append(planKeys, key)
			}
			assert.NotContains(t, key, childRunID, "rejected diverge must delete every staged child blob")
		}
		assert.Equal(t, []string{sourcePlanKey}, planKeys,
			"late precondition conflict must delete the staged child plan archive")
	})

	t.Run("matching preconditions and omitted preconditions succeed", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body func(revision uint64) string
		}{
			{name: "matching", body: func(revision uint64) string {
				return `{"base_mode":"base","expected_status":"FAILED","expected_revision":` + itoa(revision) + `,"envs":{"COPILOT_TOKEN":"x","GEMINI_API_KEY":"y"}}`
			}},
			{name: "omitted", body: func(uint64) string {
				return `{"base_mode":"base","envs":{"COPILOT_TOKEN":"x","GEMINI_API_KEY":"y"}}`
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv, backend, store, _ := newDivergeTestServer(t, nil)
				seedDivergeSourceRun(t, store, backend, buildTestSofaplanBytes(t, divergeServerPlan))
				backend.mu.Lock()
				backend.runs[divergeSourceRunID].Revision = 5
				revision := backend.runs[divergeSourceRunID].Revision
				backend.mu.Unlock()
				rec := issue185DivergeHTTP(srv, http.MethodPost,
					"/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/diverge", tc.body(revision))
				require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
				resp := issue212JSON(t, rec)
				assert.Equal(t, divergeSourceRunID, resp["parent_run_id"])
				assert.Len(t, backend.startCalls, 1)
			})
		}
	})
}

// issue212AmbiguousDivergeBackend models a diverged child actor that commits the source fence and
// parks before its durable admission decision while the StartRun reply is lost in transit. The
// child goroutine later completes the admission and owns releasing the fence.
type issue212AmbiguousDivergeBackend struct {
	*memBackend
	mu               sync.Mutex
	startCalls       int
	releaseCalls     int
	childRunID       string
	fenceCommitted   chan struct{}
	releaseAdmission chan struct{}
	admissionDone    chan struct{}
	childResp        *run.StartRunResp
	childErr         error
}

func (b *issue212AmbiguousDivergeBackend) StartRun(ctx context.Context, req *run.StartRunReq) (*run.StartRunResp, error) {
	b.mu.Lock()
	b.startCalls++
	if req != nil && req.DivergeAdmission != nil {
		b.childRunID = req.DivergeAdmission.ChildRunID
	}
	committed := b.fenceCommitted
	releaseAdmission := b.releaseAdmission
	admissionDone := b.admissionDone
	b.mu.Unlock()
	if req == nil || req.DivergeAdmission == nil {
		return b.memBackend.StartRun(ctx, req)
	}
	commit, err := b.memBackend.CommitDivergeAdmission(ctx, req.DivergeAdmission.SourceRunID, &run.DivergeAdmissionReq{
		Token:      req.DivergeAdmission.Token,
		ChildRunID: req.DivergeAdmission.ChildRunID,
	})
	if err != nil {
		return nil, err
	}
	if commit == nil || !commit.Accepted {
		return &run.StartRunResp{
			Accepted:     false,
			RunID:        req.RunID,
			Status:       run.RunStatusFailed,
			ErrorCode:    commit.ErrorCode,
			StableCode:   commit.StableCode,
			ErrorMessage: commit.ErrorMessage,
			ErrorMeta:    commit.ErrorMeta,
		}, nil
	}
	close(committed)
	childReq := *req
	go func() {
		<-releaseAdmission
		resp, runErr := b.memBackend.StartRun(context.Background(), &childReq)
		b.mu.Lock()
		b.childResp, b.childErr = resp, runErr
		b.mu.Unlock()
		close(admissionDone)
	}()
	// The RPC reply is lost before the child's durable admission decision reaches the server.
	return nil, errors.New("lost StartRun reply")
}

func (b *issue212AmbiguousDivergeBackend) ReleaseDivergeAdmission(
	ctx context.Context,
	runID string,
	req *run.DivergeAdmissionReq,
) (*run.DivergeAdmissionResp, error) {
	b.mu.Lock()
	b.releaseCalls++
	b.mu.Unlock()
	return b.memBackend.ReleaseDivergeAdmission(ctx, runID, req)
}

// TestIssue212DivergeAmbiguousStartRunRetainsFence pins the QC-002 lost-reply regression: after a
// lost StartRun reply the server must not release the committing fence, a source resume must not
// advance the fenced state while the child can still be admitted, and the child's durable
// admission must settle the fence so a later retry succeeds.
func TestIssue212DivergeAmbiguousStartRunRetainsFence(t *testing.T) {
	var ambiguous *issue212AmbiguousDivergeBackend
	srv, backend, store, _ := newDivergeTestServer(t, func(cfg *server.Config) {
		base := cfg.Backend.(*memBackend)
		ambiguous = &issue212AmbiguousDivergeBackend{
			memBackend:       base,
			fenceCommitted:   make(chan struct{}),
			releaseAdmission: make(chan struct{}),
			admissionDone:    make(chan struct{}),
		}
		cfg.Backend = ambiguous
	})
	seedDivergeSourceRun(t, store, backend, buildTestSofaplanBytes(t, divergeServerPlan))

	backend.mu.Lock()
	backend.runs[divergeSourceRunID].Revision = 7
	expectedRevision := backend.runs[divergeSourceRunID].Revision
	backend.mu.Unlock()

	body := `{"base_mode":"base","expected_revision":` + itoa(expectedRevision) + `,"envs":{"COPILOT_TOKEN":"x","GEMINI_API_KEY":"y"},"secrets":{"STAGED_CHILD_SECRET":"staged"}}`
	rec := issue185DivergeHTTP(srv, http.MethodPost,
		"/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/diverge", body)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	resp := issue212JSON(t, rec)
	assert.Equal(t, true, resp["retryable"])

	select {
	case <-ambiguous.fenceCommitted:
	case <-time.After(5 * time.Second):
		t.Fatal("child never committed the source fence")
	}
	ambiguous.mu.Lock()
	childRunID := ambiguous.childRunID
	startCalls := ambiguous.startCalls
	releaseCalls := ambiguous.releaseCalls
	ambiguous.mu.Unlock()
	require.NotEmpty(t, childRunID)
	assert.Equal(t, 1, startCalls)
	assert.Zero(t, releaseCalls, "the server must not release the committing fence on an ambiguous StartRun reply")

	// While the child can still be admitted, a source resume must not advance the fenced source.
	blocked, err := backend.ResumeFailedNode(context.Background(), divergeSourceRunID, &run.ResumeFailedNodeReq{
		NodeAddr: "worker.impl",
		Message:  "human resume while child admission is pending",
	})
	require.NoError(t, err)
	require.False(t, blocked.Accepted, "a committing diverge fence must block source resume")
	assert.Equal(t, run.ErrCodeConflict, blocked.ErrorCode)
	assert.Equal(t, run.ErrCodeInvalidState, blocked.StableCode)
	require.NotNil(t, blocked.ErrorMeta)
	require.NotNil(t, blocked.ErrorMeta.Retryable)
	assert.True(t, *blocked.ErrorMeta.Retryable)

	backend.mu.Lock()
	assert.Equal(t, expectedRevision, backend.runs[divergeSourceRunID].Revision, "blocked resume must not advance the source revision")
	if sum := findMemNodeSummary(backend.runs[divergeSourceRunID], "worker.impl"); assert.NotNil(t, sum) {
		assert.Equal(t, run.StatusFailed, sum.Status)
	}
	backend.mu.Unlock()

	// The parked child now completes its durable admission and settles the fence.
	close(ambiguous.releaseAdmission)
	select {
	case <-ambiguous.admissionDone:
	case <-time.After(5 * time.Second):
		t.Fatal("child admission never completed")
	}
	ambiguous.mu.Lock()
	childResp := ambiguous.childResp
	childErr := ambiguous.childErr
	ambiguous.mu.Unlock()
	require.NoError(t, childErr)
	require.NotNil(t, childResp)
	require.True(t, childResp.Accepted, childResp.ErrorMessage)

	backend.mu.Lock()
	_, childExists := backend.runs[childRunID]
	admissionCount := len(backend.divergeAdmissions)
	backend.mu.Unlock()
	assert.True(t, childExists, "the child must be admitted after the lost reply resolves")
	assert.Zero(t, admissionCount, "the child must release the fence after durable admission")

	retried, err := backend.ResumeFailedNode(context.Background(), divergeSourceRunID, &run.ResumeFailedNodeReq{
		NodeAddr: "worker.impl",
		Message:  "human resume after admission",
	})
	require.NoError(t, err)
	require.True(t, retried.Accepted, retried.ErrorMessage)
}
