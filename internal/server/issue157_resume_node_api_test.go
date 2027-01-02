package server_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type issue157NibClientStub struct{}

func (issue157NibClientStub) ListWorkers(context.Context, bool) (*nibclient.WorkersResponse, error) {
	return &nibclient.WorkersResponse{}, nil
}

func (issue157NibClientStub) UpdateWorkerTaints(context.Context, string, nibclient.UpdateWorkerTaintsRequest) (*nibclient.WorkerTaintsResponse, error) {
	return &nibclient.WorkerTaintsResponse{}, nil
}

func (issue157NibClientStub) ListDecisions(context.Context, ...nibclient.DecisionFilter) (*nibclient.ListDecisionsResponse, error) {
	return &nibclient.ListDecisionsResponse{}, nil
}

func (issue157NibClientStub) CreateDecision(context.Context, nibclient.CreateDecisionRequest) (*nibclient.Decision, error) {
	return &nibclient.Decision{}, nil
}

func (issue157NibClientStub) AnswerDecision(context.Context, string, nibclient.AnswerDecisionRequest) (*nibclient.AnswerDecisionResponse, error) {
	return &nibclient.AnswerDecisionResponse{}, nil
}

func (issue157NibClientStub) GetTask(context.Context, string, uint64) (*task.GetTaskResp, error) {
	return &task.GetTaskResp{}, nil
}

type issue157TaskNibClient struct {
	issue157NibClientStub
	taskResp *task.GetTaskResp
	taskErr  error
}

func (c issue157TaskNibClient) GetTask(context.Context, string, uint64) (*task.GetTaskResp, error) {
	if c.taskErr != nil {
		return nil, c.taskErr
	}
	if c.taskResp == nil {
		return &task.GetTaskResp{}, nil
	}
	cp := *c.taskResp
	return &cp, nil
}

type issue157FailOncePutStore struct {
	blob.Store
	mu            sync.Mutex
	failKeySuffix string
	failed        bool
}

func (s *issue157FailOncePutStore) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	s.mu.Lock()
	if !s.failed && strings.HasSuffix(key, s.failKeySuffix) {
		s.failed = true
		s.mu.Unlock()
		return blob.ObjectMeta{}, errors.New("injected object store outage")
	}
	s.mu.Unlock()
	return s.Store.Put(ctx, key, r, expectedSHA256)
}

const issue157APIToken = "test-secret-token-123"

func newIssue157ResumeServer(t *testing.T) (*memBackend, blob.Store, string) {
	t.Helper()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	base, baseURL := newIssue157ResumeServerWithStore(t, store)
	return base, store, baseURL
}

func newIssue157ResumeServerWithStore(t *testing.T, store blob.Store) (*memBackend, string) {
	t.Helper()
	return newIssue157ResumeServerWithClient(t, store, issue157NibClientStub{})
}

func newIssue157ResumeServerWithClient(t *testing.T, store blob.Store, client server.NibClient) (*memBackend, string) {
	t.Helper()
	base := newMemBackend()
	base.runs["run-157"] = &run.GetRunStateResp{
		RunID: "run-157", Namespace: "default", Status: run.RunStatusFailed,
		ErrorMessage: "node worker.w1 failed: qc rounds exhausted",
		Nodes: []run.NodeRunSummary{
			{
				Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
				Status: run.StatusFailed, CurrentEpoch: 1, TaskID: "task-run-157-w1",
				Generation: 1, ErrorMessage: "qc rounds exhausted",
			},
			{
				Address: "worker.w2", CanonicalAddress: "worker.w2", Kind: "worker",
				Status: run.StatusSucceeded, CurrentEpoch: 1, TaskID: "task-run-157-w2",
				Generation: 1,
			},
		},
	}
	base.runSummaries["run-157"] = run.RunSummary{
		RunID: "run-157", Namespace: "default", Status: run.RunStatusFailed,
	}
	base.nodes["run-157\x00worker.w1"] = &run.GetNodeStateResp{
		RunID: "run-157", NodeAddr: "worker.w1", Status: run.StatusFailed,
		LastError: "qc rounds exhausted",
	}
	srv, err := server.New(server.Config{
		PublicAddr: "127.0.0.1:0",
		APIToken:   issue157APIToken,
		Backend:    base,
		BlobStore:  store,
		NibClient:  client,
	})
	require.NoError(t, err)
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)
	return base, ts.URL
}

