package spec

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func decodeWorkerHCL(t *testing.T, source string, variables map[string]cty.Value) (*WorkerBlock, error) {
	t.Helper()
	syntaxFile, diags := hclsyntax.ParseConfig([]byte(source), "worker.sofa.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())
	writeFile, diags := hclwrite.ParseConfig([]byte(source), "worker.sofa.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())

	syntaxBody := syntaxFile.Body.(*hclsyntax.Body)
	writeBlocks := writeFile.Body().Blocks()
	require.Len(t, syntaxBody.Blocks, 1)
	require.Len(t, writeBlocks, 1)

	sb := syntaxBody.Blocks[0]
	labels := append([]string{""}, sb.Labels...)
	clonedSyntax := &hclsyntax.Block{
		Type:            sb.Type,
		Labels:          labels,
		Body:            sb.Body,
		TypeRange:       sb.TypeRange,
		LabelRanges:     sb.LabelRanges,
		OpenBraceRange:  sb.OpenBraceRange,
		CloseBraceRange: sb.CloseBraceRange,
	}
	hb := golden.NewHclBlock(clonedSyntax, writeBlocks[0], nil)
	base := golden.NewBasicConfig(t.TempDir(), "sofa", "sofa", nil, nil, nil)
	w := &WorkerBlock{
		BaseBlock: golden.NewBaseBlock(base, hb),
	}
	ctx := base.EmptyEvalContext()
	if ctx.Variables == nil {
		ctx.Variables = map[string]cty.Value{}
	}
	ctx.Variables["sandbox"] = cty.ObjectVal(map[string]cty.Value{
		"go_env": cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("sandbox.go_env"),
			"kind":    cty.StringVal("sandbox"),
			"name":    cty.StringVal("go_env"),
		}),
		"multi": cty.ObjectVal(map[string]cty.Value{
			"a": cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("sandbox.multi[a]"),
				"kind":    cty.StringVal("sandbox"),
			}),
		}),
	})
	ctx.Variables["harness"] = cty.ObjectVal(map[string]cty.Value{
		"local": cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("harness.local"),
			"kind":    cty.StringVal("harness"),
			"name":    cty.StringVal("local"),
		}),
		"alt": cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("harness.alt"),
			"kind":    cty.StringVal("harness"),
			"name":    cty.StringVal("alt"),
		}),
	})
	ctx.Variables["model_provider"] = cty.ObjectVal(map[string]cty.Value{
		"openai": cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("model_provider.openai"),
			"kind":    cty.StringVal("model_provider"),
			"name":    cty.StringVal("openai"),
		}),
	})
	ctx.Variables["source"] = testSourceVariables()
	for k, v := range variables {
		ctx.Variables[k] = v
	}
	err := w.Decode(hb, ctx)
	return w, err
}

func decodeQCWorker(t *testing.T, qcBody string, variables map[string]cty.Value) (*WorkerBlock, error) {
	t.Helper()
	source := `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"

  qc {
` + qcBody + `
  }
}`
	return decodeWorkerHCL(t, source, variables)
}

func testSourceVariables() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"repo": cty.ObjectVal(map[string]cty.Value{
			"address":    cty.StringVal("source.repo"),
			"kind":       cty.StringVal("source"),
			"name":       cty.StringVal("repo"),
			"url":        cty.StringVal("https://example.com/acme/repo.git"),
			"branch":     cty.StringVal("main"),
			"commit_sha": cty.UnknownVal(cty.String),
		}),
		"other": cty.ObjectVal(map[string]cty.Value{
			"address":    cty.StringVal("source.other"),
			"kind":       cty.StringVal("source"),
			"name":       cty.StringVal("other"),
			"url":        cty.StringVal("https://example.com/acme/other.git"),
			"branch":     cty.StringVal("main"),
			"commit_sha": cty.UnknownVal(cty.String),
		}),
	})
}

func validWorkerAttrs() string {
	return `
  upstream  = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"`
}

func TestWorkspaceRelativePathValidation(t *testing.T) {
	for _, value := range []string{"docs/spec.md", ".sofa/imports/design"} {
		require.NoError(t, validateWorkspaceRelativePath(value, "path", false))
	}
	require.NoError(t, validateWorkspaceRelativePath(".", "working_dir", true))
	require.Error(t, validateWorkspaceRelativePath(".", "artifact path", false))
	for _, value := range []string{"", "   ", "/absolute", "../outside", "a/../../outside", `..\outside`, `a\b`, `C:foo`, `C:/foo`} {
		require.Error(t, validateWorkspaceRelativePath(value, "path", false), value)
		require.Error(t, validateWorkspaceRelativePath(value, "working_dir", true), value)
	}
}

func TestGatekeeperDefaultsAndValidation(t *testing.T) {
	config := GatekeeperBlock{
		Name:    "test",
		Command: []string{"go", "test", "./..."},
	}.Config()
	require.Equal(t, ".", config.WorkingDir)
	require.Equal(t, "10m", config.Timeout)
	require.True(t, config.RequireCleanTree)
	require.NoError(t, validateGatekeeper(config))

	config.Command = nil
	require.ErrorContains(t, validateGatekeeper(config), "command")
	config.Command = []string{"   "}
	require.ErrorContains(t, validateGatekeeper(config), "command")
	config.Command = []string{"go"}
	config.WorkingDir = "../outside"
	require.ErrorContains(t, validateGatekeeper(config), "workspace-relative")
}

func TestP01EvaluationErrorsNotSwallowed(t *testing.T) {
	tests := []struct {
		name string
		hcl  string
	}{
		{
			name: "undeclared artifact function call in prompt",
			hcl: fmt.Sprintf(`worker "w" { %s
  prompt = "${artifact("undeclared").path}"
}`, validWorkerAttrs()),
		},
		{
			name: "unknown function in system_prompt",
			hcl: `worker "w" {
  upstream  = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = unknown_fn("x")
}`,
		},
		{
			name: "missing attribute on known object in upstream",
			hcl: `worker "w" {
  upstream      = sandbox.go_env.missing_attr
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}`,
		},
		{
			name: "missing attribute on known object in tool_use input",
			hcl: fmt.Sprintf(`worker "w" { %s
  tool_use "submit" {
    tool_id = "tool_go_tool_submit_1234"
    input = {
      bad = harness.local.does_not_exist
    }
  }
}`, validWorkerAttrs()),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeWorkerHCL(t, tt.hcl, nil)
			require.Error(t, err)
		})
	}
}

func TestP02StrictScalarTypesNullabilityKnownnessAndWholeIntegers(t *testing.T) {
	vars := map[string]cty.Value{
		"var": cty.ObjectVal(map[string]cty.Value{
			"unknown_str": cty.UnknownVal(cty.String),
			"unknown_num": cty.UnknownVal(cty.Number),
		}),
		"module": cty.ObjectVal(map[string]cty.Value{
			"front": cty.ObjectVal(map[string]cty.Value{
				"out": cty.UnknownVal(cty.String),
			}),
		}),
	}
	invalid := []struct {
		name string
		hcl  string
	}{
		{
			name: "model cannot be number",
			hcl: `worker "w" {
  upstream  = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = 123
  system_prompt = "sys"
}`,
		},
		{
			name: "model cannot be unknown",
			hcl: `worker "w" {
  upstream  = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = var.unknown_str
  system_prompt = "sys"
}`,
		},
		{
			name: "model cannot be blank",
			hcl: `worker "w" {
  upstream  = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "   "
  system_prompt = "sys"
}`,
		},
		{
			name: "profile cannot be number",
			hcl: fmt.Sprintf(`worker "w" { %s
  profile = 42
}`, validWorkerAttrs()),
		},
		{
			name: "profile cannot be blank when set",
			hcl: fmt.Sprintf(`worker "w" { %s
  profile = "   "
}`, validWorkerAttrs()),
		},
		{
			name: "reasoning_effort cannot be blank when set",
			hcl: fmt.Sprintf(`worker "w" { %s
  reasoning_effort = " "
}`, validWorkerAttrs()),
		},
		{
			name: "checkpoint_every_rounds cannot be string",
			hcl: fmt.Sprintf(`worker "w" { %s
  checkpoint_every_rounds = "five"
}`, validWorkerAttrs()),
		},
		{
			name: "checkpoint_every_rounds cannot be fractional",
			hcl: fmt.Sprintf(`worker "w" { %s
  checkpoint_every_rounds = 1.5
}`, validWorkerAttrs()),
		},
		{
			name: "checkpoint_every_rounds cannot be unknown",
			hcl: fmt.Sprintf(`worker "w" { %s
  checkpoint_every_rounds = var.unknown_num
}`, validWorkerAttrs()),
		},
		{
			name: "upstream cannot be number",
			hcl: `worker "w" {
  upstream      = 123
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}`,
		},
		{
			name: "upstream cannot be null",
			hcl: `worker "w" {
  upstream      = null
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}`,
		},
		{
			name: "system_prompt cannot be null",
			hcl: `worker "w" {
  upstream  = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = null
}`,
		},
		{
			name: "system_prompt cannot be blank when known",
			hcl: `worker "w" {
  upstream  = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "   "
}`,
		},
		{
			name: "prompt cannot be number",
			hcl: fmt.Sprintf(`worker "w" { %s
  prompt = 123
}`, validWorkerAttrs()),
		},
		{
			name: "gatekeeper expect_exit_code cannot be fractional",
			hcl: fmt.Sprintf(`worker "w" { %s
  qc {
    gatekeeper "unit" {
      command          = ["go", "test"]
      expect_exit_code = 1.5
    }
  }
}`, validWorkerAttrs()),
		},
		{
			name: "qc max_qc_rounds cannot be string",
			hcl: fmt.Sprintf(`worker "w" { %s
  qc {
    criteria      = { a = "b" }
    max_qc_rounds = "three"
  }
}`, validWorkerAttrs()),
		},
		{
			name: "import_artifact desc cannot be blank when set",
			hcl: fmt.Sprintf(`worker "w" { %s
  import_artifact "spec" {
    desc    = "   "
    sources = []
  }
}`, validWorkerAttrs()),
		},
		{
			name: "artifact description cannot be blank",
			hcl: fmt.Sprintf(`worker "w" { %s
  artifact "out" {
    type        = "file"
    path        = "out.md"
    description = "   "
  }
}`, validWorkerAttrs()),
		},
	}

	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeWorkerHCL(t, tt.hcl, vars)
			require.Error(t, err)
		})
	}

	// Valid null optionals and unknown string fields.
	validHCL := `worker "w" {
  upstream                = module.front.out
  sandbox                 = sandbox.go_env
  harness                 = harness.local
  model_provider          = null
  model                   = "gpt-5"
  profile                 = null
  reasoning_effort        = null
  system_prompt           = var.unknown_str
  prompt                  = null
  permission              = null
  timeout                 = null
  checkpoint_every_rounds = null
  max_protocol_attempts   = null
}`
	w, err := decodeWorkerHCL(t, validHCL, vars)
	require.NoError(t, err)
	require.NotEmpty(t, w.Values()["work_branch"])
}

