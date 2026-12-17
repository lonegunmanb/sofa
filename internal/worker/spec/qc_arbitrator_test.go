package spec

import (
	"fmt"
	"testing"

	arbitratorspec "github.com/lonegunmanb/sofa/internal/arbitrator/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// testArbitratorExpert is the smallest legal expert snapshot: harness name, model and the
// optional credential-bearing references stay empty so decode-time fixtures remain tiny.
func testArbitratorExpert(harnessName, model string) cty.Value {
	attrs := map[string]cty.Value{
		"harness_name":       cty.StringVal(harnessName),
		"model_provider_set": cty.BoolVal(false),
		"model":              cty.StringVal(model),
		"permission":         cty.StringVal("approve_all"),
		"tool_ids":           cty.ListValEmpty(cty.String),
	}
	if harnessName != "" {
		attrs["harness"] = cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("harness." + harnessName),
			"kind":    cty.StringVal("harness"),
			"name":    cty.StringVal(harnessName),
		})
	}
	return cty.ObjectVal(attrs)
}

// testArbitratorVariables mirrors the apply-time `arbitrator.<type>.<name>` variable table.
func testArbitratorVariables(trigger int, harness1, model1, harness2, model2 string) map[string]cty.Value {
	value := cty.ObjectVal(map[string]cty.Value{
		"address":                           cty.StringVal("arbitrator.duo_review.default"),
		"kind":                              cty.StringVal("arbitrator"),
		"type":                              cty.StringVal("duo_review"),
		"name":                              cty.StringVal("default"),
		"trigger_after_round":               cty.NumberIntVal(int64(trigger)),
		"max_arbitrations":                  cty.NumberIntVal(int64(arbitratorspec.DefaultMaxArbitrations)),
		"fresh_qc_after_arbitration":        cty.BoolVal(true),
		"require_human_confirm_on_override": cty.BoolVal(false),
		"expert1":                           testArbitratorExpert(harness1, model1),
		"expert2":                           testArbitratorExpert(harness2, model2),
	})
	return map[string]cty.Value{
		"arbitrator": cty.ObjectVal(map[string]cty.Value{
			"duo_review": cty.ObjectVal(map[string]cty.Value{
				"default": value,
			}),
		}),
	}
}

func decodeQCWorker(t *testing.T, qcBody string, variables map[string]cty.Value) (*WorkerBlock, error) {
	t.Helper()
	return decodeWorkerHCL(t, `worker "w" {`+validWorkerAttrs()+`
  qc {
`+qcBody+`
  }
}`, variables)
}

func TestDecodeQCWithoutArbitratorKeepsNegotiationDefault(t *testing.T) {
	for name, body := range map[string]string{
		"omitted": `    criteria = { correctness = "ok" }`,
		"null":    "    criteria = { correctness = \"ok\" }\n    arbitrator = null",
	} {
		t.Run(name, func(t *testing.T) {
			w, err := decodeQCWorker(t, body, nil)
			require.NoError(t, err)
			require.NotNil(t, w.planned.QC)
			require.Nil(t, w.planned.QC.ArbitratorConfig)
			require.Empty(t, w.planned.QC.ArbitratorAddr)
			require.Equal(t, DefaultMaxQCNegotiationRounds, w.planned.QC.MaxQCNegotiationRounds)
			require.False(t, w.planned.QC.MaxQCNegotiationRoundsSet)
			require.NoError(t, ValidateQCArbitrator("worker w", "local", "gpt-5", w.planned.QC))
			require.Equal(t, DefaultMaxQCNegotiationRounds, w.planned.QC.MaxQCNegotiationRounds)
		})
	}
}

func TestDecodeQCArbitratorOmittedNegotiationRoundsResolvesToZero(t *testing.T) {
	w, err := decodeQCWorker(t, `    criteria    = { correctness = "ok" }
    arbitrator  = arbitrator.duo_review.default`,
		testArbitratorVariables(2, "claude", "claude-opus", "codex", "gpt-5-codex"))
	require.NoError(t, err)

	qc := w.planned.QC
	require.Equal(t, "arbitrator.duo_review.default", qc.ArbitratorAddr)
	require.NotNil(t, qc.ArbitratorConfig)
	require.Equal(t, 2, qc.ArbitratorConfig.DuoReview.TriggerAfterRound)
	require.Equal(t, arbitratorspec.DefaultMaxArbitrations, qc.ArbitratorConfig.DuoReview.MaxArbitrations)
	require.False(t, qc.MaxQCNegotiationRoundsSet)
	require.NoError(t, ValidateQCArbitrator("worker w", "local", "gpt-5", qc))
	require.Zero(t, qc.MaxQCNegotiationRounds)
}

