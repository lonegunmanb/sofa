package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// issue131ResumeBackend models the post-fix RunActor resume contract: a FAILED worker resets
// to dispatchable PENDING/QUEUED_SLOT on a fresh generation/task identity while SUCCEEDED
// siblings stay untouched, and the run clears its FAILED error as it returns to RUNNING.
type issue131ResumeBackend struct {
	*memBackend
}

func (b *issue131ResumeBackend) ResumeRun(ctx context.Context, runID string) (*run.ResumeRunResp, error) {
	return b.ResumeRunWithReq(ctx, runID, nil)
}

func (b *issue131ResumeBackend) ResumeRunWithReq(_ context.Context, runID string, _ *run.ResumeRunReq) (*run.ResumeRunResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.runs[runID]
	if !ok {
		return nil, run.ErrRunNotFound
	}
	b.resumeCalls = append(b.resumeCalls, runID)
	st.ManualPaused = false
	st.Status = run.RunStatusRunning
	st.ErrorMessage = ""
	nodes := make([]run.NodeRunSummary, len(st.Nodes))
	copy(nodes, st.Nodes)
	for i := range nodes {
		if nodes[i].Status != run.StatusFailed {
			continue
		}
		nodes[i].Status = run.StatusQueuedSlot
		nodes[i].Generation++
		nodes[i].TaskID = "task-" + runID + "-" + strconv.FormatUint(nodes[i].Generation, 10)
		nodes[i].ErrorMessage = ""
	}
	st.Nodes = nodes
	if node, exists := b.nodes[runID+"\x00worker.w1"]; exists {
		node.Status = run.StatusQueuedSlot
		node.LastError = ""
	}
	if sum, exists := b.runSummaries[runID]; exists {
		sum.Status = st.Status
		b.runSummaries[runID] = sum
	}
	return &run.ResumeRunResp{Resumed: true, RunID: runID, Status: st.Status}, nil
}

func TestIssue131ResumeFailedWorkerAPI(t *testing.T) {
	base := newMemBackend()
	base.runs["run-131"] = &run.GetRunStateResp{
		RunID: "run-131", Namespace: "default", Status: run.RunStatusFailed,
		ErrorMessage: "node worker.w1 failed: qc negotiation exhausted",
		Nodes: []run.NodeRunSummary{
			{
				Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
				Status: run.StatusFailed, CurrentEpoch: 1, TaskID: "task-run-131-1",
				Generation: 1, ErrorMessage: "qc negotiation exhausted",
			},
			{
				Address: "worker.w2", CanonicalAddress: "worker.w2", Kind: "worker",
				Status: run.StatusSucceeded, CurrentEpoch: 1, TaskID: "task-run-131-w2", Generation: 1,
			},
		},
	}
	base.runSummaries["run-131"] = run.RunSummary{
		RunID: "run-131", Namespace: "default", Status: run.RunStatusFailed,
	}
	base.nodes["run-131\x00worker.w1"] = &run.GetNodeStateResp{
		RunID: "run-131", NodeAddr: "worker.w1", Status: run.StatusFailed,
		LastError: "qc negotiation exhausted",
	}
	backend := &issue131ResumeBackend{memBackend: base}
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	srv, err := server.New(server.Config{
		PublicAddr: "127.0.0.1:0",
		APIToken:   "test-secret-token-123",
		Backend:    backend,
		BlobStore:  store,
	})
	require.NoError(t, err)
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)

	status, raw := postPause(t, ts.URL, "/api/v1/runs/run-131/resume", nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var resumeResp map[string]any
	require.NoError(t, json.Unmarshal(raw, &resumeResp))
	assert.Equal(t, true, resumeResp["resumed"])
	assert.Equal(t, string(run.RunStatusRunning), resumeResp["status"])

	getReq, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/run-131", nil)
	require.NoError(t, err)
	getReq.Header.Set("Authorization", "Bearer test-secret-token-123")
	getResp, err := http.DefaultClient.Do(getReq)
	require.NoError(t, err)
	defer func() { _ = getResp.Body.Close() }()
	getRaw, err := io.ReadAll(getResp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, getResp.StatusCode, string(getRaw))

	var body struct {
		Status       string               `json:"status"`
		ErrorMessage string               `json:"error_message"`
		Nodes        []run.NodeRunSummary `json:"nodes"`
	}
	require.NoError(t, json.Unmarshal(getRaw, &body))
	assert.Equal(t, string(run.RunStatusRunning), body.Status)
	assert.Empty(t, body.ErrorMessage)
	require.Len(t, body.Nodes, 2)
	byAddr := map[string]run.NodeRunSummary{}
	for _, n := range body.Nodes {
		byAddr[n.CanonicalAddress] = n
	}
	assert.Equal(t, run.StatusQueuedSlot, byAddr["worker.w1"].Status)
	assert.Equal(t, uint64(2), byAddr["worker.w1"].Generation)
	assert.NotEqual(t, "task-run-131-1", byAddr["worker.w1"].TaskID)
	assert.Empty(t, byAddr["worker.w1"].ErrorMessage)
	assert.Equal(t, run.StatusSucceeded, byAddr["worker.w2"].Status)
	assert.Equal(t, "task-run-131-w2", byAddr["worker.w2"].TaskID)
}
