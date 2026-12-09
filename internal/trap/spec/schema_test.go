package spec

import (
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	actionspec "github.com/lonegunmanb/sofa/internal/action/spec"
	"github.com/lonegunmanb/sofa/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// trapTestConfig is the minimal golden config the trap decoders need: no planner, no
// runtime, no tool registry.
type trapTestConfig struct {
	*golden.BaseConfig
}

// trapPlannedBlock is the only trait the planner-side slices need; keeping it local to
// the test proves the exported surface stays inside the frozen API.
type trapPlannedBlock interface {
	golden.Block
	TrapConfig() TrapConfig
}

func initTrapConfig(t *testing.T, source string) (*trapTestConfig, error) {
	t.Helper()
	Register()
	// The action package is registered so prompts can reference action outputs.
	actionspec.Register()

	syntaxFile, diags := hclsyntax.ParseConfig([]byte(source), "trap.sofa.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())
	writeFile, diags := hclwrite.ParseConfig([]byte(source), "trap.sofa.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())
	body, ok := syntaxFile.Body.(*hclsyntax.Body)
	require.True(t, ok)

	cfg := &trapTestConfig{BaseConfig: config.NewBaseConfig(golden.NewBaseConfigArgs{
		DslAbbreviation: "sofa",
		DslFullName:     "sofa",
	})}
	if err := golden.InitConfig(cfg, golden.AsHclBlocks(body.Blocks, writeFile.Body().Blocks())); err != nil {
		return cfg, err
	}
	return cfg, cfg.RunPlan()
}

func mustTrapConfig(t *testing.T, source string) *trapTestConfig {
	t.Helper()
	cfg, err := initTrapConfig(t, source)
	require.NoError(t, err)
	return cfg
}

func requireTrapError(t *testing.T, source, want string) {
	t.Helper()
	_, err := initTrapConfig(t, source)
	require.Error(t, err)
	require.ErrorContains(t, err, want)
}

func (c *trapTestConfig) MustTrapConfig(t *testing.T, trapType, name string) TrapConfig {
	t.Helper()
	for _, block := range golden.Blocks[trapPlannedBlock](c.BaseConfig) {
		planned := block.TrapConfig()
		if planned.Type == trapType && planned.Name == name {
			return planned
		}
	}
	t.Fatalf("missing planned trap block %q %q", trapType, name)
	return TrapConfig{}
}

func trapValueOf(t *testing.T, cfg *trapTestConfig, trapType, name string) cty.Value {
	t.Helper()
	evalCtx := cfg.EvalContext()
	require.NotNil(t, evalCtx)
	trapValue, ok := evalCtx.Variables["trap"]
	require.True(t, ok, "trap blocks must be published under the trap variable")
	require.True(t, trapValue.Type().IsObjectType())
	require.True(t, trapValue.Type().HasAttribute(trapType), "missing trap type %q", trapType)
	typeValue := trapValue.GetAttr(trapType)
	require.True(t, typeValue.Type().HasAttribute(name), "missing trap %q under type %q", name, trapType)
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

// humanTrapSource renders a minimal valid human trap with the given extra body lines.
func humanTrapSource(extra string) string {
	return `
trap "human" "review" {
  prompt = "Review please"

  option "approve" {
    label = "Approve"
  }
  option "reject" {
    label = "Reject"
  }

  pass_on = ["approve"]
` + extra + `
}
`
}

func TestTrapRegistryIsOrderedAndIdempotent(t *testing.T) {
	Register()
	Register()

	require.Equal(t, []string{TypeHuman, TypeTimer, TypeProbe, TypeGitHubPR}, Types())

	for _, trapType := range []string{TypeHuman, TypeTimer, TypeProbe, TypeGitHubPR} {
		entry, ok := Lookup(trapType)
		require.True(t, ok)
		require.Equal(t, trapType, entry.Type)
		require.NotNil(t, entry.New)
		require.Equal(t, BlockName, entry.New().BlockType())
		require.Equal(t, trapType, entry.New().Type())
		require.Equal(t, 3, entry.New().AddressLength())
	}

	_, ok := Lookup("nope")
	require.False(t, ok)
}

func TestTrapBlockRequiresTwoLabels(t *testing.T) {
	_, err := initTrapConfig(t, `trap "human" {}`)
	require.Error(t, err)
	require.ErrorContains(t, err, "Missing trap block name")
}

func TestTrapUnknownTypeRejected(t *testing.T) {
	_, err := initTrapConfig(t, `trap "nope" "x" {}`)
	require.Error(t, err)
	require.ErrorContains(t, err, "unregistered trap: nope")
}

func TestTrapForbidsEnabledAttribute(t *testing.T) {
	cases := map[string]string{
		TypeHuman:    `trap "human" "review" { enabled = true }`,
		TypeTimer:    `trap "timer" "bake" { enabled = true }`,
		TypeProbe:    `trap "probe" "ci" { enabled = true }`,
		TypeGitHubPR: `trap "github_pr" "merge" { enabled = true }`,
	}
	for trapType, source := range cases {
		t.Run(trapType, func(t *testing.T) {
			requireTrapError(t, source, `unsupported argument "enabled" in trap block`)
		})
	}
}

func TestTrapForbidsNestedConfigBlock(t *testing.T) {
	cases := map[string]string{
		TypeHuman: `trap "human" "review" {
  config {}
}`,
		TypeTimer: `trap "timer" "bake" {
  config {}
}`,
		TypeProbe: `trap "probe" "ci" {
  config {}
}`,
		TypeGitHubPR: `trap "github_pr" "merge" {
  config {}
}`,
	}
	for trapType, source := range cases {
		t.Run(trapType, func(t *testing.T) {
			requireTrapError(t, source, `unsupported block type "config" in trap block`)
		})
	}
}

func TestTrapAllowsMetaArgumentsAndBlocks(t *testing.T) {
	cfg := mustTrapConfig(t, `
trap "timer" "bake" {
  duration = "1m"
}

trap "human" "review" {
  depends_on = [trap.timer.bake]
  prompt     = "Review please"

  precondition {
    condition     = true
    error_message = "always true"
  }

  option "approve" {
    label = "Approve"
  }

  pass_on = ["approve"]

  dynamic "option" {
    for_each = ["reject"]

    content {
      id               = option.value
      label            = "Reject"
      require_feedback = true
    }
  }

  dynamic "rework" {
    for_each = ["changes"]

    content {
      name = rework.value
      on   = ["reject"]
    }
  }
}
`)

	planned := cfg.MustTrapConfig(t, TypeHuman, "review")
	require.Equal(t, []string{"approve", "reject"}, planned.OptionIDs())
	require.True(t, planned.Options[1].RequireFeedback)
	require.Len(t, planned.Reworks, 1)
	require.Equal(t, "changes", planned.Reworks[0].Name)
	require.Equal(t, "caller", planned.Reworks[0].Target)
}

func TestTrapNestedBlockIdentifierDiagnostics(t *testing.T) {
	requireTrapError(t, `
trap "human" "review" {
  prompt = "Review please"

  option "approve" {
    id    = "approve"
    label = "Approve"
  }

  pass_on = ["approve"]
}
`, `trap human review option block must use either a id label or the id argument, not both`)

	requireTrapError(t, `
trap "human" "review" {
  prompt = "Review please"

  dynamic "option" {
    for_each = ["approve"]

    content {
      label = "Approve"
    }
  }

  pass_on = ["approve"]
}
`, `trap human review option block requires exactly one id label`)

	requireTrapError(t, `
trap "human" "review" {
  prompt = "Review please"

  option "approve" {
    label = "Approve"
  }

  pass_on = ["approve"]

  dynamic "rework" {
    for_each = ["changes"]

    content {
      on = ["approve"]
    }
  }
}
`, `trap human review rework block requires exactly one name label`)
}

func TestTrapHumanDecodesOptionsAndPassOn(t *testing.T) {
	cfg := mustTrapConfig(t, `
trap "human" "review" {
  prompt = "Review please"

  option "approve" {
    label = "Approve"
  }
  option "reject" {
    label            = "Send back"
    require_feedback = true
  }
  option "skip" {
    label            = "Skip"
    require_feedback = false
  }

  pass_on = ["approve", "skip"]
}
`)

	planned := cfg.MustTrapConfig(t, TypeHuman, "review")
	require.Equal(t, TypeHuman, planned.Type)
	require.Equal(t, "review", planned.Name)
	require.Equal(t, "trap.human.review", planned.Address)
	require.Equal(t, []string{"approve", "reject", "skip"}, planned.OptionIDs())
	require.Equal(t, []TrapOption{
		{ID: "approve", Label: "Approve"},
		{ID: "reject", Label: "Send back", RequireFeedback: true},
		{ID: "skip", Label: "Skip", RequireFeedback: false},
	}, planned.Options)
	require.Equal(t, []string{"approve", "skip"}, planned.PassOn)
	require.Nil(t, planned.Timeout)
}

func TestTrapHumanRequiresAtLeastOneOption(t *testing.T) {
	requireTrapError(t, `
trap "human" "review" {
  prompt  = "Review please"
  pass_on = ["approve"]
}
`, `trap "human" review requires at least one option block`)
}

func TestTrapHumanRequiresPassOn(t *testing.T) {
	requireTrapError(t, `
trap "human" "review" {
  prompt = "Review please"

  option "approve" {
    label = "Approve"
  }
}
`, `trap "human" review requires the pass_on argument`)

	requireTrapError(t, `
trap "human" "review" {
  prompt = "Review please"

  option "approve" {
    label = "Approve"
  }

  pass_on = []
}
`, "trap human review pass_on must not be empty")

	requireTrapError(t, `
trap "human" "review" {
  prompt = "Review please"

  option "approve" {
    label = "Approve"
  }

  pass_on = ["nope"]
}
`, `trap human review pass_on entry "nope" is not a declared option id`)
}

func TestTrapHumanRejectsPassOnReworkOverlap(t *testing.T) {
	requireTrapError(t, humanTrapSource(`
  rework "changes" {
    on = ["approve"]
  }
`), `trap human review rework "changes" on entry "approve" is also listed in pass_on`)
}

func TestTrapProbeRejectsPassOnReworkOverlap(t *testing.T) {
	requireTrapError(t, `
trap "probe" "ci" {
  tool    = "go_tool.check"
  pass_on = ["ok"]

  rework "retry" {
    on = ["ok"]
  }
}
`, `trap probe ci rework "retry" on entry "ok" is also listed in pass_on`)
}

func TestTrapGitHubPRRejectsPassOnReworkOverlap(t *testing.T) {
	requireTrapError(t, `
trap "github_pr" "merge" {
  source    = { address = "source.repo", kind = "source" }
  pr_number = 7
  pass_on   = ["merged"]

  rework "changes" {
    on = ["merged"]
  }
}
`, `trap github_pr merge rework "changes" on entry "merged" is also listed in pass_on`)
}

func TestTrapHumanOptionValidation(t *testing.T) {
	t.Run("duplicate id", func(t *testing.T) {
		requireTrapError(t, `
trap "human" "review" {
  prompt = "Review please"

  option "approve" {
    label = "Approve"
  }
  option "approve" {
    label = "Approve again"
  }

  pass_on = ["approve"]
}
`, `trap human review option id "approve" is declared more than once`)
	})

	t.Run("blank label", func(t *testing.T) {
		requireTrapError(t, `
trap "human" "review" {
  prompt = "Review please"

  option "approve" {
    label = "  "
  }

  pass_on = ["approve"]
}
`, `trap human review option "approve" label must not be empty`)
	})

	t.Run("missing label", func(t *testing.T) {
		requireTrapError(t, `
trap "human" "review" {
  prompt = "Review please"

  option "approve" {
    require_feedback = true
  }

  pass_on = ["approve"]
}
`, `trap human review option "approve" requires the label argument`)
	})

	t.Run("non bool require_feedback", func(t *testing.T) {
		requireTrapError(t, `
trap "human" "review" {
  prompt = "Review please"

  option "approve" {
    label            = "Approve"
    require_feedback = "yes"
  }

  pass_on = ["approve"]
}
`, `trap human review option "approve" require_feedback must be a bool`)
	})

	t.Run("nested block inside option", func(t *testing.T) {
		requireTrapError(t, `
trap "human" "review" {
  prompt = "Review please"

  option "approve" {
    label = "Approve"

    extra {}
  }

  pass_on = ["approve"]
}
`, `trap human review option "approve" does not allow nested blocks`)
	})
}

func TestTrapHumanPromptSeesCallerAndActionOutputs(t *testing.T) {
	cfg := mustTrapConfig(t, `
action "git_push" "push" {}

trap "human" "review" {
  depends_on = [action.git_push.push]
  prompt     = "pushed ${caller.commit_sha} as ${action.git_push.push.commit_sha}"

  option "approve" {
    label = "Approve"
  }

  pass_on = ["approve"]
}
`)

	planned := cfg.MustTrapConfig(t, TypeHuman, "review")
	require.True(t, planned.Prompt.Type().Equals(cty.String))
	require.False(t, planned.Prompt.IsKnown())
	require.Contains(t, planned.PromptExpr, "caller.commit_sha")
	require.Contains(t, planned.PromptExpr, "action.git_push.push.commit_sha")
}

func TestTrapHumanBindsArtifactsAndSHA(t *testing.T) {
	cfg := mustTrapConfig(t, `
trap "human" "review" {
  prompt   = "Review please"
  bind_sha = "abc123"

  artifacts = [
    {
      name = "report"
      path = "out/report.md"
    },
  ]

  option "approve" {
    label = "Approve"
  }

  pass_on = ["approve"]
}
`)

	planned := cfg.MustTrapConfig(t, TypeHuman, "review")
	require.True(t, planned.BindSHA.Type().Equals(cty.String))
	require.Equal(t, "abc123", planned.BindSHA.AsString())
	require.Contains(t, planned.BindSHAExpr, "abc123")
	require.Equal(t, 1, planned.Artifacts.LengthInt())
	require.Contains(t, planned.ArtifactsExpr, "report")

	requireTrapError(t, `
trap "human" "review" {
  prompt   = "Review please"
  bind_sha = 123

  option "approve" {
    label = "Approve"
  }

  pass_on = ["approve"]
}
`, "trap human review bind_sha must be a string")

	requireTrapError(t, `
trap "human" "review" {
  prompt = "Review please"

  artifacts = [
    {
      name = "report"
    },
  ]

  option "approve" {
    label = "Approve"
  }

  pass_on = ["approve"]
}
`, "trap human review artifacts entry must be an object with non-empty string name and path")
}

func TestTrapHumanPublishesOutcomeShape(t *testing.T) {
	cfg := mustTrapConfig(t, humanTrapSource(""))

	planned := cfg.MustTrapConfig(t, TypeHuman, "review")
	requireValueKeys(t, planned.Value(), "address", "kind", "type", "name", "outcome", "feedback")

	value := trapValueOf(t, cfg, TypeHuman, "review")
	requireValueKeys(t, value, "address", "kind", "type", "name", "outcome", "feedback", "id")
	require.Equal(t, "trap.human.review", value.GetAttr("address").AsString())
	require.Equal(t, "trap", value.GetAttr("kind").AsString())
	require.Equal(t, TypeHuman, value.GetAttr("type").AsString())
	require.Equal(t, "review", value.GetAttr("name").AsString())
	for _, name := range []string{"outcome", "feedback"} {
		attribute := value.GetAttr(name)
		require.True(t, attribute.Type().Equals(cty.String), "%s must be a string", name)
		require.False(t, attribute.IsKnown(), "%s must stay unknown during plan", name)
	}
}

func TestTrapTimerDecodesDurationAndPublishesCompletedAt(t *testing.T) {
	cfg := mustTrapConfig(t, `
trap "timer" "bake" {
  duration = "10m"
}
`)

	planned := cfg.MustTrapConfig(t, TypeTimer, "bake")
	require.Equal(t, TypeTimer, planned.Type)
	require.Equal(t, "trap.timer.bake", planned.Address)
	require.NotNil(t, planned.Duration)
	require.Equal(t, 10*time.Minute, *planned.Duration)
	require.Equal(t, "10m", planned.DurationRaw)
	requireValueKeys(t, planned.Value(), "address", "kind", "type", "name", "completed_at")

	value := trapValueOf(t, cfg, TypeTimer, "bake")
	requireValueKeys(t, value, "address", "kind", "type", "name", "completed_at", "id")
	completedAt := value.GetAttr("completed_at")
	require.True(t, completedAt.Type().Equals(cty.String))
	require.False(t, completedAt.IsKnown())
}

func TestTrapTimerForbidsPassOnOptionAndRework(t *testing.T) {
	requireTrapError(t, `
trap "timer" "bake" {
  duration = "1m"
  pass_on  = ["ok"]
}
`, `trap "timer" bake does not accept the pass_on argument`)

	requireTrapError(t, `
trap "timer" "bake" {
  duration = "1m"

  option "ok" {
    label = "OK"
  }
}
`, `trap "timer" bake does not accept the option block`)

	requireTrapError(t, `
trap "timer" "bake" {
  duration = "1m"

  rework "again" {
    on = ["failed"]
  }
}
`, `trap "timer" bake does not accept the rework block`)
}

func TestTrapTimeoutMustBePositiveDuration(t *testing.T) {
	for _, invalid := range []string{`"0s"`, `"-1m"`, `"abc"`, `""`, `30`} {
		requireTrapError(t, `
trap "timer" "bake" {
  duration = "1m"
  timeout  = `+invalid+`
}
`, "trap timer bake timeout must be a positive Go duration")
	}

	cfg := mustTrapConfig(t, `
trap "timer" "bake" {
  duration = "1m"
  timeout  = "30m"
}
`)
	planned := cfg.MustTrapConfig(t, TypeTimer, "bake")
	require.NotNil(t, planned.Timeout)
	require.Equal(t, 30*time.Minute, *planned.Timeout)
	require.Equal(t, "30m", planned.TimeoutRaw)
}

func TestTrapReworkDefaultsAndTargets(t *testing.T) {
	cases := map[string]struct {
		target     string
		wantTarget string
		wantRaw    string
	}{
		"omitted": {
			target:     "",
			wantTarget: "caller",
			wantRaw:    "",
		},
		"quoted caller": {
			target:     `target = "caller"`,
			wantTarget: "caller",
			wantRaw:    `"caller"`,
		},
		"traversal caller": {
			target:     "target = caller",
			wantTarget: "caller",
			wantRaw:    "caller",
		},
		"quoted worker": {
			target:     `target = "worker.upstream"`,
			wantTarget: "worker.upstream",
			wantRaw:    `"worker.upstream"`,
		},
		"traversal worker": {
			target:     "target = worker.upstream",
			wantTarget: "worker.upstream",
			wantRaw:    "worker.upstream",
		},
		"traversal worker index": {
			target:     "target = worker.upstream[0]",
			wantTarget: "worker.upstream[0]",
			wantRaw:    "worker.upstream[0]",
		},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := mustTrapConfig(t, humanTrapSource(`
  rework "changes" {
    on = ["reject"]
    `+testCase.target+`
  }
`))
			planned := cfg.MustTrapConfig(t, TypeHuman, "review")
			require.Len(t, planned.Reworks, 1)
			rework := planned.Reworks[0]
			require.Equal(t, "changes", rework.Name)
			require.Equal(t, []string{"reject"}, rework.On)
			require.Equal(t, testCase.wantTarget, rework.Target)
			require.Equal(t, testCase.wantRaw, rework.TargetRaw)
			require.Equal(t, DefaultMaxReworks, rework.MaxReworks)
			require.False(t, rework.MaxReworksSet)
		})
	}

	cfg := mustTrapConfig(t, humanTrapSource(`
  rework "changes" {
    on          = ["reject"]
    max_reworks = 3
  }
`))
	rework := cfg.MustTrapConfig(t, TypeHuman, "review").Reworks[0]
	require.Equal(t, 3, rework.MaxReworks)
	require.True(t, rework.MaxReworksSet)
}

func TestTrapReworkRejectsInvalidTarget(t *testing.T) {
	for _, target := range []string{
		"target = merge.upstream",
		"target = source.repo",
		`target = "worker"`,
		`target = "nope"`,
		"target = worker",
		"target = caller.name",
		"target = worker.upstream.child",
	} {
		requireTrapError(t, humanTrapSource(`
  rework "changes" {
    on = ["reject"]
    `+target+`
  }
`), `trap human review rework "changes" target must be "caller" or "worker.<name>"`)
	}
}

func TestTrapReworkValidatesOn(t *testing.T) {
	requireTrapError(t, humanTrapSource(`
  rework "changes" {
    target = caller
  }
`), `trap human review rework "changes" requires the on argument`)

	requireTrapError(t, humanTrapSource(`
  rework "changes" {
    on = []
  }
`), `trap human review rework "changes" on must not be empty`)

	requireTrapError(t, humanTrapSource(`
  rework "changes" {
    on = [1]
  }
`), `trap human review rework "changes" on must be a list of non-empty strings`)

	requireTrapError(t, humanTrapSource(`
  rework "changes" {
    on = ["reject"]
  }
  rework "changes" {
    on = ["reject"]
  }
`), `trap human review rework name "changes" is declared more than once`)

	requireTrapError(t, humanTrapSource(`
  rework "changes" {
    on = ["nope"]
  }
`), `trap human review rework "changes" on entry "nope" is not a declared option id`)

	requireTrapError(t, humanTrapSource(`
  rework "changes" {
    on          = ["reject"]
    max_reworks = 0
  }
`), `trap human review rework "changes" max_reworks must be a positive integer`)
}

func TestTrapProbeValidatesFieldsAndDefaults(t *testing.T) {
	requireTrapError(t, `
trap "probe" "ci" {
  pass_on = ["ok"]
}
`, `trap "probe" ci requires the tool argument`)

	requireTrapError(t, `
trap "probe" "ci" {
  tool = "go_tool.check"
}
`, `trap "probe" ci requires the pass_on argument`)

	requireTrapError(t, `
trap "probe" "ci" {
  tool    = "go_tool.check"
  pass_on = []
}
`, "trap probe ci pass_on must not be empty")

	cfg := mustTrapConfig(t, `
trap "probe" "ci" {
  tool = "go_tool.check"

  pass_on = ["ok"]
}
`)
	planned := cfg.MustTrapConfig(t, TypeProbe, "ci")
	require.Equal(t, "go_tool.check", planned.Tool)
	require.NotNil(t, planned.PollInterval)
	require.Equal(t, DefaultPollInterval, *planned.PollInterval)
	require.Equal(t, "", planned.PollIntervalRaw)
	require.Equal(t, []string{"ok"}, planned.PassOn)

	cfg = mustTrapConfig(t, `
trap "probe" "ci" {
  tool          = "go_tool.check"
  poll_interval = "30s"
  pass_on       = ["anything", "really"]

  sandbox = {
    address = "sandbox.go_env"
    kind    = "sandbox"
  }

  env_refs = {
    GOFLAGS = "SOFA_GOFLAGS"
  }

  input = {
    package = "./..."
  }

  rework "retry" {
    on = ["failed"]
  }
}
`)
	planned = cfg.MustTrapConfig(t, TypeProbe, "ci")
	require.Equal(t, 30*time.Second, *planned.PollInterval)
	require.Equal(t, "30s", planned.PollIntervalRaw)
	require.Equal(t, []string{"anything", "really"}, planned.PassOn)
	require.True(t, planned.Sandbox.Type().IsObjectType())
	require.Equal(t, "sandbox.go_env", planned.Sandbox.GetAttr("address").AsString())
	require.Equal(t, map[string]string{"GOFLAGS": "SOFA_GOFLAGS"}, planned.EnvRefs)
	require.True(t, planned.Input.Type().IsObjectType())
	require.Equal(t, "./...", planned.Input.GetAttr("package").AsString())
	require.Contains(t, planned.InputExpr, "package")
	require.Len(t, planned.Reworks, 1)
	require.Equal(t, "caller", planned.Reworks[0].Target)

	requireTrapError(t, `
trap "probe" "ci" {
  tool    = "go_tool.check"
  pass_on = ["ok"]

  sandbox = {
    address = "worker.review"
    kind    = "worker"
  }
}
`, `trap "probe" ci sandbox must reference a sandbox block`)

	requireTrapError(t, `
trap "probe" "ci" {
  tool    = "go_tool.check"
  pass_on = ["ok"]

  env_refs = {
    "1BAD" = "OK"
  }
}
`, `trap probe ci env_refs key "1BAD" is not a valid environment variable name`)

	requireTrapError(t, `
trap "probe" "ci" {
  tool    = "go_tool.check"
  pass_on = ["ok"]

  env_refs = {
    OK = "1BAD"
  }
}
`, `trap probe ci env_refs value "1BAD" for key "OK" is not a valid environment variable name`)

	requireTrapError(t, `
trap "probe" "ci" {
  tool    = "go_tool.check"
  pass_on = ["ok"]

  input = "nope"
}
`, "trap probe ci input must be an object")

	requireTrapError(t, `
trap "probe" "ci" {
  tool          = "go_tool.check"
  poll_interval = "0s"
  pass_on       = ["ok"]
}
`, "trap probe ci poll_interval must be a positive Go duration")
}

func TestTrapGitHubPRValidatesEnums(t *testing.T) {
	requireTrapError(t, `
trap "github_pr" "merge" {
  pr_number = 1
  pass_on   = ["merged"]
}
`, `trap "github_pr" merge requires the source argument`)

	requireTrapError(t, `
trap "github_pr" "merge" {
  pr_number = 1
  pass_on   = ["merged"]

  source = {
    address = "sandbox.go_env"
    kind    = "sandbox"
  }
}
`, `trap "github_pr" merge source must reference a source block`)

	requireTrapError(t, `
trap "github_pr" "merge" {
  pass_on = ["merged"]

  source = {
    address = "source.repo"
    kind    = "source"
  }
}
`, `trap "github_pr" merge requires the pr_number argument`)

	for _, invalid := range []string{"0", "-3", "1.5"} {
		requireTrapError(t, `
trap "github_pr" "merge" {
  pr_number = `+invalid+`
  pass_on   = ["merged"]

  source = {
    address = "source.repo"
    kind    = "source"
  }
}
`, `trap "github_pr" merge pr_number must be a positive integer`)
	}

	cfg := mustTrapConfig(t, `
action "github_pr" "open" {}

trap "github_pr" "merge" {
  depends_on = [action.github_pr.open]
  pr_number  = action.github_pr.open.pr_number
  pass_on    = ["merged"]

  source = {
    address = "source.repo"
    kind    = "source"
  }
}
`)
	planned := cfg.MustTrapConfig(t, TypeGitHubPR, "merge")
	require.False(t, planned.PRNumber.IsKnown())
	require.True(t, planned.PRNumber.Type().Equals(cty.Number))
	require.Contains(t, planned.PRNumberExpr, "action.github_pr.open.pr_number")

	requireTrapError(t, `
trap "github_pr" "merge" {
  pr_number = 7
  pass_on   = ["closed"]

  source = {
    address = "source.repo"
    kind    = "source"
  }
}
`, `trap github_pr merge pass_on entry "closed" is not a valid github_pr outcome`)

	requireTrapError(t, `
trap "github_pr" "merge" {
  pr_number = 7
  pass_on   = ["merged"]

  source = {
    address = "source.repo"
    kind    = "source"
  }

  rework "again" {
    on = ["rejected"]
  }
}
`, `trap github_pr merge rework "again" on entry "rejected" is not a valid github_pr rework outcome`)

	cfg = mustTrapConfig(t, `
trap "github_pr" "merge" {
  pr_number = 7
  pass_on   = ["approved", "checks_passed"]

  source = {
    address = "source.repo"
    kind    = "source"
  }

  rework "again" {
    on = ["changes_requested", "checks_failed"]
  }
}
`)
	planned = cfg.MustTrapConfig(t, TypeGitHubPR, "merge")
	require.False(t, planned.ChecksFailFast)
	require.Equal(t, []string{"approved", "checks_passed"}, planned.PassOn)
	require.Equal(t, []string{"changes_requested", "checks_failed"}, planned.Reworks[0].On)
	require.Equal(t, DefaultPollInterval, *planned.PollInterval)

	cfg = mustTrapConfig(t, `
trap "github_pr" "merge" {
  pr_number         = 7
  pass_on           = ["merged"]
  checks_fail_fast  = true
  poll_interval     = "2m"

  source = {
    address = "source.repo"
    kind    = "source"
  }
}
`)
	planned = cfg.MustTrapConfig(t, TypeGitHubPR, "merge")
	require.True(t, planned.ChecksFailFast)
	require.Equal(t, 2*time.Minute, *planned.PollInterval)
	require.Equal(t, "2m", planned.PollIntervalRaw)
}

func TestTrapGitHubPRPublishesContractShape(t *testing.T) {
	cfg := mustTrapConfig(t, `
trap "github_pr" "merge" {
  pr_number = 42
  pass_on   = ["merged"]

  source = {
    address = "source.repo"
    kind    = "source"
  }
}
`)

	contractKeys := []string{
		"address", "kind", "type", "name", "pr_number",
		"outcome", "state", "merge_commit_sha", "url", "branch", "commit_sha",
	}
	planned := cfg.MustTrapConfig(t, TypeGitHubPR, "merge")
	requireValueKeys(t, planned.Value(), contractKeys...)

	value := trapValueOf(t, cfg, TypeGitHubPR, "merge")
	requireValueKeys(t, value, append(contractKeys, "id")...)
	require.Equal(t, "trap.github_pr.merge", value.GetAttr("address").AsString())
	require.Equal(t, "trap", value.GetAttr("kind").AsString())

	prNumber, _ := value.GetAttr("pr_number").Unmark()
	require.True(t, prNumber.IsKnown())
	require.True(t, prNumber.Type().Equals(cty.Number))
	require.Equal(t, "42", prNumber.AsBigFloat().Text('f', -1))

	for _, name := range []string{"outcome", "state", "merge_commit_sha", "url", "branch", "commit_sha"} {
		attribute := value.GetAttr(name)
		require.True(t, attribute.Type().Equals(cty.String), "%s must be a string", name)
		require.False(t, attribute.IsKnown(), "%s must stay unknown during plan", name)
	}
}

func TestTrapConfigCloneIsDefensive(t *testing.T) {
	cfg := mustTrapConfig(t, humanTrapSource(`
  rework "changes" {
    on          = ["reject"]
    max_reworks = 3
  }
`))

	planned := cfg.MustTrapConfig(t, TypeHuman, "review")
	cloned := planned.Clone()
	cloned.PassOn[0] = "mutated"
	cloned.Reworks[0].On[0] = "mutated"
	cloned.Options[0].Label = "mutated"

	original := cfg.MustTrapConfig(t, TypeHuman, "review")
	require.Equal(t, []string{"approve"}, original.PassOn)
	require.Equal(t, []string{"reject"}, original.Reworks[0].On)
	require.Equal(t, "Approve", original.Options[0].Label)
	require.Equal(t, []string{"approve", "reject"}, original.OptionIDs())
}

func TestTrapTimerRequiresDuration(t *testing.T) {
	requireTrapError(t, `trap "timer" "bake" {}`, `trap "timer" bake requires the duration argument`)
	requireTrapError(t, `
trap "timer" "bake" {
  duration = "0s"
}
`, "trap timer bake duration must be a positive Go duration")
}

func TestTrapPassOnRejectsNonListValues(t *testing.T) {
	for _, invalid := range []string{`"approve"`, `true`, `{}`} {
		requireTrapError(t, `
trap "probe" "ci" {
  tool    = "go_tool.check"
  pass_on = `+invalid+`
}
`, "trap probe ci pass_on must be a list of non-empty strings")
	}
}

func TestTrapAttributeAndNestedBlockDiagnostics(t *testing.T) {
	humanPrefix := `
trap "human" "review" {
`

	requireTrapError(t, humanPrefix+`
  option "approve" {
    label = "Approve"
  }

  pass_on = ["approve"]
}
`, `trap "human" review requires the prompt argument`)

	requireTrapError(t, humanPrefix+`
  prompt = 42

  option "approve" {
    label = "Approve"
  }

  pass_on = ["approve"]
}
`, `trap human review prompt must be a string`)

	requireTrapError(t, humanPrefix+`
  prompt = "   "

  option "approve" {
    label = "Approve"
  }

  pass_on = ["approve"]
}
`, `trap human review prompt must not be empty`)

	requireTrapError(t, humanPrefix+`
  prompt   = "Review please"
  bind_sha = "  "

  option "approve" {
    label = "Approve"
  }

  pass_on = ["approve"]
}
`, `trap human review bind_sha must not be empty`)

	requireTrapError(t, humanPrefix+`
  prompt    = "Review please"
  artifacts = "nope"

  option "approve" {
    label = "Approve"
  }

  pass_on = ["approve"]
}
`, `trap human review artifacts must be a list of artifact objects`)

	requireTrapError(t, humanPrefix+`
  prompt = "Review please"

  option "approve" {
    label = 1
  }

  pass_on = ["approve"]
}
`, `trap human review option "approve" label must be a string`)

	requireTrapError(t, humanPrefix+`
  prompt = "Review please"

  option "approve" {
    label = "Approve"
    extra = true
  }

  pass_on = ["approve"]
}
`, `unsupported argument "extra" in option block`)

	requireTrapError(t, humanPrefix+`
  prompt = "Review please"

  option {
    id    = 1
    label = "Approve"
  }

  pass_on = ["approve"]
}
`, `trap human review option block id argument must be a string`)

	humanWithRework := humanPrefix + `
  prompt = "Review please"

  option "approve" {
    label = "Approve"
  }
  option "reject" {
    label = "Send back"
  }

  pass_on = ["approve"]

`
	requireTrapError(t, humanWithRework+`
  rework "changes" {
    name = "changes"
    on   = ["reject"]
  }
}
`, `trap human review rework block must use either a name label or the name argument, not both`)

	requireTrapError(t, humanWithRework+`
  rework {
    name = 1
    on   = ["reject"]
  }
}
`, `trap human review rework block name argument must be a string`)

	requireTrapError(t, humanWithRework+`
  rework "changes" {
    on    = ["reject"]
    extra = true
  }
}
`, `unsupported argument "extra" in rework block`)

	requireTrapError(t, humanWithRework+`
  rework "changes" {
    on = ["reject"]

    extra {}
  }
}
`, `trap human review rework "changes" does not allow nested blocks`)

	requireTrapError(t, `
trap "probe" "ci" {
  tool    = 1
  pass_on = ["ok"]
}
`, `trap probe ci tool must be a string`)

	requireTrapError(t, `
trap "probe" "ci" {
  tool    = "   "
  pass_on = ["ok"]
}
`, `trap probe ci tool must not be empty`)

	requireTrapError(t, `
trap "probe" "ci" {
  tool    = "go_tool.check"
  input   = "nope"
  pass_on = ["ok"]
}
`, `trap probe ci input must be an object`)

	requireTrapError(t, `
trap "probe" "ci" {
  tool     = "go_tool.check"
  env_refs = "PATH"
  pass_on  = ["ok"]
}
`, `trap probe ci env_refs must be a map of strings`)

	requireTrapError(t, `
trap "probe" "ci" {
  tool    = "go_tool.check"
  sandbox = { address = "source.repo", kind = "source" }
  pass_on = ["ok"]
}
`, `trap "probe" ci sandbox must reference a sandbox block`)

	requireTrapError(t, `
trap "github_pr" "merge" {
  source           = { address = "source.repo", kind = "source" }
  pr_number        = 7
  checks_fail_fast = "yes"
  pass_on          = ["merged"]
}
`, `trap github_pr merge checks_fail_fast must be a bool`)

	requireTrapError(t, `
trap "github_pr" "merge" {
  source    = { address = "sandbox.env", kind = "sandbox" }
  pr_number = 7
  pass_on   = ["merged"]
}
`, `trap "github_pr" merge source must reference a source block`)
}

func TestPollTrapTolerationsStatic(t *testing.T) {
	cfg := mustTrapConfig(t, `
trap "probe" "ci" {
  tool        = "go_tool.check"
  pass_on     = ["ok"]
  tolerations = ["upgrading", "canary", "upgrading"]
}
`)
	planned := cfg.MustTrapConfig(t, TypeProbe, "ci")
	require.Equal(t, []string{"canary", "upgrading"}, planned.Tolerations)
	require.Contains(t, planned.TolerationsExpr, "upgrading")

	cfg = mustTrapConfig(t, `
trap "github_pr" "land" {
  source      = {
    address = "source.project"
    kind    = "source"
  }
  pr_number   = 7
  pass_on     = ["merged"]
  tolerations = ["linux", "gpu"]
}
`)
	planned = cfg.MustTrapConfig(t, TypeGitHubPR, "land")
	require.Equal(t, []string{"gpu", "linux"}, planned.Tolerations)
	require.Contains(t, planned.TolerationsExpr, "linux")
}

func TestPollTrapTolerationsDefersDynamicValues(t *testing.T) {
	cfg := mustTrapConfig(t, `
trap "probe" "ci" {
  tool        = "go_tool.check"
  pass_on     = ["ok"]
  tolerations = jsondecode(caller.result).probe_tolerations
}
`)
	planned := cfg.MustTrapConfig(t, TypeProbe, "ci")
	require.Empty(t, planned.Tolerations)
	require.Equal(t, "jsondecode(caller.result).probe_tolerations", planned.TolerationsExpr)
}

func TestPollTrapTolerationsRejectInvalidStaticValue(t *testing.T) {
	requireTrapError(t, `
trap "probe" "ci" {
  tool        = "go_tool.check"
  pass_on     = ["ok"]
  tolerations = ["has space"]
}
`, "tolerations")
}

func TestControlPlaneTrapsRejectTolerations(t *testing.T) {
	requireTrapError(t, `
trap "human" "review" {
  prompt      = "ok?"
  pass_on     = ["approved"]
  tolerations = ["canary"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label = "Reject"
  }
}
`, `unsupported argument "tolerations" in trap "human" block: human traps run on the control plane without scheduling onto a worker`)

	requireTrapError(t, `
trap "timer" "wait" {
  duration    = "1m"
  tolerations = ["canary"]
}
`, `unsupported argument "tolerations" in trap "timer" block: timer traps run on the control plane without scheduling onto a worker`)
}

func TestTrapTolerationsCloneIsDeep(t *testing.T) {
	original := TrapConfig{Tolerations: []string{"canary"}, TolerationsExpr: "[\"canary\"]"}
	cloned := original.Clone()
	cloned.Tolerations[0] = "mutated"
	require.Equal(t, []string{"canary"}, original.Tolerations)
}
