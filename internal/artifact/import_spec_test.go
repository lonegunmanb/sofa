package artifact_test

import (
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestImportSpecPathsAndAliases(t *testing.T) {
	imported := artifact.ImportSpec{Name: "bundle"}
	assert.Equal(t, "/.sofa/ro/imports/bundle", imported.ContainerPath())
	assert.Equal(t, ".sofa/imports/bundle", imported.HostPath())
	assert.Equal(t, "nested/tree", artifact.EffectiveImportRelPath(artifact.ImportSpec{Name: "x", Path: "nested/tree"}))

	historical := artifact.ImportArtifact(imported)
	assert.Equal(t, imported, historical)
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

func TestImportSpecJSONRoundTripPreservesUnknownSources(t *testing.T) {
	src := cty.UnknownVal(cty.List(cty.String))
	in := artifact.ImportSpec{Name: "imported", Sources: src}

	data, err := json.Marshal(in)
	require.NoError(t, err)
	var out artifact.ImportSpec
	require.NoError(t, json.Unmarshal(data, &out))
	assert.True(t, out.Sources.IsKnown() == false)
	assert.True(t, in.Sources.Type().Equals(out.Sources.Type()))
}
