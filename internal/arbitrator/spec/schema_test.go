package spec

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// arbitratorTestConfig is the minimal golden config the arbitrator decoders need. It also
// satisfies ToolRegistry so tool_id/allow-list validation can be exercised without pulling
// in the planner.
type arbitratorTestConfig struct {
	*golden.BaseConfig
	tools map[string]struct{}
}

func (c *arbitratorTestConfig) HasRegisteredTool(id string) bool {
	_, ok := c.tools[id]
	return ok
}

var _ ToolRegistry = (*arbitratorTestConfig)(nil)

// arbitratorPlannedBlock is the only trait the planner-side slices need; keeping it local to
// the test proves the exported surface stays inside the frozen API.
type arbitratorPlannedBlock interface {
	golden.Block
	ArbitratorConfig() ArbitratorConfig
}

func initArbitratorConfig(t *testing.T, source string, tools ...string) (*arbitratorTestConfig, error) {
	t.Helper()
	Register()

	syntaxFile, diags := hclsyntax.ParseConfig([]byte(source), "arbitrator.sofa.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())
	writeFile, diags := hclwrite.ParseConfig([]byte(source), "arbitrator.sofa.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())
	body, ok := syntaxFile.Body.(*hclsyntax.Body)
	require.True(t, ok)

	registered := make(map[string]struct{}, len(tools))
	for _, id := range tools {
		registered[id] = struct{}{}
	}
	cfg := &arbitratorTestConfig{
		BaseConfig: config.NewBaseConfig(golden.NewBaseConfigArgs{
			DslAbbreviation: "sofa",
			DslFullName:     "sofa",
		}),
		tools: registered,
	}
	if err := golden.InitConfig(cfg, golden.AsHclBlocks(body.Blocks, writeFile.Body().Blocks())); err != nil {
		return cfg, err
	}
	return cfg, cfg.RunPlan()
}

func mustArbitratorConfig(t *testing.T, source string, tools ...string) *arbitratorTestConfig {
	t.Helper()
	cfg, err := initArbitratorConfig(t, source, tools...)
	require.NoError(t, err)
	return cfg
}

func requireArbitratorError(t *testing.T, source, want string) {
	t.Helper()
	_, err := initArbitratorConfig(t, source)
	require.Error(t, err)
	require.ErrorContains(t, err, want)
}

func (c *arbitratorTestConfig) mustPlanned(t *testing.T, arbType, name string) ArbitratorConfig {
	t.Helper()
	for _, block := range golden.Blocks[arbitratorPlannedBlock](c.BaseConfig) {
		planned := block.ArbitratorConfig()
		if planned.Type == arbType && planned.Name == name {
			return planned
		}
	}
	t.Fatalf("missing planned arbitrator block %q %q", arbType, name)
	return ArbitratorConfig{}
}

func arbitratorValueOf(t *testing.T, cfg *arbitratorTestConfig, arbType, name string) cty.Value {
	t.Helper()
	evalCtx := cfg.EvalContext()
	require.NotNil(t, evalCtx)
	arbValue, ok := evalCtx.Variables["arbitrator"]
	require.True(t, ok, "arbitrator blocks must be published under the arbitrator variable")
	require.True(t, arbValue.Type().IsObjectType())
	require.True(t, arbValue.Type().HasAttribute(arbType), "missing arbitrator type %q", arbType)
	typeValue := arbValue.GetAttr(arbType)
	require.True(t, typeValue.Type().HasAttribute(name), "missing arbitrator %q under type %q", name, arbType)
	return typeValue.GetAttr(name)
}

func requireValueKeys(t *testing.T, value cty.Value, expected ...string) {
	t.Helper()
	attributes := value.Type().AttributeTypes()
	require.Len(t, attributes, len(expected), "unexpected attribute set %v", attributes)
	for _, name := range expected {
		require.Contains(t, attributes, name)
	}
}

// minimalDuoReview renders a minimal valid duo_review block with extra top-level lines.
func minimalDuoReview(extra string) string {
	return `
arbitrator "duo_review" "default" {
` + extra + `
  expert1 {
    model = "claude-opus-4-6"
  }

  expert2 {
    model = "gpt-5.3-codex"
  }
}
`
}

func TestArbitratorRegistryIsOrderedAndIdempotent(t *testing.T) {
	Register()
	Register()

	require.Equal(t, []string{TypeDuoReview}, Types())
	require.True(t, IsRegisteredType(TypeDuoReview))
	require.False(t, IsRegisteredType("nope"))

	entry, ok := Lookup(TypeDuoReview)
	require.True(t, ok)
	require.Equal(t, TypeDuoReview, entry.Type)
	require.NotNil(t, entry.New)
	block := entry.New()
	require.Equal(t, BlockName, block.BlockType())
	require.Equal(t, TypeDuoReview, block.Type())
	require.Equal(t, 3, block.AddressLength())

	_, ok = Lookup("nope")
	require.False(t, ok)
}

func TestArbitratorBlockRequiresTwoLabels(t *testing.T) {
	_, err := initArbitratorConfig(t, `arbitrator "duo_review" {}`)
	require.Error(t, err)
	require.ErrorContains(t, err, "Missing arbitrator block name")
}

func TestArbitratorUnknownTypeRejected(t *testing.T) {
	_, err := initArbitratorConfig(t, `arbitrator "nope" "x" {}`)
	require.Error(t, err)
	require.ErrorContains(t, err, "unregistered arbitrator: nope")
}

func TestArbitratorMinimalConfigAppliesDefaults(t *testing.T) {
	cfg := mustArbitratorConfig(t, minimalDuoReview(""))

	planned := cfg.mustPlanned(t, TypeDuoReview, "default")
	require.Equal(t, "arbitrator.duo_review.default", planned.Address)
	require.Equal(t, TypeDuoReview, planned.Type)
	require.Equal(t, "default", planned.Name)
	require.NotNil(t, planned.DuoReview)
	require.Equal(t, DefaultTriggerAfterRound, planned.DuoReview.TriggerAfterRound)
	require.Equal(t, DefaultMaxArbitrations, planned.DuoReview.MaxArbitrations)
	require.Equal(t, DefaultFreshQCAfterArbitration, planned.DuoReview.FreshQCAfterArbitration)
	require.Equal(t, DefaultRequireHumanOnOverride, planned.DuoReview.RequireHumanConfirmOnOverride)

	expert1 := planned.DuoReview.Expert1
	require.Equal(t, "claude-opus-4-6", expert1.Model)
	require.Equal(t, DefaultExpertPermission, expert1.Permission)
	require.True(t, expert1.Harness.IsNull())
	require.Empty(t, expert1.HarnessName)
	require.False(t, expert1.ModelProviderSet)
	require.Empty(t, expert1.ToolIDs)
	require.Empty(t, expert1.AllowedTools)
	require.Equal(t, provider.RetryOverride{}, expert1.Retry)

	expert2 := planned.DuoReview.Expert2
	require.Equal(t, "gpt-5.3-codex", expert2.Model)
}

func TestArbitratorValueContract(t *testing.T) {
	cfg := mustArbitratorConfig(t, minimalDuoReview(""))

	value := arbitratorValueOf(t, cfg, TypeDuoReview, "default")
	requireValueKeys(t, value, "address", "kind", "type", "name")
	require.Equal(t, "arbitrator.duo_review.default", value.GetAttr("address").AsString())
	require.Equal(t, Kind, value.GetAttr("kind").AsString())
	require.Equal(t, TypeDuoReview, value.GetAttr("type").AsString())
	require.Equal(t, "default", value.GetAttr("name").AsString())

	// The block must stay a multi-value block: a golden.SingleValueBlock would flatten the
	// `arbitrator.<type>` level and break three-segment addressing.
	var _ golden.Block = (*ArbitratorBlock)(nil)
	_, isSingleValue := any(&ArbitratorBlock{}).(golden.SingleValueBlock)
	require.False(t, isSingleValue)
	require.Nil(t, (&ArbitratorBlock{}).Values())
}

func TestArbitratorOverridesEveryOptionalAttribute(t *testing.T) {
	cfg := mustArbitratorConfig(t, `
locals {
  harness_claude  = { address = "harness.claude", kind = "harness", name = "claude" }
  harness_codex   = { address = "harness.codex", kind = "harness", name = "codex" }
  provider_openai = { address = "model_provider.openai", kind = "model_provider", name = "openai" }
}

arbitrator "duo_review" "strict" {
  trigger_after_round               = 3
  max_arbitrations                  = 4
  fresh_qc_after_arbitration        = false
  require_human_confirm_on_override = true

  expert1 {
    harness           = local.harness_claude
    model_provider    = local.provider_openai
    model             = "claude-opus-4-6"
    profile           = "max"
    reasoning_effort  = "high"
    permission        = "approve_all"
    tool_ids          = []
    tool_call_quota   = {}
    allowed_tools     = ["sofa_arbitrator_submit_opinion"]
    disallowed_tools  = ["shell"]
    skill_directories = ["./skills"]
    skills            = ["go-review"]
    disabled_skills   = ["legacy"]

    retry {
      lifecycle_retries    = 4
      model_call_retries   = 2
      interval_seconds     = 5
      max_interval_seconds = 30
      error_message_regex  = ["rate limit"]
    }
  }

  expert2 {
    harness = local.harness_codex
    model   = "gpt-5.3-codex"
  }
}
`)

	planned := cfg.mustPlanned(t, TypeDuoReview, "strict")
	require.Equal(t, 3, planned.DuoReview.TriggerAfterRound)
	require.Equal(t, 4, planned.DuoReview.MaxArbitrations)
	require.False(t, planned.DuoReview.FreshQCAfterArbitration)
	require.True(t, planned.DuoReview.RequireHumanConfirmOnOverride)

	expert1 := planned.DuoReview.Expert1
	require.Equal(t, "claude", expert1.HarnessName)
	require.Equal(t, "harness.claude", expert1.Harness.GetAttr("address").AsString())
	require.True(t, expert1.ModelProviderSet)
	require.Equal(t, "model_provider.openai", expert1.ModelProvider.GetAttr("address").AsString())
	require.Equal(t, "claude-opus-4-6", expert1.Model)
	require.Equal(t, "max", expert1.Profile)
	require.Equal(t, "high", expert1.ReasoningEffort)
	require.Equal(t, "approve_all", expert1.Permission)
	require.Equal(t, []string{"sofa_arbitrator_submit_opinion"}, expert1.AllowedTools)
	require.Equal(t, []string{"shell"}, expert1.DisallowedTools)
	require.Equal(t, []string{"./skills"}, expert1.SkillDirectories)
	require.Equal(t, []string{"go-review"}, expert1.Skills)
	require.Equal(t, []string{"legacy"}, expert1.DisabledSkills)

	require.NotNil(t, expert1.Retry.LifecycleRetries)
	require.Equal(t, 4, *expert1.Retry.LifecycleRetries)
	require.NotNil(t, expert1.Retry.ModelCallRetries)
	require.Equal(t, 2, *expert1.Retry.ModelCallRetries)
	require.NotNil(t, expert1.Retry.Interval)
	require.Equal(t, 5*time.Second, *expert1.Retry.Interval)
	require.NotNil(t, expert1.Retry.MaxInterval)
	require.Equal(t, 30*time.Second, *expert1.Retry.MaxInterval)
	require.Equal(t, []string{"rate limit"}, expert1.Retry.ErrorMessageRegex)

	require.Equal(t, "codex", planned.DuoReview.Expert2.HarnessName)
	require.False(t, planned.DuoReview.Expert2.ModelProviderSet)
}

func TestArbitratorRejectsUnknownArguments(t *testing.T) {
	cases := map[string]struct{ source, want string }{
		"enabled": {
			source: minimalDuoReview("  enabled = true"),
			want:   `unsupported argument "enabled" in arbitrator block`,
		},
		"sandbox": {
			source: `
arbitrator "duo_review" "default" {
  sandbox = local.go_env

  expert1 {
    model = "m1"
  }

  expert2 {
    model = "m2"
  }
}
`,
			want: `unsupported argument "sandbox" in arbitrator block`,
		},
		"bogus": {
			source: minimalDuoReview("  bogus = 1"),
			want:   `unsupported argument "bogus" in arbitrator block`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			requireArbitratorError(t, tc.source, tc.want)
		})
	}
}

func TestArbitratorRejectsUnknownNestedBlocks(t *testing.T) {
	cases := map[string]struct{ source, want string }{
		"config": {
			source: minimalDuoReview("  config {}"),
			want:   `unsupported block type "config" in arbitrator block`,
		},
		"expert": {
			source: minimalDuoReview(`  expert "third" {}`),
			want:   `unsupported block type "expert" in arbitrator block`,
		},
		"expert_sandbox": {
			source: `
arbitrator "duo_review" "default" {
  expert1 {
    model = "m1"

    sandbox "x" {}
  }

  expert2 {
    model = "m2"
  }
}
`,
			want: `unsupported block type "sandbox" in expert1 block`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			requireArbitratorError(t, tc.source, tc.want)
		})
	}
}

