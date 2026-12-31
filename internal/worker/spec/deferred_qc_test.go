package spec

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func deferredModuleVariables() map[string]cty.Value {
	return map[string]cty.Value{
		"module": cty.ObjectVal(map[string]cty.Value{
			"front": cty.ObjectVal(map[string]cty.Value{
				"out": cty.UnknownVal(cty.DynamicPseudoType),
			}),
		}),
	}
}

func TestDeferredQCKeepsNegotiationDefault(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = module.front.out
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"

  qc {
    criteria = { correctness = "ok" }
  }
}`, deferredModuleVariables())
	require.NoError(t, err)

	expr := w.WorkerConfig().DeferredExpression
	require.NotEmpty(t, expr)
	require.Contains(t, expr, "max_qc_negotiation_rounds = 10")
	require.Contains(t, expr, "max_qc_negotiation_rounds_set = false")
}

func TestDeferredQCExplicitZeroRoundTrips(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = module.front.out
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"

  qc {
    criteria                  = { correctness = "ok" }
    max_qc_negotiation_rounds = 0
  }
}`, deferredModuleVariables())
	require.NoError(t, err)

	expr := w.WorkerConfig().DeferredExpression
	require.Contains(t, expr, "max_qc_negotiation_rounds = 0")
	require.Contains(t, expr, "max_qc_negotiation_rounds_set = true")
}
