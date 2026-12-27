package checkpoint_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckpointEnvelopeJSONRoundTripAndDomainMeta(t *testing.T) {
	rec := nibcheckpoint.CheckpointEnvelope{
		Seq:         2,
		TimelineSeq: 17,
		Epoch:       3,
		ArtifactsSnapshot: &blob.ObjectMeta{
			Key:       "runs/r/checkpoints/seq.zip",
			SHA256:    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			SizeBytes: 12,
		},
		Diary: nibcheckpoint.DiaryInput{
			Completed:    []string{"done"},
			TestEvidence: []string{"go test ./..."},
			NextSteps:    []string{"next"},
		},
		Status:     nibcheckpoint.StatusComplete,
		DomainMeta: json.RawMessage(`{"branch":"sofa/e3","commit_sha":"deadbeef"}`),
	}

	data, err := json.Marshal(rec)
	require.NoError(t, err)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(data, &wire))
	assert.Equal(t, float64(2), wire["seq"])
	assert.Equal(t, float64(17), wire["timeline_seq"])
	assert.Equal(t, "COMPLETE", wire["status"])
	assert.Equal(t, "done", wire["diary"].(map[string]any)["completed"].([]any)[0])
	assert.Equal(t, map[string]any{"branch": "sofa/e3", "commit_sha": "deadbeef"}, wire["domain_meta"])

	var decoded nibcheckpoint.CheckpointEnvelope
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, rec, decoded)
}

func TestCheckpointEnvelopeCloneIsDeep(t *testing.T) {
	rec := nibcheckpoint.CheckpointEnvelope{
		Diary:             nibcheckpoint.DiaryInput{Completed: []string{"done"}, NextSteps: []string{"next"}},
		ArtifactsSnapshot: &blob.ObjectMeta{Key: "k", SHA256: "sha"},
		DomainMeta:        json.RawMessage(`{"branch":"sofa/e3"}`),
	}
	got := rec.Clone()
	got.Diary.Completed[0] = "tampered"
	got.ArtifactsSnapshot.Key = "changed"
	got.DomainMeta[0] = 'X'
	assert.Equal(t, "done", rec.Diary.Completed[0])
	assert.Equal(t, "k", rec.ArtifactsSnapshot.Key)
	assert.Equal(t, byte('{'), rec.DomainMeta[0])
	assert.NotSame(t, &rec.DomainMeta[0], &got.DomainMeta[0])
}

func TestSnapshotStoreSaveAndRestore(t *testing.T) {
	ctx := context.Background()
	store, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	snapshots := nibcheckpoint.NewSnapshotStore(store, artifact.ServiceOptions{})

	src := filepath.Join(t.TempDir(), "artifacts")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "nested"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "nested", "out.txt"), []byte("payload"), 0o644))

	meta, err := snapshots.Save(ctx, "runs/r/checkpoints/node/seq-000001-e1-artifacts.zip", src)
	require.NoError(t, err)
	require.NotNil(t, meta)
	require.NoError(t, os.RemoveAll(src))

	dest := filepath.Join(t.TempDir(), "restore")
	require.NoError(t, snapshots.Restore(ctx, *meta, dest))
	got, err := os.ReadFile(filepath.Join(dest, "nested", "out.txt"))
	require.NoError(t, err)
	assert.Equal(t, "payload", string(got))
}