func TestArbitratorExpertRejectsSandboxArgument(t *testing.T) {
	requireArbitratorError(t, `
arbitrator "duo_review" "default" {
  expert1 {
    model   = "m1"
    sandbox = local.go_env
  }

  expert2 {
    model = "m2"
  }
}
`, `unsupported argument "sandbox" in expert1 block`)
}

func TestArbitratorExpertRejectsLabels(t *testing.T) {
	requireArbitratorError(t, `
arbitrator "duo_review" "default" {
  expert1 "primary" {
    model = "m1"
  }

  expert2 {
    model = "m2"
  }
}
`, "expert1 block does not accept labels")

	requireArbitratorError(t, `
arbitrator "duo_review" "default" {
  expert1 {
    model = "m1"
  }

  expert2 "secondary" {
    model = "m2"
  }
}
`, "expert2 block does not accept labels")
}

func TestArbitratorRequiresBothExperts(t *testing.T) {
	requireArbitratorError(t, `
arbitrator "duo_review" "default" {
  expert1 {
    model = "m1"
  }
}
`, `arbitrator "duo_review" "default" requires both expert1 and expert2 blocks`)

	requireArbitratorError(t, `
arbitrator "duo_review" "default" {
  expert2 {
    model = "m2"
  }
}
`, `arbitrator "duo_review" "default" requires both expert1 and expert2 blocks`)
}