func TestCheckpointThresholdsValidationAndDefaults(t *testing.T) {
	invalid := []struct {
		name string
		attr string
	}{
		{name: "zero tool calls", attr: "checkpoint_every_tool_calls = 0"},
		{name: "negative tool calls", attr: "checkpoint_every_tool_calls = -1"},
		{name: "string tool calls", attr: `checkpoint_every_tool_calls = "50"`},
		{name: "fractional tool calls", attr: "checkpoint_every_tool_calls = 1.5"},
		{name: "zero interval", attr: `checkpoint_interval = "0s"`},
		{name: "negative interval", attr: `checkpoint_interval = "-5m"`},
		{name: "malformed interval", attr: `checkpoint_interval = "bad"`},
		{name: "non-string interval", attr: "checkpoint_interval = 20"},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			hcl := fmt.Sprintf(`worker "w" { %s
  %s
}`, validWorkerAttrs(), tt.attr)
			_, err := decodeWorkerHCL(t, hcl, nil)
			require.Error(t, err)
		})
	}

	defaults, err := decodeWorkerHCL(t, fmt.Sprintf(`worker "w" { %s
}`, validWorkerAttrs()), nil)
	require.NoError(t, err)
	require.Equal(t, DefaultCheckpointToolCalls, defaults.WorkerConfig().CheckpointToolCalls)
	require.Equal(t, DefaultCheckpointInterval, defaults.WorkerConfig().CheckpointInterval)

	nullDefaults, err := decodeWorkerHCL(t, fmt.Sprintf(`worker "w" { %s
  checkpoint_every_tool_calls = null
  checkpoint_interval = null
}`, validWorkerAttrs()), nil)
	require.NoError(t, err)
	require.Equal(t, DefaultCheckpointToolCalls, nullDefaults.WorkerConfig().CheckpointToolCalls)
	require.Equal(t, DefaultCheckpointInterval, nullDefaults.WorkerConfig().CheckpointInterval)

	explicit, err := decodeWorkerHCL(t, fmt.Sprintf(`worker "w" { %s
  checkpoint_every_tool_calls = 75
  checkpoint_interval = "90s"
}`, validWorkerAttrs()), nil)
	require.NoError(t, err)
	require.Equal(t, 75, explicit.WorkerConfig().CheckpointToolCalls)
	require.Equal(t, 90*time.Second, explicit.WorkerConfig().CheckpointInterval)
}

func TestP03ContractAttributesRetryQuotaAndNestedWhitelists(t *testing.T) {
	// Valid full attributes + retry + qc.
	validHCL := fmt.Sprintf(`worker "w" { %s
  permission            = "approve_all"
  timeout               = "45m"
  max_protocol_attempts = 12
  tool_ids              = ["tool_go_tool_check_1"]
  terminate_tool_id     = "tool_go_tool_done_1"
  tool_call_quota       = { bash = 10, tool_go_tool_check_1 = 2 }
  allowed_tools         = ["bash", "custom:tool_go_tool_done_1"]
  disallowed_tools      = ["ask_user"]
  skill_directories     = ["skills"]
  skills                = ["golang-tdd"]
  disabled_skills       = ["legacy"]

  retry {
    lifecycle_retries    = 4
    model_call_retries   = 3
    interval_seconds     = 5
    max_interval_seconds = 60
    error_message_regex  = ["rate.*limit"]
  }

  qc {
    criteria          = { quality = "must pass" }
    permission        = "approve_all"
    tool_ids          = ["tool_go_tool_qc_1"]
    tool_call_quota   = { tool_go_tool_qc_1 = 3 }
    allowed_tools     = ["tool_go_tool_qc_1"]
    disallowed_tools  = ["ask_user"]
    skill_directories = ["qc-skills"]
    skills            = ["review"]
    disabled_skills   = ["skip"]
    max_qc_rounds     = 4
    retry {
      model_call_retries = 2
      interval_seconds   = 10
    }
  }
}`, validWorkerAttrs())
	_, err := decodeWorkerHCL(t, validHCL, nil)
	require.NoError(t, err)

	invalid := []struct {
		name string
		hcl  string
	}{
		{
			name: "invalid permission",
			hcl: fmt.Sprintf(`worker "w" { %s
  permission = "manual"
}`, validWorkerAttrs()),
		},
		{
			name: "non-positive timeout",
			hcl: fmt.Sprintf(`worker "w" { %s
  timeout = "-5m"
}`, validWorkerAttrs()),
		},
		{
			name: "zero max_protocol_attempts",
			hcl: fmt.Sprintf(`worker "w" { %s
  max_protocol_attempts = 0
}`, validWorkerAttrs()),
		},
		{
			name: "quota rejects mcp_tool prefix",
			hcl: fmt.Sprintf(`worker "w" { %s
  tool_call_quota = { mcp_tool_search_1 = 2 }
}`, validWorkerAttrs()),
		},
		{
			name: "quota rejects unconfigured typed tool",
			hcl: fmt.Sprintf(`worker "w" { %s
  tool_call_quota = { tool_go_tool_missing_1 = 2 }
}`, validWorkerAttrs()),
		},
		{
			name: "allowed_tools empty blocks terminate_tool_id",
			hcl: fmt.Sprintf(`worker "w" { %s
  terminate_tool_id = "tool_go_tool_done_1"
  allowed_tools     = []
}`, validWorkerAttrs()),
		},
		{
			name: "disallowed_tools blocks terminate_tool_id",
			hcl: fmt.Sprintf(`worker "w" { %s
  terminate_tool_id = "tool_go_tool_done_1"
  disallowed_tools  = ["tool_go_tool_done_1"]
}`, validWorkerAttrs()),
		},
		{
			name: "retry invalid interval",
			hcl: fmt.Sprintf(`worker "w" { %s
  retry {
    interval_seconds = 0
  }
}`, validWorkerAttrs()),
		},
		{
			name: "retry max_interval less than interval",
			hcl: fmt.Sprintf(`worker "w" { %s
  retry {
    interval_seconds     = 20
    max_interval_seconds = 10
  }
}`, validWorkerAttrs()),
		},
		{
			name: "qc invalid tool_ids not discarded",
			hcl: fmt.Sprintf(`worker "w" { %s
  qc {
    criteria = { a = "b" }
    tool_ids = "not-a-list"
  }
}`, validWorkerAttrs()),
		},
		{
			name: "unknown attr in artifact",
			hcl: fmt.Sprintf(`worker "w" { %s
  artifact "out" {
    type        = "file"
    path        = "out.md"
    description = "out"
    bogus       = true
  }
}`, validWorkerAttrs()),
		},
		{
			name: "unexpected nested block in gatekeeper",
			hcl: fmt.Sprintf(`worker "w" { %s
  qc {
    gatekeeper "unit" {
      command = ["go", "test"]
      extra {}
    }
  }
}`, validWorkerAttrs()),
		},
		{
			name: "unknown attr in retry",
			hcl: fmt.Sprintf(`worker "w" { %s
  retry {
    unknown_field = 1
  }
}`, validWorkerAttrs()),
		},
		{
			name: "unknown attr in qc",
			hcl: fmt.Sprintf(`worker "w" { %s
  qc {
    criteria = { a = "b" }
    bogus    = "x"
  }
}`, validWorkerAttrs()),
		},
		{
			name: "unexpected nested block in fallback",
			hcl: fmt.Sprintf(`worker "w" { %s
  fallback "r" {
    on     = ["qc_exhausted"]
    target = worker.up
    extra {}
  }
}`, validWorkerAttrs()),
		},
		{
			name: "unknown attr in tool_use",
			hcl: fmt.Sprintf(`worker "w" { %s
  tool_use "t" {
    tool_id = "tool_go_tool_a_1"
    bogus   = 1
  }
}`, validWorkerAttrs()),
		},
	}

	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeWorkerHCL(t, tt.hcl, nil)
			require.Error(t, err)
		})
	}
}

func TestP04FallbackArtifactsContract(t *testing.T) {
	validHCL := fmt.Sprintf(`worker "w" { %s
  artifact "test_report" {
    type        = "file"
    path        = "reports/test.json"
    description = "test summary"
  }
  fallback "rework" {
    on        = ["qc_exhausted"]
    target    = worker.tasks
    artifacts = [artifact("test_report")]
  }
}`, validWorkerAttrs())
	_, err := decodeWorkerHCL(t, validHCL, nil)
	require.NoError(t, err)

	otherWorkerVars := map[string]cty.Value{
		"worker": cty.ObjectVal(map[string]cty.Value{
			"other": cty.ObjectVal(map[string]cty.Value{
				"artifact": cty.ObjectVal(map[string]cty.Value{
					"test_report": cty.ObjectVal(map[string]cty.Value{
						"id":          cty.UnknownVal(cty.String),
						"name":        cty.StringVal("test_report"),
						"kind":        cty.StringVal("artifact"),
						"type":        cty.StringVal("file"),
						"path":        cty.StringVal("reports/test.json"),
						"description": cty.StringVal("other"),
						"required":    cty.BoolVal(false),
						"non_empty":   cty.BoolVal(false),
					}),
				}),
			}),
		}),
	}
	for _, bad := range []string{
		fmt.Sprintf(`worker "w" { %s
  artifact "test_report" {
    type        = "file"
    path        = "reports/test.json"
    description = "test summary"
  }
  fallback "rework" {
    on        = ["qc_exhausted"]
    target    = worker.tasks
    artifacts = ["test_report"]
  }
}`, validWorkerAttrs()),
		fmt.Sprintf(`worker "w" { %s
  artifact "test_report" {
    type        = "file"
    path        = "reports/test.json"
    description = "test summary"
  }
  fallback "rework" {
    on        = ["qc_exhausted"]
    target    = worker.tasks
    artifacts = [worker.other.artifact.test_report]
  }
}`, validWorkerAttrs()),
	} {
		_, err := decodeWorkerHCL(t, bad, otherWorkerVars)
		require.Error(t, err)
	}
}

