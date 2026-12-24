package spec_test

import (
	"fmt"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue167_EffectiveWritablePathsCrossNerdctlMountBudget(t *testing.T) {
	t.Parallel()
	for _, runtimeName := range []string{sandboxspec.NerdctlRuntime, sandboxspec.KataRuntime, "gvisor"} {
		t.Run(runtimeName, func(t *testing.T) {
			t.Parallel()
			if runtimeName == "gvisor" {
				t.Skip("pending implementation in next worker")
			}
			initial := []string{"src/**"}
			const hostPathBytes = 120
			withGrant := func(count int) []string {
				paths := make([]string, count)
				for i := range paths {
					paths[i] = fmt.Sprintf("granted-%02d/file.txt", i)
				}
				return session.ComputeEffectiveWritablePaths(initial, paths)
			}
			require.NoError(t, sandboxspec.ValidateNerdctlMountBudget(runtimeName, nil, initial, hostPathBytes))
			for count := 1; count <= session.MaxWritablePathGrants; count++ {
				err := sandboxspec.ValidateNerdctlMountBudget(runtimeName, nil, withGrant(count), hostPathBytes)
				if err == nil {
					continue
				}
				var exceeded *sandboxspec.MountBudgetExceededError
				require.ErrorAs(t, err, &exceeded)
				assert.Equal(t, runtimeName, exceeded.Runtime)
				assert.Equal(t, count+1, exceeded.WritablePathCount)
				assert.Greater(t, exceeded.LabelBytes, sandboxspec.ContainerdMountLabelByteLimit)
				assert.Contains(t, err.Error(), "writable_paths")
				assert.Contains(t, err.Error(), `runtime = "docker"`)
				require.NoError(t, sandboxspec.ValidateNerdctlMountBudget(runtimeName, nil, withGrant(count-1), hostPathBytes))
				return
			}
			t.Fatal("grant expansion never exceeded the containerd label budget")
		})
	}
}