func TestArbitratorAllowsAtMostOneExpertBlock(t *testing.T) {
	requireArbitratorError(t, `
arbitrator "duo_review" "default" {
  expert1 {
    model = "m1"
  }

  expert1 {
    model = "m2"
  }

  expert2 {
    model = "m3"
  }
}
`, `arbitrator "duo_review" "default" allows at most one expert1 block`)

	requireArbitratorError(t, `
arbitrator "duo_review" "default" {
  expert1 {
    model = "m1"
  }

  expert2 {
    model = "m2"
  }

  expert2 {
    model = "m3"
  }
}
`, `arbitrator "duo_review" "default" allows at most one expert2 block`)
}

func TestArbitratorExpertRequiresModel(t *testing.T) {
	requireArbitratorError(t, `
arbitrator "duo_review" "default" {
  expert1 {
    profile = "max"
  }

  expert2 {
    model = "m2"
  }
}
`, `arbitrator "duo_review" "default" expert1 model is required`)

	requireArbitratorError(t, `
arbitrator "duo_review" "default" {
  expert1 {
    model = "m1"
  }

  expert2 {
    model = "   "
  }
}
`, `arbitrator "duo_review" "default" expert2 model is required`)
}

func TestArbitratorTriggerAfterRoundMustBePositive(t *testing.T) {
	for name, value := range map[string]string{"zero": "0", "negative": "-2", "fractional": "1.5"} {
		t.Run(name, func(t *testing.T) {
			requireArbitratorError(t, minimalDuoReview("  trigger_after_round = "+value),
				`arbitrator "duo_review" "default" trigger_after_round must be a positive integer`)
		})
	}
}

