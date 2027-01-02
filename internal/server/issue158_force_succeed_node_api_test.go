package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newIssue158BlobStore(t *testing.T) blob.Store {
	t.Helper()
	local, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	return local
}

func TestIssue158ForceSucceedNodeAPI(t *testing.T) {
	base, _, baseURL := newIssue157ResumeServer(t)

	status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/force-succeed",
		strings.NewReader(`{"reason":"  hand off validated checkpoint  ","allow_unverified_gatekeeper":true}`))
	require.Equal(t, http.StatusOK, status, string(raw))

	var resp struct {
		Succeeded          bool     `json:"succeeded"`
		ForceAccepted      bool     `json:"force_accepted"`
		AlreadySucceeded   bool     `json:"already_succeeded"`
		RunID              string   `json:"run_id"`
		NodeAddr           string   `json:"node_addr"`
		Status             string   `json:"status"`
		WorkBranch         string   `json:"work_branch"`
		CommitSHA          string   `json:"commit_sha"`
		AwakenedDownstream []string `json:"awakened_downstream"`
		RunStatus          string   `json:"run_status"`
		CheckpointSeq      uint64   `json:"checkpoint_seq"`
		CheckpointSHA      string   `json:"checkpoint_sha"`
		GatekeeperVerified bool     `json:"gatekeeper_verified"`
	}
	require.NoError(t, json.Unmarshal(raw, &resp))
	assert.True(t, resp.Succeeded)
	assert.True(t, resp.ForceAccepted)
	assert.False(t, resp.AlreadySucceeded)
	assert.Equal(t, "run-157", resp.RunID)
	assert.Equal(t, "worker.w1", resp.NodeAddr)
	assert.Equal(t, string(run.StatusSucceeded), resp.Status)
	assert.Equal(t, "sofa/work/run-157/worker.w1", resp.WorkBranch)
	assert.Equal(t, "deadbeef", resp.CommitSHA)
	assert.NotNil(t, resp.AwakenedDownstream)
	assert.Equal(t, string(run.RunStatusRunning), resp.RunStatus)
	assert.Equal(t, uint64(3), resp.CheckpointSeq)
	assert.Equal(t, "deadbeef", resp.CheckpointSHA)
	assert.False(t, resp.GatekeeperVerified)

	require.Len(t, base.forceSucceedCalls, 1)
	gotReq := base.forceSucceedCalls[0]
	assert.Equal(t, "worker.w1", gotReq.NodeAddr)
	assert.Equal(t, "hand off validated checkpoint", gotReq.Reason)
	assert.True(t, gotReq.AllowUnverifiedGatekeeper)
	assert.Equal(t, session.CallerKindHuman, gotReq.Source.Kind)
}

func TestIssue158ForceSucceedNodeAPIAlreadySucceededIdempotent(t *testing.T) {
	base, _, baseURL := newIssue157ResumeServer(t)
	base.forceSucceedResp = &run.ForceSucceedNodeResp{
		Succeeded:          true,
		ForceAccepted:      true,
		AlreadySucceeded:   true,
		RunID:              "run-157",
		NodeAddr:           "worker.w1",
		Status:             run.StatusSucceeded,
		WorkBranch:         "sofa/work/run-157/worker.w1",
		CommitSHA:          "cafebabe",
		AwakenedDownstream: []string{},
		RunStatus:          run.RunStatusSucceeded,
		CheckpointSeq:      2,
		CheckpointSHA:      "cafebabe",
		GatekeeperVerified: true,
	}

	status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/force-succeed",
		strings.NewReader(`{"reason":"retry"}`))
	require.Equal(t, http.StatusOK, status, string(raw))

	var resp struct {
		Succeeded        bool   `json:"succeeded"`
		ForceAccepted    bool   `json:"force_accepted"`
		AlreadySucceeded bool   `json:"already_succeeded"`
		Status           string `json:"status"`
		CommitSHA        string `json:"commit_sha"`
	}
	require.NoError(t, json.Unmarshal(raw, &resp))
	assert.True(t, resp.Succeeded)
	assert.True(t, resp.ForceAccepted)
	assert.True(t, resp.AlreadySucceeded)
	assert.Equal(t, string(run.StatusSucceeded), resp.Status)
	assert.Equal(t, "cafebabe", resp.CommitSHA)
}

