package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue158ForceSucceedReadProjectionKeepsOverrideWithRetainedFailedReceipt(t *testing.T) {
	store := newIssue158BlobStore(t)
	client := issue157TaskNibClient{taskResp: &task.GetTaskResp{
		Found:      true,
		Status:     model.TaskStatusFailed,
		Generation: 1,
		Reason:     "nib task failed",
		Terminal: &task.TerminalReceipt{
			TaskID:       "task-run-157-w1",
			Generation:   1,
			Status:       model.TaskStatusFailed,
			ErrorMessage: "nib task failed: qc rounds exhausted",
		},
	}}
	_, baseURL := newIssue157ResumeServerWithClient(t, store, client)

	status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/force-succeed",
		strings.NewReader(`{"reason":"hand off validated checkpoint","allow_unverified_gatekeeper":true}`))
	require.Equal(t, http.StatusOK, status, string(raw))

	req, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/runs/run-157", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+issue157APIToken)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	var detail struct {
		Status string `json:"status"`
		Nodes  []struct {
			Address      string `json:"address"`
			Status       string `json:"status"`
			ErrorMessage string `json:"error_message"`
			ForceAccept  bool   `json:"force_accepted"`
		} `json:"nodes"`
	}
	require.NoError(t, json.Unmarshal(body, &detail))
	require.Len(t, detail.Nodes, 2)
	assert.Equal(t, string(run.StatusSucceeded), detail.Nodes[0].Status)
	assert.Empty(t, detail.Nodes[0].ErrorMessage)
	assert.True(t, detail.Nodes[0].ForceAccept)

	status, raw = getIssue157NodeDetail(t, baseURL)
	require.Equal(t, http.StatusOK, status, string(raw))
	var node struct {
		Status    string `json:"status"`
		LastError string `json:"last_error"`
		Summary   *struct {
			ForceAccepted bool   `json:"force_accepted"`
			ErrorMessage  string `json:"error_message"`
		} `json:"summary"`
	}
	require.NoError(t, json.Unmarshal(raw, &node))
	assert.Equal(t, string(run.StatusSucceeded), node.Status)
	assert.Empty(t, node.LastError)
	require.NotNil(t, node.Summary)
	assert.True(t, node.Summary.ForceAccepted)
	assert.Empty(t, node.Summary.ErrorMessage)
}

func putIssue158RawBlob(t *testing.T, store blob.Store, key string, raw []byte) blob.ObjectMeta {
	t.Helper()
	meta, err := store.Put(context.Background(), key, bytes.NewReader(raw), "")
	require.NoError(t, err)
	return meta
}

func issue158DetailRecord(seq uint64, sha string, status checkpoint.Status) checkpoint.CheckpointRecord {
	rec := newIssue157DetailCheckpointRecord(seq)
	rec.Status = status
	rec.CommitSHA = sha
	rec.FinalSHA = sha
	return rec
}