func TestArbitratorMaxArbitrationsValidation(t *testing.T) {
	for name, want := range map[string]int{"one": 1, "two": 2, "five": 5} {
		t.Run("valid_"+name, func(t *testing.T) {
			cfg := mustArbitratorConfig(t, minimalDuoReview(fmt.Sprintf("  max_arbitrations = %d", want)))
			planned := cfg.mustPlanned(t, TypeDuoReview, "default")
			require.Equal(t, want, planned.DuoReview.MaxArbitrations)
		})
	}
	for name, value := range map[string]string{
		"zero":       "0",
		"negative":   "-1",
		"fractional": "1.5",
		"string":     `"2"`,
	} {
		t.Run("invalid_"+name, func(t *testing.T) {
			requireArbitratorError(t, minimalDuoReview("  max_arbitrations = "+value),
				`arbitrator "duo_review" "default" max_arbitrations must be a positive integer`)
		})
	}
}

func TestArbitratorAllowsMetaArgumentsAndBlocks(t *testing.T) {
	cfg := mustArbitratorConfig(t, `
locals {
  experts = ["a", "b"]
}

arbitrator "duo_review" "base" {
  expert1 {
    model = "m1"
  }

  expert2 {
    model = "m2"
  }
}

arbitrator "duo_review" "dependent" {
  depends_on = [arbitrator.duo_review.base]

  precondition {
    condition     = arbitrator.duo_review.base.type == "duo_review"
    error_message = "always true"
  }

  expert1 {
    model = "m1"
  }

  expert2 {
    model = "m2"
  }
}

arbitrator "duo_review" "fanout" {
  for_each = toset(local.experts)

  expert1 {
    model = "m1-${each.key}"
  }

  expert2 {
    model = "m2-${each.key}"
  }
}
`)

	require.NotNil(t, cfg.mustPlanned(t, TypeDuoReview, "base"))

	planned := cfg.mustPlanned(t, TypeDuoReview, "dependent")
	require.Equal(t, "m1", planned.DuoReview.Expert1.Model)

	// for_each expansion produces one planned block per key that keeps the declared name,
	// so collect by rendered model strings instead of by name.
	fanout := map[string]string{}
	for _, block := range golden.Blocks[arbitratorPlannedBlock](cfg.BaseConfig) {
		instance := block.ArbitratorConfig()
		if instance.Type != TypeDuoReview || instance.Name != "fanout" {
			continue
		}
		fanout[instance.DuoReview.Expert1.Model] = instance.DuoReview.Expert2.Model
	}
	require.Equal(t, map[string]string{"m1-a": "m2-a", "m1-b": "m2-b"}, fanout)
}