func TestP05StrictBlockReferenceKindAndKnownness(t *testing.T) {
	badRefs := []struct {
		name string
		hcl  string
	}{
		{
			name: "sandbox gets harness",
			hcl: `worker "w" {
  upstream  = source.repo
  sandbox       = harness.local
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}`,
		},
		{
			name: "sandbox gets for_each map",
			hcl: `worker "w" {
  upstream  = source.repo
  sandbox       = sandbox.multi
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}`,
		},
		{
			name: "sandbox gets arbitrary object",
			hcl: `worker "w" {
  upstream  = source.repo
  sandbox       = { foo = "bar" }
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}`,
		},
		{
			name: "harness gets sandbox",
			hcl: `worker "w" {
  upstream  = source.repo
  sandbox       = sandbox.go_env
  harness       = sandbox.go_env
  model         = "gpt-5"
  system_prompt = "sys"
}`,
		},
		{
			name: "model_provider gets number",
			hcl: fmt.Sprintf(`worker "w" { %s
  model_provider = 123
}`, validWorkerAttrs()),
		},
		{
			name: "model_provider gets sandbox",
			hcl: fmt.Sprintf(`worker "w" { %s
  model_provider = sandbox.go_env
}`, validWorkerAttrs()),
		},
		{
			name: "qc harness gets sandbox",
			hcl: fmt.Sprintf(`worker "w" { %s
  qc {
    criteria = { a = "b" }
    harness  = sandbox.go_env
  }
}`, validWorkerAttrs()),
		},
		{
			name: "qc model_provider gets harness",
			hcl: fmt.Sprintf(`worker "w" { %s
  qc {
    criteria       = { a = "b" }
    model_provider = harness.local
  }
}`, validWorkerAttrs()),
		},
	}

	for _, tt := range badRefs {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeWorkerHCL(t, tt.hcl, nil)
			require.Error(t, err)
		})
	}
}

func TestP06ImportArtifactValidationDuplicatesAndInterpolation(t *testing.T) {
	vars := map[string]cty.Value{
		"worker": cty.ObjectVal(map[string]cty.Value{
			"up": cty.ObjectVal(map[string]cty.Value{
				"artifact": cty.ObjectVal(map[string]cty.Value{
					"spec": cty.ObjectVal(map[string]cty.Value{
						"id":   cty.UnknownVal(cty.String),
						"name": cty.StringVal("spec"),
						"kind": cty.StringVal("artifact"),
					}),
				}),
			}),
			"w": cty.ObjectVal(map[string]cty.Value{
				"artifact": cty.ObjectVal(map[string]cty.Value{
					"own": cty.ObjectVal(map[string]cty.Value{
						"id":   cty.UnknownVal(cty.String),
						"name": cty.StringVal("own"),
						"kind": cty.StringVal("artifact"),
					}),
				}),
			}),
		}),
	}

	okHCL := fmt.Sprintf(`worker "w" { %s
  prompt = "Read $${import_artifact.spec.path}"
  import_artifact "spec" {
    desc    = "upstream spec"
    sources = [worker.up.artifact.spec]
  }
}`, validWorkerAttrs())
	okHCL = strings.ReplaceAll(okHCL, "$$", "$")
	_, err := decodeWorkerHCL(t, okHCL, vars)
	require.NoError(t, err)

	for _, bad := range []string{
		fmt.Sprintf(`worker "w" { %s
  import_artifact "spec" {
    desc    = "a"
    sources = []
  }
  import_artifact "spec" {
    desc    = "b"
    sources = []
  }
}`, validWorkerAttrs()),
		fmt.Sprintf(`worker "w" { %s
  import_artifact "spec" {
    desc    = "a"
    sources = null
  }
}`, validWorkerAttrs()),
		fmt.Sprintf(`worker "w" { %s
  import_artifact "spec" {
    desc    = "a"
    sources = "not-a-list"
  }
}`, validWorkerAttrs()),
		fmt.Sprintf(`worker "w" { %s
  artifact "own" {
    type        = "file"
    path        = "own.md"
    description = "own"
  }
  import_artifact "spec" {
    desc    = "self import"
    sources = [worker.w.artifact.own]
  }
}`, validWorkerAttrs()),
	} {
		_, err := decodeWorkerHCL(t, bad, vars)
		require.Error(t, err)
	}
}

