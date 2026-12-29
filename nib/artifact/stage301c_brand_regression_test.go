package artifact_test

import (
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/brand"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStage301cPublishContainerPathFollowsConfiguredBrand(t *testing.T) {
	t.Parallel()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	dir := t.TempDir()
	decl := artifact.Artifact{Name: "report", Type: "file", Path: "report.txt", Required: true, NonEmpty: true}
	require.NoError(t, os.WriteFile(filepath.Join(dir, decl.Path), []byte("report"), 0o600))
	for _, tc := range []struct {
		name string
		opts artifact.ServiceOptions
		want string
	}{
		{"zero config uses nib default", artifact.ServiceOptions{}, "/.nib/rw/artifacts/report.txt"},
		{"explicit sofa", artifact.ServiceOptions{Brand: brand.DefaultSofa()}, "/.sofa/rw/artifacts/report.txt"},
		{"explicit custom root", artifact.ServiceOptions{Brand: brand.Config{ContainerRootDir: "/.custom/state"}}, "/.custom/state/rw/artifacts/report.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			published, err := artifact.NewService(store, tc.opts).Publish(t.Context(), "run-301c", dir, []artifact.Artifact{decl})
			require.NoError(t, err)
			require.Len(t, published, 1)
			assert.Equal(t, tc.want, published[0].ContainerPath)
			assert.Equal(t, decl.ContainerPathFor(tc.opts.Brand), published[0].ContainerPath)
		})
	}
}

func TestStage301cValidateDiagnosticsUseSingleProjectionRoot(t *testing.T) {
	t.Parallel()
	decl := artifact.Artifact{Name: "report", Type: "file", Path: "reports/x.txt", Required: true, NonEmpty: true}
	for _, tc := range []struct {
		name string
		opts artifact.ValidationOptions
		root string
	}{
		{"default nib", artifact.ValidationOptions{}, "/.nib/rw/artifacts"},
		{"explicit sofa", artifact.ValidationOptions{ArtifactsRoot: "/.sofa/rw/artifacts"}, "/.sofa/rw/artifacts"},
		{"explicit custom", artifact.ValidationOptions{ArtifactsRoot: "/.custom/state/rw/artifacts"}, "/.custom/state/rw/artifacts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("blocked parent", func(t *testing.T) {
				dir := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(dir, "reports"), []byte("file, not directory"), 0o600))
				_, issues, err := artifact.ValidateWithOptions(dir, []artifact.Artifact{decl}, tc.opts)
				require.NoError(t, err)
				require.Len(t, issues, 1)
				require.Equal(t, "artifact_path_blocked", issues[0].Code)
				require.NotNil(t, issues[0].Path)
				assert.Equal(t, tc.root+"/reports/x.txt", *issues[0].Path)
				assert.Contains(t, issues[0].Message, tc.root+"/reports")
				assertProjectionRootIsolation(t, issues[0].Message, tc.root)
			})
			t.Run("missing", func(t *testing.T) {
				dir := t.TempDir()
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "reports"), 0o700))
				_, issues, err := artifact.ValidateWithOptions(dir, []artifact.Artifact{decl}, tc.opts)
				require.NoError(t, err)
				require.Len(t, issues, 1)
				require.Equal(t, "artifact_missing", issues[0].Code)
				require.NotNil(t, issues[0].Path)
				assert.Equal(t, tc.root+"/reports/x.txt", *issues[0].Path)
			})
			t.Run("empty", func(t *testing.T) {
				dir := t.TempDir()
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "reports"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "reports", "x.txt"), nil, 0o600))
				_, issues, err := artifact.ValidateWithOptions(dir, []artifact.Artifact{decl}, tc.opts)
				require.NoError(t, err)
				require.Len(t, issues, 1)
				require.Equal(t, "artifact_empty", issues[0].Code)
				require.NotNil(t, issues[0].Path)
				assert.Equal(t, tc.root+"/reports/x.txt", *issues[0].Path)
			})
		})
	}
}

func assertProjectionRootIsolation(t *testing.T, message, selectedRoot string) {
	t.Helper()
	for _, other := range []string{"/.nib/rw/artifacts", "/.sofa/rw/artifacts"} {
		if other == selectedRoot {
			continue
		}
		assert.NotContains(t, message, other, "diagnostic must not leak a different root namespace")
	}
}

func TestStage301cHostPathForStaysWorkspaceRelative(t *testing.T) {
	t.Parallel()
	decl := artifact.ArtifactSpec{Path: "report.txt"}
	for _, root := range []string{"/.custom/state", "//.custom/state", "///.custom/state/"} {
		t.Run(root, func(t *testing.T) {
			cfg := brand.Config{ContainerRootDir: root}
			host := decl.HostPathFor(cfg)
			assert.False(t, path.IsAbs(host), "host path %q for root %q must be workspace-relative", host, root)
			assert.Equal(t, ".custom/state/artifacts/report.txt", host)
			assert.Equal(t, "/.custom/state/rw/artifacts/report.txt", decl.ContainerPathFor(cfg))
		})
	}
}