func TestArbitratorToolIDsValidatedAgainstRegistry(t *testing.T) {
	source := `
arbitrator "duo_review" "default" {
  expert1 {
    model    = "m1"
    tool_ids = ["tool_a"]
  }

  expert2 {
    model = "m2"
  }
}
`
	_, err := initArbitratorConfig(t, source)
	require.Error(t, err)
	require.ErrorContains(t, err, `tool_id "tool_a" is not registered`)

	cfg, err := initArbitratorConfig(t, source, "tool_a")
	require.NoError(t, err)
	require.Equal(t, []string{"tool_a"}, cfg.mustPlanned(t, TypeDuoReview, "default").DuoReview.Expert1.ToolIDs)
}

func TestArbitratorRejectsSelfLockingToolFilters(t *testing.T) {
	_, err := initArbitratorConfig(t, `
arbitrator "duo_review" "default" {
  expert1 {
    model         = "m1"
    allowed_tools = ["shell"]
  }

  expert2 {
    model = "m2"
  }
}
`)
	require.Error(t, err)
	require.ErrorContains(t, err, OpinionToolID)

	requireArbitratorError(t, `
arbitrator "duo_review" "default" {
  expert1 {
    model = "m1"
  }

  expert2 {
    model            = "m2"
    disallowed_tools = ["custom:*"]
  }
}
`, OpinionToolID)

	for name, allowed := range map[string]string{
		"explicit": `["sofa_arbitrator_submit_opinion"]`,
		"wildcard": `["custom:*"]`,
		"mixed":    `["sofa_arbitrator_submit_opinion", "shell"]`,
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := initArbitratorConfig(t, `
arbitrator "duo_review" "default" {
  expert1 {
    model         = "m1"
    allowed_tools = `+allowed+`
  }

  expert2 {
    model = "m2"
  }
}
`)
			require.NoError(t, err)
			require.NotNil(t, cfg.mustPlanned(t, TypeDuoReview, "default"))
		})
	}
}

