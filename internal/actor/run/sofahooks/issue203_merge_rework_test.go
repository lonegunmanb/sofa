package sofahooks

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/merge/spec"
	"github.com/stretchr/testify/require"
)

func TestIssue203_MergeReworkPolicyPreservesFiniteDefault(t *testing.T) {
	t.Parallel()

	policy := mergePolicyFromConfig(spec.Config{
		Name:          "integrate",
		MaxReworks:    3,
		MaxReworksSet: false,
	})

	require.Equal(t, 3, policy.MaxReworks)
	require.False(t, policy.MaxReworksSet)
}
