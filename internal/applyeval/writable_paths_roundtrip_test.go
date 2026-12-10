package applyeval_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/plan"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const writablePathsRoundtripInfra = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}
`

// workspaceWithGit returns a host workspace carrying a .git directory so the
// whole-workspace branch of ComputeWorkspaceMounts also emits the read-only .git mount.
func workspaceWithGit(t *testing.T) string {
	t.Helper()
	workspace := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o700))
	return workspace
}

func loadRoundtripPlan(t *testing.T, rootDir, archivePath, extractDir string) *plan.Plan {
	t.Helper()
	planned := compileTestPlan(t, rootDir)
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{ConfigDir: rootDir}))
	loaded, err := plan.LoadArchive(archivePath, extractDir, plan.LoadArchiveOptions{})
	require.NoError(t, err)
	return loaded.Plan
}

// TestWorkerWritablePathsNilVsEmptySurvivesPlanApplyRoundTrip pins Issue #47: an omitted
// writable_paths must stay nil (whole workspace writable) through .sofaplan serialization and
// apply-time worker evaluation, while an explicit empty list must stay non-nil empty (read-only).
func TestWorkerWritablePathsNilVsEmptySurvivesPlanApplyRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		hcl         string
		wantNil     bool
		wantMounted bool
	}{
		{name: "omitted stays nil", hcl: "", wantNil: true, wantMounted: true},
		{name: "explicit empty stays non-nil empty", hcl: "  writable_paths = []", wantNil: false, wantMounted: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rootDir := t.TempDir()
			archivePath := filepath.Join(t.TempDir(), "writable-paths.sofaplan")
			extractDir := t.TempDir()
			writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), writablePathsRoundtripInfra+`
worker "work" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "do work"
`+tc.hcl+`
}
`)

			planned := loadRoundtripPlan(t, rootDir, archivePath, extractDir)
			cfg, err := applyeval.EvalReadyWorker(
				&hcl.EvalContext{},
				nodeByAddress(t, planned, "worker.work"),
				applyeval.WithPlan(planned),
			)
			require.NoError(t, err)

			if tc.wantNil {
				require.Nil(t, cfg.WritablePaths, "omitted writable_paths must decode back to nil")
			} else {
				require.NotNil(t, cfg.WritablePaths, "explicit empty writable_paths must decode back to a non-nil empty slice")
				require.Empty(t, cfg.WritablePaths)
			}

			workspace := workspaceWithGit(t)
			mounts, err := sandboxruntime.ComputeWorkspaceMounts(workspace, false, cfg.WritablePaths)
			require.NoError(t, err)
			if tc.wantMounted {
				require.Len(t, mounts, 2, "nil writable_paths must mount the whole workspace rw plus a ro .git")
				assert.Equal(t, sandboxruntime.BindMount{Source: workspace, Target: "/workspace", ReadOnly: false}, mounts[0])
				assert.Equal(t, sandboxruntime.BindMount{Source: filepath.Join(workspace, ".git"), Target: "/workspace/.git", ReadOnly: true}, mounts[1])
				return
			}
			assert.Equal(t, []sandboxruntime.BindMount{
				{Source: workspace, Target: "/workspace", ReadOnly: true},
			}, mounts, "explicit empty writable_paths must mount a read-only workspace")
		})
	}
}

// TestDynamicWorkerWritablePathsNilVsEmptySurvivesPlanApplyRoundTrip keeps the same tri-state
// contract for planned dynamic_worker elements.
func TestDynamicWorkerWritablePathsNilVsEmptySurvivesPlanApplyRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		hcl     string
		wantNil bool
	}{
		{name: "omitted stays nil", hcl: "", wantNil: true},
		{name: "explicit empty stays non-nil empty", hcl: "      writable_paths = []", wantNil: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rootDir := t.TempDir()
			archivePath := filepath.Join(t.TempDir(), "writable-paths-dynamic.sofaplan")
			extractDir := t.TempDir()
			writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), writablePathsRoundtripInfra+`
dynamic_worker "fanout" {
  workers = [
    {
      name          = "one"
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "do work"
`+tc.hcl+`
    },
  ]
}
`)

			planned := loadRoundtripPlan(t, rootDir, archivePath, extractDir)
			ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
				Sources: map[string]applyeval.SourceRuntimeState{
					"source.project": {CommitSHA: "1111111111111111111111111111111111111111"},
				},
			}, applyeval.WithBaseDir(extractDir))
			require.NoError(t, err)

			items, err := applyeval.EvalDynamicWorkerList(
				ctx,
				nodeByAddress(t, planned, "dynamic_worker.fanout"),
				workerspec.ResolveInheritedWorkerDefaults(ctx),
				applyeval.WithPlan(planned),
			)
			require.NoError(t, err)
			require.Len(t, items, 1)

			if tc.wantNil {
				require.Nil(t, items[0].Config.WritablePaths, "omitted writable_paths must decode back to nil")
				return
			}
			require.NotNil(t, items[0].Config.WritablePaths, "explicit empty writable_paths must decode back to a non-nil empty slice")
			require.Empty(t, items[0].Config.WritablePaths)
		})
	}
}
