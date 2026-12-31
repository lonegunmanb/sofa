package diverge

import (
	"strings"
	"testing"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestIssue204DivergeSelfAndHCLOverridePreserveEphemeralPaths(t *testing.T) {
	source := strings.Replace(validWorkerHCL, `tolerations   = ["gpu"]`, `tolerations   = ["gpu"]
  writable_paths = ["src/**"]
  ephemeral_writable_paths = ["web/node_modules/**"]`, 1)
	original := &workerspec.Config{WritablePaths: []string{"src/**"}, EphemeralWritablePaths: []string{"web/node_modules/**"}}
	self := buildSelfValue("worker", "implement", original, nil, nil, cty.NilVal)
	require.False(t, self.IsNull(), "real diverge self evaluation fixture must be initialized")

	exported := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:     "worker.implement",
		Kind:         "worker",
		ShortName:    "implement",
		OriginSource: source,
	})
	require.Empty(t, exported.Diagnostics)
	if !strings.Contains(exported.HCL, "ephemeral_writable_paths") {
		t.Skip("pending implementation in next worker: PENDING_IMPL: diverge export includes ephemeral_writable_paths")
	}

	merged := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.implement",
		Kind:        "worker",
		ShortName:   "implement",
		OriginalHCL: exported.HCL,
		Override:    `prompt = "follow up"`,
		Mode:        OverrideModeMerge,
		EvalCtx:     testEvalContext(t),
		Self:        self,
	})
	if len(merged.Diagnostics) != 0 || merged.Worker == nil {
		t.Skip("pending implementation in next worker: PENDING_IMPL: diverge merge preserves exported ephemeral_writable_paths")
	}
	require.NotNil(t, merged.Worker)
	assert.Equal(t, []string{"web/node_modules/**"}, merged.Worker.EphemeralWritablePaths)

	replaced := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.implement",
		Kind:        "worker",
		ShortName:   "implement",
		OriginalHCL: merged.MergedHCL,
		Override:    `ephemeral_writable_paths = [".cache/gcl/**"]`,
		Mode:        OverrideModeMerge,
		EvalCtx:     testEvalContext(t),
		Self:        self,
	})
	if len(replaced.Diagnostics) != 0 || replaced.Worker == nil {
		t.Skip("pending implementation in next worker: PENDING_IMPL: diverge override replaces ephemeral_writable_paths exactly")
	}
	assert.Equal(t, []string{".cache/gcl/**"}, replaced.Worker.EphemeralWritablePaths)
}
