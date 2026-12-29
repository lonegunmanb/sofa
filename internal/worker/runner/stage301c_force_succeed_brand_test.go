package runner_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/require"
)

func TestStage301cForceSucceedPreservesSofaArtifactContainerPath(t *testing.T) {
	ctx := t.Context()
	store, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	runID := "run-301c-force-succeed"

	planDir := t.TempDir()
	planned, err := plan.New(plan.Args{
		Directory:  planDir,
		BundlePath: "config",
		Nodes: []plan.NodeSpec{{
			Address:          "worker.w1",
			CanonicalAddress: "worker.w1",
			Kind:             "worker",
		}},
	})
	require.NoError(t, err)
	archivePath := filepath.Join(t.TempDir(), "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{ConfigDir: planDir}))
	rawPlan, err := os.ReadFile(archivePath)
	require.NoError(t, err)
	planSum := sha256.Sum256(rawPlan)
	planSHA := hex.EncodeToString(planSum[:])
	planMeta, err := store.Put(ctx, "runs/"+runID+"/plan/plan.sofaplan", strings.NewReader(string(rawPlan)), planSHA)
	require.NoError(t, err)

	staging := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(staging, "report.txt"), []byte("artifact contents\n"), 0o600))
	snapMeta, err := artifact.NewService(store, artifact.ServiceOptions{}).SnapshotStagingDir(
		ctx, "runs/"+runID+"/checkpoints/worker.w1/seq-000004/artifacts.zip", staging,
	)
	require.NoError(t, err)

	const seq = uint64(4)
	commitSHA := strings.Repeat("a", 40)
	record := checkpoint.CheckpointRecord{
		Seq: seq, Epoch: 1, Status: checkpoint.StatusComplete,
		Branch: "candidate/worker.w1", FinalSHA: commitSHA, ArtifactsSnapshot: snapMeta,
	}
	rawRecord, err := json.Marshal(record)
	require.NoError(t, err)
	recordSum := sha256.Sum256(rawRecord)
	recordDigest := hex.EncodeToString(recordSum[:])
	recordKey := "runs/" + runID + "/checkpoints/worker.w1/seq-000004.json"
	_, err = store.Put(ctx, recordKey, strings.NewReader(string(rawRecord)), recordDigest)
	require.NoError(t, err)

	marker, err := checkpoint.EncodeGatekeeperVerification(checkpoint.GatekeeperVerification{
		Version: 1, Verified: true, CheckpointSeq: seq, CheckpointSHA: commitSHA, TreeSHA: commitSHA, Epoch: 1,
	})
	require.NoError(t, err)
	markerSum := sha256.Sum256(marker)
	_, err = store.Put(
		ctx, checkpoint.GatekeeperMarkerKey(recordKey), strings.NewReader(string(marker)), hex.EncodeToString(markerSum[:]),
	)
	require.NoError(t, err)

	decl := artifact.Artifact{Name: "report", Type: "file", Path: "report.txt", Required: true, NonEmpty: true}
	sm := actorrt.NewMemStateManager()
	require.NoError(t, sm.Set(ctx, "run_actor_v1", map[string]any{
		"run_id": runID, "namespace": "default", "status": run.RunStatusFailed,
		"plan_blob_key": planMeta.Key, "plan_sha256": planSHA,
		"nodes": map[string]any{
			"worker.w1": map[string]any{
				"address": "worker.w1", "canonical_address": "worker.w1", "kind": "worker",
				"status": run.StatusFailed, "current_epoch": uint64(1), "generation": uint64(1),
				"task_id":                       "task-w1",
				"worker_artifacts":              []artifact.Artifact{decl},
				"inherited_checkpoint_seq":      seq,
				"inherited_checkpoint_digest":   recordDigest,
				"inherited_checkpoint_blob_key": recordKey,
			},
		},
	}))
	require.NoError(t, sm.Save(ctx))

	actor := run.NewRunActor(run.RunOptions{
		BlobStore:       store,
		BundleCacheRoot: t.TempDir(),
		Clock:           time.Now,
	})
	actor.SetID(runID)
	actor.SetStateManager(sm)

	resp, err := actor.ForceSucceedNode(ctx, &run.ForceSucceedNodeReq{
		NodeAddr: "worker.w1", Reason: "operator verified",
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Succeeded, resp.ErrorMessage)
	require.True(t, resp.GatekeeperVerified)

	var state map[string]any
	require.NoError(t, sm.Get(ctx, "run_actor_v1", &state))
	nodes, ok := state["nodes"].(map[string]any)
	require.True(t, ok)
	node, ok := nodes["worker.w1"].(map[string]any)
	require.True(t, ok)
	encoded, err := json.Marshal(node["artifacts"])
	require.NoError(t, err)
	var published []artifact.PublishedArtifact
	require.NoError(t, json.Unmarshal(encoded, &published))
	require.Len(t, published, 1)
	require.Equal(t, "/.sofa/rw/artifacts/report.txt", published[0].ContainerPath)
}
