package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMaterializeTaskBundleResolvesVerifiedPlanArchive(t *testing.T) {
	ctx := context.Background()
	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "main.sofa.hcl"), []byte("# bundle\n"), 0o644))
	planned, err := plan.New(plan.Args{
		Directory:  configDir,
		BundlePath: "config",
		Nodes: []plan.NodeSpec{{
			Address:          "worker.w1",
			CanonicalAddress: "worker.w1",
			Kind:             "worker",
		}},
	})
	require.NoError(t, err)
	archivePath := filepath.Join(t.TempDir(), "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{
		ConfigDir:     configDir,
		RootSourceDir: configDir,
	}))
	archiveBytes, err := os.ReadFile(archivePath)
	require.NoError(t, err)
	digestBytes := sha256.Sum256(archiveBytes)
	digest := hex.EncodeToString(digestBytes[:])

	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	key := "runs/run-bundle/plans/plan.sofaplan"
	_, err = store.Put(ctx, key, bytes.NewReader(archiveBytes), digest)
	require.NoError(t, err)

	task := nibworker.AssignedTask{Spec: model.TaskSpec{
		TaskID:   "task-bundle",
		Executor: SofaWorkerExecutorName,
		Inputs: []model.ArtifactRef{{
			Name:    "plan",
			BlobKey: key,
			Digest:  digest,
		}},
	}}
	payload := SofaWorkerTaskPayload{BundleDir: "config"}

	scopedStore := &attemptScopedBlobStore{
		inner: store,
		scope: attemptScope{generation: 1, attempt: 1},
	}
	extractDir, verifiedPlan, cleanup, err := materializeTaskBundle(ctx, task, payload, scopedStore)
	require.NoError(t, err)
	require.NotNil(t, cleanup)
	require.NotNil(t, verifiedPlan)
	require.Len(t, verifiedPlan.Nodes(), 1)
	_, err = os.Stat(filepath.Join(extractDir, "config", "main.sofa.hcl"))
	require.NoError(t, err)
	cleanup()
	_, err = os.Stat(extractDir)
	require.True(t, os.IsNotExist(err), "cleanup must remove the extracted bundle")

	mismatch := task
	mismatch.Spec.Inputs = []model.ArtifactRef{{
		Name:    "plan",
		BlobKey: key,
		Digest:  strings.Repeat("0", 64),
	}}
	_, _, _, err = materializeTaskBundle(ctx, mismatch, payload, scopedStore)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "digest")
}