func TestP11DeferredExpressionCompleteness(t *testing.T) {
	vars := map[string]cty.Value{
		"var": cty.ObjectVal(map[string]cty.Value{
			"unknown_str": cty.UnknownVal(cty.String),
		}),
		"worker": cty.ObjectVal(map[string]cty.Value{
			"up": cty.ObjectVal(map[string]cty.Value{
				"artifact": cty.ObjectVal(map[string]cty.Value{
					"spec": cty.ObjectVal(map[string]cty.Value{
						"id":   cty.UnknownVal(cty.String),
						"name": cty.StringVal("spec"),
						"kind": cty.StringVal("artifact"),
					}),
				}),
			}),
		}),
	}

	// Even when upstream, system_prompt, and prompt are known, unknown import_artifact.sources triggers deferred.
	hclCode := fmt.Sprintf(`worker "w" { %s
  prompt = "Read ${import_artifact.spec.path}"
  retry {
    lifecycle_retries = 3
  }
  import_artifact "spec" {
    desc    = "spec"
    sources = [worker.up.artifact.spec]
  }
  artifact "report" {
    type        = "file"
    path        = "reports/r.md"
    description = "report"
  }
  qc {
    criteria = { a = "b" }
    gatekeeper "unit" {
      command = ["go", "test"]
    }
  }
  fallback "rework" {
    on        = ["qc_exhausted"]
    target    = worker.up
    artifacts = [artifact("report")]
  }
}`, validWorkerAttrs())
	w, err := decodeWorkerHCL(t, hclCode, vars)
	require.NoError(t, err)
	expr := w.WorkerConfig().DeferredExpression
	require.NotEmpty(t, expr)
	_, diags := hclsyntax.ParseExpression([]byte(expr), "deferred.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())
	require.Contains(t, expr, "retry =")
	require.Contains(t, expr, "artifact =")
	require.Contains(t, expr, "import_artifact =")
	require.Contains(t, expr, `"/.sofa/ro/imports/spec"`)
	require.Contains(t, expr, "qc =")
	require.Contains(t, expr, "gatekeeper =")
	require.Contains(t, expr, "fallback =")
	require.Contains(t, expr, `"worker.up"`)
}

func TestP14LabelsAndUniqueNestedNames(t *testing.T) {
	for _, bad := range []string{
		fmt.Sprintf("worker \"  \" { %s\n}", validWorkerAttrs()),
		fmt.Sprintf(`worker "w" { %s
  artifact ".." {
    type        = "file"
    path        = "out.md"
    description = "out"
  }
}`, validWorkerAttrs()),
		fmt.Sprintf(`worker "w" { %s
  import_artifact "a/b" {
    desc    = "x"
    sources = []
  }
}`, validWorkerAttrs()),
		fmt.Sprintf(`worker "w" { %s
  qc {
    gatekeeper "unit" {
      command = ["go", "test"]
    }
    gatekeeper "unit" {
      command = ["go", "vet"]
    }
  }
}`, validWorkerAttrs()),
		fmt.Sprintf(`worker "w" { %s
  tool_use "dup" {
    tool_id = "tool_go_tool_a_1"
  }
  tool_use "dup" {
    tool_id = "tool_go_tool_b_2"
  }
}`, validWorkerAttrs()),
	} {
		_, err := decodeWorkerHCL(t, bad, nil)
		require.Error(t, err)
	}
}

func TestWorkerConfigDeepCopyAndQCNullModelProvider(t *testing.T) {
	hclCode := fmt.Sprintf(`worker "w" { %s
  model_provider    = model_provider.openai
  writable_paths    = ["internal/**"]
  tool_ids          = ["tool_go_tool_a_1"]
  mcp_tool_ids      = ["mcp_tool_m_1"]
  mcp_resource_ids  = ["mcp_resource_r_1"]
  tool_call_quota   = { bash = 5 }
  allowed_tools     = ["bash"]
  disallowed_tools  = ["ask_user"]
  skill_directories = ["skills"]
  skills            = ["tdd"]
  disabled_skills   = ["old"]
  timeout           = "15m"

  artifact "out" {
    type        = "file"
    path        = "out.md"
    description = "output"
  }

  import_artifact "in" {
    desc    = "input"
    sources = []
  }

  retry {
    lifecycle_retries   = 2
    error_message_regex = ["timeout"]
  }

  qc {
    model_provider = null
    criteria       = { ok = "yes" }
    tool_ids       = ["tool_go_tool_qc_1"]
    tool_call_quota = { tool_go_tool_qc_1 = 1 }
    gatekeeper "unit" {
      command = ["go", "test", "./..."]
    }
    retry {
      model_call_retries = 3
    }
  }

  fallback "rework" {
    on        = ["qc_exhausted"]
    target    = worker.up
    artifacts = [artifact("out")]
  }
}`, validWorkerAttrs())

	w, err := decodeWorkerHCL(t, hclCode, nil)
	require.NoError(t, err)

	snapshot := w.WorkerConfig()
	require.NotNil(t, snapshot.QC)
	require.True(t, snapshot.QC.ModelProviderSet)
	require.True(t, snapshot.QC.ModelProvider.IsNull())

	// Mutate every slice, map, and pointer on snapshot; subsequent WorkerConfig() must stay unchanged.
	snapshot.WritablePaths[0] = "mutated"
	snapshot.ToolIDs[0] = "mutated"
	snapshot.MCPToolIDs[0] = "mutated"
	snapshot.MCPResourceIDs[0] = "mutated"
	snapshot.ToolCallQuota["bash"] = 999
	snapshot.AllowedTools[0] = "mutated"
	snapshot.DisallowedTools[0] = "mutated"
	snapshot.SkillDirectories[0] = "mutated"
	snapshot.Skills[0] = "mutated"
	snapshot.DisabledSkills[0] = "mutated"
	*snapshot.Timeout = 1
	*snapshot.Retry.LifecycleRetries = 999
	snapshot.Retry.ErrorMessageRegex[0] = "mutated"
	snapshot.Artifacts["extra"] = Artifact{Name: "extra"}
	snapshot.Imports["extra"] = ImportArtifact{Name: "extra"}
	snapshot.QC.Gatekeepers[0].Command[0] = "mutated"
	snapshot.QC.ToolIDs[0] = "mutated"
	snapshot.QC.ToolCallQuota["tool_go_tool_qc_1"] = 999
	*snapshot.QC.Retry.ModelCallRetries = 999
	snapshot.Fallbacks[0].On[0] = "mutated"
	snapshot.Fallbacks[0].Artifacts[0] = "mutated"

	fresh := w.WorkerConfig()
	require.Equal(t, []string{"internal/**"}, fresh.WritablePaths)
	require.Equal(t, []string{"tool_go_tool_a_1"}, fresh.ToolIDs)
	require.Equal(t, []string{"mcp_tool_m_1"}, fresh.MCPToolIDs)
	require.Equal(t, []string{"mcp_resource_r_1"}, fresh.MCPResourceIDs)
	require.Equal(t, 5, fresh.ToolCallQuota["bash"])
	require.Equal(t, []string{"bash"}, fresh.AllowedTools)
	require.Equal(t, []string{"ask_user"}, fresh.DisallowedTools)
	require.Equal(t, []string{"skills"}, fresh.SkillDirectories)
	require.Equal(t, []string{"tdd"}, fresh.Skills)
	require.Equal(t, []string{"old"}, fresh.DisabledSkills)
	require.Equal(t, 15, int(fresh.Timeout.Minutes()))
	require.Equal(t, 2, *fresh.Retry.LifecycleRetries)
	require.Equal(t, []string{"timeout"}, fresh.Retry.ErrorMessageRegex)
	require.NotContains(t, fresh.Artifacts, "extra")
	require.NotContains(t, fresh.Imports, "extra")
	require.Equal(t, "go", fresh.QC.Gatekeepers[0].Command[0])
	require.Equal(t, []string{"tool_go_tool_qc_1"}, fresh.QC.ToolIDs)
	require.Equal(t, 1, fresh.QC.ToolCallQuota["tool_go_tool_qc_1"])
	require.Equal(t, 3, *fresh.QC.Retry.ModelCallRetries)
	require.Equal(t, []string{"qc_exhausted"}, fresh.Fallbacks[0].On)
	require.Equal(t, []string{"out"}, fresh.Fallbacks[0].Artifacts)
}

func TestDeferredDynamicGatekeeperEvaluatesWithoutIteratorVar(t *testing.T) {
	vars := map[string]cty.Value{
		"var": cty.ObjectVal(map[string]cty.Value{
			"unknown_branch": cty.UnknownVal(cty.String),
		}),
		"module": cty.ObjectVal(map[string]cty.Value{
			"front": cty.ObjectVal(map[string]cty.Value{
				"out": cty.UnknownVal(cty.String),
			}),
		}),
	}
	hclCode := `worker "w" {
  upstream      = module.front.out
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"

  qc {
    dynamic "gatekeeper" {
      for_each = toset(["test"])
      content "unit" {
        command = ["go", gatekeeper.value, "./..."]
      }
    }
  }
}`
	w, err := decodeWorkerHCL(t, hclCode, vars)
	require.NoError(t, err)
	exprStr := w.WorkerConfig().DeferredExpression
	require.NotEmpty(t, exprStr)
	require.NotContains(t, exprStr, "gatekeeper.value")

	parsed, diags := hclsyntax.ParseExpression([]byte(exprStr), "deferred.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())

	evalCtx := &hcl.EvalContext{
		Variables: map[string]cty.Value{
			"var": cty.ObjectVal(map[string]cty.Value{
				"unknown_branch": cty.StringVal("feature/x"),
			}),
			"module": cty.ObjectVal(map[string]cty.Value{
				"front": cty.ObjectVal(map[string]cty.Value{
					"out": cty.StringVal("feature/x"),
				}),
			}),
			"sandbox": cty.ObjectVal(map[string]cty.Value{
				"go_env": cty.ObjectVal(map[string]cty.Value{
					"address": cty.StringVal("sandbox.go_env"),
					"kind":    cty.StringVal("sandbox"),
				}),
			}),
			"harness": cty.ObjectVal(map[string]cty.Value{
				"local": cty.ObjectVal(map[string]cty.Value{
					"address": cty.StringVal("harness.local"),
					"kind":    cty.StringVal("harness"),
				}),
			}),
		},
	}
	val, valDiags := parsed.Value(evalCtx)
	require.False(t, valDiags.HasErrors(), valDiags.Error())
	cmd := val.GetAttr("qc").GetAttr("gatekeeper").GetAttr("unit").GetAttr("command").AsValueSlice()
	require.Len(t, cmd, 3)
	require.Equal(t, "test", cmd[1].AsString())
}

func TestFallbackWithDynamicGatekeeperAndQuotedTarget(t *testing.T) {
	otherWorkerVars := map[string]cty.Value{
		"worker": cty.ObjectVal(map[string]cty.Value{
			"other": cty.ObjectVal(map[string]cty.Value{
				"artifact": cty.ObjectVal(map[string]cty.Value{
					"test_report": cty.ObjectVal(map[string]cty.Value{
						"id":          cty.UnknownVal(cty.String),
						"name":        cty.StringVal("test_report"),
						"kind":        cty.StringVal("artifact"),
						"type":        cty.StringVal("file"),
						"path":        cty.StringVal("reports/test.json"),
						"description": cty.StringVal("test summary"),
						"required":    cty.BoolVal(false),
						"non_empty":   cty.BoolVal(false),
					}),
				}),
			}),
			"tasks": cty.ObjectVal(map[string]cty.Value{
				"work_branch": cty.UnknownVal(cty.String),
				"commit_sha":  cty.UnknownVal(cty.String),
			}),
		}),
	}

	// (a) Worker containing qc dynamic "gatekeeper" AND fallback referencing worker.other.artifact.test_report MUST fail.
	dynamicAndForeignArtifact := fmt.Sprintf(`worker "w" { %s
  artifact "test_report" {
    type        = "file"
    path        = "reports/test.json"
    description = "test summary"
  }
  qc {
    dynamic "gatekeeper" {
      for_each = toset(["unit"])
      content "unit" {
        command = ["go", "test"]
      }
    }
  }
  fallback "rework" {
    on        = ["qc_exhausted"]
    target    = worker.tasks
    artifacts = [worker.other.artifact.test_report]
  }
}`, validWorkerAttrs())
	_, err := decodeWorkerHCL(t, dynamicAndForeignArtifact, otherWorkerVars)
	require.Error(t, err)

	// (b) Quoted string literal fallback target MUST fail.
	quotedTarget := fmt.Sprintf(`worker "w" { %s
  fallback "rework" {
    on     = ["qc_exhausted"]
    target = "worker.tasks"
  }
}`, validWorkerAttrs())
	_, err = decodeWorkerHCL(t, quotedTarget, otherWorkerVars)
	require.Error(t, err)
}

func TestQCSandboxIsRejected(t *testing.T) {
	const wantErr = `unsupported argument "sandbox" in qc block`

	// The qc block has no sandbox dimension: QC and Gatekeeper always run with the owning
	// worker's sandbox. Explicit null is rejected exactly like a block reference.
	for _, qcBody := range []string{
		"sandbox = sandbox.go_env\n    criteria = { a = \"b\" }",
		"sandbox = null\n    criteria = { a = \"b\" }",
		"sandbox = harness.local\n    criteria = { a = \"b\" }",
	} {
		_, err := decodeWorkerHCL(t, fmt.Sprintf("worker \"w\" { %s\n  qc {\n    %s\n  }\n}", validWorkerAttrs(), qcBody), nil)
		require.ErrorContains(t, err, wantErr)
	}
}

func TestQCSupportedDimensionsStillDecode(t *testing.T) {
	w, err := decodeWorkerHCL(t, fmt.Sprintf(`worker "w" { %s
  qc {
    harness          = harness.local
    model_provider   = model_provider.openai
    model            = "gpt-5"
    profile          = "opus-audit"
    criteria         = { a = "b" }
  }
}`, validWorkerAttrs()), nil)
	require.NoError(t, err)
	qc := w.WorkerConfig().QC
	require.NotNil(t, qc)
	require.Equal(t, "harness.local", qc.Harness.GetAttr("address").AsString())
	require.Equal(t, "gpt-5", qc.Model)
	require.Equal(t, "opus-audit", qc.Profile)
}

func TestQCProfileValidation(t *testing.T) {
	for _, badQC := range []string{
		"profile  = \"   \"\n    criteria = { a = \"b\" }",
		"profile  = 42\n    criteria = { a = \"b\" }",
	} {
		_, err := decodeWorkerHCL(t, fmt.Sprintf("worker \"w\" { %s\n  qc {\n    %s\n  }\n}", validWorkerAttrs(), badQC), nil)
		require.Error(t, err)
	}
}

func TestContainerExternalArtifactAndImportPaths(t *testing.T) {
	vars := map[string]cty.Value{
		"worker": cty.ObjectVal(map[string]cty.Value{
			"up": cty.ObjectVal(map[string]cty.Value{
				"artifact": cty.ObjectVal(map[string]cty.Value{
					"spec": cty.ObjectVal(map[string]cty.Value{
						"id":   cty.UnknownVal(cty.String),
						"name": cty.StringVal("spec"),
						"kind": cty.StringVal("artifact"),
					}),
				}),
			}),
		}),
	}
	hclCode := fmt.Sprintf(`worker "w" { %s
  prompt = "$${artifact("design").path}|$${artifact("design").rel_path}|$${import_artifact.defaulted.path}|$${import_artifact.explicit.path}"

  artifact "design" {
    type        = "file"
    path        = "docs/plan.md"
    description = "Plan"
  }

  import_artifact "defaulted" {
    desc    = "defaulted"
    sources = [worker.up.artifact.spec]
  }

  import_artifact "explicit" {
    desc    = "explicit"
    path    = "inputs/plan.md"
    sources = [worker.up.artifact.spec]
  }
}`, validWorkerAttrs())
	hclCode = strings.ReplaceAll(hclCode, "$$", "$")
	w, err := decodeWorkerHCL(t, hclCode, vars)
	require.NoError(t, err)
	cfg := w.WorkerConfig()
	require.Equal(t, "/.sofa/rw/artifacts/docs/plan.md|docs/plan.md|/.sofa/ro/imports/defaulted|/.sofa/ro/imports/inputs/plan.md", cfg.Prompt.AsString())
	artVal := w.Values()["artifact"].GetAttr("design")
	require.Equal(t, "/.sofa/rw/artifacts/docs/plan.md", artVal.GetAttr("path").AsString())
	require.Equal(t, "docs/plan.md", artVal.GetAttr("rel_path").AsString())

	// Absolute or escaping artifact/import paths MUST fail.
	for _, badPath := range []string{"/etc/passwd", "../escape", "."} {
		_, err := decodeWorkerHCL(t, fmt.Sprintf(`worker "w" { %s
  artifact "out" {
    type        = "file"
    path        = %q
    description = "out"
  }
}`, validWorkerAttrs(), badPath), nil)
		require.Error(t, err)
	}
}

func TestHostSandboxRelativeArtifactAndImportPaths(t *testing.T) {
	hostVars := map[string]cty.Value{
		"sandbox": cty.ObjectVal(map[string]cty.Value{
			"host_dev": cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("sandbox.host_dev"),
				"kind":    cty.StringVal("sandbox"),
				"name":    cty.StringVal("host_dev"),
				"runtime": cty.StringVal("host"),
				"image":   cty.StringVal(""),
				"network": cty.StringVal("host"),
			}),
		}),
	}
	workerHCL := func(sandboxRef string) string {
		code := fmt.Sprintf(`worker "w" {
  upstream  = source.repo
  sandbox       = %s
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  prompt        = "$${artifact("design").path}|$${import_artifact.defaulted.path}|$${import_artifact.explicit.path}"

  artifact "design" {
    type        = "file"
    path        = "summary.md"
    description = "Plan"
  }

  import_artifact "defaulted" {
    desc    = "defaulted"
    sources = [worker.up.artifact.spec]
  }

  import_artifact "explicit" {
    desc    = "explicit"
    path    = "in"
    sources = [worker.up.artifact.spec]
  }
}`, sandboxRef)
		return strings.ReplaceAll(code, "$$", "$")
	}
	upstreamVars := map[string]cty.Value{
		"worker": cty.ObjectVal(map[string]cty.Value{
			"up": cty.ObjectVal(map[string]cty.Value{
				"artifact": cty.ObjectVal(map[string]cty.Value{
					"spec": cty.ObjectVal(map[string]cty.Value{
						"id":   cty.UnknownVal(cty.String),
						"name": cty.StringVal("spec"),
						"kind": cty.StringVal("artifact"),
					}),
				}),
			}),
		}),
	}
	mergeVars := func(extra map[string]cty.Value) map[string]cty.Value {
		merged := map[string]cty.Value{}
		for name, value := range upstreamVars {
			merged[name] = value
		}
		for name, value := range extra {
			merged[name] = value
		}
		return merged
	}

	// Host sandboxes resolve artifact and import paths relative to the workspace root.
	w, err := decodeWorkerHCL(t, workerHCL("sandbox.host_dev"), mergeVars(hostVars))
	require.NoError(t, err)
	require.Equal(t,
		".sofa/artifacts/summary.md|.sofa/imports/defaulted|.sofa/imports/in",
		w.WorkerConfig().Prompt.AsString())
	artVal := w.Values()["artifact"].GetAttr("design")
	require.Equal(t, ".sofa/artifacts/summary.md", artVal.GetAttr("path").AsString())
	require.Equal(t, "summary.md", artVal.GetAttr("rel_path").AsString())

	// Container sandboxes keep the container-absolute roots.
	w, err = decodeWorkerHCL(t, workerHCL("sandbox.go_env"), upstreamVars)
	require.NoError(t, err)
	require.Equal(t,
		"/.sofa/rw/artifacts/summary.md|/.sofa/ro/imports/defaulted|/.sofa/ro/imports/in",
		w.WorkerConfig().Prompt.AsString())
	require.Equal(t,
		"/.sofa/rw/artifacts/summary.md",
		w.Values()["artifact"].GetAttr("design").GetAttr("path").AsString())
}