func TestIssue157ResumeFailedNodeAPI(t *testing.T) {
	base, store, baseURL := newIssue157ResumeServer(t)

	status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/resume",
		strings.NewReader(`{"reset_qc_rounds":false,"extra_qc_rounds":2,"message":"try again from checkpoint"}`))
	require.Equal(t, http.StatusOK, status, string(raw))

	var resp struct {
		Resumed       bool   `json:"resumed"`
		RunID         string `json:"run_id"`
		NodeAddr      string `json:"node_addr"`
		Status        string `json:"status"`
		Generation    uint64 `json:"generation"`
		QCRoundBudget int    `json:"qc_round_budget"`
		CheckpointRef string `json:"checkpoint_ref"`
	}
	require.NoError(t, json.Unmarshal(raw, &resp))
	assert.True(t, resp.Resumed)
	assert.Equal(t, "run-157", resp.RunID)
	assert.Equal(t, "worker.w1", resp.NodeAddr)
	assert.Equal(t, string(run.StatusQueuedSlot), resp.Status)
	assert.Equal(t, uint64(1), resp.Generation)
	assert.Equal(t, 8, resp.QCRoundBudget)
	assert.Equal(t, "ckpt/worker.w1", resp.CheckpointRef)

	require.Len(t, base.failedResumeCalls, 1)
	gotReq := base.failedResumeCalls[0]
	assert.Equal(t, "worker.w1", gotReq.NodeAddr)
	require.NotNil(t, gotReq.ResetQCRounds)
	assert.False(t, *gotReq.ResetQCRounds)
	assert.Equal(t, 2, gotReq.ExtraQCRounds)
	assert.Equal(t, "try again from checkpoint", gotReq.Message)

	assertResumeBoardBlobContains(t, store, "try again from checkpoint")
	assertBoardMessagesContain(t, baseURL, "try again from checkpoint")
}

func TestIssue157ResumeFailedNodeAPIDefaults(t *testing.T) {
	base, _, baseURL := newIssue157ResumeServer(t)
	status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/resume", nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Len(t, base.failedResumeCalls, 1)
	gotReq := base.failedResumeCalls[0]
	assert.Nil(t, gotReq.ResetQCRounds, "omitted reset_qc_rounds must stay nil for backend default true")
	assert.Equal(t, 0, gotReq.ExtraQCRounds)
	assert.Empty(t, gotReq.Message)
}

func TestIssue157ResumeFailedNodeAPIValidationErrors(t *testing.T) {
	t.Run("negative extra_qc_rounds", func(t *testing.T) {
		base, _, baseURL := newIssue157ResumeServer(t)
		status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/resume",
			strings.NewReader(`{"extra_qc_rounds":-1}`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		assert.Empty(t, base.failedResumeCalls)
	})

	t.Run("invalid JSON body", func(t *testing.T) {
		base, _, baseURL := newIssue157ResumeServer(t)
		status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/resume",
			strings.NewReader(`{"extra_qc_rounds":`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		assert.Empty(t, base.failedResumeCalls)
	})
}

func TestIssue157ResumeFailedNodeAPIErrorMapping(t *testing.T) {
	tests := []struct {
		name         string
		resumeErr    error
		wantCode     int
		wantErrID    string
		wantStableID string
	}{
		{
			name:         "no checkpoint is 409 NO_CHECKPOINT",
			resumeErr:    fmt.Errorf("node worker.w1 has no valid checkpoint; use full rerun: %w", run.ErrNoCheckpoint),
			wantCode:     http.StatusConflict,
			wantErrID:    run.ErrCodeNoCheckpoint,
			wantStableID: run.ErrCodeCheckpointUnavailable,
		},
		{
			name:         "non-failed node conflict is 409",
			resumeErr:    fmt.Errorf("node worker.w1 is not FAILED: %w", run.ErrRunConflict),
			wantCode:     http.StatusConflict,
			wantStableID: run.ErrCodeInvalidState,
		},
		{
			name:         "invalid input is 400",
			resumeErr:    fmt.Errorf("bad resume request: %w", run.ErrInvalidInput),
			wantCode:     http.StatusBadRequest,
			wantStableID: run.ErrCodeInvalidInput,
		},
		{
			name:         "unknown run is 404",
			resumeErr:    run.ErrRunNotFound,
			wantCode:     http.StatusNotFound,
			wantStableID: run.ErrCodeNotFound,
		},
		{
			name:         "transient checkpoint lookup is retryable 503",
			resumeErr:    fmt.Errorf("task lookup unavailable: %w", run.ErrResumeLookupTransient),
			wantCode:     http.StatusServiceUnavailable,
			wantErrID:    run.ErrCodeResumeTransient,
			wantStableID: run.ErrCodeCheckpointUnavailable,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base, _, baseURL := newIssue157ResumeServer(t)
			base.failedResumeErr = map[string]error{"run-157": tc.resumeErr}
			status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/resume",
				strings.NewReader(`{"extra_qc_rounds":1}`))
			require.Equal(t, tc.wantCode, status, string(raw))
			var body struct {
				Error     string `json:"error"`
				ErrorCode string `json:"error_code"`
				Code      string `json:"code"`
				Retryable bool   `json:"retryable"`
			}
			require.NoError(t, json.Unmarshal(raw, &body))
			assert.NotEmpty(t, body.Error)
			assert.Equal(t, tc.wantErrID, body.ErrorCode)
			if tc.wantStableID != "" {
				assert.Equal(t, tc.wantStableID, body.Code)
			}
			if tc.wantCode == http.StatusServiceUnavailable {
				assert.True(t, body.Retryable)
			}
		})
	}
}

