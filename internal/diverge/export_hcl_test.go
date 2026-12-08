package diverge

import (
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// testEvalContext reproduces the module-scope evaluation context used by the
// worker planner tests: standard HCL functions plus the module singletons.
func testEvalContext(t *testing.T) *hcl.EvalContext {
	t.Helper()
	base := golden.NewBasicConfig(t.TempDir(), "sofa", "sofa", nil, nil, nil)
	ctx := base.EmptyEvalContext()
	if ctx.Variables == nil {
		ctx.Variables = map[string]cty.Value{}
	}
	ctx.Variables["sandbox"] = cty.ObjectVal(map[string]cty.Value{
		"go_env":   sandboxObject("go_env", "container"),
		"host_env": sandboxObject("host_env", "host"),
	})
	ctx.Variables["harness"] = cty.ObjectVal(map[string]cty.Value{
		"local": harnessObject("local"),
	})
	ctx.Variables["model_provider"] = cty.ObjectVal(map[string]cty.Value{
		"openai": modelProviderObject("openai"),
	})
	ctx.Variables["source"] = cty.ObjectVal(map[string]cty.Value{
		"repo": cty.ObjectVal(map[string]cty.Value{
			"address":    cty.StringVal("source.repo"),
			"kind":       cty.StringVal("source"),
			"name":       cty.StringVal("repo"),
			"url":        cty.StringVal("https://example.com/acme/repo.git"),
			"branch":     cty.StringVal("main"),
			"commit_sha": cty.UnknownVal(cty.String),
		}),
	})
	return ctx
}

func sandboxObject(name, runtime string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("sandbox." + name),
		"kind":    cty.StringVal("sandbox"),
		"name":    cty.StringVal(name),
		"runtime": cty.StringVal(runtime),
	})
}

func harnessObject(name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("harness." + name),
		"kind":    cty.StringVal("harness"),
		"name":    cty.StringVal(name),
	})
}

func modelProviderObject(name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("model_provider." + name),
		"kind":    cty.StringVal("model_provider"),
		"name":    cty.StringVal(name),
	})
}

const validWorkerHCL = `
worker "implement" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  prompt        = "base prompt"
  tool_ids      = ["tool_logs"]
  disallowed_tools = ["bash"]
  artifact "summary" {
    type        = "file"
    path        = "summary.md"
    description = "summary artifact"
  }
  qc {
    criteria      = { correctness = "must pass" }
    max_qc_rounds = 2
    gatekeeper "test" {
      command = ["go", "test", "./..."]
    }
  }
}
`

func decodeWorkerForTest(t *testing.T, source string) *workerspec.Config {
	t.Helper()
	out := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.implement",
		Kind:        "worker",
		ShortName:   "implement",
		OriginalHCL: source,
		Override:    source,
		Mode:        OverrideModeReplace,
		EvalCtx:     testEvalContext(t),
	})
	require.Empty(t, out.Diagnostics)
	require.NotNil(t, out.Worker)
	return out.Worker
}

func TestExportStaticWorkerPreservesRawSource(t *testing.T) {
	source := `
worker "implement" {
  # keep this reviewer comment
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  prompt        = <<-EOT
    line one
    line two
  EOT
  tolerations   = ["gpu"]
}
`
	res := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:     "worker.implement",
		Kind:         "worker",
		ShortName:    "implement",
		OriginSource: source,
		Symbols:      AvailableSymbols{Sandboxes: []string{"sandbox.go_env"}},
	})
	require.Empty(t, res.Diagnostics)
	require.Contains(t, res.HCL, "# keep this reviewer comment")
	require.Contains(t, res.HCL, "<<-EOT")
	require.Contains(t, res.HCL, "line one")
	require.Contains(t, res.HCL, `tolerations   = ["gpu"]`)
	require.Equal(t, "sandbox.go_env", res.Symbols.Sandboxes[0])
	require.Equal(t, string(hclwrite.Format([]byte(source))), res.HCL)
}

