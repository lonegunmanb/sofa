package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/session"
)

type issueNibClient struct {
	mu      sync.Mutex
	task    *task.GetTaskResp
	taskErr error
	calls   []*task.GetTaskReq
}

func (c *issueNibClient) ListWorkers(context.Context, bool) (*nibclient.WorkersResponse, error) {
	return &nibclient.WorkersResponse{}, nil
}

func (c *issueNibClient) UpdateWorkerTaints(context.Context, string, nibclient.UpdateWorkerTaintsRequest) (*nibclient.WorkerTaintsResponse, error) {
	return &nibclient.WorkerTaintsResponse{}, nil
}

func (c *issueNibClient) ListDecisions(context.Context, ...nibclient.DecisionFilter) (*nibclient.ListDecisionsResponse, error) {
	return &nibclient.ListDecisionsResponse{}, nil
}

func (c *issueNibClient) CreateDecision(context.Context, nibclient.CreateDecisionRequest) (*nibclient.Decision, error) {
	return &nibclient.Decision{}, nil
}

func (c *issueNibClient) AnswerDecision(context.Context, string, nibclient.AnswerDecisionRequest) (*nibclient.AnswerDecisionResponse, error) {
	return &nibclient.AnswerDecisionResponse{}, nil
}

func (c *issueNibClient) GetTask(_ context.Context, taskID string, generation uint64) (*task.GetTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, &task.GetTaskReq{TaskID: taskID, Generation: generation})
	if c.taskErr != nil {
		return nil, c.taskErr
	}
	if c.task == nil {
		return &task.GetTaskResp{Found: false}, nil
	}
	return c.task, nil
}

func (c *issueNibClient) taskCallCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

type issueBlobStore struct {
	objects map[string][]byte
	errs    map[string]error
}

func newIssueBlobStore() *issueBlobStore {
	return &issueBlobStore{objects: map[string][]byte{}, errs: map[string]error{}}
}

func (s *issueBlobStore) Put(_ context.Context, key string, r io.Reader, _ string) (blob.ObjectMeta, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return blob.ObjectMeta{}, err
	}
	s.objects[key] = data
	return blob.ObjectMeta{}, nil
}

func (s *issueBlobStore) Get(_ context.Context, key, _ string) (io.ReadCloser, blob.ObjectMeta, error) {
	if err := s.errs[key]; err != nil {
		return nil, blob.ObjectMeta{}, err
	}
	data, ok := s.objects[key]
	if !ok {
		return nil, blob.ObjectMeta{}, blob.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(data)), blob.ObjectMeta{}, nil
}

func (s *issueBlobStore) Stat(_ context.Context, key string) (blob.ObjectMeta, error) {
	if _, ok := s.objects[key]; ok {
		return blob.ObjectMeta{}, nil
	}
	return blob.ObjectMeta{}, blob.ErrNotFound
}

func (s *issueBlobStore) Delete(_ context.Context, key string) error {
	delete(s.objects, key)
	return nil
}

func (s *issueBlobStore) DeletePrefix(_ context.Context, prefix string) error {
	for key := range s.objects {
		if strings.HasPrefix(key, prefix) {
			delete(s.objects, key)
		}
	}
	return nil
}

type issueBackend struct {
	Backend
	mu            sync.Mutex
	runState      *run.GetRunStateResp
	nodeState     *run.GetNodeStateResp
	nodeStateErr  error
	enqueueErr    error
	askErr        error
	getErr        error
	resetErr      error
	askAppIDs     []string
	askCalls      []runner.SidecarAskRequest
	nodeStateRead int
	enqueued      []run.EnqueueInterjectionReq
}

func (b *issueBackend) GetRunState(context.Context, string) (*run.GetRunStateResp, error) {
	return b.runState, nil
}