func TestHostSandboxDynamicExpansionUsesHostPaths(t *testing.T) {
	vars := map[string]cty.Value{
		"sandbox": cty.ObjectVal(map[string]cty.Value{
			"host_dev": cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("sandbox.host_dev"),
				"kind":    cty.StringVal("sandbox"),
				"name":    cty.StringVal("host_dev"),
				"runtime": cty.StringVal("host"),
				"image":   cty.StringVal(""),
				"network": cty.StringVal("host"),
			}),
			"go_env": cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("sandbox.go_env"),
				"kind":    cty.StringVal("sandbox"),
				"name":    cty.StringVal("go_env"),
				"runtime": cty.StringVal("podman"),
				"image":   cty.StringVal("ghcr.io/example/go:1.27"),
				"network": cty.StringVal("bridge"),
			}),
		}),
		"worker": cty.ObjectVal(map[string]cty.Value{
			"up": cty.ObjectVal(map[string]cty.Value{
				"artifact": cty.ObjectVal(map[string]cty.Value{
					"spec": cty.ObjectVal(map[string]cty.Value{
						"id":   cty.UnknownVal(cty.String),
						"name": cty.StringVal("spec"),
						"kind": cty.StringVal("artifact"),
					}),
				}),
			}),
		}),
	}
	workerHCL := func(sandboxRef string) string {
		code := fmt.Sprintf(`worker "w" {
  upstream  = source.repo
  sandbox       = %s
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"

  artifact "report" {
    type        = "file"
    path        = "summary.md"
    description = "report"
  }

  import_artifact "spec" {
    desc    = "spec"
    path    = "in"
    sources = [worker.up.artifact.spec]
  }

  qc {
    dynamic "gatekeeper" {
      for_each = toset([artifact("report").path])
      content "artifact" {
        command = ["test", "-f", gatekeeper.value]
      }
    }
    dynamic "gatekeeper" {
      for_each = toset([import_artifact.spec.path])
      content "import" {
        command = ["test", "-f", gatekeeper.value]
      }
    }
  }
}`, sandboxRef)
		return strings.ReplaceAll(code, "$$", "$")
	}
	gatekeeperCommands := func(t *testing.T, w *WorkerBlock) map[string][]string {
		t.Helper()
		cfg := w.WorkerConfig()
		require.NotNil(t, cfg.QC)
		commands := make(map[string][]string, len(cfg.QC.Gatekeepers))
		for _, gk := range cfg.QC.Gatekeepers {
			commands[gk.Name] = gk.Command
		}
		return commands
	}

	w, err := decodeWorkerHCL(t, workerHCL("sandbox.host_dev"), vars)
	require.NoError(t, err)
	hostCommands := gatekeeperCommands(t, w)
	require.Equal(t, []string{"test", "-f", ".sofa/artifacts/summary.md"}, hostCommands["artifact"])
	require.Equal(t, []string{"test", "-f", ".sofa/imports/in"}, hostCommands["import"])

	w, err = decodeWorkerHCL(t, workerHCL("sandbox.go_env"), vars)
	require.NoError(t, err)
	containerCommands := gatekeeperCommands(t, w)
	require.Equal(t, []string{"test", "-f", "/.sofa/rw/artifacts/summary.md"}, containerCommands["artifact"])
	require.Equal(t, []string{"test", "-f", "/.sofa/ro/imports/in"}, containerCommands["import"])
}

func TestHostSandboxFallbackDeclaredArtifactPath(t *testing.T) {
	hostVars := map[string]cty.Value{
		"sandbox": cty.ObjectVal(map[string]cty.Value{
			"host_dev": cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("sandbox.host_dev"),
				"kind":    cty.StringVal("sandbox"),
				"name":    cty.StringVal("host_dev"),
				"runtime": cty.StringVal("host"),
			}),
		}),
	}
	hostVars["worker"] = cty.ObjectVal(map[string]cty.Value{
		"tasks": cty.ObjectVal(map[string]cty.Value{
			"artifact": cty.EmptyObjectVal,
		}),
	})
	code := `worker "w" {
  upstream  = source.repo
  sandbox       = sandbox.host_dev
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"

  artifact "design" {
    type        = "file"
    path        = "summary.md"
    description = "Plan"
  }

  fallback "retry" {
    on        = ["qc_exhausted"]
    target    = worker.tasks
    artifacts = [artifact("design")]
  }
}`
	_, err := decodeWorkerHCL(t, code, hostVars)
	require.NoError(t, err, "host-resolved artifact paths MUST be accepted by fallback declarations")
}