func TestDecodeArbitratorConfigValueMaxArbitrations(t *testing.T) {
	base := testArbitratorVariables(2, "claude", "claude-opus", "codex", "gpt-5-codex")["arbitrator"].GetAttr("duo_review").GetAttr("default")
	attrs := base.AsValueMap()

	delete(attrs, "max_arbitrations")
	omitted, err := DecodeArbitratorConfigValue("test", cty.ObjectVal(attrs))
	require.NoError(t, err)
	require.NotNil(t, omitted.DuoReview)
	require.Equal(t, arbitratorspec.DefaultMaxArbitrations, omitted.DuoReview.MaxArbitrations)

	attrs["max_arbitrations"] = cty.NumberIntVal(5)
	explicit, err := DecodeArbitratorConfigValue("test", cty.ObjectVal(attrs))
	require.NoError(t, err)
	require.Equal(t, 5, explicit.DuoReview.MaxArbitrations)

	attrs["max_arbitrations"] = cty.NumberIntVal(0)
	zero, err := DecodeArbitratorConfigValue("test", cty.ObjectVal(attrs))
	require.NoError(t, err)
	require.Zero(t, zero.DuoReview.MaxArbitrations)
	qc := &QCConfig{
		Criteria:         cty.MapVal(map[string]cty.Value{"correctness": cty.StringVal("ok")}),
		MaxQCRounds:      DefaultMaxQCRounds,
		ArbitratorConfig: zero,
	}
	err = ValidateQCArbitrator("worker w", "local", "gpt-5", qc)
	require.ErrorContains(t, err, "max_arbitrations must be a positive integer")
}

func TestDecodeQCArbitratorExplicitNegotiationRounds(t *testing.T) {
	qcBody := func(rounds int) string {
		return fmt.Sprintf(`    criteria                  = { correctness = "ok" }
    arbitrator                = arbitrator.duo_review.default
    max_qc_negotiation_rounds = %d`, rounds)
	}

	t.Run("zero accepted", func(t *testing.T) {
		w, err := decodeQCWorker(t, qcBody(0), testArbitratorVariables(2, "claude", "claude-opus", "codex", "gpt-5-codex"))
		require.NoError(t, err)
		require.True(t, w.planned.QC.MaxQCNegotiationRoundsSet)
		require.NoError(t, ValidateQCArbitrator("worker w", "local", "gpt-5", w.planned.QC))
		require.Zero(t, w.planned.QC.MaxQCNegotiationRounds)
	})

	t.Run("positive rejected", func(t *testing.T) {
		w, err := decodeQCWorker(t, qcBody(2), testArbitratorVariables(2, "claude", "claude-opus", "codex", "gpt-5-codex"))
		require.NoError(t, err)
		err = ValidateQCArbitrator("worker w", "local", "gpt-5", w.planned.QC)
		require.ErrorContains(t, err, "qc max_qc_negotiation_rounds must be 0 or omitted when arbitrator is configured")
	})
}

func TestDecodeQCArbitratorMustReferenceArbitratorBlock(t *testing.T) {
	_, err := decodeQCWorker(t, `    criteria   = { correctness = "ok" }
    arbitrator = harness.local`, nil)
	require.ErrorContains(t, err, "qc arbitrator must reference an arbitrator block")
}

