package spec

import (
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/config"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

type actionTestConfig struct {
	*golden.BaseConfig
}

// actionToolRegistryConfig layers a fake tool registry over the minimal action config so
// registry-aware tool-action tests can run without planner plumbing. The default
// actionTestConfig deliberately does NOT implement spec.ToolRegistry, which keeps every
// 048a decoding test on the "no registry -> dynamic result" path.
type actionToolRegistryConfig struct {
	*actionTestConfig
	tools map[string]workerspec.ModuleToolInfo
}

func (c *actionToolRegistryConfig) LookupRegisteredTool(id string) (workerspec.ModuleToolInfo, bool) {
	info, ok := c.tools[id]
	return info, ok
}

func initActionConfig(t *testing.T, source string) (*actionTestConfig, error) {
	t.Helper()
	return initActionConfigWithRegistry(t, source, nil)
}

func initActionConfigWithRegistry(t *testing.T, source string, tools map[string]workerspec.ModuleToolInfo) (*actionTestConfig, error) {
	t.Helper()
	Register()

	syntaxFile, diags := hclsyntax.ParseConfig([]byte(source), "action.sofa.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())
	writeFile, diags := hclwrite.ParseConfig([]byte(source), "action.sofa.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())
	body, ok := syntaxFile.Body.(*hclsyntax.Body)
	require.True(t, ok)

	cfg := &actionTestConfig{BaseConfig: config.NewBaseConfig(golden.NewBaseConfigArgs{
		DslAbbreviation: "sofa",
		DslFullName:     "sofa",
	})}
	var target golden.Config = cfg
	if tools != nil {
		target = &actionToolRegistryConfig{actionTestConfig: cfg, tools: tools}
	}
	if err := golden.InitConfig(target, golden.AsHclBlocks(body.Blocks, writeFile.Body().Blocks())); err != nil {
		return cfg, err
	}
	return cfg, cfg.RunPlan()
}

func mustActionConfig(t *testing.T, source string) *actionTestConfig {
	t.Helper()
	cfg, err := initActionConfig(t, source)
	require.NoError(t, err)
	return cfg
}

func actionValueOf(t *testing.T, cfg *actionTestConfig, actionType, name string) cty.Value {
	t.Helper()
	evalCtx := cfg.EvalContext()
	require.NotNil(t, evalCtx)
	actionValue, ok := evalCtx.Variables["action"]
	require.True(t, ok, "action blocks must be published under the action variable")
	require.True(t, actionValue.Type().IsObjectType())
	require.True(t, actionValue.Type().HasAttribute(actionType), "missing action type %q", actionType)
	typeValue := actionValue.GetAttr(actionType)
	require.True(t, typeValue.Type().HasAttribute(name), "missing action %q under type %q", name, actionType)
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

func TestActionRegistryIsOrderedAndIdempotent(t *testing.T) {
	Register()
	Register()

	require.Equal(t, []string{TypeTool, TypeGitPush, TypeGitHubPR}, Types())

	for _, actionType := range []string{TypeTool, TypeGitPush, TypeGitHubPR} {
		entry, ok := Lookup(actionType)
		require.True(t, ok)
		require.Equal(t, actionType, entry.Type)
		require.NotNil(t, entry.New)
	}

	_, ok := Lookup("nope")
	require.False(t, ok)
}

func TestActionBlockRequiresTwoLabels(t *testing.T) {
	_, err := initActionConfig(t, `action "tool" {}`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "Missing action block name")
}

func TestActionUnknownTypeRejected(t *testing.T) {
	_, err := initActionConfig(t, `action "nope" "x" {}`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unregistered action: nope")
}

func TestActionForbidsEnabledAttribute(t *testing.T) {
	sources := map[string]string{
		TypeTool: `
action "tool" "list_files" {
  tool    = "go_tool.list"
  enabled = true
}`,
		TypeGitPush:  "action \"git_push\" \"push\" {\n  enabled = true\n}",
		TypeGitHubPR: "action \"github_pr\" \"open\" {\n  enabled = true\n}",
	}
	for actionType, source := range sources {
		t.Run(actionType, func(t *testing.T) {
			_, err := initActionConfig(t, source)
			require.Error(t, err)
			require.Contains(t, err.Error(), `unsupported argument "enabled" in action block`)
		})
	}
}

func TestActionRejectsUnknownAttribute(t *testing.T) {
	_, err := initActionConfig(t, `action "git_push" "push" { nope = 1 }`)
	require.Error(t, err)
	require.Contains(t, err.Error(), `unsupported argument "nope" in action block`)
}

func TestActionRejectsUnknownNestedBlock(t *testing.T) {
	_, err := initActionConfig(t, `
action "git_push" "push" {
  foo {}
}`)
	require.Error(t, err)
	require.Contains(t, err.Error(), `unsupported block type "foo" in action block`)
}

func TestActionRejectsLabelledNestedBlocks(t *testing.T) {
	_, err := initActionConfig(t, `
action "git_push" "push" {
  retry "x" {}
}`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "retry block does not accept labels")

	_, err = initActionConfig(t, `
action "git_push" "push" {
  config "x" {}
}`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "config block does not accept labels")
}

func TestActionEnvRefsMustBeValidEnvNames(t *testing.T) {
	_, err := initActionConfig(t, `action "git_push" "push" { env_refs = { "1BAD" = "GITHUB_TOKEN" } }`)
	require.Error(t, err)
	require.Contains(t, err.Error(), `action env_refs key "1BAD" is not a valid environment variable name`)

	_, err = initActionConfig(t, `action "git_push" "push" { env_refs = { GITHUB_TOKEN = "1BAD" } }`)
	require.Error(t, err)
	require.Contains(t, err.Error(), `action env_refs value "1BAD" for key "GITHUB_TOKEN" is not a valid environment variable name`)

	_, err = initActionConfig(t, `action "git_push" "push" { env_refs = "GITHUB_TOKEN" }`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "action env_refs must be a map of strings")

	cfg := mustActionConfig(t, `action "git_push" "push" { env_refs = { GITHUB_TOKEN = "GITHUB_ACTIONS_TOKEN" } }`)
	require.Equal(t, map[string]string{"GITHUB_TOKEN": "GITHUB_ACTIONS_TOKEN"}, cfg.MustActionConfig(t, TypeGitPush, "push").EnvRefs)
}

func (c *actionTestConfig) MustActionConfig(t *testing.T, actionType, name string) ActionConfig {
	t.Helper()
	for _, block := range golden.Blocks[PlannedBlock](c) {
		cfg := block.ActionConfig()
		if cfg.Type == actionType && cfg.Name == name {
			return cfg
		}
	}
	t.Fatalf("action %s.%s not planned", actionType, name)
	return ActionConfig{}
}

func TestActionAllowsAtMostOneRetryAndOneConfigBlock(t *testing.T) {
	cfg := mustActionConfig(t, `action "git_push" "push" {}`)
	planned := cfg.MustActionConfig(t, TypeGitPush, "push")
	require.False(t, planned.HasRetry)
	require.False(t, planned.HasConfig)

	cfg = mustActionConfig(t, `
action "git_push" "push" {
  retry {
    lifecycle_retries = 3
    interval_seconds  = 5
  }
  config {
    ref = "main"
  }
}
`)
	planned = cfg.MustActionConfig(t, TypeGitPush, "push")
	require.True(t, planned.HasRetry)
	require.Equal(t, 3, *planned.Retry.LifecycleRetries)
	require.Equal(t, "5s", planned.Retry.Interval.String())
	require.True(t, planned.HasConfig)

	_, err := initActionConfig(t, `
action "git_push" "push" {
  retry {}
  retry {}
}
`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "action block allows at most one retry block")

	_, err = initActionConfig(t, `
action "git_push" "push" {
  config {}
  config {}
}
`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "action block allows at most one config block")
}

func TestActionRetryRejectsUnknownArgumentAndNestedBlocks(t *testing.T) {
	_, err := initActionConfig(t, `
action "git_push" "push" {
  retry {
    nope = 1
  }
}
`)
	require.Error(t, err)
	require.Contains(t, err.Error(), `unsupported argument "nope" in retry block`)

	_, err = initActionConfig(t, `
action "git_push" "push" {
  retry {
    foo {}
  }
}
`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "retry block does not allow nested blocks")
}

func TestActionRetryRejectsInvalidOverrides(t *testing.T) {
	cases := map[string]struct {
		body    string
		wantErr string
	}{
		"negative lifecycle retries": {
			body:    "lifecycle_retries = -1",
			wantErr: "action retry: lifecycle retries must not be negative",
		},
		"negative model call retries": {
			body:    "model_call_retries = -1",
			wantErr: "action retry: model call retries must not be negative",
		},
		"zero interval": {
			body:    "interval_seconds = 0",
			wantErr: "action retry: retry interval must be positive",
		},
		"negative interval": {
			body:    "interval_seconds = -5",
			wantErr: "action retry interval_seconds is out of range",
		},
		"max interval below interval": {
			body:    "interval_seconds = 30\n    max_interval_seconds = 10",
			wantErr: "action retry: maximum retry interval must not be less than retry interval",
		},
		"fractional retries": {
			body:    "lifecycle_retries = 1.5",
			wantErr: "action retry lifecycle_retries must be a finite whole integer",
		},
		"non numeric retries": {
			body:    `lifecycle_retries = "3"`,
			wantErr: "action retry lifecycle_retries must be an integer",
		},
		"invalid error message regex": {
			body:    `error_message_regex = "("`,
			wantErr: "action retry: compile error message regex",
		},
		"blank error message regex": {
			body:    `error_message_regex = [" "]`,
			wantErr: "action retry error_message_regex must not contain blank entries",
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := initActionConfig(t, `
action "git_push" "push" {
  retry {
    `+testCase.body+`
  }
}
`)
			require.Error(t, err)
			require.Contains(t, err.Error(), testCase.wantErr)
		})
	}
}

func TestActionToolSandboxMustBeSandboxBlockReference(t *testing.T) {
	cases := map[string]struct {
		sandbox string
		wantErr string
	}{
		"plain string": {
			sandbox: `"sandbox.go_env"`,
			wantErr: "action sandbox must reference a sandbox object",
		},
		"object without reference attributes": {
			sandbox: `{ foo = "bar" }`,
			wantErr: "action sandbox must reference a sandbox block",
		},
		"object referencing another kind": {
			sandbox: `{ address = "worker.review", kind = "worker" }`,
			wantErr: `action sandbox must reference a sandbox block (got "worker")`,
		},
		"object with empty address": {
			sandbox: `{ address = "  ", kind = "sandbox" }`,
			wantErr: "action sandbox reference address must be a non-empty string",
		},
		"object with non string kind": {
			sandbox: `{ address = "sandbox.go_env", kind = 1 }`,
			wantErr: `action sandbox reference kind must be "sandbox"`,
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := initActionConfig(t, `
action "tool" "list_files" {
  tool    = "go_tool.list"
  sandbox = `+testCase.sandbox+`
}
`)
			require.Error(t, err)
			require.Contains(t, err.Error(), testCase.wantErr)
		})
	}
}

func TestActionTimeoutValidation(t *testing.T) {
	_, err := initActionConfig(t, `action "git_push" "push" { timeout = "" }`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "action timeout must not be empty")

	_, err = initActionConfig(t, `action "git_push" "push" { timeout = "abc" }`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "action timeout must be a positive duration")

	_, err = initActionConfig(t, `action "git_push" "push" { timeout = "0s" }`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "action timeout must be a positive duration")

	cfg := mustActionConfig(t, `action "git_push" "push" { timeout = "90s" }`)
	planned := cfg.MustActionConfig(t, TypeGitPush, "push")
	require.NotNil(t, planned.Timeout)
	require.Equal(t, "1m30s", planned.Timeout.String())
	require.Equal(t, "90s", planned.TimeoutRaw)
}

func TestActionToolTypeRequiresToolArgument(t *testing.T) {
	_, err := initActionConfig(t, `action "tool" "list_files" {}`)
	require.Error(t, err)
	require.Contains(t, err.Error(), `action type "tool" requires the tool argument`)

	cfg := mustActionConfig(t, `action "tool" "list_files" { tool = "go_tool.list" }`)
	planned := cfg.MustActionConfig(t, TypeTool, "list_files")
	require.Equal(t, "go_tool.list", planned.ToolID)
	require.True(t, planned.Sandbox.IsNull())
}

func TestActionNonToolTypesRejectToolArguments(t *testing.T) {
	for _, actionType := range []string{TypeGitPush, TypeGitHubPR} {
		t.Run(actionType, func(t *testing.T) {
			_, err := initActionConfig(t, `action "`+actionType+`" "x" { tool = "go_tool.list" }`)
			require.Error(t, err)
			require.Contains(t, err.Error(), `action type "`+actionType+`" does not accept the tool argument`)

			_, err = initActionConfig(t, `action "`+actionType+`" "x" { sandbox = "sandbox.go_env" }`)
			require.Error(t, err)
			require.Contains(t, err.Error(), `action type "`+actionType+`" does not accept the sandbox argument`)
		})
	}
}

func TestActionConfigCallerPlaceholderIsUnknown(t *testing.T) {
	cases := map[string]struct {
		body    string
		mustSee string
	}{
		"whole caller": {
			body:    "from = caller",
			mustSee: "from = caller",
		},
		"artifact attribute": {
			body:    "body = caller.artifact.summary",
			mustSee: "body = caller.artifact.summary",
		},
		"name attribute": {
			body:    "summary = caller.name",
			mustSee: "summary = caller.name",
		},
		"commit sha attribute": {
			body:    "sha = caller.commit_sha",
			mustSee: "sha = caller.commit_sha",
		},
		"result attribute": {
			body:    "output = caller.result",
			mustSee: "output = caller.result",
		},
		"work branch attribute": {
			body:    "branch = caller.work_branch",
			mustSee: "branch = caller.work_branch",
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := mustActionConfig(t, `
action "git_push" "push" {
  config {
    `+testCase.body+`
  }
}
`)
			planned := cfg.MustActionConfig(t, TypeGitPush, "push")
			require.True(t, planned.HasConfig)
			require.Contains(t, planned.ConfigExpr, testCase.mustSee)
		})
	}

	_, err := initActionConfig(t, `
action "git_push" "push" {
  config {
    bad = caller.nope
  }
}
`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "Unsupported attribute")
}

func TestActionConfigExprIsDeterministic(t *testing.T) {
	cfg := mustActionConfig(t, `
action "git_push" "push" {
  config {
    ref  = "main"
    from = caller
  }
}
`)
	planned := cfg.MustActionConfig(t, TypeGitPush, "push")
	require.Equal(t, "from = caller\nref = \"main\"\n", planned.ConfigExpr)
}

func TestActionConfigRejectsNestedBlocks(t *testing.T) {
	_, err := initActionConfig(t, `
action "git_push" "push" {
  config {
    foo {}
  }
}
`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "config block does not allow nested blocks")
}

func TestActionAcceptsGoldenMetaBlocks(t *testing.T) {
	cfg := mustActionConfig(t, `
action "git_push" "push" {
  for_each = { main = "main" }
  precondition {
    condition     = true
    error_message = "never"
  }
}
`)
	require.Len(t, golden.Blocks[PlannedBlock](cfg), 1)
	require.Equal(t, "action.git_push.push[main]", golden.Blocks[PlannedBlock](cfg)[0].Address())
}

func TestToolActionValueContract(t *testing.T) {
	cfg := mustActionConfig(t, `action "tool" "list_files" { tool = "go_tool.list" }`)

	value := actionValueOf(t, cfg, TypeTool, "list_files")
	requireValueKeys(t, value, "address", "kind", "type", "name", "result", "id")
	require.Equal(t, "action.tool.list_files", value.GetAttr("address").AsString())
	require.Equal(t, Kind, value.GetAttr("kind").AsString())
	require.Equal(t, TypeTool, value.GetAttr("type").AsString())
	require.Equal(t, "list_files", value.GetAttr("name").AsString())
	// The schema-level harness has no ToolRegistry, so the 048a dynamic result contract
	// is unchanged here; registry-backed typing is covered by
	// TestToolActionPublishesRegisteredOutputType.
	result := value.GetAttr("result")
	require.False(t, result.IsKnown())
	require.True(t, result.Type().Equals(cty.DynamicPseudoType))
}

func TestGitPushValueContract(t *testing.T) {
	cfg := mustActionConfig(t, `action "git_push" "push" {}`)

	value := actionValueOf(t, cfg, TypeGitPush, "push")
	requireValueKeys(t, value, "address", "kind", "type", "name", "url", "ref", "commit_sha", "id")
	require.Equal(t, "action.git_push.push", value.GetAttr("address").AsString())
	require.Equal(t, Kind, value.GetAttr("kind").AsString())
	require.Equal(t, TypeGitPush, value.GetAttr("type").AsString())
	require.Equal(t, "push", value.GetAttr("name").AsString())
	for _, attribute := range []string{"url", "ref", "commit_sha"} {
		item := value.GetAttr(attribute)
		require.False(t, item.IsKnown(), "%s must stay unknown during plan", attribute)
		require.True(t, item.Type().Equals(cty.String), "%s must be a string", attribute)
	}
}

func TestGitHubPRValueContract(t *testing.T) {
	cfg := mustActionConfig(t, `action "github_pr" "open" {}`)

	value := actionValueOf(t, cfg, TypeGitHubPR, "open")
	requireValueKeys(t, value,
		"address", "kind", "type", "name",
		"pr_number", "pr_url", "head_branch", "base_branch", "head_sha", "id",
	)
	require.Equal(t, "action.github_pr.open", value.GetAttr("address").AsString())
	require.Equal(t, Kind, value.GetAttr("kind").AsString())
	require.Equal(t, TypeGitHubPR, value.GetAttr("type").AsString())
	require.Equal(t, "open", value.GetAttr("name").AsString())
	prNumber := value.GetAttr("pr_number")
	require.False(t, prNumber.IsKnown())
	require.True(t, prNumber.Type().Equals(cty.Number))
	for _, attribute := range []string{"pr_url", "head_branch", "base_branch", "head_sha"} {
		item := value.GetAttr(attribute)
		require.False(t, item.IsKnown(), "%s must stay unknown during plan", attribute)
		require.True(t, item.Type().Equals(cty.String), "%s must be a string", attribute)
	}
}

func TestActionAllThreeTypesPlanTogether(t *testing.T) {
	cfg := mustActionConfig(t, `
action "tool" "list_files" {
  tool = "go_tool.list"
}

action "git_push" "push" {}

action "github_pr" "open" {}
`)
	blocks := golden.Blocks[PlannedBlock](cfg)
	require.Len(t, blocks, 3)
	addresses := make([]string, 0, len(blocks))
	for _, block := range blocks {
		addresses = append(addresses, block.Address())
	}
	require.ElementsMatch(t, []string{"action.tool.list_files", "action.git_push.push", "action.github_pr.open"}, addresses)
}

func toolInfo(inputType, outputType cty.Type) workerspec.ModuleToolInfo {
	return workerspec.ModuleToolInfo{ID: "go_tool.list", InputType: inputType, OutputType: outputType}
}

func TestToolActionPublishesRegisteredOutputType(t *testing.T) {
	cfg, err := initActionConfigWithRegistry(t, `
action "tool" "list_files" {
  tool = "go_tool.list"
}
`, map[string]workerspec.ModuleToolInfo{
		"go_tool.list": toolInfo(cty.EmptyObject, cty.String),
	})
	require.NoError(t, err)

	result := actionValueOf(t, cfg, TypeTool, "list_files").GetAttr("result")
	require.False(t, result.IsKnown(), "result must stay unknown during plan")
	require.True(t, result.Type().Equals(cty.String), "result must adopt the tool OutputType, got %s", result.Type().FriendlyName())
}

func TestToolActionRejectsUnregisteredToolID(t *testing.T) {
	_, err := initActionConfigWithRegistry(t, `
action "tool" "list_files" {
  tool = "go_tool.missing"
}
`, map[string]workerspec.ModuleToolInfo{})
	require.Error(t, err)
	require.Contains(t, err.Error(), `action "tool" "list_files" references unregistered tool_id "go_tool.missing"`)
}

func TestToolActionConfigMatchesInputType(t *testing.T) {
	_, err := initActionConfigWithRegistry(t, `
action "tool" "list_files" {
  tool = "go_tool.list"
  config {
    path = "docs"
  }
}
`, map[string]workerspec.ModuleToolInfo{
		"go_tool.list": toolInfo(cty.Object(map[string]cty.Type{"path": cty.String}), cty.String),
	})
	require.NoError(t, err)

	_, err = initActionConfigWithRegistry(t, `
action "tool" "list_files" {
  tool = "go_tool.list"
  config {
    path = caller.result
  }
}
`, map[string]workerspec.ModuleToolInfo{
		"go_tool.list": toolInfo(cty.Object(map[string]cty.Type{"path": cty.String}), cty.String),
	})
	require.NoError(t, err, "dynamic caller-derived config attributes must not be rejected")
}

func TestToolActionConfigRejectsTypeMismatch(t *testing.T) {
	_, err := initActionConfigWithRegistry(t, `
action "tool" "list_files" {
  tool = "go_tool.list"
  config {
    count = "many"
  }
}
`, map[string]workerspec.ModuleToolInfo{
		"go_tool.list": toolInfo(cty.Object(map[string]cty.Type{"count": cty.Number}), cty.String),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), `action "tool" "list_files" config does not match tool "go_tool.list" input type: attribute "count" is not assignable to number`)
}

func TestToolActionConfigRejectsExtraAttribute(t *testing.T) {
	_, err := initActionConfigWithRegistry(t, `
action "tool" "list_files" {
  tool = "go_tool.list"
  config {
    bogus = true
  }
}
`, map[string]workerspec.ModuleToolInfo{
		"go_tool.list": toolInfo(cty.EmptyObject, cty.String),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), `action "tool" "list_files" config does not match tool "go_tool.list" input type: unsupported attribute "bogus"`)
}

func TestToolActionConfigMissingRequiredInputAttribute(t *testing.T) {
	_, err := initActionConfigWithRegistry(t, `
action "tool" "list_files" {
  tool = "go_tool.list"
}
`, map[string]workerspec.ModuleToolInfo{
		"go_tool.list": toolInfo(cty.Object(map[string]cty.Type{"path": cty.String}), cty.String),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), `action "tool" "list_files" config does not match tool "go_tool.list" input type: missing attribute "path"`)
}

func TestToolActionConfigDetailsAreSortedAndJoined(t *testing.T) {
	_, err := initActionConfigWithRegistry(t, `
action "tool" "list_files" {
  tool = "go_tool.list"
  config {
    zeta  = true
    beta  = "not-a-number"
  }
}
`, map[string]workerspec.ModuleToolInfo{
		"go_tool.list": toolInfo(cty.Object(map[string]cty.Type{
			"alpha": cty.String,
			"beta":  cty.Number,
		}), cty.String),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(),
		`input type: missing attribute "alpha"; attribute "beta" is not assignable to number; unsupported attribute "zeta"`)
}

func TestToolActionConfigAllowsOmittedOptionalInput(t *testing.T) {
	inputType := cty.ObjectWithOptionalAttrs(map[string]cty.Type{
		"path":  cty.String,
		"limit": cty.Number,
	}, []string{"limit"})

	_, err := initActionConfigWithRegistry(t, `
action "tool" "list_files" {
  tool = "go_tool.list"
  config {
    path = "docs"
  }
}
`, map[string]workerspec.ModuleToolInfo{
		"go_tool.list": toolInfo(inputType, cty.String),
	})
	require.NoError(t, err)
}

func TestToolActionDynamicResultWithoutRegistry(t *testing.T) {
	cfg := mustActionConfig(t, `
action "tool" "list_files" {
  tool = "go_tool.list"
}
`)
	result := actionValueOf(t, cfg, TypeTool, "list_files").GetAttr("result")
	require.False(t, result.IsKnown())
	require.True(t, result.Type().Equals(cty.DynamicPseudoType))
}

func TestToolActionEmptyConfigValidWhenInputIsEmptyObject(t *testing.T) {
	_, err := initActionConfigWithRegistry(t, `
action "tool" "list_files" {
  tool = "go_tool.list"
}
`, map[string]workerspec.ModuleToolInfo{
		"go_tool.list": toolInfo(cty.EmptyObject, cty.String),
	})
	require.NoError(t, err)
}

func TestActionTolerationsStatic(t *testing.T) {
	cases := []struct {
		actionType string
		name       string
		source     string
	}{
		{
			actionType: TypeTool,
			name:       "list_files",
			source: `
action "tool" "list_files" {
  tool        = "go_tool.list"
  tolerations = ["upgrading", "canary", "upgrading"]
}`,
		},
		{
			actionType: TypeGitPush,
			name:       "push",
			source: `
action "git_push" "push" {
  tolerations = ["upgrading", "canary", "upgrading"]
}`,
		},
		{
			actionType: TypeGitHubPR,
			name:       "open",
			source: `
action "github_pr" "open" {
  tolerations = ["upgrading", "canary", "upgrading"]
}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.actionType, func(t *testing.T) {
			cfg := mustActionConfig(t, tc.source)
			planned := cfg.MustActionConfig(t, tc.actionType, tc.name)
			require.Equal(t, []string{"canary", "upgrading"}, planned.Tolerations)
			require.Contains(t, planned.TolerationsExpr, "upgrading")
		})
	}
}

func TestActionTolerationsWithToolRegistry(t *testing.T) {
	tools := map[string]workerspec.ModuleToolInfo{
		"go_tool.list": toolInfo(cty.EmptyObject, cty.String),
	}
	cfg, err := initActionConfigWithRegistry(t, `
action "tool" "list_files" {
  tool        = "go_tool.list"
  tolerations = ["canary"]
}
`, tools)
	require.NoError(t, err, "tolerations is a top-level action attribute even when a tool registry resolves the tool")
	require.Equal(t, []string{"canary"}, cfg.MustActionConfig(t, TypeTool, "list_files").Tolerations)
}

func TestActionTolerationsDefersDynamicValues(t *testing.T) {
	cfg := mustActionConfig(t, `
action "git_push" "push" {
  tolerations = jsondecode(caller.result).taints
}`)
	planned := cfg.MustActionConfig(t, TypeGitPush, "push")
	require.Empty(t, planned.Tolerations, "a wholly unknown toleration set must not be frozen at plan time")
	require.Equal(t, "jsondecode(caller.result).taints", planned.TolerationsExpr)

	cfg = mustActionConfig(t, `
action "git_push" "push" {
  tolerations = [caller.result, "canary"]
}`)
	planned = cfg.MustActionConfig(t, TypeGitPush, "push")
	require.Empty(t, planned.Tolerations, "a partially unknown toleration set must not be frozen at plan time")
	require.Contains(t, planned.TolerationsExpr, "canary")
}

func TestActionTolerationsRejectsInvalidStaticValue(t *testing.T) {
	_, err := initActionConfig(t, `
action "git_push" "push" {
  tolerations = ["has space"]
}`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "tolerations")
	require.Contains(t, err.Error(), "has space")

	_, err = initActionConfig(t, `
action "git_push" "push" {
  tolerations = "canary"
}`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "action git_push push tolerations must be a list of strings")

	_, err = initActionConfig(t, `
action "git_push" "push" {
  tolerations = ["`+strings.Repeat("a", 200)+`"]
}`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "tolerations")
}

func TestActionTolerationsCloneIsDeep(t *testing.T) {
	original := ActionConfig{Tolerations: []string{"canary"}, TolerationsExpr: "[\"canary\"]"}
	cloned := original.Clone()
	cloned.Tolerations[0] = "mutated"
	require.Equal(t, []string{"canary"}, original.Tolerations)
	require.Equal(t, "[\"canary\"]", original.TolerationsExpr)
}

func TestToolActionConfigTolerationsHint(t *testing.T) {
	inputType := cty.Object(map[string]cty.Type{"path": cty.String})
	_, err := initActionConfigWithRegistry(t, `
action "tool" "list_files" {
  tool = "go_tool.list"
  config {
    tolerations = ["canary"]
  }
}
`, map[string]workerspec.ModuleToolInfo{"go_tool.list": toolInfo(inputType, cty.String)})
	require.Error(t, err)
	require.Contains(t, err.Error(),
		`unsupported attribute "tolerations" (move tolerations to the top level of the action block)`)

	_, err = initActionConfigWithRegistry(t, `
action "tool" "list_files" {
  tool = "go_tool.list"
  config {
    tolerations = ["canary"]
  }
}
`, map[string]workerspec.ModuleToolInfo{
		"go_tool.list": toolInfo(cty.Object(map[string]cty.Type{"tolerations": cty.List(cty.String)}), cty.String),
	})
	require.NoError(t, err, "a tool that declares a tolerations input must keep working")
}
