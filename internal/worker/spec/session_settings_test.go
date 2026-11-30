package spec

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zclconf/go-cty/cty"
)

func sessionRef(kind, name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal(kind + "." + name),
		"kind":    cty.StringVal(kind),
		"name":    cty.StringVal(name),
	})
}

func TestBlockAddress_ReturnsAddressOnlyForKnownObjectReferences(t *testing.T) {
	cases := map[string]struct {
		val  cty.Value
		want string
	}{
		"object reference":    {sessionRef("harness", "copilot"), "harness.copilot"},
		"trimmed address":     {cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("  sandbox.work  ")}), "sandbox.work"},
		"nil value":           {cty.NilVal, ""},
		"null object":         {cty.NullVal(cty.EmptyObject), ""},
		"null string":         {cty.NullVal(cty.String), ""},
		"unknown value":       {cty.DynamicVal, ""},
		"unknown string attr": {cty.ObjectVal(map[string]cty.Value{"address": cty.UnknownVal(cty.String)}), ""},
		"non-object":          {cty.StringVal("harness.copilot"), ""},
		"missing address":     {cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal("copilot")}), ""},
		"empty address":       {cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("   ")}), ""},
		"non-string address":  {cty.ObjectVal(map[string]cty.Value{"address": cty.NumberIntVal(1)}), ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, BlockAddress(tc.val))
		})
	}
}

func TestEffectiveQCSettings_InheritsWorkerWhenQCNil(t *testing.T) {
	worker := Config{
		Model:           "gpt-5",
		Profile:         "work",
		ReasoningEffort: "high",
		ModelProvider:   sessionRef("model_provider", "openai"),
		Harness:         sessionRef("harness", "copilot"),
		Sandbox:         sessionRef("sandbox", "work"),
	}

	got := EffectiveQCSettings(worker)

	assert.Equal(t, "gpt-5", got.Model)
	assert.Equal(t, "work", got.Profile)
	assert.Equal(t, "high", got.ReasoningEffort)
	assert.Equal(t, "model_provider.openai", got.ModelProvider)
	assert.False(t, got.ModelProviderScoped)
	assert.Equal(t, "harness.copilot", got.Harness)
	assert.False(t, got.HarnessOverridden)
	assert.Equal(t, "sandbox.work", got.Sandbox)
	assert.False(t, got.SandboxOverridden)
}

func TestEffectiveQCSettings_BlankQCSettingsInheritWorker(t *testing.T) {
	worker := Config{
		Model:           "gpt-5",
		Profile:         "work",
		ReasoningEffort: "high",
		ModelProvider:   sessionRef("model_provider", "openai"),
		Harness:         sessionRef("harness", "copilot"),
		Sandbox:         sessionRef("sandbox", "work"),
		QC: &QCConfig{
			Model:           "   ",
			Profile:         "",
			ReasoningEffort: "\t",
			ModelProvider:   cty.NullVal(cty.EmptyObject),
			Harness:         cty.NullVal(cty.EmptyObject),
			Sandbox:         cty.NullVal(cty.EmptyObject),
			MaxQCRounds:     3,
		},
	}

	got := EffectiveQCSettings(worker)

	assert.Equal(t, "gpt-5", got.Model)
	assert.Equal(t, "work", got.Profile)
	assert.Equal(t, "high", got.ReasoningEffort)
	assert.Equal(t, "model_provider.openai", got.ModelProvider)
	assert.False(t, got.ModelProviderScoped)
	assert.Equal(t, "harness.copilot", got.Harness)
	assert.False(t, got.HarnessOverridden)
	assert.Equal(t, "sandbox.work", got.Sandbox)
	assert.False(t, got.SandboxOverridden)
}

func TestEffectiveQCSettings_ExplicitQCValuesWin(t *testing.T) {
	worker := Config{
		Model:           "gpt-5",
		Profile:         "work",
		ReasoningEffort: "high",
		ModelProvider:   sessionRef("model_provider", "openai"),
		Harness:         sessionRef("harness", "copilot"),
		Sandbox:         sessionRef("sandbox", "work"),
		QC: &QCConfig{
			Model:            "gemini-2.5-pro",
			Profile:          "qc-profile",
			ReasoningEffort:  "low",
			ModelProviderSet: true,
			ModelProvider:    sessionRef("model_provider", "gemini"),
			Harness:          sessionRef("harness", "antigravity"),
			Sandbox:          sessionRef("sandbox", "qc"),
			MaxQCRounds:      2,
		},
	}

	got := EffectiveQCSettings(worker)

	assert.Equal(t, "gemini-2.5-pro", got.Model)
	assert.Equal(t, "qc-profile", got.Profile)
	assert.Equal(t, "low", got.ReasoningEffort)
	assert.Equal(t, "model_provider.gemini", got.ModelProvider)
	assert.True(t, got.ModelProviderScoped)
	assert.Equal(t, "harness.antigravity", got.Harness)
	assert.True(t, got.HarnessOverridden)
	assert.Equal(t, "sandbox.qc", got.Sandbox)
	assert.True(t, got.SandboxOverridden)
}

func TestEffectiveQCSettings_ExplicitNullProviderClearsInheritance(t *testing.T) {
	worker := Config{
		Model:         "gpt-5",
		ModelProvider: sessionRef("model_provider", "openai"),
		Harness:       sessionRef("harness", "copilot"),
		Sandbox:       sessionRef("sandbox", "work"),
		QC: &QCConfig{
			ModelProviderSet: true,
			ModelProvider:    cty.NullVal(cty.EmptyObject),
			Harness:          cty.NullVal(cty.EmptyObject),
			Sandbox:          cty.NullVal(cty.EmptyObject),
			MaxQCRounds:      1,
		},
	}

	got := EffectiveQCSettings(worker)

	assert.True(t, got.ModelProviderScoped)
	assert.Equal(t, "", got.ModelProvider, "an explicitly null qc model_provider must not inherit the worker's")
	assert.Equal(t, "harness.copilot", got.Harness)
	assert.Equal(t, "sandbox.work", got.Sandbox)
}

func TestEffectiveQCSettings_UnknownReferencesAreNotOverrides(t *testing.T) {
	worker := Config{
		Harness: sessionRef("harness", "copilot"),
		Sandbox: sessionRef("sandbox", "work"),
		QC: &QCConfig{
			Harness:     cty.DynamicVal,
			Sandbox:     cty.ObjectVal(map[string]cty.Value{"address": cty.UnknownVal(cty.String)}),
			MaxQCRounds: 1,
		},
	}

	got := EffectiveQCSettings(worker)

	assert.Equal(t, "harness.copilot", got.Harness)
	assert.False(t, got.HarnessOverridden)
	assert.Equal(t, "sandbox.work", got.Sandbox)
	assert.False(t, got.SandboxOverridden)
}
