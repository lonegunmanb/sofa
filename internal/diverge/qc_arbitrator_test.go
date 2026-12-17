package diverge

import (
	"testing"

	"github.com/hashicorp/hcl/v2"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

const arbitratorWorkerHCL = `
worker "implement" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "Implement the change"
  prompt        = "Do it"

  qc {
    criteria   = { quality = "ok" }
    arbitrator = arbitrator.duo_review.default
  }
}
`

func arbitratorTestContext(t *testing.T) *hcl.EvalContext {
	t.Helper()
	ctx := testEvalContext(t)
	ctx.Variables["arbitrator"] = cty.ObjectVal(map[string]cty.Value{
		"duo_review": cty.ObjectVal(map[string]cty.Value{
			"default": runtimeArbitratorObject("default"),
		}),
	})
	return ctx
}

func runtimeArbitratorObject(name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address":                           cty.StringVal("arbitrator.duo_review." + name),
		"kind":                              cty.StringVal("arbitrator"),
		"type":                              cty.StringVal("duo_review"),
		"name":                              cty.StringVal(name),
		"trigger_after_round":               cty.NumberIntVal(2),
		"max_arbitrations":                  cty.NumberIntVal(5),
		"fresh_qc_after_arbitration":        cty.True,
		"require_human_confirm_on_override": cty.False,
		"expert1":                           runtimeExpertObject("local", "gpt-5-mini"),
		"expert2":                           runtimeExpertObject("copilot", "gpt-5"),
	})
}

func runtimeExpertObject(harnessName, model string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"harness": cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("harness." + harnessName),
			"kind":    cty.StringVal("harness"),
			"name":    cty.StringVal(harnessName),
		}),
		"harness_name": cty.StringVal(harnessName),
		"model":        cty.StringVal(model),
	})
}

func arbitratorOverrideContext(t *testing.T, override string) ApplyHCLOverrideResult {
	t.Helper()
	return ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.implement",
		Kind:        "worker",
		ShortName:   "implement",
		OriginalHCL: arbitratorWorkerHCL,
		Override:    override,
		Mode:        OverrideModeMerge,
		EvalCtx:     arbitratorTestContext(t),
	})
}

// TestDivergeDynamicExportRendersArbitratorReference covers the lossless `.sofahcl` export of a
// bound `qc.arbitrator`: the reference must survive as a module symbol while the forced
// `max_qc_negotiation_rounds = 0` must not be materialized into the exported source.
func TestDivergeDynamicExportRendersArbitratorReference(t *testing.T) {
	t.Parallel()

	cfg := workerspec.Config{
		Upstream:     cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("source.repo")}),
		Sandbox:      sandboxObject("go_env", "container"),
		Harness:      harnessObject("local"),
		Model:        "gpt-5",
		SystemPrompt: cty.StringVal("Implement the change"),
		Prompt:       cty.StringVal("Do it"),
		QC: &workerspec.QCConfig{
			Criteria:                  cty.ObjectVal(map[string]cty.Value{"quality": cty.StringVal("ok")}),
			Harness:                   cty.NullVal(cty.EmptyObject),
			ModelProvider:             cty.NullVal(cty.EmptyObject),
			MaxQCRounds:               3,
			MaxQCNegotiationRounds:    0,
			MaxQCNegotiationRoundsSet: false,
			MaxGatekeeperReworks:      1,
			Arbitrator: cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("arbitrator.duo_review.default"),
				"kind":    cty.StringVal("arbitrator"),
			}),
			ArbitratorAddr: "arbitrator.duo_review.default",
		},
	}

	exported := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:  "dynamic_worker.verify[0]",
		Kind:      "dynamic_worker",
		ShortName: "verify",
		DynamicItem: &workerspec.NamedWorkerItem{
			Name:   "verify",
			Config: cfg,
			Value: cty.ObjectVal(map[string]cty.Value{
				"name": cty.StringVal("verify"),
				"qc": cty.ObjectVal(map[string]cty.Value{
					"criteria":   cty.ObjectVal(map[string]cty.Value{"quality": cty.StringVal("ok")}),
					"arbitrator": cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("arbitrator.duo_review.default")}),
				}),
			}),
		},
		Symbols: AvailableSymbols{
			Arbitrators: []string{"arbitrator.duo_review.default"},
		},
	})
	require.Empty(t, exported.Diagnostics)
	require.Contains(t, exported.HCL, "arbitrator = arbitrator.duo_review.default")
	require.NotContains(t, exported.HCL, "max_qc_negotiation_rounds")
	require.NotContains(t, exported.HCL, "arbitrator_config")
}

// TestDivergeOverrideValidatesQCArbitrator covers the frozen validation matrix at the diverge
// boundary: a legal override round-trips with an inline snapshot, while an illegal one is
// rejected with the frozen message instead of producing a corrupt plan.
func TestDivergeOverrideValidatesQCArbitrator(t *testing.T) {
	t.Parallel()

	t.Run("legal override keeps the binding and inlines the snapshot", func(t *testing.T) {
		t.Parallel()
		out := arbitratorOverrideContext(t, `
qc {
  max_qc_rounds = 4
}
`)
		require.Empty(t, out.Diagnostics)
		require.NotNil(t, out.Worker)
		require.NotNil(t, out.Worker.QC)
		require.Equal(t, "arbitrator.duo_review.default", out.Worker.QC.ArbitratorAddr)
		require.NotNil(t, out.Worker.QC.ArbitratorConfig)
		require.NotNil(t, out.Worker.QC.ArbitratorConfig.DuoReview)
		require.Equal(t, "gpt-5-mini", out.Worker.QC.ArbitratorConfig.DuoReview.Expert1.Model)
		require.Equal(t, 5, out.Worker.QC.ArbitratorConfig.DuoReview.MaxArbitrations)
		require.Equal(t, 0, out.Worker.QC.MaxQCNegotiationRounds)
	})

	t.Run("explicit negotiation rounds are rejected", func(t *testing.T) {
		t.Parallel()
		out := arbitratorOverrideContext(t, `
qc {
  max_qc_negotiation_rounds = 5
}
`)
		require.NotEmpty(t, out.Diagnostics)
		require.Nil(t, out.Worker)
		require.Contains(t, out.Diagnostics[0].Detail, "must be 0 or omitted when arbitrator is configured")
	})

	t.Run("expert1 identical to the qc pair is rejected", func(t *testing.T) {
		t.Parallel()
		out := arbitratorOverrideContext(t, `
qc {
  model = "gpt-5-mini"
}
`)
		require.NotEmpty(t, out.Diagnostics)
		require.Nil(t, out.Worker)
		require.Contains(t, out.Diagnostics[0].Detail, "must differ from qc")
	})
}
