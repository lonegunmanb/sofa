package planner

import (
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/zclconf/go-cty/cty"
)

func plannedHarnessRef(address string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal(address)})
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
