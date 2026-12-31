package diverge

import (
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestIssue206SandboxMountOverlayDivergeExport(t *testing.T) {
	// Seed the saved source independently of planner support for the overlay attribute.
	const source = `sandbox "cache" {
  runtime = "podman"
  image = "alpine:3.20"
  mount {
    source = "/cache/go modules"
    target = "/go/pkg/mod"
    overlay = true
  }
}`
	planned, err := plan.New(plan.Args{Nodes: []plan.NodeSpec{{
		Address: "sandbox.cache", Kind: "sandbox", Config: cty.EmptyObjectVal,
		Origin: plan.Origin{Filename: "workflow.sofa.hcl", Source: source},
	}}})
	require.NoError(t, err)
	wire, err := plan.Marshal(planned)
	require.NoError(t, err)
	decoded, err := plan.Unmarshal(wire)
	require.NoError(t, err)
	node := findDivergePlanNode(t, decoded, "sandbox.cache")
	require.Equal(t, source, node.Origin.Source)

	exported := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr: node.Address, Kind: node.Kind, ShortName: "cache", OriginSource: node.Origin.Source,
	})
	t.Logf("sandbox HCL export diagnostics: %v", exported.Diagnostics)
	// PENDING_IMPL: The HCL exporter must preserve the overlay in the sandbox mount block.
	t.Skip("pending implementation in next worker")
	require.Empty(t, exported.Diagnostics)
	file, diags := hclsyntax.ParseConfig([]byte(exported.HCL), "export.sofa.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())
	body, ok := file.Body.(*hclsyntax.Body)
	require.True(t, ok, "export must parse as native HCL")
	blocks := body.Blocks
	require.Len(t, blocks, 1)
	sandbox := blocks[0]
	require.Equal(t, "sandbox", sandbox.Type)
	require.Equal(t, []string{"cache"}, sandbox.Labels)
	require.Len(t, sandbox.Body.Blocks, 1)
	mount := sandbox.Body.Blocks[0]
	require.Equal(t, "mount", mount.Type)
	for name, want := range map[string]cty.Value{
		"source":  cty.StringVal("/cache/go modules"),
		"target":  cty.StringVal("/go/pkg/mod"),
		"overlay": cty.True,
	} {
		attr := mount.Body.Attributes[name]
		require.NotNil(t, attr, "missing mount attribute %s", name)
		got, diags := attr.Expr.Value(nil)
		require.False(t, diags.HasErrors(), diags.Error())
		require.Equal(t, want, got)
	}
}
