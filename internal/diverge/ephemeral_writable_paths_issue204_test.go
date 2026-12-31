package diverge

import (
	"testing"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestIssue204DivergeSelfAndHCLOverridePreserveEphemeralPaths(t *testing.T) {
	cfg := &workerspec.Config{}
	self := buildSelfValue("worker", "implement", cfg, nil, nil, cty.NilVal)
	require.False(t, self.IsNull(), "real diverge self evaluation fixture must be initialized")
	t.Skip("pending implementation in next worker: PENDING_IMPL: self.* and diverge HCL export/override preserve ephemeral_writable_paths, including nil versus empty")
}
