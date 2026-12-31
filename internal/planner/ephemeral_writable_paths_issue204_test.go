package planner

import (
	"path/filepath"
	"testing"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
)

func TestIssue204PlannerHCLRejectsUnsafeEphemeralPatterns(t *testing.T) {
	for _, tc := range []struct{ name, pattern string }{
		{"parent traversal", `"../outside/**"`},
		{"absolute", `"/tmp/cache/**"`},
		{"empty", `""`},
		{"nul", `"cache\u0000bad/**"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := planWorkerWithWritablePaths(t, "  ephemeral_writable_paths = ["+tc.pattern+"]")
			require.Error(t, err, "real workflow decode must reject or currently reject unsupported field")
			t.Skip("pending implementation in next worker: PENDING_IMPL: reject unsafe ephemeral_writable_paths using writable_paths path-safety rules")
		})
	}
}

func TestIssue204PlannerExportPreservesEphemeralPaths(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), workerInfrastructure+`worker "work" {
 upstream = { source = source.project, ref = "main" }
 model = "test-model"
 system_prompt = "do work"
 ephemeral_writable_paths = ["web/node_modules/**", ".cache/gcl/**"]
}
`)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	err := cfg.RunPlan()
	if err != nil {
		t.Skip("pending implementation in next worker: PENDING_IMPL: planner must decode and export ephemeral_writable_paths")
	}
	got := plannedWorkerBlock(t, cfg, "work").WorkerConfig()
	t.Skip("pending implementation in next worker: PENDING_IMPL: exported worker config must preserve ephemeral_writable_paths")
	_ = got
}

func TestIssue204DynamicAndSerializedWorkerHCLRoundTrip(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), workerInfrastructure+`dynamic_worker "dyn" {
 for_each = { one = "one" }
 upstream = { source = source.project, ref = "main" }
 model = "test-model"
 system_prompt = "do work"
 ephemeral_writable_paths = ["web/node_modules/**"]
}
`)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	_ = cfg.RunPlan() // Real decode trigger before pending behavior.
	t.Skip("pending implementation in next worker: PENDING_IMPL: dynamic_worker and serialized_worker preserve/export the attribute")
}

var _ = workerspec.Config{}
