package run

import (
	"testing"
	"time"

	nibartifact "github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

func TestIssue114_Adversarial(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		refs []model.ArtifactRef
		want []nibartifact.PublishedArtifact
	}{
		{
			name: "positive file and directory artifacts preserve metadata",
			refs: []model.ArtifactRef{
				{
					Name: "report", Type: "file", RelPath: "dist/report.html",
					BlobKey: "runs/r1/artifacts/art_1.zip", Digest: "sha-file", SizeBytes: 11,
				},
				{
					Name: "site", Type: "directory", RelPath: "dist/site",
					BlobKey: "runs/r1/artifacts/art_2.zip", Digest: "sha-dir", SizeBytes: 22,
				},
			},
			want: []nibartifact.PublishedArtifact{
				{
					ID: "report", Name: "report", Type: "file", RelPath: "dist/report.html",
					BlobKey: "runs/r1/artifacts/art_1.zip", SHA256: "sha-file", SizeBytes: 11,
				},
				{
					ID: "site", Name: "site", Type: "directory", RelPath: "dist/site",
					BlobKey: "runs/r1/artifacts/art_2.zip", SHA256: "sha-dir", SizeBytes: 22,
				},
			},
		},
		{
			name: "backward-compatible legacy ref keeps empty metadata",
			refs: []model.ArtifactRef{{
				Name: "legacy", BlobKey: "runs/r1/artifacts/art_3.zip", Digest: "sha-legacy", SizeBytes: 33,
			}},
			want: []nibartifact.PublishedArtifact{{
				ID: "legacy", Name: "legacy", BlobKey: "runs/r1/artifacts/art_3.zip", SHA256: "sha-legacy", SizeBytes: 33,
			}},
		},
		{
			name: "empty name falls back to blob key and keeps metadata",
			refs: []model.ArtifactRef{{
				Name: " ", Type: "file", RelPath: "logs/out.log", BlobKey: "blob-only",
			}},
			want: []nibartifact.PublishedArtifact{{
				ID: "blob-only", Name: "blob-only", Type: "file", RelPath: "logs/out.log", BlobKey: "blob-only",
			}},
		},
		{
			name: "empty name and blob key are skipped",
			refs: []model.ArtifactRef{{Name: " ", BlobKey: " ", Type: "file", RelPath: "dist/base"}},
			want: []nibartifact.PublishedArtifact{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := PublishedArtifactsFromRefs(tc.refs)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestIssue114_AdversarialAdoptionPersistsArtifactMetadata(t *testing.T) {
	t.Parallel()
	const runID = "run-issue114-adopt"
	now := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	taskID := nibTaskID(runID, "worker.w1", NibTaskRoleWorker, 1)
	cur := persistedRunState{
		RunID: runID, Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
				Status: StatusRunning, CurrentEpoch: 1, TaskID: taskID, Generation: 1,
				IssuedAt: now.Add(-time.Minute),
			},
		},
	}
	rec := cur.Nodes["worker.w1"]
	ad := nibTerminalAdoption{
		RunID: runID, NodeAddr: "worker.w1", TaskID: taskID, Generation: 1, Attempt: 1,
		Status: model.TaskStatusSucceeded, FinishedAt: now,
		ArtifactRefs: []model.ArtifactRef{
			{
				Name: "report", Type: "file", RelPath: "dist/report.html",
				BlobKey: "g1-a1/runs/run/artifacts/art_1.zip", Digest: "digest-1", SizeBytes: 5,
			},
			{
				Name: "site", Type: "directory", RelPath: "dist/site",
				BlobKey: "g1-a1/runs/run/artifacts/art_2.zip", Digest: "digest-2", SizeBytes: 9,
			},
		},
	}
	applyNibTerminalAdoptionLocked(&cur, rec, ad)
	require.Len(t, rec.Artifacts, 2)
	require.Len(t, cur.PublishedArtifacts, 2)
	for _, want := range []struct {
		id, typ, rel, blob, sha string
		size                    int64
	}{
		{"report", "file", "dist/report.html", "g1-a1/runs/run/artifacts/art_1.zip", "digest-1", 5},
		{"site", "directory", "dist/site", "g1-a1/runs/run/artifacts/art_2.zip", "digest-2", 9},
	} {
		nodeArt := findPublishedArtifact(rec.Artifacts, want.id)
		require.NotNil(t, nodeArt, want.id)
		require.Equal(t, want.typ, nodeArt.Type)
		require.Equal(t, want.rel, nodeArt.RelPath)
		require.Equal(t, want.blob, nodeArt.BlobKey)
		require.Equal(t, want.sha, nodeArt.SHA256)
		require.Equal(t, want.size, nodeArt.SizeBytes)

		runArt, ok := cur.PublishedArtifacts[want.id]
		require.True(t, ok, want.id)
		require.Equal(t, want.typ, runArt.Type)
		require.Equal(t, want.rel, runArt.RelPath)
		require.Equal(t, want.blob, runArt.BlobKey)
		require.Equal(t, want.sha, runArt.SHA256)
		require.Equal(t, want.size, runArt.SizeBytes)
	}
}

func findPublishedArtifact(arts []nibartifact.PublishedArtifact, id string) *nibartifact.PublishedArtifact {
	for i := range arts {
		if arts[i].ID == id {
			return &arts[i]
		}
	}
	return nil
}
