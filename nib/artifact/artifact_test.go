package artifact_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestArtifactSpecPathsAndAliases(t *testing.T) {
	spec := artifact.ArtifactSpec{Name: "plan", Type: "file", Path: "docs/plan.md"}
	// historical pins that artifact.Artifact remains a usable alias of artifact.ArtifactSpec.
	historical := artifact.Artifact(spec)
	assert.Equal(t, spec, historical)
	assert.Equal(t, "/.sofa/artifacts/docs/plan.md", spec.ContainerPath())
	assert.Equal(t, ".sofa/artifacts/docs/plan.md", spec.HostPath())
	assert.Equal(t, ".sofa/artifacts/docs/plan.md", spec.ArtifactPath(true))
	assert.Equal(t, "/.sofa/artifacts/docs/plan.md", spec.ArtifactPath(false))

	imported := artifact.ImportSpec{Name: "bundle"}
	assert.Equal(t, "/.sofa/imports/bundle", imported.ContainerPath())
	assert.Equal(t, ".sofa/imports/bundle", imported.HostPath())
	assert.Equal(t, "nested/tree", artifact.EffectiveImportRelPath(artifact.ImportSpec{Name: "x", Path: "nested/tree"}))

	require.NoError(t, artifact.ValidateSafeLabel("safe", "artifact", true))
	require.Error(t, artifact.ValidateSafeLabel("../escape", "artifact", true))
}

func TestImportSpecJSONRoundTripPreservesCtySources(t *testing.T) {
	src := cty.ListVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
		"id":   cty.StringVal("art_1"),
		"name": cty.StringVal("plan"),
		"kind": cty.StringVal("artifact"),
	})})
	in := artifact.ImportSpec{Name: "imported", Desc: "upstream", Path: "inputs", Sources: src}

	data, err := json.Marshal(in)
	require.NoError(t, err)
	var out artifact.ImportSpec
	require.NoError(t, json.Unmarshal(data, &out))
	assert.Equal(t, in.Name, out.Name)
	assert.Equal(t, in.Desc, out.Desc)
	assert.Equal(t, in.Path, out.Path)
	assert.True(t, in.Sources.RawEquals(out.Sources))
}

func TestArtifactValidateAndCrossMachineServiceRoundTrip(t *testing.T) {
	ctx := context.Background()
	store, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)

	machineA := filepath.Join(t.TempDir(), "a")
	artifactsDir := filepath.Join(machineA, "artifacts")
	require.NoError(t, os.MkdirAll(filepath.Join(artifactsDir, "docs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(artifactsDir, "docs", "plan.md"), []byte("plan\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(artifactsDir, "dist"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(artifactsDir, "dist", "out.bin"), []byte{1, 2, 3}, 0o644))

	decls := []artifact.Artifact{
		{Name: "plan", Type: "file", Path: "docs/plan.md", Required: true, NonEmpty: true},
		{Name: "dist", Type: "directory", Path: "dist", Required: true, NonEmpty: true},
	}
	valid, issues, err := artifact.Validate(artifactsDir, decls)
	require.NoError(t, err)
	assert.Empty(t, issues)

	svc := artifact.NewService(store, artifact.ServiceOptions{CacheDir: filepath.Join(t.TempDir(), "cache")})
	published, err := svc.Publish(ctx, "run-182", artifactsDir, valid)
	require.NoError(t, err)
	require.Len(t, published, 2)
	assert.Equal(t, "/.sofa/artifacts/docs/plan.md", published[0].ContainerPath)

	require.NoError(t, os.RemoveAll(machineA))
	importsDir := filepath.Join(t.TempDir(), "imports")
	require.NoError(t, svc.StageImports(ctx, importsDir, []artifact.ImportRequest{
		{Name: "plan", RelPath: "inputs/plan.md", Sources: []artifact.ImportSource{{Artifact: published[0]}}},
		{Name: "dist", RelPath: "design", Sources: []artifact.ImportSource{{Artifact: published[1]}}},
	}))

	plan, err := os.ReadFile(filepath.Join(importsDir, "inputs", "plan.md"))
	require.NoError(t, err)
	assert.Equal(t, "plan\n", string(plan))
	out, err := os.ReadFile(filepath.Join(importsDir, "design", "out.bin"))
	require.NoError(t, err)
	assert.Equal(t, []byte{1, 2, 3}, out)

	missing, issues, err := artifact.Validate(filepath.Join(t.TempDir(), "missing"), []artifact.Artifact{
		{Name: "required", Type: "file", Path: "out.txt", Required: true},
	})
	require.NoError(t, err)
	assert.Empty(t, missing)
	require.Len(t, issues, 1)
	assert.Equal(t, "artifact_missing", issues[0].Code)
}
