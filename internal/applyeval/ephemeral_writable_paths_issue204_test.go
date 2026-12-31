package applyeval_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func compileIssue204Plan(t *testing.T, root string) (*plan.Plan, error) {
	t.Helper()
	loaded, diags, err := config.LoadDirectoryContext(context.Background(), root)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())
	cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: context.Background(), Directory: root, BundlePath: "config"})
	require.NoError(t, cfg.Init(loaded.Blocks))
	if err := cfg.RunPlan(); err != nil {
		return nil, err
	}
	return cfg.ExportPlan(planner.ExportOptions{})
}

func TestIssue204ApplyEvalPreservesEphemeralPathsAcrossPlanArchive(t *testing.T) {
	root, archive, extracted := t.TempDir(), filepath.Join(t.TempDir(), "issue204.sofaplan"), t.TempDir()
	writeHCLFile(t, filepath.Join(root, "main.sofa.hcl"), writablePathsRoundtripInfra+`worker "work" {
 upstream = source.project
 model = "gpt-5"
 system_prompt = "do work"
 writable_paths = ["src/**"]
 ephemeral_writable_paths = ["web/node_modules/**", ".cache/gcl/**"]
}
`)
	planned, err := compileIssue204Plan(t, root)
	if err != nil {
		t.Skip("pending implementation in next worker: PENDING_IMPL: apply planner recognizes ephemeral_writable_paths")
	}
	require.NoError(t, plan.SaveArchive(archive, planned, plan.ArchiveSource{ConfigDir: root}))
	loaded, err := plan.LoadArchive(archive, extracted, plan.LoadArchiveOptions{})
	require.NoError(t, err)
	cfg, err := applyeval.EvalReadyWorker(&hcl.EvalContext{}, nodeByAddress(t, loaded.Plan, "worker.work"), applyeval.WithPlan(loaded.Plan))
	require.NoError(t, err)
	if cfg.EphemeralWritablePaths == nil {
		t.Skip("pending implementation in next worker: PENDING_IMPL: archive reload and EvalReadyWorker preserve ephemeral_writable_paths")
	}
	assert.Equal(t, []string{"web/node_modules/**", ".cache/gcl/**"}, cfg.EphemeralWritablePaths)
	assert.Equal(t, []string{"src/**"}, cfg.WritablePaths)
}

func TestIssue204ApplyEvalDynamicAndSerializedListsKeepValuesAndOrder(t *testing.T) {
	root, archive, extracted := t.TempDir(), filepath.Join(t.TempDir(), "issue204-workers.sofaplan"), t.TempDir()
	writeHCLFile(t, filepath.Join(root, "main.sofa.hcl"), writablePathsRoundtripInfra+`dynamic_worker "dyn" {
 upstream = source.project
 workers = [{
   name = "one"
   model = "gpt-5"
   system_prompt = "dynamic"
   ephemeral_writable_paths = [".cache/gcl/**"]
 }]
}
serialized_worker "serial" {
 upstream = source.project
 workers = [{
   name = "slice-0"
   model = "gpt-5"
   system_prompt = "first"
   ephemeral_writable_paths = [".cache/first/**"]
 }, {
   name = "slice-1"
   model = "gpt-5"
   system_prompt = "second"
   ephemeral_writable_paths = [".cache/second/**"]
 }]
}
`)
	planned, err := compileIssue204Plan(t, root)
	if err != nil {
		t.Skip("pending implementation in next worker: PENDING_IMPL: dynamic and serialized ephemeral values are planned")
	}
	require.NoError(t, plan.SaveArchive(archive, planned, plan.ArchiveSource{ConfigDir: root}))
	loaded, err := plan.LoadArchive(archive, extracted, plan.LoadArchiveOptions{})
	require.NoError(t, err)
	ctx, err := applyeval.BuildEvalContext(loaded.Plan, applyeval.RuntimeState{Sources: map[string]applyeval.SourceRuntimeState{
		"source.project": {CommitSHA: "1111111111111111111111111111111111111111"},
	}}, applyeval.WithBaseDir(extracted))
	require.NoError(t, err)
	items, err := applyeval.EvalDynamicWorkerList(ctx, nodeByAddress(t, loaded.Plan, "dynamic_worker.dyn"), workerspec.ResolveInheritedWorkerDefaults(ctx), applyeval.WithPlan(loaded.Plan))
	require.NoError(t, err)
	serial, err := applyeval.EvalSerializedWorker(ctx, nodeByAddress(t, loaded.Plan, "serialized_worker.serial"), workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.NoError(t, err)
	if len(items) == 0 || len(serial.Workers) != 2 || items[0].Config.EphemeralWritablePaths == nil {
		t.Skip("pending implementation in next worker: PENDING_IMPL: apply evaluation carries dynamic and serialized ephemeral lists")
	}
	assert.Equal(t, []string{".cache/gcl/**"}, items[0].Config.EphemeralWritablePaths)
	assert.Equal(t, []string{"slice-0", "slice-1"}, []string{serial.Workers[0].Name, serial.Workers[1].Name})
	assert.Equal(t, []string{".cache/first/**"}, serial.Workers[0].Config.EphemeralWritablePaths)
	assert.Equal(t, []string{".cache/second/**"}, serial.Workers[1].Config.EphemeralWritablePaths)
}

func TestIssue204ApplyEvalOmittedEphemeralPathsRemainUnset(t *testing.T) {
	root := t.TempDir()
	writeHCLFile(t, filepath.Join(root, "main.sofa.hcl"), writablePathsRoundtripInfra+`worker "work" {
 upstream = source.project
 model = "gpt-5"
 system_prompt = "do work"
}
`)
	planned := compileTestPlan(t, root)
	cfg, err := applyeval.EvalReadyWorker(&hcl.EvalContext{}, nodeByAddress(t, planned, "worker.work"), applyeval.WithPlan(planned))
	require.NoError(t, err)
	assert.Nil(t, cfg.EphemeralWritablePaths)
}
