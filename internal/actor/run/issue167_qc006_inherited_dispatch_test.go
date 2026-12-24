package run_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const qc006RefreshPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "default" {
  runtime = "podman"
  image   = "example.invalid/go:1.27"
}

harness "copilot" {}

worker "docs" {
  upstream       = source.project
  model          = "gpt-5"
  system_prompt  = "Edit the docs."
  writable_paths = ["src/"]
}
`

func startQC006RefreshRun(t *testing.T, runID string, fake *issue157NibClient) (*runHarness, model.TaskSpec) {
	t.Helper()
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(fake, func() time.Time { return time.Now().UTC() })
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": qc006RefreshPlan,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	subs := fake.submissions()
	require.Len(t, subs, 1)
	first := subs[0]

	fake.markTerminal(first.TaskID, model.TaskStatusRunning)
	node := qcNodeSummary(t, h, "worker.docs")
	_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID: runID, NodeAddr: "worker.docs", Epoch: node.CurrentEpoch, Status: run.StatusRunning,
	})
	require.NoError(t, err)
	require.Equal(t, run.StatusRunning, qcNodeSummary(t, h, "worker.docs").Status)
	return h, first
}

func pauseQC006RunForRefresh(t *testing.T, h *runHarness, fake *issue157NibClient, taskID string) {
	t.Helper()
	grant, err := h.runActor.GrantNodeWritablePaths(h.ctx, &run.GrantNodeWritablePathsReq{
		RunID: h.runID, NodeAddr: "worker.docs", Paths: []string{"docs/"},
	})
	require.NoError(t, err)
	require.True(t, grant.RefreshNeeded)

	_, err = h.runActor.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	fake.markTerminal(taskID, model.TaskStatusPaused)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, rErr := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "qc006 settle pause"})
		if !assert.NoError(c, rErr) {
			return
		}
		state, sErr := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
		if assert.NoError(c, sErr) {
			assert.Equal(c, run.RunStatusPaused, state.Status)
		}
	}, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, run.StatusPaused, qcNodeSummary(t, h, "worker.docs").Status)
}

func seedQC006InheritedCheckpoint(t *testing.T, h *runHarness, digest, key string) {
	t.Helper()
	var doc map[string]any
	require.NoError(t, json.Unmarshal(persistedRunStateRaw(t, h), &doc))
	nodes, ok := doc["nodes"].(map[string]any)
	require.True(t, ok)
	rec, ok := nodes["worker.docs"].(map[string]any)
	require.True(t, ok)
	rec["inherited_checkpoint_seq"] = float64(7)
	rec["inherited_checkpoint_digest"] = digest
	rec["inherited_checkpoint_blob_key"] = key
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	setPersistedRunStateRaw(t, h, raw)
}

func deleteQC006NibTask(fake *issue157NibClient, taskID string) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	delete(fake.statuses, taskID)
}

// TestIssue167QC006_MissingTaskInheritedCheckpointReachesReplacementPayload locks in QC-006: a
// missing nib task must still resume from the persisted inherited checkpoint through the real
// RunActor resume and submit seam for both authoritative not-found forms, while a missing or
// corrupt blob must dispatch a fresh start without any inherited checkpoint reference.
func TestIssue167QC006_MissingTaskInheritedCheckpointReachesReplacementPayload(t *testing.T) {
	t.Parallel()
	for idx, tc := range []struct {
		name           string
		missingTask    func(fake *issue157NibClient, taskID string)
		blob           string
		wantCheckpoint bool
	}{
		{
			name: "TASK_NOT_FOUND uses valid inherited checkpoint",
			missingTask: func(fake *issue157NibClient, taskID string) {
				fake.setGetTaskErrFor(taskID, &nibclient.APIError{StatusCode: 404, Code: "TASK_NOT_FOUND", Message: "missing"})
			},
			blob:           "valid",
			wantCheckpoint: true,
		},
		{
			name:        "Found false uses valid inherited checkpoint",
			missingTask: deleteQC006NibTask,
			blob:        "valid",

			wantCheckpoint: true,
		},
		{
			name: "TASK_NOT_FOUND with missing blob drops inherited checkpoint",
			missingTask: func(fake *issue157NibClient, taskID string) {
				fake.setGetTaskErrFor(taskID, &nibclient.APIError{StatusCode: 404, Code: "TASK_NOT_FOUND", Message: "missing"})
			},
			blob:           "missing",
			wantCheckpoint: false,
		},
		{
			name:           "Found false with corrupt blob drops inherited checkpoint",
			missingTask:    deleteQC006NibTask,
			blob:           "corrupt",
			wantCheckpoint: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := newIssue157NibClient()
			h, first := startQC006RefreshRun(t, fmt.Sprintf("run-qc006-%d", idx), fake)
			pauseQC006RunForRefresh(t, h, fake, first.TaskID)

			var digest, key string
			switch tc.blob {
			case "valid":
				digest, key = putIssue157Checkpoint(t, h, "runs/"+h.runID+"/checkpoints/worker.docs/seq-000007.json", 7)
			case "corrupt":
				digest, key = putIssue157RawBlob(t, h, "runs/"+h.runID+"/checkpoints/worker.docs/corrupt.json", []byte("{not-json"))
			case "missing":
				digest = "digest-missing"
				key = "runs/" + h.runID + "/checkpoints/worker.docs/missing.json"
			}
			seedQC006InheritedCheckpoint(t, h, digest, key)
			tc.missingTask(fake, first.TaskID)

			resp, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
			require.NoError(t, err)
			require.NotNil(t, resp)
			require.True(t, resp.Resumed)

			subs := fake.submissions()
			require.Len(t, subs, 2, "exactly one replacement task must be submitted")
			next := subs[1]
			assert.Greater(t, next.Generation, first.Generation)
			assert.NotEqual(t, first.TaskID, next.TaskID)
			payload, err := runner.DecodeSofaWorkerTaskPayload(next.Payload)
			require.NoError(t, err)
			assert.Equal(t, "worker.docs", payload.NodeAddr)
			if tc.wantCheckpoint {
				assert.Equal(t, uint64(7), payload.ResumeCheckpointSeq)
				assert.Equal(t, digest, payload.ResumeCheckpointDigest)
				assert.Equal(t, key, payload.ResumeCheckpointBlobKey)
			} else {
				assert.Zero(t, payload.ResumeCheckpointSeq)
				assert.Empty(t, payload.ResumeCheckpointDigest)
				assert.Empty(t, payload.ResumeCheckpointBlobKey)
			}
		})
	}
}