func TestQCNestedGatekeeperAndMaxReworksValidation(t *testing.T) {
	// 1. Worker-level gatekeeper and dynamic "gatekeeper" MUST fail with migration error pointing to qc.
	for _, bad := range []string{
		fmt.Sprintf(`worker "w" { %s
  gatekeeper "unit" {
    command = ["go", "test"]
  }
}`, validWorkerAttrs()),
		fmt.Sprintf(`worker "w" { %s
  dynamic "gatekeeper" {
    for_each = toset(["unit"])
    content "unit" {
      command = ["go", "test"]
    }
  }
}`, validWorkerAttrs()),
	} {
		_, err := decodeWorkerHCL(t, bad, nil)
		require.Error(t, err)
		require.ErrorContains(t, err, "qc")
	}

	// 2. qc with gatekeepers only (no criteria) succeeds, with default max_gatekeeper_reworks = 3.
	gkOnlyHCL := fmt.Sprintf(`worker "w" { %s
  qc {
    gatekeeper "unit" {
      command = ["go", "test", "./..."]
    }
  }
}`, validWorkerAttrs())
	wGKOnly, err := decodeWorkerHCL(t, gkOnlyHCL, nil)
	require.NoError(t, err)
	qcOnly := wGKOnly.WorkerConfig().QC
	require.NotNil(t, qcOnly)
	require.Equal(t, 3, qcOnly.MaxGatekeeperReworks)
	require.False(t, qcOnly.MaxGatekeeperReworksSet)
	require.True(t, qcOnly.Criteria.IsNull() || qcOnly.Criteria.LengthInt() == 0)
	require.Len(t, qcOnly.Gatekeepers, 1)
	require.Equal(t, "unit", qcOnly.Gatekeepers[0].Name)

	// 3. qc with explicit max_gatekeeper_reworks = 0 succeeds and marks MaxGatekeeperReworksSet = true.
	zeroReworkHCL := fmt.Sprintf(`worker "w" { %s
  qc {
    max_gatekeeper_reworks = 0
    gatekeeper "unit" {
      command = ["go", "test"]
    }
  }
}`, validWorkerAttrs())
	wZero, err := decodeWorkerHCL(t, zeroReworkHCL, nil)
	require.NoError(t, err)
	require.Equal(t, 0, wZero.WorkerConfig().QC.MaxGatekeeperReworks)
	require.True(t, wZero.WorkerConfig().QC.MaxGatekeeperReworksSet)

	// 4. dynamic "gatekeeper" inside qc expands via golden.
	dynGKHCL := fmt.Sprintf(`worker "w" { %s
  qc {
    dynamic "gatekeeper" {
      for_each = toset(["unit", "vet"])
      content "unit" {
        command = ["go", gatekeeper.value, "./..."]
      }
    }
  }
}`, validWorkerAttrs())
	// Duplicate label "unit" above should fail duplicate check; distinct labels via separate blocks or single element succeeds.
	_, err = decodeWorkerHCL(t, dynGKHCL, nil)
	require.Error(t, err)

	dynSingleGKHCL := fmt.Sprintf(`worker "w" { %s
  qc {
    dynamic "gatekeeper" {
      for_each = toset(["test"])
      content "unit" {
        command = ["go", gatekeeper.value, "./..."]
      }
    }
  }
}`, validWorkerAttrs())
	wDyn, err := decodeWorkerHCL(t, dynSingleGKHCL, nil)
	require.NoError(t, err)
	require.Len(t, wDyn.WorkerConfig().QC.Gatekeepers, 1)
	require.Equal(t, []string{"go", "test", "./..."}, wDyn.WorkerConfig().QC.Gatekeepers[0].Command)

	// 5. Invalid qc configurations: neither gatekeeper nor criteria, negative max_gatekeeper_reworks, duplicate gatekeepers.
	for _, bad := range []string{
		fmt.Sprintf(`worker "w" { %s
  qc {
    max_qc_rounds = 2
  }
}`, validWorkerAttrs()),
		fmt.Sprintf(`worker "w" { %s
  qc {
    criteria = null
  }
}`, validWorkerAttrs()),
		fmt.Sprintf(`worker "w" { %s
  qc {
    max_gatekeeper_reworks = -1
    criteria               = { ok = "yes" }
  }
}`, validWorkerAttrs()),
		fmt.Sprintf(`worker "w" { %s
  qc {
    max_gatekeeper_reworks = 1.5
    criteria               = { ok = "yes" }
  }
}`, validWorkerAttrs()),
		fmt.Sprintf(`worker "w" { %s
  qc {
    gatekeeper "dup" { command = ["go", "test"] }
    gatekeeper "dup" { command = ["go", "vet"] }
  }
}`, validWorkerAttrs()),
	} {
		_, err := decodeWorkerHCL(t, bad, nil)
		require.Error(t, err)
	}
}

func TestQCMaxQCNegotiationRoundsSchema(t *testing.T) {
	decode := func(qcAttrs string) (*WorkerBlock, error) {
		t.Helper()
		return decodeWorkerHCL(t, fmt.Sprintf(`worker "w" { %s
  qc {
    criteria = { quality = "must pass" }
    %s
  }
}`, validWorkerAttrs(), qcAttrs), nil)
	}

	defaults, err := decode("")
	require.NoError(t, err)
	require.Equal(t, DefaultMaxQCNegotiationRounds, defaults.WorkerConfig().QC.MaxQCNegotiationRounds)
	require.Equal(t, 10, defaults.WorkerConfig().QC.MaxQCNegotiationRounds)

	nullDefaults, err := decode("max_qc_negotiation_rounds = null")
	require.NoError(t, err)
	require.Equal(t, DefaultMaxQCNegotiationRounds, nullDefaults.WorkerConfig().QC.MaxQCNegotiationRounds)

	zero, err := decode("max_qc_negotiation_rounds = 0")
	require.NoError(t, err)
	require.Equal(t, 0, zero.WorkerConfig().QC.MaxQCNegotiationRounds)

	for _, tc := range []struct {
		name string
		expr string
	}{
		{name: "negative", expr: "max_qc_negotiation_rounds = -1"},
		{name: "fractional", expr: "max_qc_negotiation_rounds = 1.5"},
		{name: "string", expr: `max_qc_negotiation_rounds = "ten"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decode(tc.expr)
			require.Error(t, err)
			require.ErrorContains(t, err, "qc max_qc_negotiation_rounds")
		})
	}
}

func TestDecodeWorkerWritablePathsExplicitEmptyAndBlankRejection(t *testing.T) {
	explicitEmpty, err := decodeWorkerHCL(t, fmt.Sprintf(`worker "w" { %s
  writable_paths = []
}`, validWorkerAttrs()), nil)
	require.NoError(t, err)
	require.NotNil(t, explicitEmpty.WorkerConfig().WritablePaths)
	require.Empty(t, explicitEmpty.WorkerConfig().WritablePaths)

	unset, err := decodeWorkerHCL(t, fmt.Sprintf(`worker "w" { %s
}`, validWorkerAttrs()), nil)
	require.NoError(t, err)
	require.Nil(t, unset.WorkerConfig().WritablePaths)

	populated, err := decodeWorkerHCL(t, fmt.Sprintf(`worker "w" { %s
  writable_paths = ["internal/**"]
}`, validWorkerAttrs()), nil)
	require.NoError(t, err)
	require.Equal(t, []string{"internal/**"}, populated.WorkerConfig().WritablePaths)

	// Blank entries are rejected during decoding, so an "all-blank compacts to empty" state can
	// never reach the prompt renderer or the sandbox mount validator.
	for _, value := range []string{`[""]`, `["   "]`, `["internal/**", "\t"]`} {
		_, err := decodeWorkerHCL(t, fmt.Sprintf(`worker "w" { %s
  writable_paths = %s
}`, validWorkerAttrs(), value), nil)
		require.Error(t, err, value)
		require.Contains(t, err.Error(), "must not contain empty strings", value)
	}
}

func TestUpstreamAttributeRejectsLegacyBasedSource(t *testing.T) {
	_, err := decodeWorkerHCL(t, `worker "w" {
  based_source  = source.repo.branch
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}`, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), `unsupported argument "based_source"`)
}

func TestUpstreamIsRequired(t *testing.T) {
	_, err := decodeWorkerHCL(t, `worker "w" {
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}`, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "upstream is required")
}

func TestUpstreamRejectsBareBranchName(t *testing.T) {
	_, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = "main"
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}`, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not a branch name")
	require.Contains(t, err.Error(), "upstream = source.<name>")
}

func TestUpstreamResolvesSourceBlock(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.other
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}`, nil)
	require.NoError(t, err)
	cfg := w.WorkerConfig()
	require.Equal(t, "https://example.com/acme/other.git", cfg.UpstreamURL)
	require.Equal(t, "main", cfg.UpstreamRef)
	require.Empty(t, cfg.UpstreamSHA)
	require.Contains(t, cfg.UpstreamExpr, "source.other")
}

func TestUpstreamWorkerBlockPropagatesReference(t *testing.T) {
	vars := map[string]cty.Value{
		"worker": cty.ObjectVal(map[string]cty.Value{
			"plan": cty.ObjectVal(map[string]cty.Value{
				"work_branch": cty.UnknownVal(cty.String),
				"commit_sha":  cty.UnknownVal(cty.String),
			}),
		}),
	}
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = worker.plan
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}`, vars)
	require.NoError(t, err)
	cfg := w.WorkerConfig()
	require.Empty(t, cfg.UpstreamURL)
	require.Empty(t, cfg.UpstreamRef)
	require.Empty(t, cfg.UpstreamSHA)
	require.Equal(t, cty.String, cfg.Upstream.GetAttr("commit_sha").Type())
}

func TestUpstreamFallbackObjectAccepted(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = { source = source.repo, ref = "release/1.0" }
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}`, nil)
	require.NoError(t, err)
	cfg := w.WorkerConfig()
	require.Equal(t, "https://example.com/acme/repo.git", cfg.UpstreamURL)
	require.Equal(t, "release/1.0", cfg.UpstreamRef)
}

func TestUpstreamModuleOutputDeferredAndRendered(t *testing.T) {
	vars := map[string]cty.Value{
		"module": cty.ObjectVal(map[string]cty.Value{
			"front": cty.ObjectVal(map[string]cty.Value{
				"out": cty.UnknownVal(cty.DynamicPseudoType),
			}),
		}),
	}
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = module.front.out
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}`, vars)
	require.NoError(t, err)
	cfg := w.WorkerConfig()
	require.NotEmpty(t, cfg.DeferredExpression)
	require.Contains(t, cfg.DeferredExpression, "upstream")
	require.NotContains(t, cfg.DeferredExpression, "based_source")
	require.Equal(t, "module.front.out", cfg.UpstreamExpr)
}

