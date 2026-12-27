package run_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const issue158ArtifactPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "test-model"
  system_prompt = "Produce the report artifact."
  artifact "report" {
    type        = "file"
    path        = "report.txt"
    description = "report artifact"
    required    = true
    non_empty   = true
  }
}

worker "w2" {
  upstream      = worker.w1
  model         = "test-model"
  system_prompt = "Consume the report artifact."
  import_artifact "report" {
    desc    = "report artifact"
    sources = [worker.w1.artifact.report]
    path    = "report.txt"
  }
}
`

func issue158PutArtifactCheckpoint(
	t *testing.T, h *runHarness, fake *issue157NibClient, taskID, blobKey string, seq uint64, sha string,
	withSnapshot bool, corrupt bool,
) string {
	t.Helper()
	record := checkpoint.CheckpointRecord{
		Seq: seq, Epoch: 1, Status: checkpoint.StatusComplete,
		Branch: "candidate/" + taskID, FinalSHA: sha,
	}
	if withSnapshot {
		staging := t.TempDir()
		if !corrupt {
			require.NoError(t, writeFile(filepath.Join(staging, "report.txt"), "artifact contents\n"))
		} else {
			require.NoError(t, writeFile(filepath.Join(staging, "unrelated.txt"), "missing report\n"))
		}
		svc := artifact.NewService(h.blobStore, artifact.ServiceOptions{})
		meta, err := svc.SnapshotStagingDir(h.ctx, "runs/"+h.runID+"/checkpoints/worker.w1/seq-"+itoaSeq(seq)+"/artifacts.zip", staging)
		require.NoError(t, err)
		require.NotNil(t, meta)
		record.ArtifactsSnapshot = meta
	}
	digest, key := putIssue157CheckpointRecord(t, h, blobKey, record)
	fake.setCheckpoint(taskID, issue157Checkpoint{seq: seq, digest: digest, blobKey: key})
	return key
}

func itoaSeq(seq uint64) string {
	if seq == 0 {
		return "0"
	}
	var digits []byte
	for seq > 0 {
		digits = append([]byte{byte('0' + seq%10)}, digits...)
		seq /= 10
	}
	return string(digits)
}

func writeFile(path, content string) error {
	return writeFileMode(path, content)
}

func TestIssue158ForceSucceedPublishesCheckpointArtifacts(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157RunWithPlan(t, "run-158-artifacts", fake, issue158ArtifactPlan)
	const seq = uint64(4)
	blobKey := issue158BlobKey(h.runID, "worker.w1", seq)
	issue158PutArtifactCheckpoint(t, h, fake, qcNodeSummary(t, h, "worker.w1").TaskID, blobKey, seq, issue158FinalSHA, true, false)
	issue158PutVerifiedMarker(t, h, blobKey, seq, issue158FinalSHA)
	failIssue157Node(t, h, fake, "worker.w1", "qc exhausted")

	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: "worker.w1", Reason: issue158Reason,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Succeeded, resp.ErrorMessage)

	summary := qcNodeSummary(t, h, "worker.w1")
	require.Len(t, summary.Artifacts, 1)
	assert.Equal(t, "report", summary.Artifacts[0].Name)
	state := loadPersistedRunStateMap(t, h.runSM)
	published, ok := state["published_artifacts"]
	require.True(t, ok, "published artifact index must be populated")
	assert.Contains(t, toJSONString(t, published), "report")
}

func TestIssue158ForceSucceedRefusesMissingCheckpointArtifacts(t *testing.T) {
	for _, tc := range []struct {
		name         string
		withSnapshot bool
		corrupt      bool
	}{
		{name: "no snapshot metadata"},
		{name: "snapshot missing required file", withSnapshot: true, corrupt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newIssue157NibClient()
			h := startIssue157RunWithPlan(t, "run-158-artifacts-refuse", fake, issue158ArtifactPlan)
			const seq = uint64(4)
			blobKey := issue158BlobKey(h.runID, "worker.w1", seq)
			issue158PutArtifactCheckpoint(t, h, fake, qcNodeSummary(t, h, "worker.w1").TaskID, blobKey, seq, issue158FinalSHA, tc.withSnapshot, tc.corrupt)
			issue158PutVerifiedMarker(t, h, blobKey, seq, issue158FinalSHA)
			failIssue157Node(t, h, fake, "worker.w1", "qc exhausted")

			eventMark := len(h.events.eventsSnapshot())
			resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
				NodeAddr: "worker.w1", Reason: issue158Reason,
			})
			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.False(t, resp.Succeeded)
			assert.Equal(t, run.ErrCodeNoCheckpoint, resp.ErrorCode)
			assert.Contains(t, strings.ToLower(resp.ErrorMessage), "artifact")
			assert.Equal(t, run.StatusFailed, qcNodeSummary(t, h, "worker.w1").Status)
			assert.False(t, hasEventSince(h.events.eventsSnapshot(), eventMark, func(p map[string]any) bool {
				return p["kind"] == "node_force_accepted"
			}))
		})
	}
}

var _ = blob.ObjectMeta{}

func writeFileMode(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}

func toJSONString(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return string(raw)
}

const issue158OptionalArtifactPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "test-model"
  system_prompt = "Produce an optional report artifact."
  artifact "report" {
    type        = "file"
    path        = "report.txt"
    description = "optional report artifact"
    required    = false
    non_empty   = true
  }
}
`

func TestIssue158ForceSucceedAcceptsAbsentOptionalCheckpointArtifact(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157RunWithPlan(t, "run-158-artifacts-optional", fake, issue158OptionalArtifactPlan)
	w1 := qcNodeSummary(t, h, "worker.w1")
	const seq = uint64(4)
	blobKey := issue158BlobKey(h.runID, "worker.w1", seq)
	issue158PutArtifactCheckpoint(t, h, fake, w1.TaskID, blobKey, seq, issue158FinalSHA, false, false)
	issue158PutVerifiedMarker(t, h, blobKey, seq, issue158FinalSHA)
	failIssue157Node(t, h, fake, "worker.w1", "qc exhausted")

	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: "worker.w1", Reason: issue158Reason,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Succeeded, "absent optional artifacts must be accepted: %s", resp.ErrorMessage)
	assert.Empty(t, qcNodeSummary(t, h, "worker.w1").Artifacts)
	state := loadPersistedRunStateMap(t, h.runSM)
	if published, ok := state["published_artifacts"]; ok {
		assert.NotContains(t, toJSONString(t, published), `"report"`)
	}
}
