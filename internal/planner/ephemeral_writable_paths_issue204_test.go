package planner

import (
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/plan"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestIssue204PlannerHCLRejectsUnsafeEphemeralPatterns(t *testing.T) {
	// First prove the attribute is recognized by a known-good control. Unsupported-attribute
	// diagnostics must not be mistaken for path-safety validation.
	_, controlErr := planWorkerWithWritablePaths(t, `  ephemeral_writable_paths = ["web/node_modules/**"]`)
	require.NoError(t, controlErr)

	for _, tc := range []struct {
		name, pattern string
		want          string
	}{
		{"parent traversal", `"../outside/**"`, ".."},
		{"absolute", `"/tmp/cache/**"`, "absolute"},
		{"empty", `""`, "empty"},
		{"nul", `"cache\u0000bad/**"`, "NUL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := planWorkerWithWritablePaths(t, "  ephemeral_writable_paths = ["+tc.pattern+"]")
			require.Error(t, err, "unsafe configured entry must fail closed")
			assert.Contains(t, err.Error(), "ephemeral_writable_paths")
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestIssue204PlannerExportPreservesEphemeralPaths(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), workerInfrastructure+`worker "work" {
 upstream = { source = source.project, ref = "main" }
 model = "test-model"
 system_prompt = "do work"
 writable_paths = ["src/**"]
 ephemeral_writable_paths = ["web/node_modules/**", ".cache/gcl/**"]
}
`)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(ExportOptions{})
	require.NoError(t, err)
	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	reloaded, err := plan.Unmarshal(encoded)
	require.NoError(t, err)
	node := nodeByAddressIssue204(t, reloaded, "worker.work")
	require.True(t, node.Config.Type().HasAttribute("ephemeral_writable_paths"))
	got := node.Config.GetAttr("ephemeral_writable_paths")
	require.True(t, got.IsKnown())
	assert.Equal(t, []string{"web/node_modules/**", ".cache/gcl/**"}, ctyStringListIssue204(got))
	assert.Equal(t, []string{"src/**"}, plannedWorkerBlock(t, cfg, "work").WorkerConfig().WritablePaths)
}

func TestIssue204DynamicAndSerializedWorkerHCLRoundTrip(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), workerInfrastructure+`worker "work" {
 upstream = { source = source.project, ref = "main" }
 model = "test-model"
 system_prompt = "do work"
 ephemeral_writable_paths = ["web/node_modules/**"]
}

dynamic_worker "dyn" {
 workers = [{
   name = "one"
   upstream = source.project
   model = "test-model"
   system_prompt = "dynamic"
   ephemeral_writable_paths = [".cache/gcl/**"]
 }]
}

serialized_worker "serial" {
 upstream = { source = source.project, ref = "main" }
 workers = [{
   name = "slice-0"
   model = "test-model"
   system_prompt = "first"
   ephemeral_writable_paths = [".cache/first/**"]
 }, {
   name = "slice-1"
   model = "test-model"
   system_prompt = "second"
   ephemeral_writable_paths = [".cache/second/**"]
 }]
}
`)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())
	exported, err := cfg.ExportPlan(ExportOptions{})
	require.NoError(t, err)
	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	reloaded, err := plan.Unmarshal(encoded)
	require.NoError(t, err)
	for _, addr := range []string{"worker.work", "dynamic_worker.dyn", "serialized_worker.serial"} {
		node := nodeByAddressIssue204(t, reloaded, addr)
		if addr == "worker.work" {
			require.True(t, node.Config.Type().HasAttribute("ephemeral_writable_paths"))
			continue
		}
		workers := node.Config.GetAttr("workers")
		require.NotEmpty(t, workers.LengthInt())
		first := workers.Index(cty.NumberIntVal(0))
		require.True(t, first.Type().HasAttribute("ephemeral_writable_paths"), "node %s elements must preserve ephemeral_writable_paths", addr)
	}
}

func nodeByAddressIssue204(t *testing.T, p *plan.Plan, addr string) plan.NodeSpec {
	t.Helper()
	for _, n := range p.Nodes() {
		if n.Address == addr {
			return n
		}
	}
	t.Fatalf("node %q not found", addr)
	return plan.NodeSpec{}
}

func ctyStringListIssue204(v cty.Value) []string {
	out := make([]string, 0, v.LengthInt())
	for it := v.ElementIterator(); it.Next(); {
		_, value := it.Element()
		out = append(out, value.AsString())
	}
	return out
}

var _ = workerspec.Config{}