func TestArbitratorExpertJSONRoundTrip(t *testing.T) {
	lifecycleRetries := 4
	interval := 5 * time.Second
	original := ExpertConfig{
		Harness:          cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("harness.claude")}),
		HarnessName:      "claude",
		ModelProvider:    cty.NullVal(cty.EmptyObject),
		ModelProviderSet: true,
		Model:            "claude-opus-4-6",
		Profile:          "max",
		ReasoningEffort:  "high",
		Permission:       "approve_all",
		ToolIDs:          []string{"tool_a"},
		ToolCallQuota:    map[string]int{"tool_a": 3},
		AllowedTools:     []string{"custom:*"},
		DisallowedTools:  []string{"shell"},
		SkillDirectories: []string{"./skills"},
		Skills:           []string{"go-review"},
		DisabledSkills:   []string{"legacy"},
		Retry: provider.RetryOverride{
			LifecycleRetries:  &lifecycleRetries,
			Interval:          &interval,
			ErrorMessageRegex: []string{"rate limit"},
		},
	}

	encoded, err := json.Marshal(original)
	require.NoError(t, err)
	var decoded ExpertConfig
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, original.Model, decoded.Model)
	require.Equal(t, original.HarnessName, decoded.HarnessName)
	require.True(t, decoded.ModelProviderSet)
	require.True(t, decoded.ModelProvider.RawEquals(original.ModelProvider))
	require.True(t, decoded.Harness.RawEquals(original.Harness))
	require.Equal(t, original.ToolIDs, decoded.ToolIDs)
	require.Equal(t, original.ToolCallQuota, decoded.ToolCallQuota)
	require.Equal(t, original.AllowedTools, decoded.AllowedTools)
	require.Equal(t, original.DisallowedTools, decoded.DisallowedTools)
	require.Equal(t, original.SkillDirectories, decoded.SkillDirectories)
	require.Equal(t, original.Skills, decoded.Skills)
	require.Equal(t, original.DisabledSkills, decoded.DisabledSkills)
	require.NotNil(t, decoded.Retry.LifecycleRetries)
	require.Equal(t, 4, *decoded.Retry.LifecycleRetries)
	require.NotNil(t, decoded.Retry.Interval)
	require.Equal(t, 5*time.Second, *decoded.Retry.Interval)
	require.Equal(t, original.Retry.ErrorMessageRegex, decoded.Retry.ErrorMessageRegex)
}