func assertResumeBoardBlobContains(t *testing.T, store blob.Store, want string) {
	t.Helper()
	reader, _, err := store.Get(context.Background(),
		"runs/run-157/nodes/worker.w1/node-board.json", "")
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()
	raw, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Contains(t, string(raw), want)
}

func assertBoardMessagesContain(t *testing.T, baseURL, want string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet,
		baseURL+"/api/v1/runs/run-157/nodes/worker.w1/messages", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+issue157APIToken)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), want)
}

func readIssue157BoardConversation(t *testing.T, store blob.Store) []session.ConversationEntry {
	t.Helper()
	reader, _, err := store.Get(context.Background(),
		"runs/run-157/nodes/worker.w1/node-board.json", "")
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()
	var state struct {
		Conversation []session.ConversationEntry `json:"conversation"`
	}
	require.NoError(t, json.NewDecoder(reader).Decode(&state))
	return state.Conversation
}

func TestIssue157ResumeFailedNodeAPIBoardPersistenceFailureRecovers(t *testing.T) {
	local, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	failing := &issue157FailOncePutStore{Store: local, failKeySuffix: "node-board.json"}
	base, baseURL := newIssue157ResumeServerWithStore(t, failing)

	body := `{"message":"continue after outage","extra_qc_rounds":1}`
	status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/resume",
		strings.NewReader(body))
	require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
	var errBody struct {
		ErrorCode string `json:"error_code"`
		Retryable bool   `json:"retryable"`
	}
	require.NoError(t, json.Unmarshal(raw, &errBody))
	assert.Equal(t, "RESUME_BOARD_PERSIST_FAILED", errBody.ErrorCode)
	assert.True(t, errBody.Retryable)

	require.Len(t, base.failedResumeCalls, 1)
	firstGuidanceID := base.failedResumeCalls[0].GuidanceID
	require.NotEmpty(t, firstGuidanceID, "backend accepted resume must expose durable guidance id")

	_, _, getErr := local.Get(context.Background(),
		"runs/run-157/nodes/worker.w1/node-board.json", "")
	require.ErrorIs(t, getErr, blob.ErrNotFound, "failed Put must not leave a durable board row")

	// Retrying the already accepted resume directly (without polling messages first) must
	// project the same durable guidance identity idempotently.
	status, raw = postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/resume",
		strings.NewReader(body))
	require.Equal(t, http.StatusOK, status, string(raw))
	var retried struct {
		Resumed    bool   `json:"resumed"`
		GuidanceID string `json:"guidance_id"`
	}
	require.NoError(t, json.Unmarshal(raw, &retried))
	assert.True(t, retried.Resumed)
	assert.Equal(t, firstGuidanceID, retried.GuidanceID)

	persisted := readIssue157BoardConversation(t, local)
	require.Len(t, persisted, 1)
	assert.Equal(t, firstGuidanceID, persisted[0].ID)

	// The board listing sees the same single row with no duplicate.
	req, err := http.NewRequest(http.MethodGet,
		baseURL+"/api/v1/runs/run-157/nodes/worker.w1/messages", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+issue157APIToken)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	raw, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var listed struct {
		Conversation []session.ConversationEntry `json:"conversation"`
	}
	require.NoError(t, json.Unmarshal(raw, &listed))
	require.Len(t, listed.Conversation, 1)
	assert.Equal(t, firstGuidanceID, listed.Conversation[0].ID)
	assert.Equal(t, "continue after outage", listed.Conversation[0].Text)
	assert.Equal(t, session.CallerKindHuman, listed.Conversation[0].Source.Kind)
}

