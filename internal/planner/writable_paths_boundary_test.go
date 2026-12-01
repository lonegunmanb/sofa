package planner

import (
	"path/filepath"
	"testing"

	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func planWorkerWithWritablePaths(t *testing.T, writablePathsHCL string) (*SofaConfig, error) {
	t.Helper()
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), workerInfrastructure+`
worker "work" {
  upstream  = { source = source.project, ref = "main" }
  model         = "test-model"
  system_prompt = "do work"
`+writablePathsHCL+`
}
`)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	return cfg, cfg.RunPlan()
}

func plannedWorkerBlock(t *testing.T, cfg *SofaConfig, name string) *workerspec.WorkerBlock {
	t.Helper()
	for _, vertex := range cfg.GetVertices() {
		if candidate, ok := vertex.(*workerspec.WorkerBlock); ok && candidate.Name() == name {
			return candidate
		}
	}
	t.Fatalf("worker %q not found in plan", name)
	return nil
}

// TestPlannedWorkerWritablePathsBoundaryMatchesSandboxMounts decodes a real workflow and feeds the
// decoded writable_paths into the sandbox mount validator, so the prompt contract and the trusted
// enforcement boundary cannot drift apart again.
func TestPlannedWorkerWritablePathsBoundaryMatchesSandboxMounts(t *testing.T) {
	t.Run("absent writable_paths keeps the workspace writable", func(t *testing.T) {
		cfg, err := planWorkerWithWritablePaths(t, "")
		require.NoError(t, err)

		writablePaths := plannedWorkerBlock(t, cfg, "work").WorkerConfig().WritablePaths
		require.Nil(t, writablePaths)

		workspace := t.TempDir()
		mounts, err := sandboxruntime.ComputeWorkspaceMounts(workspace, false, writablePaths)
		require.NoError(t, err)
		require.NotEmpty(t, mounts)
		assert.Equal(t, sandboxruntime.BindMount{Source: workspace, Target: "/workspace", ReadOnly: false}, mounts[0])
	})

	t.Run("explicit empty writable_paths mounts a read-only workspace", func(t *testing.T) {
		cfg, err := planWorkerWithWritablePaths(t, "  writable_paths = []")
		require.NoError(t, err)

		writablePaths := plannedWorkerBlock(t, cfg, "work").WorkerConfig().WritablePaths
		require.NotNil(t, writablePaths)
		require.Empty(t, writablePaths)

		workspace := t.TempDir()
		mounts, err := sandboxruntime.ComputeWorkspaceMounts(workspace, false, writablePaths)
		require.NoError(t, err)
		assert.Equal(t, []sandboxruntime.BindMount{
			{Source: workspace, Target: "/workspace", ReadOnly: true},
		}, mounts)
	})

	t.Run("blank writable_paths entries are rejected before a session can launch", func(t *testing.T) {
		for _, value := range []string{`[""]`, `["   "]`, `["docs/**", "\t"]`} {
			_, err := planWorkerWithWritablePaths(t, "  writable_paths = "+value)
			require.Error(t, err, value)
			assert.Contains(t, err.Error(), "writable_paths must not contain empty strings", value)
		}
	})
}