func TestExportDynamicShardMasksSensitivePrompt(t *testing.T) {
	const secret = "sk-top-secret"
	markedPrompt := cty.StringVal(secret).Mark(golden.SensitiveMark)
	ctx := testEvalContext(t)
	item := workerspec.NamedWorkerItem{
		Name: "071-logs",
		Config: workerspec.Config{
			Sandbox:      sandboxObject("go_env", "container"),
			Harness:      harnessObject("local"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
			Prompt:       markedPrompt,
			ToolIDs:      []string{"tool_logs"},
		},
		Value: cty.ObjectVal(map[string]cty.Value{
			"upstream":      ctx.Variables["source"].GetAttr("repo"),
			"sandbox":       sandboxObject("go_env", "container"),
			"harness":       harnessObject("local"),
			"model":         cty.StringVal("gpt-5"),
			"system_prompt": cty.StringVal("sys"),
			"prompt":        markedPrompt,
			"tool_ids":      cty.ListVal([]cty.Value{cty.StringVal("tool_logs")}),
		}),
	}

	res := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:    `dynamic_worker.implement_slices["071-logs"]`,
		Kind:        "dynamic_worker",
		ShortName:   "071-logs",
		DynamicItem: &item,
	})
	require.Empty(t, res.Diagnostics)
	require.Contains(t, res.HCL, `worker "071-logs"`)
	require.Contains(t, res.HCL, "self.prompt")
	require.NotContains(t, res.HCL, secret)
	require.NotContains(t, res.HCL, base64.StdEncoding.EncodeToString([]byte(secret)))
	require.NotContains(t, res.HCL, hex.EncodeToString([]byte(secret)))
	require.Contains(t, res.HCL, "sandbox.go_env")
	require.Contains(t, res.HCL, "harness.local")

	back := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.071-logs",
		Kind:        "worker",
		ShortName:   "071-logs",
		OriginalHCL: res.HCL,
		Override:    res.HCL,
		Mode:        OverrideModeReplace,
		EvalCtx:     testEvalContext(t),
		Self:        item.Value,
	})
	require.Empty(t, back.Diagnostics)
	require.NotNil(t, back.Worker)
	unmarked, _ := back.Worker.Prompt.UnmarkDeep()
	require.Equal(t, secret, unmarked.AsString())
}

func TestExportDynamicShardRendersMinimalAttributes(t *testing.T) {
	ctx := testEvalContext(t)
	item := workerspec.NamedWorkerItem{
		Name: "shard",
		Config: workerspec.Config{
			Sandbox:      sandboxObject("go_env", "container"),
			Harness:      harnessObject("local"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
			Prompt:       cty.StringVal("first line\nsecond line"),
		},
		Value: cty.ObjectVal(map[string]cty.Value{
			"sandbox":       sandboxObject("go_env", "container"),
			"harness":       harnessObject("local"),
			"model":         cty.StringVal("gpt-5"),
			"system_prompt": cty.StringVal("sys"),
			"prompt":        cty.StringVal("first line\nsecond line"),
			"upstream":      ctx.Variables["source"].GetAttr("repo"),
		}),
	}
	res := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:    `dynamic_worker.dynamic["shard"]`,
		Kind:        "dynamic_worker",
		ShortName:   "shard",
		DynamicItem: &item,
	})
	require.Empty(t, res.Diagnostics)
	require.Contains(t, res.HCL, "<<-EOT")
	require.Contains(t, res.HCL, "first line")
	require.Contains(t, res.HCL, "second line")
	require.Contains(t, res.HCL, "sandbox.go_env")
	for _, absent := range []string{"profile", "qc", "artifact", "tool_ids", "mcp_tool_ids"} {
		require.NotContains(t, res.HCL, absent)
	}
}

func TestExportStaticRequiresSource(t *testing.T) {
	res := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:  "worker.empty",
		Kind:      "worker",
		ShortName: "empty",
	})
	require.Empty(t, res.HCL)
	require.NotEmpty(t, res.Diagnostics)
	require.Equal(t, "worker.empty", res.Diagnostics[0].NodeAddr)
}

func TestExportDynamicShardOmitsSensitiveToolIDs(t *testing.T) {
	// A marked non-string attribute must fall back to the self reference instead of
	// leaking the planned value.
	markedTools := cty.ListVal([]cty.Value{cty.StringVal("tool_secret")}).Mark(golden.SensitiveMark)
	item := workerspec.NamedWorkerItem{
		Name: "shard",
		Config: workerspec.Config{
			ToolIDs: []string{"tool_secret"},
		},
		Value: cty.ObjectVal(map[string]cty.Value{
			"tool_ids": markedTools,
		}),
	}
	res := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:    `dynamic_worker.dynamic["shard"]`,
		Kind:        "dynamic_worker",
		ShortName:   "shard",
		DynamicItem: &item,
	})
	require.Empty(t, res.Diagnostics)
	require.Contains(t, res.HCL, "self.tool_ids")
	require.NotContains(t, res.HCL, "tool_secret")
	require.True(t, strings.Contains(res.HCL, "# sensitive"))
}