func (b *issueBackend) BeginSchedulingAdmission(context.Context, *run.BeginSchedulingAdmissionReq) (*run.BeginSchedulingAdmissionResp, error) {
	return &run.BeginSchedulingAdmissionResp{Granted: true, LeaseID: "issue-backend-lease"}, nil
}

func (b *issueBackend) EndSchedulingAdmission(context.Context, *run.EndSchedulingAdmissionReq) (*run.EndSchedulingAdmissionResp, error) {
	return &run.EndSchedulingAdmissionResp{OK: true}, nil
}

func (b *issueBackend) GetNodeState(context.Context, string, string) (*run.GetNodeStateResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nodeStateRead++
	if b.nodeStateErr != nil {
		return nil, b.nodeStateErr
	}
	if b.nodeState == nil {
		return nil, errors.Join(run.ErrNodeNotFound, errors.New("no legacy node actor"))
	}
	return b.nodeState, nil
}

func (b *issueBackend) EnqueueInterjection(_ context.Context, _ string, _ string, req *run.EnqueueInterjectionReq) (*run.EnqueueInterjectionResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req != nil {
		b.enqueued = append(b.enqueued, *req)
	}
	if b.enqueueErr != nil {
		return nil, b.enqueueErr
	}
	id := ""
	if req != nil {
		id = req.ID
	}
	return &run.EnqueueInterjectionResp{ID: id, Status: run.InterjectionStatusPending}, nil
}

func (b *issueBackend) SidecarAsk(_ context.Context, workerAppID string, req runner.SidecarAskRequest) (runner.SidecarAskResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.askAppIDs = append(b.askAppIDs, workerAppID)
	b.askCalls = append(b.askCalls, req)
	if b.askErr != nil {
		return runner.SidecarAskResponse{}, b.askErr
	}
	return runner.SidecarAskResponse{TurnID: "turn-1", SidecarSessionID: "side-1"}, nil
}

func (b *issueBackend) SidecarGet(context.Context, string, runner.SidecarGetRequest) (runner.SidecarGetResponse, error) {
	if b.getErr != nil {
		return runner.SidecarGetResponse{}, b.getErr
	}
	return runner.SidecarGetResponse{Running: true, Supported: true, Roles: []runner.SidecarSessionStatus{}}, nil
}

func (b *issueBackend) SidecarReset(context.Context, string, runner.SidecarResetRequest) (runner.SidecarResetResponse, error) {
	if b.resetErr != nil {
		return runner.SidecarResetResponse{}, b.resetErr
	}
	return runner.SidecarResetResponse{Closed: true}, nil
}

func issueWorkerRunState(taskID string, generation, epoch uint64) *run.GetRunStateResp {
	return &run.GetRunStateResp{
		RunID:     "run-1",
		Namespace: "default",
		Status:    run.RunStatusRunning,
		Nodes: []run.NodeRunSummary{{
			Address:          "worker.a",
			CanonicalAddress: "worker.a",
			Kind:             "worker",
			Status:           run.StatusRunning,
			CurrentEpoch:     epoch,
			TaskID:           taskID,
			Generation:       generation,
		}},
	}
}

func issueTestServer(t *testing.T, backend *issueBackend, nib *issueNibClient, store blob.Store) *httptest.Server {
	t.Helper()
	cfg := Config{
		PublicAddr: "127.0.0.1:0",
		APIToken:   sidecarTestToken,
		Backend:    backend,
		BlobStore:  store,
	}
	if nib != nil {
		cfg.NibClient = nib
	}
	srv, err := New(cfg)
	require.NoError(t, err)
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)
	return ts
}

func issueHTTP(t *testing.T, ts *httptest.Server, method, path, body string) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, ts.URL+path, reader)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+sidecarTestToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

func issueDecodeJSON(t *testing.T, resp *http.Response, out any) {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	if out != nil {
		require.NoError(t, json.Unmarshal(raw, out), string(raw))
	}
}