func TestIssue157ResumeFailedNodeAPIBoardReadReconcilesAfterCrashWindow(t *testing.T) {
	local, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	failing := &issue157FailOncePutStore{Store: local, failKeySuffix: "node-board.json"}
	base, baseURL := newIssue157ResumeServerWithStore(t, failing)

	body := `{"message":"recover board after crash","extra_qc_rounds":0}`
	status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/resume",
		strings.NewReader(body))
	require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
	require.Len(t, base.failedResumeCalls, 1)
	firstGuidanceID := base.failedResumeCalls[0].GuidanceID
	require.NotEmpty(t, firstGuidanceID)

	// Simulate a server crash after actor acceptance: no retry POST, the dashboard simply polls.
	req, err := http.NewRequest(http.MethodGet,
		baseURL+"/api/v1/runs/run-157/nodes/worker.w1/messages", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+issue157APIToken)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	raw, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var listed struct {
		Conversation []session.ConversationEntry `json:"conversation"`
	}
	require.NoError(t, json.Unmarshal(raw, &listed))
	require.Len(t, listed.Conversation, 1)
	assert.Equal(t, firstGuidanceID, listed.Conversation[0].ID)
	assert.Equal(t, "recover board after crash", listed.Conversation[0].Text)

	persisted := readIssue157BoardConversation(t, local)
	require.Len(t, persisted, 1)
	assert.Equal(t, firstGuidanceID, persisted[0].ID)

	retryStatus, retryRaw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/resume",
		strings.NewReader(body))
	require.Equal(t, http.StatusOK, retryStatus, string(retryRaw))
	persisted = readIssue157BoardConversation(t, local)
	require.Len(t, persisted, 1)
	assert.Equal(t, firstGuidanceID, persisted[0].ID)
}

func TestIssue157ResumeFailedNodeAPICarriesPriorBoardConversation(t *testing.T) {
	base, store, baseURL := newIssue157ResumeServer(t)

	status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/messages",
		strings.NewReader(`{"message":"keep this constraint on resume"}`))
	require.Equal(t, http.StatusOK, status, string(raw))

	prior := readIssue157BoardConversation(t, store)
	require.Len(t, prior, 1)
	priorID := prior[0].ID
	require.NotEmpty(t, priorID)

	status, raw = postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/resume",
		strings.NewReader(`{"message":"follow up after failure"}`))
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Len(t, base.failedResumeCalls, 1)
	gotReq := base.failedResumeCalls[0]
	require.Len(t, gotReq.BoardConversation, 1, "resume payload must carry prior board conversation")
	assert.Equal(t, priorID, gotReq.BoardConversation[0].ID)
	assert.Equal(t, "keep this constraint on resume", gotReq.BoardConversation[0].Text)
	assert.GreaterOrEqual(t, gotReq.BoardNextTimelineSeq, prior[0].TimelineSeq)

	persisted := readIssue157BoardConversation(t, store)
	require.Len(t, persisted, 2)
	assert.Equal(t, priorID, persisted[0].ID)
	assert.Equal(t, gotReq.GuidanceID, persisted[1].ID)
	assert.Equal(t, "follow up after failure", persisted[1].Text)
}

func TestIssue157PostBoardMessagePersistenceFailureReturns503(t *testing.T) {
	local, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	failing := &issue157FailOncePutStore{Store: local, failKeySuffix: "node-board.json"}
	_, baseURL := newIssue157ResumeServerWithStore(t, failing)

	status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/messages",
		strings.NewReader(`{"message":"must not silently drop"}`))
	require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
	assert.Contains(t, string(raw), "persist board message")

	_, _, getErr := local.Get(context.Background(),
		"runs/run-157/nodes/worker.w1/node-board.json", "")
	require.ErrorIs(t, getErr, blob.ErrNotFound)
}

func newIssue157DetailCheckpointRecord(seq uint64) checkpoint.CheckpointRecord {
	return checkpoint.CheckpointRecord{
		Seq:         seq,
		TimelineSeq: seq,
		Epoch:       1,
		Branch:      "work",
		InitialSHA:  strings.Repeat("a", 40),
		FinalSHA:    strings.Repeat("b", 40),
		CommitSHA:   strings.Repeat("b", 40),
		Status:      checkpoint.StatusComplete,
		Diary: checkpoint.DiaryInput{
			Completed: []string{"visible diary work"},
			NextSteps: []string{"next step"},
		},
	}
}