func TestArbitratorConfigJSONRoundTrip(t *testing.T) {
	cfg := mustArbitratorConfig(t, `
locals {
  harness_claude = { address = "harness.claude", kind = "harness", name = "claude" }
  harness_codex  = { address = "harness.codex", kind = "harness", name = "codex" }
}

arbitrator "duo_review" "default" {
  trigger_after_round = 3
  max_arbitrations    = 5

  expert1 {
    harness = local.harness_claude
    model   = "claude-opus-4-6"
  }

  expert2 {
    harness = local.harness_codex
    model   = "gpt-5.3-codex"
  }
}
`)

	original := cfg.mustPlanned(t, TypeDuoReview, "default")
	encoded, err := json.Marshal(original)
	require.NoError(t, err)
	var decoded ArbitratorConfig
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, original.Address, decoded.Address)
	require.Equal(t, original.Type, decoded.Type)
	require.Equal(t, original.Name, decoded.Name)
	require.NotNil(t, decoded.DuoReview)
	require.Equal(t, original.DuoReview.TriggerAfterRound, decoded.DuoReview.TriggerAfterRound)
	require.Equal(t, 5, decoded.DuoReview.MaxArbitrations)
	require.Equal(t, original.DuoReview.FreshQCAfterArbitration, decoded.DuoReview.FreshQCAfterArbitration)
	require.Equal(t, original.DuoReview.RequireHumanConfirmOnOverride, decoded.DuoReview.RequireHumanConfirmOnOverride)
	require.True(t, decoded.DuoReview.Expert1.Harness.RawEquals(original.DuoReview.Expert1.Harness))
	require.Equal(t, original.DuoReview.Expert1.HarnessName, decoded.DuoReview.Expert1.HarnessName)
	require.Equal(t, original.DuoReview.Expert2.Model, decoded.DuoReview.Expert2.Model)
}

func TestArbitratorConfigJSONDefaultsOmittedMaxArbitrations(t *testing.T) {
	original := mustArbitratorConfig(t, minimalDuoReview("")).mustPlanned(t, TypeDuoReview, "default")
	encoded, err := json.Marshal(original)
	require.NoError(t, err)

	var wire map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &wire))
	var duo map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(wire["duo_review"], &duo))
	require.Contains(t, duo, "max_arbitrations")
	delete(duo, "max_arbitrations")
	wire["duo_review"], err = json.Marshal(duo)
	require.NoError(t, err)
	legacy, err := json.Marshal(wire)
	require.NoError(t, err)

	var decoded ArbitratorConfig
	require.NoError(t, json.Unmarshal(legacy, &decoded))
	require.NotNil(t, decoded.DuoReview)
	require.Equal(t, DefaultMaxArbitrations, decoded.DuoReview.MaxArbitrations)
}

func TestArbitratorConfigCloneIsIndependent(t *testing.T) {
	cfg := mustArbitratorConfig(t, `
arbitrator "duo_review" "default" {
  expert1 {
    model           = "m1"
    tool_ids        = ["tool_a"]
    tool_call_quota = { tool_a = 1 }
    skills          = ["s1"]
  }

  expert2 {
    model = "m2"
  }
}
`, "tool_a")

	original := cfg.mustPlanned(t, TypeDuoReview, "default")
	cloned := original.Clone()
	require.NotSame(t, original.DuoReview, cloned.DuoReview)

	cloned.DuoReview.Expert1.ToolIDs[0] = "mutated"
	cloned.DuoReview.Expert1.Skills[0] = "mutated"
	cloned.DuoReview.Expert1.ToolCallQuota["tool_a"] = 99
	cloned.DuoReview.TriggerAfterRound = 42
	cloned.DuoReview.MaxArbitrations = 99

	require.Equal(t, []string{"tool_a"}, original.DuoReview.Expert1.ToolIDs)
	require.Equal(t, []string{"s1"}, original.DuoReview.Expert1.Skills)
	require.Equal(t, 1, original.DuoReview.Expert1.ToolCallQuota["tool_a"])
	require.Equal(t, DefaultTriggerAfterRound, original.DuoReview.TriggerAfterRound)
	require.Equal(t, DefaultMaxArbitrations, original.DuoReview.MaxArbitrations)

	// ArbitratorConfig() must never hand out its internal pointer.
	fresh := cfg.mustPlanned(t, TypeDuoReview, "default")
	assert.Equal(t, DefaultTriggerAfterRound, fresh.DuoReview.TriggerAfterRound)
	assert.Equal(t, DefaultMaxArbitrations, fresh.DuoReview.MaxArbitrations)
}