func TestIssue158ForceSucceedSelectionParityAndExpectedSHAConflict(t *testing.T) {
	store := newIssue158BlobStore(t)
	const baseKey = "runs/run-157/checkpoints/worker.w1/seq-%06d.json"
	oldSHA := strings.Repeat("a", 40)
	newSHA := strings.Repeat("b", 40)
	oldKey := "runs/run-157/checkpoints/worker.w1/seq-000001.json"
	newKey := "runs/run-157/checkpoints/worker.w1/seq-000002.json"
	badKey := "runs/run-157/checkpoints/worker.w1/seq-000003.json"
	markerKey := "runs/run-157/checkpoints/worker.w1/seq-000004.json"

	oldMeta := putIssue157CheckpointBlob(t, store, oldKey, issue158DetailRecord(1, oldSHA, checkpoint.StatusComplete))
	newMeta := putIssue157CheckpointBlob(t, store, newKey, issue158DetailRecord(2, newSHA, checkpoint.StatusComplete))
	badRec := issue158DetailRecord(3, "not-a-valid-sha", checkpoint.StatusComplete)
	badMeta := putIssue157CheckpointBlob(t, store, badKey, badRec)
	// A worker pause lifecycle marker can be persisted as a task checkpoint but is not promotable.
	markerMeta := putIssue158RawBlob(t, store, markerKey, []byte(`{"kind":"pause_requested","seq":4}`))
	_ = fmt.Sprintf(baseKey, 1)

	client := issue157TaskNibClient{taskResp: &task.GetTaskResp{
		Found:         true,
		Status:        model.TaskStatusFailed,
		Generation:    1,
		CheckpointSeq: 0,
		CheckpointHistory: []task.CheckpointRef{
			{Seq: 1, BlobKey: oldKey, OutcomeDigest: oldMeta.SHA256},
			{Seq: 2, BlobKey: newKey, OutcomeDigest: newMeta.SHA256},
			{Seq: 3, BlobKey: badKey, OutcomeDigest: badMeta.SHA256},
			{Seq: 4, BlobKey: markerKey, OutcomeDigest: markerMeta.SHA256},
		},
	}}
	base, baseURL := newIssue157ResumeServerWithClient(t, store, client)

	status, raw := getIssue157NodeDetail(t, baseURL)
	require.Equal(t, http.StatusOK, status, string(raw))
	var detail struct {
		ForceSucceedEligible      bool   `json:"force_succeed_eligible"`
		ForceSucceedCheckpointSHA string `json:"force_succeed_checkpoint_sha"`
	}
	require.NoError(t, json.Unmarshal(raw, &detail))
	assert.True(t, detail.ForceSucceedEligible)
	assert.Equal(t, newSHA, detail.ForceSucceedCheckpointSHA,
		"projection must select the newest valid completed checkpoint, skipping invalid SHA and pause lifecycle marker")

	// Submitting the previously displayed (stale) checkpoint identity must conflict.
	base.forceSucceedErr = map[string]error{"run-157": fmt.Errorf("checkpoint selection changed: %w", run.ErrRunConflict)}
	status, raw = postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/force-succeed",
		strings.NewReader(`{"reason":"accept checkpoint","allow_unverified_gatekeeper":true,"expected_checkpoint_sha":"`+oldSHA+`"}`))
	assert.Equal(t, http.StatusConflict, status, string(raw))
	require.NotEmpty(t, base.forceSucceedCalls)
	assert.Equal(t, oldSHA, base.forceSucceedCalls[len(base.forceSucceedCalls)-1].ExpectedCheckpointSHA)

	// Submitting the checkpoint identity displayed by the projection is accepted and forwarded.
	base.forceSucceedErr = nil
	status, raw = postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/force-succeed",
		strings.NewReader(`{"reason":"accept checkpoint","allow_unverified_gatekeeper":true,"expected_checkpoint_sha":"`+newSHA+`"}`))
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, newSHA, base.forceSucceedCalls[len(base.forceSucceedCalls)-1].ExpectedCheckpointSHA)
}

func TestIssue158ForceSucceedProjectionSurvivesNibTaskNotFound(t *testing.T) {
	store := newIssue158BlobStore(t)
	key := "runs/run-157/checkpoints/worker.w1/seq-000002.json"
	sha := strings.Repeat("c", 40)
	meta := putIssue157CheckpointBlob(t, store, key, issue158DetailRecord(2, sha, checkpoint.StatusComplete))

	client := issue157TaskNibClient{taskErr: &nibclient.APIError{
		StatusCode: http.StatusNotFound, Code: "TASK_NOT_FOUND", Message: "task not found",
	}}
	base, baseURL := newIssue157ResumeServerWithClient(t, store, client)
	base.runs["run-157"].Nodes[0].LineageCheckpoints = []task.CheckpointRef{
		{Seq: 2, BlobKey: key, OutcomeDigest: meta.SHA256},
	}

	status, raw := getIssue157NodeDetail(t, baseURL)
	require.Equal(t, http.StatusOK, status, string(raw))
	var detail struct {
		ForceSucceedEligible      bool   `json:"force_succeed_eligible"`
		ForceSucceedCheckpointSHA string `json:"force_succeed_checkpoint_sha"`
	}
	require.NoError(t, json.Unmarshal(raw, &detail))
	assert.True(t, detail.ForceSucceedEligible,
		"expired/404 nib task must not hide a persisted lineage-scoped checkpoint")
	assert.Equal(t, sha, detail.ForceSucceedCheckpointSHA)
	assert.Equal(t, key, base.runs["run-157"].Nodes[0].LineageCheckpoints[0].BlobKey)
}

func TestIssue158ForceSucceedProjectionKeepsTransientLookupFailure(t *testing.T) {
	store := newIssue158BlobStore(t)
	key := "runs/run-157/checkpoints/worker.w1/seq-000002.json"
	sha := strings.Repeat("d", 40)
	meta := putIssue157CheckpointBlob(t, store, key, issue158DetailRecord(2, sha, checkpoint.StatusComplete))
	client := issue157TaskNibClient{taskErr: errors.New("nib database temporarily unavailable")}
	base, baseURL := newIssue157ResumeServerWithClient(t, store, client)
	base.runs["run-157"].Nodes[0].LineageCheckpoints = []task.CheckpointRef{
		{Seq: 2, BlobKey: key, OutcomeDigest: meta.SHA256},
	}

	status, raw := getIssue157NodeDetail(t, baseURL)
	assert.NotEqual(t, http.StatusOK, status, "a transient nib outage must remain visible, not become NO_CHECKPOINT")
	assert.GreaterOrEqual(t, status, http.StatusInternalServerError)
	assert.NotContains(t, string(raw), run.ErrCodeNoCheckpoint)
}