func TestIssue158ForceSucceedNodeAPIValidationErrors(t *testing.T) {
	t.Run("missing reason", func(t *testing.T) {
		base, _, baseURL := newIssue157ResumeServer(t)
		status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/force-succeed",
			strings.NewReader(`{}`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		assert.Empty(t, base.forceSucceedCalls)
	})

	t.Run("whitespace reason", func(t *testing.T) {
		base, _, baseURL := newIssue157ResumeServer(t)
		status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/force-succeed",
			strings.NewReader(`{"reason":"   "}`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		assert.Empty(t, base.forceSucceedCalls)
	})

	t.Run("empty body", func(t *testing.T) {
		base, _, baseURL := newIssue157ResumeServer(t)
		status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/force-succeed", nil)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		assert.Empty(t, base.forceSucceedCalls)
	})

	t.Run("invalid JSON body", func(t *testing.T) {
		base, _, baseURL := newIssue157ResumeServer(t)
		status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/force-succeed",
			strings.NewReader(`{"reason":`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		assert.Empty(t, base.forceSucceedCalls)
	})
}

func TestIssue158ForceSucceedNodeAPIErrorMapping(t *testing.T) {
	tests := []struct {
		name         string
		opErr        error
		wantCode     int
		wantErrID    string
		wantStableID string
	}{
		{
			name:         "no checkpoint is 409 NO_CHECKPOINT",
			opErr:        fmt.Errorf("no valid checkpoint: %w", run.ErrNoCheckpoint),
			wantCode:     http.StatusConflict,
			wantErrID:    run.ErrCodeNoCheckpoint,
			wantStableID: run.ErrCodeCheckpointUnavailable,
		},
		{
			name:         "unverified gatekeeper is 409 GATEKEEPER_UNVERIFIED",
			opErr:        fmt.Errorf("gatekeeper not verified: %w", run.ErrGatekeeperUnverified),
			wantCode:     http.StatusConflict,
			wantErrID:    run.ErrCodeGatekeeperUnverified,
			wantStableID: run.ErrCodeGatekeeperUnverified,
		},
		{
			name:         "system paused is 409 SYSTEM_PAUSED",
			opErr:        fmt.Errorf("system is globally paused: %w", run.ErrSystemPaused),
			wantCode:     http.StatusConflict,
			wantErrID:    run.ErrCodeSystemPaused,
			wantStableID: run.ErrCodeSystemPaused,
		},
		{
			name:         "active node conflict is 409",
			opErr:        fmt.Errorf("node worker.w1 is RUNNING: %w", run.ErrRunConflict),
			wantCode:     http.StatusConflict,
			wantStableID: run.ErrCodeInvalidState,
		},
		{
			name:         "invalid input is 400",
			opErr:        fmt.Errorf("reason is required: %w", run.ErrInvalidInput),
			wantCode:     http.StatusBadRequest,
			wantStableID: run.ErrCodeInvalidInput,
		},
		{
			name:         "unknown run is 404",
			opErr:        run.ErrRunNotFound,
			wantCode:     http.StatusNotFound,
			wantStableID: run.ErrCodeNotFound,
		},
		{
			name:         "unknown node is 404",
			opErr:        run.ErrNodeNotFound,
			wantCode:     http.StatusNotFound,
			wantStableID: run.ErrCodeNotFound,
		},
		{
			name:         "transient checkpoint lookup is retryable 503",
			opErr:        fmt.Errorf("task lookup unavailable: %w", run.ErrForceSucceedLookupTransient),
			wantCode:     http.StatusServiceUnavailable,
			wantErrID:    run.ErrCodeForceSucceedTransient,
			wantStableID: run.ErrCodeCheckpointUnavailable,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base, _, baseURL := newIssue157ResumeServer(t)
			base.forceSucceedErr = map[string]error{"run-157": tc.opErr}
			status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/force-succeed",
				strings.NewReader(`{"reason":"operator override"}`))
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

func TestIssue158ForceSucceedNodeAPIStructuredRespErrorMapping(t *testing.T) {
	base, _, baseURL := newIssue157ResumeServer(t)
	base.forceSucceedResp = &run.ForceSucceedNodeResp{
		ErrorCode:    run.ErrCodeGatekeeperUnverified,
		ErrorMessage: "gatekeeper verification is required; set allow_unverified_gatekeeper=true",
	}
	status, raw := postPause(t, baseURL, "/api/v1/runs/run-157/nodes/worker.w1/force-succeed",
		strings.NewReader(`{"reason":"operator override"}`))
	require.Equal(t, http.StatusConflict, status, string(raw))
	var body struct {
		Error     string `json:"error"`
		ErrorCode string `json:"error_code"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.Equal(t, run.ErrCodeGatekeeperUnverified, body.ErrorCode)
	assert.Contains(t, body.Error, "allow_unverified_gatekeeper")
}

func TestIssue158NodeDetailForceSucceedEligibilityAndGatekeeperStatus(t *testing.T) {
	const key = "runs/run-157/checkpoints/worker.w1/seq-000001.json"
	const sha = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	t.Run("verified marker projects eligible and gatekeeper_verified true", func(t *testing.T) {
		local := newIssue158BlobStore(t)
		meta := putIssue157CheckpointBlob(t, local, key, newIssue157DetailCheckpointRecord(1))
		markerRaw, err := checkpoint.EncodeGatekeeperVerification(checkpoint.GatekeeperVerification{
			Verified: true, CheckpointSeq: 1, CheckpointSHA: sha,
			TreeSHA: strings.Repeat("c", 40),
		})
		require.NoError(t, err)
		_, err = local.Put(context.Background(), checkpoint.GatekeeperMarkerKey(key),
			bytes.NewReader(markerRaw), "")
		require.NoError(t, err)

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
			ForceSucceedEligible      bool   `json:"force_succeed_eligible"`
			ForceSucceedCheckpointSHA string `json:"force_succeed_checkpoint_sha"`
			GatekeeperVerified        *bool  `json:"gatekeeper_verified"`
			ResumeEligible            bool   `json:"resume_eligible"`
		}
		require.NoError(t, json.Unmarshal(raw, &detail))
		assert.True(t, detail.ForceSucceedEligible)
		assert.Equal(t, sha, detail.ForceSucceedCheckpointSHA)
		require.NotNil(t, detail.GatekeeperVerified)
		assert.True(t, *detail.GatekeeperVerified)
		assert.True(t, detail.ResumeEligible)
	})

	t.Run("missing marker projects eligible and gatekeeper_verified false", func(t *testing.T) {
		local := newIssue158BlobStore(t)
		meta := putIssue157CheckpointBlob(t, local, key, newIssue157DetailCheckpointRecord(1))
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
			ForceSucceedEligible      bool   `json:"force_succeed_eligible"`
			ForceSucceedCheckpointSHA string `json:"force_succeed_checkpoint_sha"`
			GatekeeperVerified        *bool  `json:"gatekeeper_verified"`
		}
		require.NoError(t, json.Unmarshal(raw, &detail))
		assert.True(t, detail.ForceSucceedEligible)
		assert.Equal(t, sha, detail.ForceSucceedCheckpointSHA)
		require.NotNil(t, detail.GatekeeperVerified)
		assert.False(t, *detail.GatekeeperVerified)
	})

	t.Run("succeeded node is not eligible", func(t *testing.T) {
		local := newIssue158BlobStore(t)
		client := issue157TaskNibClient{taskResp: &task.GetTaskResp{
			Found:      true,
			Status:     model.TaskStatusSucceeded,
			Generation: 1,
		}}
		_, baseURL := newIssue157ResumeServerWithClient(t, local, client)
		status, raw := getIssue157NodeDetail(t, baseURL)
		require.Equal(t, http.StatusOK, status, string(raw))

		var detail struct {
			ForceSucceedEligible bool `json:"force_succeed_eligible"`
		}
		require.NoError(t, json.Unmarshal(raw, &detail))
		assert.False(t, detail.ForceSucceedEligible)
	})
}