func TestWorkerValuesExposeURL(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}`, nil)
	require.NoError(t, err)
	values := w.Values()
	require.Equal(t, cty.StringVal("https://example.com/acme/repo.git"), values["url"])
	require.True(t, values["work_branch"].Type().Equals(cty.String))
}

func TestWorkerConfigJSONRoundTripPreservesUpstream(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = { source = source.repo, ref = "v1.2.0" }
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}`, nil)
	require.NoError(t, err)
	cfg := w.WorkerConfig()

	encoded, err := json.Marshal(cfg)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"Upstream"`)
	require.NotContains(t, string(encoded), `"BasedSource"`)

	var decoded Config
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, cfg.UpstreamURL, decoded.UpstreamURL)
	require.Equal(t, cfg.UpstreamRef, decoded.UpstreamRef)
	require.Equal(t, cfg.UpstreamSHA, decoded.UpstreamSHA)
	require.Equal(t, cfg.UpstreamExpr, decoded.UpstreamExpr)
	require.NotNil(t, decoded.Upstream)
	require.True(t, decoded.Upstream.Type().IsObjectType())
}

func testActionObjType() cty.Type {
	return cty.Object(map[string]cty.Type{
		"kind":    cty.String,
		"address": cty.String,
		"type":    cty.String,
		"name":    cty.String,
	})
}

func testTrapRefValue(trapType, name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"kind":    cty.StringVal("trap"),
		"address": cty.StringVal("trap." + trapType + "." + name),
		"type":    cty.StringVal(trapType),
		"name":    cty.StringVal(name),
	})
}

func testTrapIndexedRefValue(trapType, name, key string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"kind":    cty.StringVal("trap"),
		"address": cty.StringVal("trap." + trapType + "." + name + "[" + key + "]"),
		"type":    cty.StringVal(trapType),
		"name":    cty.StringVal(name),
	})
}

func testActionNotifyValue() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"kind":    cty.StringVal("action"),
		"address": cty.StringVal("action.tool.notify"),
		"type":    cty.StringVal("tool"),
		"name":    cty.StringVal("notify"),
	})
}

// testActionRefVariables supplies the `action` and `trap` namespaces the worker schema
// does not register itself, plus non-action and unknown reference values for the `after`
// tests.
func testActionRefVariables() map[string]cty.Value {
	return map[string]cty.Value{
		"action": cty.ObjectVal(map[string]cty.Value{
			"tool": cty.ObjectVal(map[string]cty.Value{
				"notify": testActionNotifyValue(),
			}),
		}),
		"trap": cty.ObjectVal(map[string]cty.Value{
			"human": cty.ObjectVal(map[string]cty.Value{
				"approval": testTrapRefValue("human", "approval"),
				// `review` is a for_each instance map so `trap.human.review[blue]`
				// exercises the indexed reference path.
				"review": cty.MapVal(map[string]cty.Value{
					"blue": testTrapIndexedRefValue("human", "review", "blue"),
				}),
			}),
			"timer": cty.ObjectVal(map[string]cty.Value{
				"bake": testTrapRefValue("timer", "bake"),
			}),
			"probe": cty.ObjectVal(map[string]cty.Value{
				"health": testTrapRefValue("probe", "health"),
			}),
			"github_pr": cty.ObjectVal(map[string]cty.Value{
				"gate": testTrapRefValue("github_pr", "gate"),
			}),
		}),
		"blue": cty.StringVal("blue"),
		"refs": cty.ObjectVal(map[string]cty.Value{
			"worker": cty.ObjectVal(map[string]cty.Value{
				"kind":    cty.StringVal("worker"),
				"address": cty.StringVal("worker.impl"),
			}),
			"forbidden": cty.ObjectVal(map[string]cty.Value{
				"kind":    cty.StringVal("merge"),
				"address": cty.StringVal("merge.integrate"),
			}),
			"unknown_after": cty.UnknownVal(cty.List(testActionObjType())),
			"unknown_items": cty.UnknownVal(cty.List(cty.String)),
		}),
	}
}

func TestWorkerAfterListAcceptsActionReferences(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [action.tool.notify]
}`, testActionRefVariables())
	require.NoError(t, err)

	cfg := w.WorkerConfig()
	require.True(t, cfg.After.Type().IsTupleType())
	require.Equal(t, 1, cfg.After.LengthInt())
	elem := cfg.After.Index(cty.NumberIntVal(0))
	require.Equal(t, "action", elem.GetAttr("kind").AsString())
	require.Equal(t, "action.tool.notify", elem.GetAttr("address").AsString())
	require.True(t, cfg.After.RawEquals(cty.TupleVal([]cty.Value{testActionNotifyValue()})))
}

func TestWorkerAfterOmittedAndEmpty(t *testing.T) {
	base := `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
%s}`

	w, err := decodeWorkerHCL(t, fmt.Sprintf(base, ""), testActionRefVariables())
	require.NoError(t, err)
	require.Equal(t, cty.NilVal, w.WorkerConfig().After)

	w, err = decodeWorkerHCL(t, fmt.Sprintf(base, "  after = null\n"), testActionRefVariables())
	require.NoError(t, err)
	require.Equal(t, cty.NilVal, w.WorkerConfig().After)

	for _, expr := range []string{"[]", "tolist([])"} {
		w, err = decodeWorkerHCL(t, fmt.Sprintf(base, "  after = "+expr+"\n"), testActionRefVariables())
		require.NoError(t, err, expr)
		after := w.WorkerConfig().After
		require.True(t, after.IsKnown(), expr)
		require.Equal(t, 0, after.LengthInt(), expr)
		require.True(t, after.RawEquals(cty.EmptyTupleVal), expr)
	}
}

func TestWorkerAfterRejectsNonList(t *testing.T) {
	_, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = "action.tool.notify"
}`, testActionRefVariables())
	require.ErrorContains(t, err, `worker "w" after must be a list or tuple of action or trap block references, got string`)
}

func TestWorkerAfterRejectsNonObjectElement(t *testing.T) {
	_, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = ["action.tool.notify"]
}`, testActionRefVariables())
	require.ErrorContains(t, err, `worker "w" after element 0 must be an action block reference, got string`)
}

func TestWorkerAfterRejectsWrongKind(t *testing.T) {
	_, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [refs.worker]
}`, testActionRefVariables())
	require.ErrorContains(t, err, `worker "w" after element 0 must reference an action block`)
	require.ErrorContains(t, err, `"worker"`)
}

func TestWorkerAfterDefersUnknownValues(t *testing.T) {
	base := `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = %s
}`

	for _, expr := range []string{
		"refs.unknown_after",
		"[for item in refs.unknown_items : action.tool.notify]",
	} {
		w, err := decodeWorkerHCL(t, fmt.Sprintf(base, expr), testActionRefVariables())
		require.NoError(t, err, expr)
		after := w.WorkerConfig().After
		require.NotEqual(t, cty.NilVal, after, expr)
		require.False(t, after.IsNull(), expr)
		require.False(t, after.IsWhollyKnown(), expr)
	}
}

func TestWorkerConfigJSONRoundTripPreservesAfter(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [action.tool.notify]
}`, testActionRefVariables())
	require.NoError(t, err)
	cfg := w.WorkerConfig()

	encoded, err := json.Marshal(cfg)
	require.NoError(t, err)

	var decoded Config
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.NotEqual(t, cty.NilVal, decoded.After)
	require.True(t, decoded.After.RawEquals(cfg.After))

	unknown, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = refs.unknown_after
}`, testActionRefVariables())
	require.NoError(t, err)
	_, err = json.Marshal(unknown.WorkerConfig())
	require.NoError(t, err)
}

func TestWorkerAfterRejectsNullElement(t *testing.T) {
	_, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [null]
}`, testActionRefVariables())
	require.ErrorContains(t, err, `worker "w" after element 0 must be an action block reference, got dynamic`)
}

func TestWorkerAfterRejectsMissingKind(t *testing.T) {
	_, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [{ address = "action.tool.notify" }]
}`, testActionRefVariables())
	require.ErrorContains(t, err, `worker "w" after element 0 must be an action block reference (missing kind)`)
}

func TestWorkerAfterRejectsNullKind(t *testing.T) {
	_, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [{ kind = null, address = "action.tool.notify" }]
}`, testActionRefVariables())
	require.ErrorContains(t, err, `worker "w" after element 0 must be an action block reference (missing kind)`)
}

func TestWorkerAfterRejectsNonStringKind(t *testing.T) {
	_, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [{ kind = 1, address = "action.tool.notify" }]
}`, testActionRefVariables())
	require.ErrorContains(t, err, `worker "w" after element 0 must be an action block reference (missing kind)`)
}

func TestWorkerAfterRejectsEmptyAddress(t *testing.T) {
	_, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [{ kind = "action", address = "" }]
}`, testActionRefVariables())
	require.ErrorContains(t, err, `worker "w" after element 0 reference address must be a non-empty string`)
}

func TestWorkerAfterListAcceptsTrapReferences(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [trap.human.approval, trap.timer.bake, trap.probe.health, trap.github_pr.gate]
}`, testActionRefVariables())
	require.NoError(t, err)

	cfg := w.WorkerConfig()
	require.True(t, cfg.After.Type().IsTupleType())
	require.Equal(t, 4, cfg.After.LengthInt())
	for index, address := range []string{
		"trap.human.approval",
		"trap.timer.bake",
		"trap.probe.health",
		"trap.github_pr.gate",
	} {
		elem := cfg.After.Index(cty.NumberIntVal(int64(index)))
		require.Equal(t, "trap", elem.GetAttr("kind").AsString())
		require.Equal(t, address, elem.GetAttr("address").AsString())
	}
}

func TestWorkerAfterListAcceptsMixedActionAndTrapReferences(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [action.tool.notify, trap.human.approval]
}`, testActionRefVariables())
	require.NoError(t, err)

	cfg := w.WorkerConfig()
	require.Equal(t, 2, cfg.After.LengthInt())
	require.Equal(t, "action", cfg.After.Index(cty.NumberIntVal(0)).GetAttr("kind").AsString())
	require.Equal(t, "trap", cfg.After.Index(cty.NumberIntVal(1)).GetAttr("kind").AsString())
	require.True(t, cfg.After.RawEquals(cty.TupleVal([]cty.Value{
		testActionNotifyValue(),
		testTrapRefValue("human", "approval"),
	})))
}

func TestWorkerAfterListAcceptsIndexedTrapReference(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [trap.human.review[blue]]
}`, testActionRefVariables())
	require.NoError(t, err)

	cfg := w.WorkerConfig()
	require.Equal(t, 1, cfg.After.LengthInt())
	elem := cfg.After.Index(cty.NumberIntVal(0))
	require.Equal(t, "trap", elem.GetAttr("kind").AsString())
	require.Equal(t, "trap.human.review[blue]", elem.GetAttr("address").AsString())
}

func TestWorkerAfterDefersUnknownTrapValues(t *testing.T) {
	base := `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = %s
}`

	for _, expr := range []string{
		"[for item in refs.unknown_items : trap.human.approval]",
	} {
		w, err := decodeWorkerHCL(t, fmt.Sprintf(base, expr), testActionRefVariables())
		require.NoError(t, err, expr)
		after := w.WorkerConfig().After
		require.NotEqual(t, cty.NilVal, after, expr)
		require.False(t, after.IsNull(), expr)
		require.False(t, after.IsWhollyKnown(), expr)
	}
}

func TestWorkerConfigJSONRoundTripPreservesTrapReferences(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [action.tool.notify, trap.human.approval]
}`, testActionRefVariables())
	require.NoError(t, err)
	cfg := w.WorkerConfig()

	encoded, err := json.Marshal(cfg)
	require.NoError(t, err)

	var decoded Config
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.NotEqual(t, cty.NilVal, decoded.After)
	require.True(t, decoded.After.RawEquals(cfg.After))
}