func putIssue157CheckpointBlob(
	t *testing.T,
	store blob.Store,
	key string,
	rec checkpoint.CheckpointRecord,
) blob.ObjectMeta {
	t.Helper()
	raw, err := json.Marshal(rec)
	require.NoError(t, err)
	meta, err := store.Put(context.Background(), key, bytes.NewReader(raw), "")
	require.NoError(t, err)
	return meta
}

func getIssue157NodeDetail(t *testing.T, baseURL string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet,
		baseURL+"/api/v1/runs/run-157/nodes/worker.w1", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+issue157APIToken)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, raw
}

func TestIssue157NodeDetailResumeEligibilityScopedToCurrentLineage(t *testing.T) {
	const key = "runs/run-157/checkpoints/worker.w1/seq-000001.json"
	local, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	meta := putIssue157CheckpointBlob(t, local, key, newIssue157DetailCheckpointRecord(1))

	t.Run("historical checkpoint after full rerun is ineligible while diary stays visible", func(t *testing.T) {
		client := issue157TaskNibClient{taskResp: &task.GetTaskResp{
			Found:      true,
			Status:     model.TaskStatusFailed,
			Generation: 2,
		}}
		_, baseURL := newIssue157ResumeServerWithClient(t, local, client)
		status, raw := getIssue157NodeDetail(t, baseURL)
		require.Equal(t, http.StatusOK, status, string(raw))

		var detail struct {
			ResumeEligible bool                          `json:"resume_eligible"`
			Checkpoints    []checkpoint.CheckpointRecord `json:"checkpoints"`
		}
		require.NoError(t, json.Unmarshal(raw, &detail))
		assert.False(t, detail.ResumeEligible)
		require.Len(t, detail.Checkpoints, 1)
		assert.Equal(t, checkpoint.StatusComplete, detail.Checkpoints[0].Status)
		assert.Contains(t, string(raw), "visible diary work",
			"historical checkpoint diary must remain visible even though resume is ineligible")
	})

	t.Run("current task checkpoint reference is eligible", func(t *testing.T) {
		client := issue157TaskNibClient{taskResp: &task.GetTaskResp{
			Found:             true,
			Status:            model.TaskStatusFailed,
			Generation:        1,
			CheckpointSeq:     1,
			CheckpointBlobKey: key,
			CheckpointDigest:  meta.SHA256,
		}}
		_, baseURL := newIssue157ResumeServerWithClient(t, local, client)
		status, raw := getIssue157NodeDetail(t, baseURL)
		require.Equal(t, http.StatusOK, status, string(raw))

		var detail struct {
			ResumeEligible bool `json:"resume_eligible"`
		}
		require.NoError(t, json.Unmarshal(raw, &detail))
		assert.True(t, detail.ResumeEligible)
	})
}

func TestIssue157NodeDetailRedactsQCLedgerSnapshotAndSecret(t *testing.T) {
	const secret = "sk-qc-issue-evidence-secret"
	key := "runs/run-157/checkpoints/worker.w1/seq-000001.json"
	qcSnap := []byte(`{"round":2,"criteria":{"correctness":"secret=` + secret + `"},"history":[{"message":"quoted ` + secret + `"}]}`)
	rec := newIssue157DetailCheckpointRecord(1)
	rec.QCLedgerSnapshot = qcSnap

	local, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	meta := putIssue157CheckpointBlob(t, local, key, rec)

	client := issue157TaskNibClient{taskResp: &task.GetTaskResp{
		Found:             true,
		Status:            model.TaskStatusFailed,
		Generation:        1,
		CheckpointSeq:     1,
		CheckpointBlobKey: key,
		CheckpointDigest:  meta.SHA256,
	}}
	base, baseURL := newIssue157ResumeServerWithClient(t, local, client)
	base.nodes["run-157\x00worker.w1"].Checkpoints = []checkpoint.CheckpointRecord{rec}

	status, raw := getIssue157NodeDetail(t, baseURL)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.NotContains(t, string(raw), "qc_ledger_snapshot")
	assert.NotContains(t, string(raw), secret)
	assert.NotContains(t, string(raw), base64.StdEncoding.EncodeToString(qcSnap))
	assert.Contains(t, string(raw), "visible diary work")

	var detail struct {
		Checkpoints []checkpoint.CheckpointRecord `json:"checkpoints"`
	}
	require.NoError(t, json.Unmarshal(raw, &detail))
	require.Len(t, detail.Checkpoints, 1)
	assert.Nil(t, detail.Checkpoints[0].QCLedgerSnapshot)
	assert.Equal(t, checkpoint.StatusComplete, detail.Checkpoints[0].Status)
	assert.Contains(t, detail.Checkpoints[0].Diary.Completed, "visible diary work")
}