func TestExportDynamicShardMasksSensitiveQCCriteria(t *testing.T) {
	const secret = "qc-secret-criteria"
	markedCriteria := cty.StringVal(secret).Mark(golden.SensitiveMark)
	item := workerspec.NamedWorkerItem{
		Name: "shard",
		Config: workerspec.Config{
			Sandbox:      sandboxObject("go_env", "container"),
			Harness:      harnessObject("local"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
			Prompt:       cty.StringVal("do it"),
			QC:           &workerspec.QCConfig{Criteria: markedCriteria},
		},
		Value: cty.ObjectVal(map[string]cty.Value{
			"sandbox":       sandboxObject("go_env", "container"),
			"harness":       harnessObject("local"),
			"model":         cty.StringVal("gpt-5"),
			"system_prompt": cty.StringVal("sys"),
			"prompt":        cty.StringVal("do it"),
			"qc":            cty.ObjectVal(map[string]cty.Value{"criteria": markedCriteria}),
		}),
	}
	res := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:    `dynamic_worker.dynamic["shard"]`,
		Kind:        "dynamic_worker",
		ShortName:   "shard",
		DynamicItem: &item,
	})
	require.Empty(t, res.Diagnostics)
	require.Contains(t, res.HCL, "self.qc.criteria # sensitive")
	require.NotContains(t, res.HCL, secret)
	require.NotContains(t, res.HCL, base64.StdEncoding.EncodeToString([]byte(secret)))
}

func TestExportDynamicShardRendersTolerations(t *testing.T) {
	ctx := testEvalContext(t)
	item := workerspec.NamedWorkerItem{
		Name: "shard",
		Config: workerspec.Config{
			Sandbox:      sandboxObject("go_env", "container"),
			Harness:      harnessObject("local"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
			Tolerations:  []string{"canary", "gpu"},
		},
		Value: cty.ObjectVal(map[string]cty.Value{
			"sandbox":       sandboxObject("go_env", "container"),
			"harness":       harnessObject("local"),
			"model":         cty.StringVal("gpt-5"),
			"system_prompt": cty.StringVal("sys"),
			"upstream":      ctx.Variables["source"].GetAttr("repo"),
			"tolerations":   cty.ListVal([]cty.Value{cty.StringVal("canary"), cty.StringVal("gpu")}),
		}),
	}
	res := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:    `dynamic_worker.dynamic["shard"]`,
		Kind:        "dynamic_worker",
		ShortName:   "shard",
		DynamicItem: &item,
	})
	require.Empty(t, res.Diagnostics)
	require.Contains(t, res.HCL, `tolerations   = ["canary", "gpu"]`)

	back := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.shard",
		Kind:        "worker",
		ShortName:   "shard",
		OriginalHCL: res.HCL,
		Override:    res.HCL,
		Mode:        OverrideModeReplace,
		EvalCtx:     testEvalContext(t),
		Self:        item.Value,
	})
	require.Empty(t, back.Diagnostics, "%#v", back.Diagnostics)
	require.NotNil(t, back.Worker)
	require.Equal(t, []string{"canary", "gpu"}, back.Worker.Tolerations)
}

func TestExportDynamicShardOmitsUndeclaredTolerations(t *testing.T) {
	ctx := testEvalContext(t)
	item := workerspec.NamedWorkerItem{
		Name: "shard",
		Config: workerspec.Config{
			Sandbox:      sandboxObject("go_env", "container"),
			Harness:      harnessObject("local"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
		},
		Value: cty.ObjectVal(map[string]cty.Value{
			"sandbox":       sandboxObject("go_env", "container"),
			"harness":       harnessObject("local"),
			"model":         cty.StringVal("gpt-5"),
			"system_prompt": cty.StringVal("sys"),
			"upstream":      ctx.Variables["source"].GetAttr("repo"),
		}),
	}
	res := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:    `dynamic_worker.dynamic["shard"]`,
		Kind:        "dynamic_worker",
		ShortName:   "shard",
		DynamicItem: &item,
	})
	require.Empty(t, res.Diagnostics)
	require.NotContains(t, res.HCL, "tolerations")
}