func TestDynamicWorkerElementAfterAcceptsTrapReference(t *testing.T) {
	src := fmt.Sprintf(`
dynamic_worker "implement" {
  workers = [
    %s,
  ]
}
`, workerElement("impl", `after = [trap.human.approval]`))

	dw, err := decodeDynamicWorkerHCL(t, src, testActionRefVariables())
	require.NoError(t, err)

	items := dw.DynamicWorkerConfig().Items
	require.Len(t, items, 1)
	after := items[0].Config.After
	require.True(t, after.Type().IsTupleType())
	require.Equal(t, 1, after.LengthInt())
	elem := after.Index(cty.NumberIntVal(0))
	require.Equal(t, "trap", elem.GetAttr("kind").AsString())
	require.Equal(t, "trap.human.approval", elem.GetAttr("address").AsString())
}

func TestWorkerBlockRejectsRemovedHumanApproval(t *testing.T) {
	_, err := decodeWorkerHCL(t, `worker "w" {
  upstream       = source.repo
  sandbox        = sandbox.go_env
  harness        = harness.local
  model          = "gpt-5"
  system_prompt  = "sys"
  human_approval = "required"
}`, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), `unsupported argument "human_approval" in worker block`)
}

func TestFallbackRejectsRemovedHumanReturnedUpstreamTrigger(t *testing.T) {
	_, err := decodeWorkerHCL(t, `worker "w" {
  upstream       = source.repo
  sandbox        = sandbox.go_env
  harness        = harness.local
  model          = "gpt-5"
  system_prompt  = "sys"

  fallback "again" {
    on     = ["human_returned_upstream"]
    target = worker.w
  }
}`, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), `has invalid trigger "human_returned_upstream"`)
}

func TestWorkerTolerationsStaticNormalizationAndValidation(t *testing.T) {
	src := `worker "w" {` + validWorkerAttrs() + `
  tolerations = ["canary", "gpu", "canary"]
}`
	w, err := decodeWorkerHCL(t, src, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"canary", "gpu"}, w.WorkerConfig().Tolerations)
	require.Empty(t, w.WorkerConfig().DeferredExpression)

	invalid := `worker "w" {` + validWorkerAttrs() + `
  tolerations = ["bad taint!"]
}`
	_, err = decodeWorkerHCL(t, invalid, nil)
	require.ErrorContains(t, err, "invalid taint/toleration token")

	overCap := `worker "w" {` + validWorkerAttrs() + `
  tolerations = [`
	for i := 0; i < 64; i++ {
		overCap += fmt.Sprintf(`"tok-%02d", `, i)
	}
	overCap += `"tok-over-limit"]
}`
	_, err = decodeWorkerHCL(t, overCap, nil)
	require.ErrorContains(t, err, "exceeds maximum of 64 entries")
}

func TestWorkerTolerationsDeferUpstreamRuntimeResult(t *testing.T) {
	src := `worker "downstream" {` + validWorkerAttrs() + `
  prompt      = "static prompt"
  tolerations = [worker.upstream.result]
}`
	w, err := decodeWorkerHCL(t, src, map[string]cty.Value{
		"worker": cty.ObjectVal(map[string]cty.Value{
			"upstream": cty.ObjectVal(map[string]cty.Value{
				"result":      cty.UnknownVal(cty.String),
				"work_branch": cty.UnknownVal(cty.String),
			}),
		}),
	})
	require.NoError(t, err, "an Apply-time unknown toleration must not fail the plan")
	require.Empty(t, w.WorkerConfig().Tolerations)
	require.NotEmpty(t, w.WorkerConfig().DeferredExpression, "tolerations-only unknown must still defer")
	require.Contains(t, w.WorkerConfig().DeferredExpression, "tolerations")

	badSrc := `worker "downstream" {` + validWorkerAttrs() + `
  tolerations = ["ok", "bad taint!"]
}`
	_, err = decodeWorkerHCL(t, badSrc, nil)
	require.ErrorContains(t, err, "invalid taint/toleration token")
}

func TestWorkerSpec_ContextWindowAndReadQuotaValidation(t *testing.T) {
	defaults, err := decodeWorkerHCL(t, fmt.Sprintf(`worker "w" { %s
}`, validWorkerAttrs()), nil)
	require.NoError(t, err)
	defaultCfg := defaults.WorkerConfig()
	require.Zero(t, defaultCfg.ContextWindow)
	require.Zero(t, defaultCfg.AutoCompactTokenLimit)
	require.Zero(t, defaultCfg.ReadOnlyCallCap)

	nulls, err := decodeWorkerHCL(t, fmt.Sprintf(`worker "w" { %s
  context_window = null
  auto_compact_token_limit = null
  read_only_call_cap = null
  qc {
    criteria = { correctness = "ok" }
    context_window = null
    auto_compact_token_limit = null
  }
}`, validWorkerAttrs()), nil)
	require.NoError(t, err)
	nullCfg := nulls.WorkerConfig()
	require.Zero(t, nullCfg.ContextWindow)
	require.Zero(t, nullCfg.AutoCompactTokenLimit)
	require.Zero(t, nullCfg.ReadOnlyCallCap)
	require.NotNil(t, nullCfg.QC)
	require.Zero(t, nullCfg.QC.ContextWindow)
	require.False(t, nullCfg.QC.ContextWindowSet)
	require.Zero(t, nullCfg.QC.AutoCompactTokenLimit)
	require.False(t, nullCfg.QC.AutoCompactTokenLimitSet)

	configured, err := decodeWorkerHCL(t, fmt.Sprintf(`worker "w" { %s
  context_window = 128000
  auto_compact_token_limit = 115200
  read_only_call_cap = 40
  qc {
    criteria = { correctness = "ok" }
    context_window = 400000
    auto_compact_token_limit = 360000
  }
}`, validWorkerAttrs()), nil)
	require.NoError(t, err)
	cfg := configured.WorkerConfig()
	require.Equal(t, int64(128000), cfg.ContextWindow)
	require.Equal(t, int64(115200), cfg.AutoCompactTokenLimit)
	require.Equal(t, 40, cfg.ReadOnlyCallCap)
	require.NotNil(t, cfg.QC)
	require.Equal(t, int64(400000), cfg.QC.ContextWindow)
	require.True(t, cfg.QC.ContextWindowSet)
	require.Equal(t, int64(360000), cfg.QC.AutoCompactTokenLimit)
	require.True(t, cfg.QC.AutoCompactTokenLimitSet)

	encoded, err := json.Marshal(cfg)
	require.NoError(t, err)
	var decoded Config
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, cfg.ContextWindow, decoded.ContextWindow)
	require.Equal(t, cfg.AutoCompactTokenLimit, decoded.AutoCompactTokenLimit)
	require.Equal(t, cfg.ReadOnlyCallCap, decoded.ReadOnlyCallCap)
	require.NotNil(t, decoded.QC)
	require.Equal(t, cfg.QC.ContextWindow, decoded.QC.ContextWindow)
	require.True(t, decoded.QC.ContextWindowSet)
	require.Equal(t, cfg.QC.AutoCompactTokenLimit, decoded.QC.AutoCompactTokenLimit)
	require.True(t, decoded.QC.AutoCompactTokenLimitSet)

	invalidWorker := []struct {
		name     string
		attrs    string
		wantPart string
	}{
		{name: "zero context window", attrs: "context_window = 0", wantPart: "context_window must be a positive integer"},
		{name: "negative context window", attrs: "context_window = -1", wantPart: "context_window must be a positive integer"},
		{name: "fractional context window", attrs: "context_window = 128.5", wantPart: "context_window must be a positive integer"},
		{name: "zero auto compact", attrs: "auto_compact_token_limit = 0", wantPart: "auto_compact_token_limit must be a positive integer"},
		{name: "negative auto compact", attrs: "auto_compact_token_limit = -1", wantPart: "auto_compact_token_limit must be a positive integer"},
		{name: "zero read only cap", attrs: "read_only_call_cap = 0", wantPart: "read_only_call_cap must be a positive integer"},
		{name: "negative read only cap", attrs: "read_only_call_cap = -1", wantPart: "read_only_call_cap must be a positive integer"},
		{name: "fractional read only cap", attrs: "read_only_call_cap = 1.5", wantPart: "read_only_call_cap must be a positive integer"},
		{name: "compact exceeds window", attrs: "context_window = 128000\n  auto_compact_token_limit = 130000", wantPart: "auto_compact_token_limit (130000) must not exceed context_window (128000)"},
	}
	for _, tt := range invalidWorker {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeWorkerHCL(t, fmt.Sprintf("worker \"w\" { %s\n  %s\n}", validWorkerAttrs(), tt.attrs), nil)
			require.ErrorContains(t, err, tt.wantPart)
		})
	}

	invalidQC := []struct {
		name     string
		attrs    string
		wantPart string
	}{
		{name: "zero context window", attrs: "context_window = 0", wantPart: "context_window must be a positive integer"},
		{name: "negative auto compact", attrs: "auto_compact_token_limit = -1", wantPart: "auto_compact_token_limit must be a positive integer"},
		{name: "compact exceeds window", attrs: "context_window = 400000\n    auto_compact_token_limit = 410000", wantPart: "auto_compact_token_limit (410000) must not exceed context_window (400000)"},
	}
	for _, tt := range invalidQC {
		t.Run("qc "+tt.name, func(t *testing.T) {
			hcl := fmt.Sprintf("worker \"w\" { %s\n  qc {\n    criteria = { correctness = \"ok\" }\n    %s\n  }\n}", validWorkerAttrs(), tt.attrs)
			_, err := decodeWorkerHCL(t, hcl, nil)
			require.ErrorContains(t, err, tt.wantPart)
		})
	}

	_, err = decodeWorkerHCL(t, fmt.Sprintf(`worker "w" { %s
  qc {
    criteria = { correctness = "ok" }
    read_only_call_cap = 10
  }
}`, validWorkerAttrs()), nil)
	require.ErrorContains(t, err, `unsupported argument "read_only_call_cap" in qc block`)
}
