package spec

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func deferredArbitratorVariables() map[string]cty.Value {
	vars := testArbitratorVariables(2, "claude", "claude-opus", "codex", "gpt-5-codex")
	vars["module"] = cty.ObjectVal(map[string]cty.Value{
		"front": cty.ObjectVal(map[string]cty.Value{
			"out": cty.UnknownVal(cty.DynamicPseudoType),
		}),
	})
	return vars
}

func TestDeferredQCNeverInjectsNegotiationDefaultWithArbitrator(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = module.front.out
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"

  qc {
    criteria                  = { correctness = "ok" }
    arbitrator                = arbitrator.duo_review.default
  }
}`, deferredArbitratorVariables())
	require.NoError(t, err)

	expr := w.WorkerConfig().DeferredExpression
	require.NotEmpty(t, expr)
	require.Contains(t, expr, "arbitrator = arbitrator.duo_review.default")
	require.Contains(t, expr, "max_qc_negotiation_rounds = 0")
	require.Contains(t, expr, "max_qc_negotiation_rounds_set = false")
	require.NotContains(t, expr, "max_qc_negotiation_rounds = 10")
}

func TestDeferredQCWithoutArbitratorKeepsNegotiationDefault(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = module.front.out
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"

  qc {
    criteria = { correctness = "ok" }
  }
}`, deferredArbitratorVariables())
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
    arbitrator                = arbitrator.duo_review.default
    max_qc_negotiation_rounds = 0
  }
}`, deferredArbitratorVariables())
	require.NoError(t, err)

	expr := w.WorkerConfig().DeferredExpression
	require.Contains(t, expr, "max_qc_negotiation_rounds = 0")
	require.Contains(t, expr, "max_qc_negotiation_rounds_set = true")
}
