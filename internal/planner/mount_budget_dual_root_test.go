package planner

import (
	"path/filepath"
	"testing"

	arbitratorspec "github.com/lonegunmanb/sofa/internal/arbitrator/spec"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func plannedHarnessRef(address string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal(address)})
}

func plannedDuoReviewArbitrator(expert1Harness, expert2Harness string) *arbitratorspec.ArbitratorConfig {
	return &arbitratorspec.ArbitratorConfig{
		DuoReview: &arbitratorspec.DuoReviewConfig{
			Expert1: arbitratorspec.ExpertConfig{
				Harness: plannedHarnessRef(expert1Harness),
				Model:   "model-expert1",
			},
			Expert2: arbitratorspec.ExpertConfig{
				Harness: plannedHarnessRef(expert2Harness),
				Model:   "model-expert2",
			},
		},
	}
}

func TestPlannedWorkerMountBudgetOptionsDistinctHarnesses(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		config  workerspec.Config
		sandbox sandboxspec.SandboxConfig
		want    sandboxspec.DualRootMountBudgetOptions
	}{
		{
			name:   "single harness",
			config: workerspec.Config{Harness: plannedHarnessRef("harness.local")},
			want:   sandboxspec.DualRootMountBudgetOptions{DistinctHarnesses: 1},
		},
		{
			name:   "missing harness defaults to one",
			config: workerspec.Config{},
			want:   sandboxspec.DualRootMountBudgetOptions{DistinctHarnesses: 1},
		},
		{
			name: "heterogeneous qc",
			config: workerspec.Config{
				Harness: plannedHarnessRef("harness.local"),
				QC:      &workerspec.QCConfig{Harness: plannedHarnessRef("harness.alt")},
			},
			want: sandboxspec.DualRootMountBudgetOptions{DistinctHarnesses: 2},
		},
		{
			name: "duo review with three distinct harnesses",
			config: workerspec.Config{
				Harness: plannedHarnessRef("harness.work"),
				QC: &workerspec.QCConfig{
					Harness:          plannedHarnessRef("harness.work"),
					ArbitratorConfig: plannedDuoReviewArbitrator("harness.expert1", "harness.expert2"),
				},
			},
			want: sandboxspec.DualRootMountBudgetOptions{DistinctHarnesses: 3},
		},
		{
			name: "duo review with four distinct harnesses",
			config: workerspec.Config{
				Harness: plannedHarnessRef("harness.work"),
				QC: &workerspec.QCConfig{
					Harness:          plannedHarnessRef("harness.qc"),
					ArbitratorConfig: plannedDuoReviewArbitrator("harness.expert1", "harness.expert2"),
				},
			},
			want: sandboxspec.DualRootMountBudgetOptions{DistinctHarnesses: 4},
		},
		{
			name: "duo review dedups same harness with different models",
			config: workerspec.Config{
				Harness: plannedHarnessRef("harness.local"),
				QC: &workerspec.QCConfig{
					Harness:          plannedHarnessRef("harness.local"),
					ArbitratorConfig: plannedDuoReviewArbitrator("harness.local", "harness.local"),
				},
			},
			want: sandboxspec.DualRootMountBudgetOptions{DistinctHarnesses: 1},
		},
		{
			name:    "container nesting flag",
			config:  workerspec.Config{Harness: plannedHarnessRef("harness.local")},
			sandbox: sandboxspec.SandboxConfig{ContainerNesting: &sandboxspec.ContainerNestingSpec{}},
			want:    sandboxspec.DualRootMountBudgetOptions{DistinctHarnesses: 1, HasContainerNesting: true},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := &SofaConfig{}
			got := cfg.plannedWorkerMountBudgetOptions(tc.config, tc.sandbox)
			assert.Equal(t, tc.want, got)
			assert.False(t, got.HasLLMProxy)
		})
	}
}

func TestPlannedWorkerMountBudgetOptionsFallsBackToLookupArbitrator(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "main.sofa.hcl"), qcArbitratorRoots+qcArbitratorBlock+qcArbitratorWorker)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())

	workers := cfg.plannedSandboxWorkers()
	require.Len(t, workers, 1)
	workerConfig := workers[0].config
	require.NotNil(t, workerConfig.QC)
	require.NotNil(t, workerConfig.QC.ArbitratorConfig)

	sandboxBlock, _, ok := cfg.boundSandboxBlock(workerConfig)
	require.True(t, ok)
	sandbox := sandboxBlock.SandboxConfig()
	inline := cfg.plannedWorkerMountBudgetOptions(workerConfig, sandbox)
	assert.Equal(t, 2, inline.DistinctHarnesses)

	workerConfig.QC.ArbitratorConfig = nil
	fallback := cfg.plannedWorkerMountBudgetOptions(workerConfig, sandbox)
	assert.Equal(t, inline, fallback)
}