func TestValidateQCArbitratorRoundBudgetAndCriteria(t *testing.T) {
	base := func() *QCConfig {
		cfg, err := DecodeArbitratorConfigValue("test", testArbitratorVariables(2, "claude", "claude-opus", "codex", "gpt-5-codex")["arbitrator"].GetAttr("duo_review").GetAttr("default"))
		require.NoError(t, err)
		return &QCConfig{
			Criteria:         cty.MapVal(map[string]cty.Value{"correctness": cty.StringVal("ok")}),
			MaxQCRounds:      DefaultMaxQCRounds,
			ArbitratorConfig: cfg,
			ArbitratorAddr:   cfg.Address,
		}
	}

	t.Run("criteria required", func(t *testing.T) {
		qc := base()
		qc.Criteria = cty.MapValEmpty(cty.String)
		qc.Gatekeepers = []GatekeeperConfig{{Name: "test"}}
		err := ValidateQCArbitrator("worker w", "local", "gpt-5", qc)
		require.ErrorContains(t, err, "qc arbitrator requires non-empty qc criteria")
	})

	t.Run("round budget", func(t *testing.T) {
		qc := base()
		qc.MaxQCRounds = 2
		err := ValidateQCArbitrator("worker w", "local", "gpt-5", qc)
		require.ErrorContains(t, err, "qc max_qc_rounds (2) must be at least trigger_after_round + 1 (3) when arbitrator is configured")
	})

	t.Run("nil receiver", func(t *testing.T) {
		require.NoError(t, ValidateQCArbitrator("worker w", "local", "gpt-5", nil))
		require.NoError(t, ValidateQCArbitrator("worker w", "local", "gpt-5", &QCConfig{}))
	})
}

func TestValidateQCArbitratorHeterogeneity(t *testing.T) {
	build := func(harness1, model1, harness2, model2 string) *QCConfig {
		cfg, err := DecodeArbitratorConfigValue("test", testArbitratorVariables(2, harness1, model1, harness2, model2)["arbitrator"].GetAttr("duo_review").GetAttr("default"))
		require.NoError(t, err)
		return &QCConfig{
			Criteria:         cty.MapVal(map[string]cty.Value{"correctness": cty.StringVal("ok")}),
			MaxQCRounds:      DefaultMaxQCRounds,
			ArbitratorConfig: cfg,
		}
	}

	t.Run("expert1 equals qc", func(t *testing.T) {
		qc := build("local", "gpt-5", "codex", "gpt-5-codex")
		err := ValidateQCArbitrator("worker w", "local", "gpt-5", qc)
		require.ErrorContains(t, err, `expert1 (local, gpt-5) must differ from qc (local, gpt-5)`)
	})

	t.Run("expert2 equals qc", func(t *testing.T) {
		qc := build("claude", "claude-opus", "local", " gpt-5 ")
		err := ValidateQCArbitrator("worker w", "local", "gpt-5", qc)
		require.ErrorContains(t, err, `expert2 (local, gpt-5) must differ from qc (local, gpt-5)`)
	})

	t.Run("experts identical", func(t *testing.T) {
		qc := build("claude", "claude-opus", "claude", "claude-opus")
		err := ValidateQCArbitrator("worker w", "local", "gpt-5", qc)
		require.ErrorContains(t, err, `expert1 and expert2 must not use identical (harness, model): (claude, claude-opus)`)
	})

	t.Run("distinct accepted", func(t *testing.T) {
		qc := build("claude", "claude-opus", "codex", "gpt-5-codex")
		require.NoError(t, ValidateQCArbitrator("worker w", "local", "gpt-5", qc))
	})
}

func TestEffectiveQCArbitratorHarnessModelInheritsWorker(t *testing.T) {
	worker := Config{
		Harness: cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("harness.local"),
			"kind":    cty.StringVal("harness"),
			"name":    cty.StringVal("local"),
		}),
		Model: "gpt-5",
		QC:    &QCConfig{},
	}
	harness, model := EffectiveQCArbitratorHarnessModel(worker.QC, worker.Harness, worker.Model)
	require.Equal(t, "local", harness)
	require.Equal(t, "gpt-5", model)

	worker.QC = &QCConfig{
		Harness: cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("harness.alt"),
			"kind":    cty.StringVal("harness"),
			"name":    cty.StringVal("alt"),
		}),
		Model: "gemini-3",
	}
	harness, model = EffectiveQCArbitratorHarnessModel(worker.QC, worker.Harness, worker.Model)
	require.Equal(t, "alt", harness)
	require.Equal(t, "gemini-3", model)
}
