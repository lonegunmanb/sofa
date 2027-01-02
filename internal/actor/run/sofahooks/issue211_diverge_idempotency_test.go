package sofahooks

import (
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/diverge"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func issue211EvalContext() *hcl.EvalContext {
	return &hcl.EvalContext{
		Variables: map[string]cty.Value{
			"sandbox": cty.ObjectVal(map[string]cty.Value{
				"go_env": cty.ObjectVal(map[string]cty.Value{
					"address": cty.StringVal("sandbox.go_env"),
					"kind":    cty.StringVal("sandbox"),
					"name":    cty.StringVal("go_env"),
					"runtime": cty.StringVal("container"),
				}),
			}),
			"harness": cty.ObjectVal(map[string]cty.Value{
				"local": cty.ObjectVal(map[string]cty.Value{
					"address": cty.StringVal("harness.local"),
					"kind":    cty.StringVal("harness"),
					"name":    cty.StringVal("local"),
				}),
			}),
			"model_provider": cty.ObjectVal(map[string]cty.Value{
				"openai": cty.ObjectVal(map[string]cty.Value{
					"address": cty.StringVal("model_provider.openai"),
					"kind":    cty.StringVal("model_provider"),
					"name":    cty.StringVal("openai"),
				}),
			}),
			"source": cty.ObjectVal(map[string]cty.Value{
				"repo": cty.ObjectVal(map[string]cty.Value{
					"address":    cty.StringVal("source.repo"),
					"kind":       cty.StringVal("source"),
					"name":       cty.StringVal("repo"),
					"url":        cty.StringVal("https://example.com/acme/repo.git"),
					"branch":     cty.StringVal("main"),
					"commit_sha": cty.UnknownVal(cty.String),
				}),
			}),
		},
	}
}

func TestIssue211DivergeOverrideApplicationIsDeterministic(t *testing.T) {
	t.Parallel()
	hooks := SofaRunHooks{}
	req := run.NodeOverrideRequest{
		NodeAddr:  "worker.implement",
		Kind:      "worker",
		ShortName: "implement",
		OriginalHCL: `
worker "implement" {
  upstream         = source.repo
  sandbox          = sandbox.go_env
  harness          = harness.local
  model            = "gpt-5"
  system_prompt    = "sys"
  prompt           = "base prompt"
  tool_ids         = ["tool_logs"]
  disallowed_tools = ["bash"]
  qc {
    criteria      = { correctness = "must pass" }
    max_qc_rounds = 2
    gatekeeper "test" {
      command = ["go", "test", "./..."]
    }
  }
}
`,
		OverlayHCL: `
prompt = "diverged prompt"
`,
		Mode:    diverge.OverrideModeMerge,
		EvalCtx: issue211EvalContext(),
	}

	first, err := hooks.ApplyNodeOverride(req)
	require.NoError(t, err)
	require.Empty(t, first.Diagnostics)
	require.NotEmpty(t, first.MergedHCL)

	second, err := hooks.ApplyNodeOverride(req)
	require.NoError(t, err)
	require.Empty(t, second.Diagnostics)
	require.Equal(t, first.MergedHCL, second.MergedHCL,
		"identical override requests must produce identical effective HCL for idempotent replay")
}
