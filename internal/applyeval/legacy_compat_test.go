package applyeval

import (
	"testing"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// Archived .sofaplan files may still carry the removed human_approval attribute;
// materialization must ignore it instead of failing in-flight recovery.
func TestDecodeWorkerConfigFromPlanValIgnoresLegacyHumanApproval(t *testing.T) {
	legacy := cty.ObjectVal(map[string]cty.Value{
		"upstream":       cty.StringVal("source.repo"),
		"model":          cty.StringVal("gpt-5"),
		"system_prompt":  cty.StringVal("sys"),
		"human_approval": cty.StringVal("required"),
	})

	cfg, err := decodeWorkerConfigFromPlanVal(legacy, "worker.legacy")
	require.NoError(t, err)
	require.Equal(t, "gpt-5", cfg.Model)

	deferred, err := decodeWorkerConfigFromDeferredObject(cty.ObjectVal(map[string]cty.Value{
		"model":          cty.StringVal("gpt-5"),
		"system_prompt":  cty.StringVal("sys"),
		"human_approval": cty.StringVal("required"),
	}), workerspec.Config{Model: "gpt-5"}, "dynamic_worker.fanout[0]")
	require.NoError(t, err)
	require.Equal(t, "gpt-5", deferred.Model)
}
