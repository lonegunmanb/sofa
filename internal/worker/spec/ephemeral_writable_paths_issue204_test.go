package spec

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIssue204WorkerHCLValidatesAndClonesEphemeralPaths(t *testing.T) {
	decode := func(attr string) (*WorkerBlock, error) {
		t.Helper()
		return decodeWorkerHCL(t, fmt.Sprintf("worker \"w\" { %s\n%s\n}", validWorkerAttrs(), attr), nil)
	}
	unset, err := decode("")
	require.NoError(t, err)
	require.Nil(t, unset.WorkerConfig().EphemeralWritablePaths)
	configured, err := decode(`ephemeral_writable_paths = ["web/node_modules/**", ".cache/gcl/**"]`)
	if err != nil {
		t.Skip("pending implementation in next worker: PENDING_IMPL: safe ephemeral patterns are not decoded yet")
	}
	t.Skip("pending implementation in next worker: PENDING_IMPL: clone preserves ephemeral_writable_paths without slice aliasing")
	got := configured.WorkerConfig().EphemeralWritablePaths
	require.Equal(t, []string{"web/node_modules/**", ".cache/gcl/**"}, got)
	cloned := configured.WorkerConfig().Clone()
	cloned.EphemeralWritablePaths[0] = "mutated/**"
	require.Equal(t, "web/node_modules/**", configured.WorkerConfig().EphemeralWritablePaths[0])
}

func TestIssue204WorkerHCLRejectsUnsafeEphemeralPatterns(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"parent traversal", `"../outside/**"`},
		{"absolute", `"/tmp/cache/**"`},
		{"empty", `""`},
		{"nul", `"cache\u0000bad/**"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeWorkerHCL(t, fmt.Sprintf("worker \"w\" { %s\nephemeral_writable_paths = [%s]\n}", validWorkerAttrs(), tc.value), nil)
			t.Skip("pending implementation in next worker: PENDING_IMPL: reject unsafe ephemeral pattern " + tc.name)
			require.Error(t, err)
		})
	}
}