func issueCheckpointRecord() checkpoint.CheckpointRecord {
	return checkpoint.CheckpointRecord{
		Seq:         3,
		TimelineSeq: 7,
		Epoch:       5,
		Branch:      "sofa/epoch-5",
		Diary: session.DiaryInput{
			Completed:    []string{"finished implementation"},
			NextSteps:    []string{"run tests"},
			TestEvidence: []string{"go test ./... passed"},
		},
	}
}

func TestIssue109NodeDetailProjectsNibCheckpointDiary(t *testing.T) {
	rec := issueCheckpointRecord()
	raw, err := json.Marshal(rec)
	require.NoError(t, err)
	const blobKey = "task-1/g5-a1/checkpoints/3.json"
	store := newIssueBlobStore()
	store.objects[blobKey] = raw
	nib := &issueNibClient{task: &task.GetTaskResp{
		Found: true, Status: model.TaskStatusRunning, Generation: 5,
		ProcessID: "proc-9", AppID: "app-9", CheckpointSeq: 3, CheckpointBlobKey: blobKey,
	}}
	backend := &issueBackend{runState: issueWorkerRunState("task-1", 5, 5), nodeStateErr: errors.Join(run.ErrNodeNotFound, errors.New("legacy actor missing"))}
	ts := issueTestServer(t, backend, nib, store)

	resp := issueHTTP(t, ts, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var detail NodeDetailResponse
	issueDecodeJSON(t, resp, &detail)
	require.Len(t, detail.Checkpoints, 1)
	assert.Equal(t, uint64(3), detail.Checkpoints[0].Seq)
	assert.Equal(t, []string{"finished implementation"}, detail.Checkpoints[0].Diary.Completed)
	assert.Equal(t, "proc-9", detail.WorkerProcessID)
	assert.Equal(t, "app-9", detail.WorkerAppID)
	assert.Equal(t, uint64(5), detail.CurrentEpoch)
	var foundCheckpointEntry bool
	for _, entry := range detail.Conversation {
		if entry.Kind == checkpointConversationKind {
			foundCheckpointEntry = true
			assert.Equal(t, uint64(3), entry.CheckpointSeq)
		}
	}
	assert.True(t, foundCheckpointEntry, "checkpoint diary must be projected into the timeline conversation")
}

type issueFailingListBlobStore struct {
	*issueBlobStore
}

func (s *issueFailingListBlobStore) List(context.Context, string) ([]string, error) {
	return nil, errors.New("access denied")
}

type issueListingBlobStore struct {
	*issueBlobStore
}

func (s *issueListingBlobStore) List(_ context.Context, prefix string) ([]string, error) {
	keys := make([]string, 0, len(s.objects))
	for key := range s.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

func issueCheckpointBlob(t *testing.T, seq, timelineSeq, epoch uint64, diary string) []byte {
	t.Helper()
	rec := checkpoint.CheckpointRecord{
		Seq:         seq,
		TimelineSeq: timelineSeq,
		Epoch:       epoch,
		Branch:      "sofa/epoch",
		Diary:       session.DiaryInput{Completed: []string{diary}},
	}
	raw, err := json.Marshal(rec)
	require.NoError(t, err)
	return raw
}

func TestIssue109NodeDetailProjectsRetainedHistoryWithoutList(t *testing.T) {
	cases := []struct {
		name          string
		generation    uint64
		attempt       uint64
		seq           uint64
		currentKey    string
		retainedKey   string
		retainedEpoch uint64
		listMode      string
		historyRefs   []task.CheckpointRef
		wantSeqs      []uint64
	}{
		{
			name:          "no_list_prior_sequence_above_256",
			generation:    5,
			attempt:       1,
			seq:           258,
			currentKey:    "task-1/g5-a1/checkpoints/258.json",
			retainedKey:   "runs/run-1/checkpoints/worker.a/seq-000257.json",
			retainedEpoch: 4,
			listMode:      "none",
			wantSeqs:      []uint64{257, 258},
		},
		{
			name:          "failing_list_prior_sequence_above_256",
			generation:    5,
			attempt:       1,
			seq:           258,
			currentKey:    "task-1/g5-a1/checkpoints/258.json",
			retainedKey:   "runs/run-1/checkpoints/worker.a/seq-000257.json",
			retainedEpoch: 4,
			listMode:      "fail",
			wantSeqs:      []uint64{257, 258},
		},
		{
			name:          "no_list_prior_candidate_after_key_budget",
			generation:    5,
			attempt:       2,
			seq:           256,
			currentKey:    "task-1/g5-a2/checkpoints/256.json",
			retainedKey:   "task-1/g5-a1/checkpoints/255.json",
			retainedEpoch: 5,
			listMode:      "none",
			wantSeqs:      []uint64{255, 256},
		},
		{
			name:          "failing_list_prior_candidate_after_key_budget",
			generation:    5,
			attempt:       2,
			seq:           256,
			currentKey:    "task-1/g5-a2/checkpoints/256.json",
			retainedKey:   "task-1/g5-a1/checkpoints/255.json",
			retainedEpoch: 5,
			listMode:      "fail",
			wantSeqs:      []uint64{255, 256},
		},
		{
			name:          "no_list_recent_prior_attempt_outside_scope_budget",
			generation:    5,
			attempt:       18,
			seq:           3,
			currentKey:    "task-1/g5-a18/checkpoints/3.json",
			retainedKey:   "task-1/g5-a17/checkpoints/2.json",
			retainedEpoch: 5,
			listMode:      "none",
			wantSeqs:      []uint64{2, 3},
		},
		{
			name:          "failing_list_recent_prior_attempt_outside_scope_budget",
			generation:    5,
			attempt:       18,
			seq:           3,
			currentKey:    "task-1/g5-a18/checkpoints/3.json",
			retainedKey:   "task-1/g5-a17/checkpoints/2.json",
			retainedEpoch: 5,
			listMode:      "fail",
			wantSeqs:      []uint64{2, 3},
		},
		{
			name:          "no_list_prior_generation_beyond_scope_limit",
			generation:    600,
			attempt:       1,
			seq:           2,
			currentKey:    "task-1/g600-a1/checkpoints/2.json",
			retainedKey:   "task-1/g88-a1/checkpoints/1.json",
			retainedEpoch: 88,
			listMode:      "none",
			wantSeqs:      []uint64{1, 2},
		},
		{
			name:          "no_list_prior_attempt_beyond_scope_limit",
			generation:    5,
			attempt:       600,
			seq:           2,
			currentKey:    "task-1/g5-a600/checkpoints/2.json",
			retainedKey:   "task-1/g5-a88/checkpoints/1.json",
			retainedEpoch: 5,
			listMode:      "none",
			wantSeqs:      []uint64{1, 2},
		},
		{
			name:          "successful_scoped_s3_listing",
			generation:    5,
			attempt:       1,
			seq:           3,
			currentKey:    "g5-a1/runs/run-1/checkpoints/worker-a/seq-000003.json",
			retainedKey:   "g4-a1/runs/run-1/checkpoints/worker-a/seq-000002.json",
			retainedEpoch: 4,
			listMode:      "list",
			wantSeqs:      []uint64{2, 3},
		},
		{
			name:          "persisted_history_ref_without_list",
			generation:    5,
			attempt:       1,
			seq:           3,
			currentKey:    "task-1/g5-a1/checkpoints/3.json",
			retainedKey:   "custom/retained/worker.a/seq-2.json",
			retainedEpoch: 4,
			listMode:      "none",
			historyRefs: []task.CheckpointRef{{
				Seq: 2, Generation: 4, Attempt: 1, BlobKey: "custom/retained/worker.a/seq-2.json",
			}},
			wantSeqs: []uint64{2, 3},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseStore := newIssueBlobStore()
			retainedSeq := tc.wantSeqs[0]
			baseStore.objects[tc.currentKey] = issueCheckpointBlob(t, tc.seq, 2*tc.seq, tc.generation, "current diary")
			baseStore.objects[tc.retainedKey] = issueCheckpointBlob(t, retainedSeq, 2*retainedSeq, tc.retainedEpoch, "retained diary")
			var store blob.Store
			switch tc.listMode {
			case "fail":
				store = &issueFailingListBlobStore{issueBlobStore: baseStore}
			case "list":
				store = &issueListingBlobStore{issueBlobStore: baseStore}
			default:
				store = baseStore
				_, hasList := store.(blobKeyLister)
				require.False(t, hasList, "regression must exercise a Store without List support")
			}
			nib := &issueNibClient{task: &task.GetTaskResp{
				Found: true, Status: model.TaskStatusRunning, Generation: tc.generation, Attempt: tc.attempt,
				ProcessID: "proc-9", AppID: "app-9", CheckpointSeq: tc.seq,
				CheckpointBlobKey: tc.currentKey, CheckpointDigest: "current-digest",
				CheckpointHistory: tc.historyRefs,
			}}
			backend := &issueBackend{
				runState:     issueWorkerRunState("task-1", tc.generation, tc.generation),
				nodeStateErr: errors.Join(run.ErrNodeNotFound, errors.New("legacy actor missing")),
			}
			ts := issueTestServer(t, backend, nib, store)

			resp := issueHTTP(t, ts, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a", "")
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var detail NodeDetailResponse
			issueDecodeJSON(t, resp, &detail)
			require.Len(t, detail.Checkpoints, len(tc.wantSeqs))
			for i, wantSeq := range tc.wantSeqs {
				assert.Equal(t, wantSeq, detail.Checkpoints[i].Seq)
			}
			assert.Equal(t, []string{"retained diary"}, detail.Checkpoints[0].Diary.Completed)
			assert.Equal(t, []string{"current diary"}, detail.Checkpoints[1].Diary.Completed)

			var checkpointEntries []session.ConversationEntry
			for _, entry := range detail.Conversation {
				if entry.Kind == checkpointConversationKind {
					checkpointEntries = append(checkpointEntries, entry)
				}
			}
			require.Len(t, checkpointEntries, len(tc.wantSeqs))
			for i, wantSeq := range tc.wantSeqs {
				assert.Equal(t, wantSeq, checkpointEntries[i].CheckpointSeq)
			}
			assert.Contains(t, checkpointEntries[0].Text, "retained diary")
			assert.NotContains(t, checkpointEntries[0].Text, "current diary")
			assert.Contains(t, checkpointEntries[1].Text, "current diary")
			assert.NotContains(t, checkpointEntries[1].Text, "retained diary")
		})
	}
}

func TestIssue110NodeDetailProjectsNibMetadataAndBoardChat(t *testing.T) {
	nib := &issueNibClient{task: &task.GetTaskResp{
		Found: true, Status: model.TaskStatusPaused, Generation: 5,
		ProcessID: "proc-paused", AppID: "app-paused",
		Terminal: &task.TerminalReceipt{Status: model.TaskStatusFailed, ErrorMessage: "boom"},
		Reason:   "operator paused",
	}}
	backend := &issueBackend{
		runState:     issueWorkerRunState("task-1", 5, 5),
		nodeStateErr: errors.Join(run.ErrNodeNotFound, errors.New("legacy actor missing")),
		enqueueErr:   errors.Join(run.ErrNodeNotFound, errors.New("legacy actor missing")),
	}
	ts := issueTestServer(t, backend, nib, newIssueBlobStore())

	resp := issueHTTP(t, ts, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var detail NodeDetailResponse
	issueDecodeJSON(t, resp, &detail)
	assert.Equal(t, "proc-paused", detail.WorkerProcessID)
	assert.Equal(t, "app-paused", detail.WorkerAppID)
	assert.True(t, detail.ManualPaused)
	assert.Equal(t, "boom", detail.LastError)
	require.NotNil(t, detail.Outcome)
	assert.Equal(t, runner.OutcomeStatus("failed"), detail.Outcome.Status)
	assert.Equal(t, "boom", detail.Outcome.FailureReason)

	listResp := issueHTTP(t, ts, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a/messages", "")
	require.Equal(t, http.StatusOK, listResp.StatusCode)
	var initial BoardConversationResponse
	issueDecodeJSON(t, listResp, &initial)
	assert.NotNil(t, initial.Conversation)
	assert.Empty(t, initial.Conversation)

	postResp := issueHTTP(t, ts, http.MethodPost, "/api/v1/runs/run-1/nodes/worker.a/messages", `{"message":"please also check tests"}`)
	require.Equal(t, http.StatusOK, postResp.StatusCode)
	var posted run.EnqueueInterjectionResp
	issueDecodeJSON(t, postResp, &posted)
	assert.NotEmpty(t, posted.ID)
	assert.Equal(t, run.InterjectionStatusPending, posted.Status)
	assert.Equal(t, 1, posted.QueuedCount)

	listResp2 := issueHTTP(t, ts, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a/messages", "")
	require.Equal(t, http.StatusOK, listResp2.StatusCode)
	var after BoardConversationResponse
	issueDecodeJSON(t, listResp2, &after)
	require.Len(t, after.Conversation, 1)
	assert.Contains(t, after.Conversation[0].Text, "please also check tests")
	assert.Equal(t, 1, after.PendingUnrepliedHumanCount)

	detailResp := issueHTTP(t, ts, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a", "")
	require.Equal(t, http.StatusOK, detailResp.StatusCode)
	var detailAfter NodeDetailResponse
	issueDecodeJSON(t, detailResp, &detailAfter)
	assert.Contains(t, detailAfter.Conversation, after.Conversation[0])
}

func TestIssue113SidecarTargetResolvesFromNibTask(t *testing.T) {
	nib := &issueNibClient{task: &task.GetTaskResp{
		Found: true, Status: model.TaskStatusRunning, Generation: 5, AppID: "worker-app-nib", ProcessID: "proc-1",
	}}
	backend := &issueBackend{runState: issueWorkerRunState("task-1", 9, 5), nodeStateErr: errors.Join(run.ErrNodeNotFound, errors.New("legacy actor missing"))}
	ts := issueTestServer(t, backend, nib, newIssueBlobStore())

	getResp := issueHTTP(t, ts, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a/sidecar-ask", "")
	require.Equal(t, http.StatusOK, getResp.StatusCode)
	var got map[string]any
	issueDecodeJSON(t, getResp, &got)
	assert.Equal(t, true, got["running"])

	askResp := issueHTTP(t, ts, http.MethodPost, "/api/v1/runs/run-1/nodes/worker.a/sidecar-ask", `{"question":"what changed?"}`)
	require.Equal(t, http.StatusAccepted, askResp.StatusCode)
	var asked map[string]any
	issueDecodeJSON(t, askResp, &asked)
	assert.Equal(t, "turn-1", asked["turn_id"])
	require.Equal(t, []string{"worker-app-nib"}, backend.askAppIDs)
	require.Len(t, backend.askCalls, 1)
	assert.Equal(t, int64(5), backend.askCalls[0].Epoch)
	assert.Zero(t, backend.nodeStateRead, "nib-backed target resolution must not read the legacy NodeActor")
	require.NotEmpty(t, nib.calls)
	assert.Equal(t, "task-1", nib.calls[0].TaskID)
	assert.Equal(t, uint64(9), nib.calls[0].Generation)
}

func TestIssue109_110_113_Adversarial(t *testing.T) {
	t.Run("109 corrupt checkpoint blob fails soft while metadata survives", func(t *testing.T) {
		const key = "task-1/corrupt.json"
		store := newIssueBlobStore()
		store.objects[key] = []byte("{not json")
		nib := &issueNibClient{task: &task.GetTaskResp{
			Found: true, Status: model.TaskStatusRunning, Generation: 5,
			ProcessID: "proc-1", AppID: "app-1", CheckpointSeq: 3, CheckpointBlobKey: key,
		}}
		backend := &issueBackend{runState: issueWorkerRunState("task-1", 5, 5), nodeStateErr: run.ErrNodeNotFound}
		ts := issueTestServer(t, backend, nib, store)
		resp := issueHTTP(t, ts, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a", "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var detail NodeDetailResponse
		issueDecodeJSON(t, resp, &detail)
		assert.Empty(t, detail.Checkpoints)
		assert.Equal(t, "proc-1", detail.WorkerProcessID)
		assert.Equal(t, "app-1", detail.WorkerAppID)
	})

	t.Run("109 blob store read error fails soft", func(t *testing.T) {
		const key = "task-1/broken.json"
		store := newIssueBlobStore()
		store.errs[key] = errors.New("s3 unavailable")
		nib := &issueNibClient{task: &task.GetTaskResp{
			Found: true, Status: model.TaskStatusRunning, Generation: 5, CheckpointSeq: 3, CheckpointBlobKey: key,
		}}
		backend := &issueBackend{runState: issueWorkerRunState("task-1", 5, 5), nodeStateErr: run.ErrNodeNotFound}
		ts := issueTestServer(t, backend, nib, store)
		resp := issueHTTP(t, ts, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a", "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var detail NodeDetailResponse
		issueDecodeJSON(t, resp, &detail)
		assert.Empty(t, detail.Checkpoints)
	})

	t.Run("110 board message rerun is idempotent and preserves order", func(t *testing.T) {
		nib := &issueNibClient{task: &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning, Generation: 5, AppID: "a"}}
		backend := &issueBackend{
			runState:     issueWorkerRunState("task-1", 5, 5),
			nodeStateErr: errors.Join(run.ErrNodeNotFound, errors.New("missing")),
			enqueueErr:   errors.Join(run.ErrNodeNotFound, errors.New("missing")),
		}
		ts := issueTestServer(t, backend, nib, newIssueBlobStore())
		post1 := issueHTTP(t, ts, http.MethodPost, "/api/v1/runs/run-1/nodes/worker.a/messages", `{"message":"first"}`)
		require.Equal(t, http.StatusOK, post1.StatusCode)
		var r1 run.EnqueueInterjectionResp
		issueDecodeJSON(t, post1, &r1)
		post2 := issueHTTP(t, ts, http.MethodPost, "/api/v1/runs/run-1/nodes/worker.a/messages", `{"message":"second"}`)
		require.Equal(t, http.StatusOK, post2.StatusCode)
		var r2 run.EnqueueInterjectionResp
		issueDecodeJSON(t, post2, &r2)
		assert.NotEqual(t, r1.ID, r2.ID)
		assert.Equal(t, 2, r2.QueuedCount)
		listResp := issueHTTP(t, ts, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a/messages", "")
		require.Equal(t, http.StatusOK, listResp.StatusCode)
		var after BoardConversationResponse
		issueDecodeJSON(t, listResp, &after)
		require.Len(t, after.Conversation, 2)
		assert.Contains(t, after.Conversation[0].Text, "first")
		assert.Contains(t, after.Conversation[1].Text, "second")
	})

	t.Run("110 fallback stays off when node is not nib-backed", func(t *testing.T) {
		nib := &issueNibClient{task: &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning, Generation: 5, AppID: "a"}}
		backend := &issueBackend{
			runState:     issueWorkerRunState("", 0, 5),
			nodeStateErr: errors.Join(run.ErrNodeNotFound, errors.New("missing")),
		}
		ts := issueTestServer(t, backend, nib, newIssueBlobStore())
		resp := issueHTTP(t, ts, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a/messages", "")
		assert.NotEqual(t, http.StatusOK, resp.StatusCode, "legacy nodes without a nib task must keep the legacy error path")
		issueDecodeJSON(t, resp, nil)
	})

	sidecarCases := []struct {
		name      string
		mutateRun func(*run.GetRunStateResp)
		task      *task.GetTaskResp
		taskErr   error
		path      string
		status    int
		code      string
	}{
		{
			name: "113 not found task is conflict",
			task: &task.GetTaskResp{Found: false}, path: "/api/v1/runs/run-1/nodes/worker.a/sidecar-ask",
			status: http.StatusConflict, code: "NODE_NOT_RUNNING",
		},
		{
			name:   "113 paused task is conflict",
			task:   &task.GetTaskResp{Found: true, Status: model.TaskStatusPaused, Generation: 5, AppID: "a"},
			path:   "/api/v1/runs/run-1/nodes/worker.a/sidecar-ask",
			status: http.StatusConflict, code: "NODE_NOT_RUNNING",
		},
		{
			name:   "113 empty app id is conflict",
			task:   &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning, Generation: 5},
			path:   "/api/v1/runs/run-1/nodes/worker.a/sidecar-ask",
			status: http.StatusConflict, code: "NODE_NOT_RUNNING",
		},
		{
			name: "113 zero epoch is conflict",
			mutateRun: func(rs *run.GetRunStateResp) {
				rs.Nodes[0].CurrentEpoch = 0
				rs.Nodes[0].Generation = 0
			},
			task:   &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning, AppID: "a"},
			path:   "/api/v1/runs/run-1/nodes/worker.a/sidecar-ask",
			status: http.StatusConflict, code: "NODE_NOT_RUNNING",
		},
		{
			name:    "113 nib error is worker unavailable",
			taskErr: errors.New("nib down"), path: "/api/v1/runs/run-1/nodes/worker.a/sidecar-ask",
			status: http.StatusServiceUnavailable, code: "WORKER_UNAVAILABLE",
		},
	}
	for _, tc := range sidecarCases {
		t.Run(tc.name, func(t *testing.T) {
			nib := &issueNibClient{task: tc.task, taskErr: tc.taskErr}
			runState := issueWorkerRunState("task-1", 9, 5)
			if tc.mutateRun != nil {
				tc.mutateRun(runState)
			}
			backend := &issueBackend{runState: runState, nodeStateErr: run.ErrNodeNotFound}
			ts := issueTestServer(t, backend, nib, newIssueBlobStore())
			resp := issueHTTP(t, ts, http.MethodPost, tc.path, `{"question":"hi"}`)
			require.Equal(t, tc.status, resp.StatusCode)
			body := decodeBody(t, resp)
			assert.Equal(t, tc.code, body["code"])
			assert.Empty(t, backend.askAppIDs)
		})
	}

	t.Run("113 non-worker node is rejected before nib lookup", func(t *testing.T) {
		nib := &issueNibClient{task: &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning, Generation: 5, AppID: "a"}}
		runState := issueWorkerRunState("task-1", 9, 5)
		runState.Nodes = append(runState.Nodes, run.NodeRunSummary{
			Address: "merge.main", CanonicalAddress: "merge.main", Kind: "merge", Status: run.StatusRunning, CurrentEpoch: 1, TaskID: "merge-task",
		})
		backend := &issueBackend{runState: runState, nodeStateErr: run.ErrNodeNotFound}
		ts := issueTestServer(t, backend, nib, newIssueBlobStore())
		resp := issueHTTP(t, ts, http.MethodPost, "/api/v1/runs/run-1/nodes/merge.main/sidecar-ask", `{"question":"hi"}`)
		require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
		assert.Equal(t, "UNSUPPORTED_CAPABILITY", decodeBody(t, resp)["code"])
		assert.Zero(t, nib.taskCallCount())
	})
}
