package runner

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

func TestIssue114_Adversarial(t *testing.T) {
	t.Parallel()
	scope := attemptScope{generation: 2, attempt: 1, runID: "run-1", nodeAddr: "worker.w1"}
	digest := strings.Repeat("a", 64)

	tests := []struct {
		name  string
		items []artifact.PublishedArtifact
		want  []model.ArtifactRef
	}{
		{
			name: "positive file artifact preserves type and rel_path",
			items: []artifact.PublishedArtifact{{
				Name: "report", Type: "file", RelPath: "dist/report.html",
				BlobKey: "runs/run-1/artifacts/art_1.zip", SHA256: digest, SizeBytes: 512,
			}},
			want: []model.ArtifactRef{{
				Name: "report", Type: "file", RelPath: "dist/report.html",
				BlobKey: "g2-a1/runs/run-1/artifacts/art_1.zip", Digest: digest, SizeBytes: 512,
			}},
		},
		{
			name: "positive directory artifact preserves type and rel_path",
			items: []artifact.PublishedArtifact{{
				Name: "site", Type: "directory", RelPath: "site",
				BlobKey: "g2-a1/runs/run-1/artifacts/art_2.zip", SHA256: digest, SizeBytes: 1024,
			}},
			want: []model.ArtifactRef{{
				Name: "site", Type: "directory", RelPath: "site",
				BlobKey: "g2-a1/runs/run-1/artifacts/art_2.zip", Digest: digest, SizeBytes: 1024,
			}},
		},
		{
			name:  "backward-compatible legacy item keeps empty metadata",
			items: []artifact.PublishedArtifact{{Name: "legacy", BlobKey: "g2-a1/runs/legacy.zip"}},
			want:  []model.ArtifactRef{{Name: "legacy", BlobKey: "g2-a1/runs/legacy.zip"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := appendPublicationRefs(nil, scope, tc.items)
			require.Equal(t, tc.want, got)

			raw, err := json.Marshal(got)
			require.NoError(t, err)
			if tc.want[0].Type == "" {
				require.NotContains(t, string(raw), `"type"`)
				require.NotContains(t, string(raw), `"rel_path"`)
			} else {
				require.Contains(t, string(raw), `"type":"`+tc.want[0].Type+`"`)
				require.Contains(t, string(raw), `"rel_path":"`+tc.want[0].RelPath+`"`)
			}
		})
	}
}

func TestIssue114_AdversarialMapDedupePreservesMetadata(t *testing.T) {
	t.Parallel()
	scope := attemptScope{generation: 3, attempt: 2, runID: "run-2", nodeAddr: "worker.w2"}
	primary := []artifact.PublishedArtifact{{
		Name: "site", Type: "directory", RelPath: "dist/site",
		BlobKey: "runs/run-2/artifacts/art_1.zip", SHA256: "sha-primary", SizeBytes: 10,
	}}
	fallback := []artifact.PublishedArtifact{
		{
			Name: "site", Type: "directory", RelPath: "dist/site",
			BlobKey: "runs/run-2/artifacts/art_1.zip", SHA256: "sha-primary", SizeBytes: 10,
		},
		{
			Name: "log", Type: "file", RelPath: "logs/build.txt",
			BlobKey: "runs/run-2/artifacts/art_2.zip", SHA256: "sha-fallback", SizeBytes: 20,
		},
	}
	refs := mapWorkerArtifacts(scope, primary, fallback)
	require.Len(t, refs, 2)
	require.Equal(t, "directory", refs[0].Type)
	require.Equal(t, "dist/site", refs[0].RelPath)
	require.Equal(t, "g3-a2/runs/run-2/artifacts/art_1.zip", refs[0].BlobKey)
	require.Equal(t, "file", refs[1].Type)
	require.Equal(t, "logs/build.txt", refs[1].RelPath)
}
