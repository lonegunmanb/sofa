package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/require"
)

func TestStage301cRunnerArtifactServiceUsesSofaBrand(t *testing.T) {
	t.Parallel()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "report.txt"), []byte("report"), 0o600))
	r := &WorkerRunner{deps: WorkerRunnerDeps{BlobStore: store}}
	published, err := r.artifactService().Publish(t.Context(), "run-301c", dir, []artifact.Artifact{
		{Name: "report", Type: "file", Path: "report.txt"},
	})
	require.NoError(t, err)
	require.Len(t, published, 1)
	require.Equal(t, "/.sofa/rw/artifacts/report.txt", published[0].ContainerPath)
}

func TestStage301cSofaArtifactRepairPromptUsesConsistentPaths(t *testing.T) {
	t.Parallel()
	decl := artifact.Artifact{Name: "report", Type: "file", Path: "reports/x.txt", Required: true, NonEmpty: true}
	layouts := []struct {
		name   string
		layout promptPathLayout
	}{
		{"container", newPromptPathLayout("podman", "")},
		{"host", newPromptPathLayout(HostSandboxRuntime, "/host/ws")},
	}
	for _, layoutTC := range layouts {
		t.Run(layoutTC.name, func(t *testing.T) {
			require.NotEmpty(t, layoutTC.layout.artifactsRoot)
			for _, scenario := range []string{"blocked", "missing", "empty"} {
				t.Run(scenario, func(t *testing.T) {
					dir := stage301cArtifactScenarioDir(t, scenario)
					_, issues, err := artifact.ValidateWithOptions(dir, []artifact.Artifact{decl}, artifact.ValidationOptions{
						ArtifactsRoot: layoutTC.layout.artifactsRoot,
					})
					require.NoError(t, err)
					require.Len(t, issues, 1)
					prompt := formatArtifactIssuesPromptWithRoot(issues, layoutTC.layout.artifactsRoot)
					require.Contains(t, prompt, "under "+layoutTC.layout.artifactsRoot+" and resubmit")
					require.Contains(t, prompt, layoutTC.layout.artifactsRoot+"/reports/x.txt")
					if scenario == "blocked" {
						require.Contains(t, prompt, layoutTC.layout.artifactsRoot+"/reports")
					}
					require.NotContains(t, prompt, "/.nib")
				})
			}
		})
	}
}

func stage301cArtifactScenarioDir(t *testing.T, scenario string) string {
	t.Helper()
	dir := t.TempDir()
	switch scenario {
	case "blocked":
		require.NoError(t, os.WriteFile(filepath.Join(dir, "reports"), []byte("file, not directory"), 0o600))
	case "missing":
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "reports"), 0o700))
	case "empty":
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "reports"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "reports", "x.txt"), nil, 0o600))
	default:
		t.Fatalf("unknown scenario %q", scenario)
	}
	return dir
}
