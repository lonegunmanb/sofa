package spec

import (
	"fmt"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func decodeDynamicWorkerHCL(t *testing.T, source string, variables map[string]cty.Value) (*DynamicWorkerBlock, error) {
	t.Helper()
	syntaxFile, diags := hclsyntax.ParseConfig([]byte(source), "dynamic_worker.sofa.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())
	writeFile, diags := hclwrite.ParseConfig([]byte(source), "dynamic_worker.sofa.hcl", hcl.InitialPos)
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
	base := config.NewBaseConfig(golden.NewBaseConfigArgs{
		Basedir:         t.TempDir(),
		DslAbbreviation: "sofa",
		DslFullName:     "sofa",
	})
	d := &DynamicWorkerBlock{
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
	})
	ctx.Variables["harness"] = cty.ObjectVal(map[string]cty.Value{
		"local": cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("harness.local"),
			"kind":    cty.StringVal("harness"),
			"name":    cty.StringVal("local"),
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
	err := d.Decode(hb, ctx)
	return d, err
}

// workerElement renders one `workers` list element with the shared environment fields.
func workerElement(name, extra string) string {
	return fmt.Sprintf(`{
      name          = %q
      upstream      = source.repo
      sandbox       = sandbox.go_env
      harness       = harness.local
      model         = "gpt-5"
      system_prompt = "sys"
      %s
    }`, name, extra)
}

func TestDynamicWorkerStaticListPreservesOrder(t *testing.T) {
	src := fmt.Sprintf(`
dynamic_worker "implement" {
  parallelism = 3
  workers = [
    %s,
    %s,
  ]
}
`, workerElement("slice-2", `
      prompt = "do slice 2"
      artifacts = {
        summary = { type = "file", path = "summary.md", description = "summary", required = true, non_empty = true }
      }`),
		workerElement("slice-10", `prompt = "do slice 10"`))

	d, err := decodeDynamicWorkerHCL(t, src, nil)
	require.NoError(t, err)

	cfg := d.DynamicWorkerConfig()
	require.Equal(t, "implement", cfg.Name)
	require.NotNil(t, cfg.Parallelism)
	require.Equal(t, 3, *cfg.Parallelism)
	require.Len(t, cfg.Items, 2)
	require.Equal(t, "slice-2", cfg.Items[0].Name)
	require.Equal(t, "slice-10", cfg.Items[1].Name)

	artifact, ok := cfg.Items[0].Config.Artifacts["summary"]
	require.True(t, ok)
	require.Equal(t, "file", artifact.Type)
	require.Equal(t, "summary.md", artifact.Path)
	require.True(t, artifact.Required)
	require.True(t, artifact.NonEmpty)
	require.Empty(t, cfg.Items[1].Config.Artifacts)

	require.True(t, cfg.Workers.IsKnown())
	require.Equal(t, 2, cfg.Workers.LengthInt())
	require.Contains(t, cfg.WorkersExpr, "slice-2")

	require.NoError(t, d.ExecuteDuringPlan())
	val := d.Value()
	require.Equal(t, "dynamic_worker.implement", val.GetAttr("address").AsString())
	require.Equal(t, "dynamic_worker", val.GetAttr("kind").AsString())
	require.Equal(t, "implement", val.GetAttr("name").AsString())

	workersType := val.Type().AttributeType("workers")
	require.True(t, workersType.IsMapType())
	itemType := workersType.ElementType()
	require.True(t, itemType.HasAttribute("work_branch"))
	require.True(t, itemType.HasAttribute("commit_sha"))
	require.True(t, itemType.AttributeType("artifact").HasAttribute("summary"))
	branchesType := val.Type().AttributeType("work_branches")
	require.True(t, branchesType.IsListType())
	require.True(t, branchesType.ElementType().Equals(cty.String))
}

func TestDynamicWorkerParallelismOptional(t *testing.T) {
	src := fmt.Sprintf(`
dynamic_worker "implement" {
  workers = [%s]
}
`, workerElement("only", ""))
	d, err := decodeDynamicWorkerHCL(t, src, nil)
	require.NoError(t, err)
	require.Nil(t, d.DynamicWorkerConfig().Parallelism)
	require.NoError(t, d.ExecuteDuringPlan())
}

func TestDynamicWorkerCheckpointThresholdsDecode(t *testing.T) {
	src := fmt.Sprintf(`
dynamic_worker "implement" {
  workers = [%s]
}
`, workerElement("only", `
      checkpoint_every_tool_calls = 73
      checkpoint_interval        = "7m"`))
	d, err := decodeDynamicWorkerHCL(t, src, nil)
	require.NoError(t, err)
	require.Len(t, d.DynamicWorkerConfig().Items, 1)
	cfg := d.DynamicWorkerConfig().Items[0].Config
	require.Equal(t, 73, cfg.CheckpointToolCalls)
	require.Equal(t, 7*time.Minute, cfg.CheckpointInterval)
}

func TestDynamicWorkerEmptyList(t *testing.T) {
	src := `
dynamic_worker "implement" {
  workers = []
}
`
	d, err := decodeDynamicWorkerHCL(t, src, nil)
	require.NoError(t, err)
	cfg := d.DynamicWorkerConfig()
	require.Empty(t, cfg.Items)
	require.True(t, cfg.Workers.IsKnown())
	require.Equal(t, 0, cfg.Workers.LengthInt())

	require.NoError(t, d.ExecuteDuringPlan())
	val := d.Value()
	workersType := val.Type().AttributeType("workers")
	require.True(t, workersType.IsMapType())
}

func TestDynamicWorkerDeferredForExpression(t *testing.T) {
	src := `
dynamic_worker "implement" {
  workers = [
    for key, prompt in local.slices : {
      name          = key
      upstream      = source.repo
      sandbox       = sandbox.go_env
      harness       = harness.local
      model         = "gpt-5"
      system_prompt = "sys"
      prompt        = prompt
    }
  ]
}
`
	vars := map[string]cty.Value{
		"local": cty.ObjectVal(map[string]cty.Value{
			"slices": cty.UnknownVal(cty.Map(cty.String)),
		}),
	}
	d, err := decodeDynamicWorkerHCL(t, src, vars)
	require.NoError(t, err)
	cfg := d.DynamicWorkerConfig()
	require.Empty(t, cfg.Items)
	require.False(t, cfg.Workers.IsKnown())
	require.Contains(t, cfg.WorkersExpr, "for key, prompt")

	// Deferral must not fail planning; the value stays unknown until apply time.
	require.NoError(t, d.ExecuteDuringPlan())
	require.False(t, d.Value().GetAttr("workers").IsKnown())
}

func TestDynamicWorkerInheritedSingletons(t *testing.T) {
	inheritSrc := `
dynamic_worker "implement" {
  workers = [{
    name          = "one"
    upstream      = source.repo
    model         = "gpt-5"
    system_prompt = "sys"
  }]
}
`
	d, err := decodeDynamicWorkerHCL(t, inheritSrc, nil)
	require.NoError(t, err)
	item := d.DynamicWorkerConfig().Items[0]
	require.Equal(t, "sandbox.go_env", item.Config.Sandbox.GetAttr("address").AsString())
	require.Equal(t, "harness.local", item.Config.Harness.GetAttr("address").AsString())
	require.Equal(t, "model_provider.openai", item.Config.ModelProvider.GetAttr("address").AsString())

	dualSandbox := map[string]cty.Value{
		"sandbox": cty.ObjectVal(map[string]cty.Value{
			"go_env": cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("sandbox.go_env"),
				"kind":    cty.StringVal("sandbox"),
			}),
			"other": cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("sandbox.other"),
				"kind":    cty.StringVal("sandbox"),
			}),
		}),
	}
	_, err = decodeDynamicWorkerHCL(t, inheritSrc, dualSandbox)
	require.Error(t, err)
	require.ErrorContains(t, err, "must declare sandbox explicitly")

	nullProviderSrc := `
dynamic_worker "implement" {
  workers = [{
    name           = "one"
    upstream       = source.repo
    sandbox        = sandbox.go_env
    harness        = harness.local
    model_provider = null
    model          = "gpt-5"
    system_prompt  = "sys"
  }]
}
`
	dNull, err := decodeDynamicWorkerHCL(t, nullProviderSrc, nil)
	require.NoError(t, err)
	require.True(t, dNull.DynamicWorkerConfig().Items[0].Config.ModelProvider.IsNull())
}

func TestDynamicWorkerRemovedGrammarRejected(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "dynamic_worker_block",
			want: "no longer supports dynamic",
			src: `
dynamic_worker "verify" {
  dynamic "worker" {
    for_each = toset(["a"])
    content {
      upstream = source.repo
    }
  }
}
`,
		},
		{
			name: "serial",
			want: "no longer supports serial",
			src: `
dynamic_worker "verify" {
  serial  = true
  workers = []
}
`,
		},
		{
			name: "iterator",
			want: "no longer supports",
			src: `
dynamic_worker "verify" {
  iterator = "item"
  workers  = []
}
`,
		},
		{
			name: "content",
			want: "no longer supports",
			src: `
dynamic_worker "verify" {
  content  = "body"
  workers  = []
}
`,
		},
		{
			name: "content_template",
			want: "no longer supports",
			src: `
dynamic_worker "verify" {
  content_template = "body"
  workers          = []
}
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeDynamicWorkerHCL(t, tc.src, nil)
			require.Error(t, err)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestDynamicWorkerObjectValidation(t *testing.T) {
	valid := `
dynamic_worker "verify" {
  workers = [{
    name          = "one"
    upstream      = source.repo
    sandbox       = sandbox.go_env
    harness       = harness.local
    model         = "gpt-5"
    system_prompt = "sys"
  }]
}
`
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "unknown_attribute",
			want: "unsupported argument",
			src: `
dynamic_worker "verify" {
  workers = [{
    name          = "one"
    upstream      = source.repo
    sandbox       = sandbox.go_env
    harness       = harness.local
    model         = "gpt-5"
    system_prompt = "sys"
    bogus         = 1
  }]
}
`,
		},
		{
			name: "missing_upstream",
			want: "upstream is required",
			src: `
dynamic_worker "verify" {
  workers = [{
    name          = "one"
    sandbox       = sandbox.go_env
    harness       = harness.local
    model         = "gpt-5"
    system_prompt = "sys"
  }]
}
`,
		},
		{
			name: "empty_name",
			want: "name must not be empty",
			src: `
dynamic_worker "verify" {
  workers = [{
    name          = "   "
    upstream      = source.repo
    sandbox       = sandbox.go_env
    harness       = harness.local
    model         = "gpt-5"
    system_prompt = "sys"
  }]
}
`,
		},
		{
			name: "duplicate_name",
			want: "duplicate worker name",
			src: `
dynamic_worker "verify" {
  workers = [
    {
      name          = "one"
      upstream      = source.repo
      sandbox       = sandbox.go_env
      harness       = harness.local
      model         = "gpt-5"
      system_prompt = "sys"
    },
    {
      name          = "one"
      upstream      = source.repo
      sandbox       = sandbox.go_env
      harness       = harness.local
      model         = "gpt-5"
      system_prompt = "sys"
    },
  ]
}
`,
		},
		{
			name: "null_workers",
			want: "must not be null",
			src: `
dynamic_worker "verify" {
  workers = null
}
`,
		},
		{
			name: "map_workers",
			want: "must be a list of objects",
			src: `
dynamic_worker "verify" {
  workers = { one = "x" }
}
`,
		},
		{
			name: "primitive_workers",
			want: "must be a list of objects",
			src: `
dynamic_worker "verify" {
  workers = 42
}
`,
		},
		{
			name: "invalid_qc",
			want: "qc",
			src: `
dynamic_worker "verify" {
  workers = [{
    name          = "one"
    upstream      = source.repo
    sandbox       = sandbox.go_env
    harness       = harness.local
    model         = "gpt-5"
    system_prompt = "sys"
    qc            = {}
  }]
}
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeDynamicWorkerHCL(t, tc.src, nil)
			require.Error(t, err)
			require.ErrorContains(t, err, tc.want)
		})
	}

	_, err := decodeDynamicWorkerHCL(t, valid, nil)
	require.NoError(t, err)
}

func TestDynamicWorkerStructuredObjectMembers(t *testing.T) {
	src := `
dynamic_worker "verify" {
  workers = [{
    name          = "one"
    upstream      = source.repo
    sandbox       = sandbox.go_env
    harness       = harness.local
    model         = "gpt-5"
    system_prompt = "sys"

    artifacts = {
      summary = { type = "file", path = "summary.md", description = "summary", required = true }
    }
    imports = {
      spec = { desc = "spec", path = "in", sources = [worker.up.artifact.spec] }
    }
    qc = {
      max_qc_rounds          = 2
      max_qc_negotiation_rounds = 7
      max_gatekeeper_reworks = 4
      criteria               = { ok = "yes" }
      gatekeepers = [{
        name                   = "quality"
        command                = ["go", "test", "./..."]
        working_dir            = "."
        timeout                = "10m"
        expect_exit_code       = 0
        require_clean_worktree = true
      }]
    }
    retry = {
      lifecycle_retries  = 2
      model_call_retries = 1
      interval_seconds   = 5
    }
    tool_uses = [{
      name      = "finish"
      tool_id   = "tool_finish"
      terminate = true
    }]
    fallbacks = [{
      name   = "recover"
      on     = ["qc_exhausted"]
      target = worker.backup
    }]
  }]
}
`
	vars := map[string]cty.Value{
		"worker": cty.ObjectVal(map[string]cty.Value{
			"up": cty.ObjectVal(map[string]cty.Value{
				"artifact": cty.ObjectVal(map[string]cty.Value{
					"spec": artifactValue(Artifact{
						Name:        "spec",
						Type:        "file",
						Path:        "docs/spec.md",
						Description: "spec",
					}),
				}),
			}),
			"backup": cty.ObjectVal(map[string]cty.Value{
				"address":     cty.StringVal("worker.backup"),
				"kind":        cty.StringVal("worker"),
				"name":        cty.StringVal("backup"),
				"work_branch": cty.UnknownVal(cty.String),
				"commit_sha":  cty.UnknownVal(cty.String),
			}),
		}),
	}
	d, err := decodeDynamicWorkerHCL(t, src, vars)
	require.NoError(t, err)

	cfg := d.DynamicWorkerConfig().Items[0].Config
	require.Contains(t, cfg.Artifacts, "summary")
	require.Contains(t, cfg.Imports, "spec")
	require.NotNil(t, cfg.QC)
	require.Equal(t, 2, cfg.QC.MaxQCRounds)
	require.Equal(t, 7, cfg.QC.MaxQCNegotiationRounds)
	require.Equal(t, 4, cfg.QC.MaxGatekeeperReworks)
	require.Len(t, cfg.QC.Gatekeepers, 1)
	require.Equal(t, "quality", cfg.QC.Gatekeepers[0].Name)
	require.Equal(t, []string{"go", "test", "./..."}, cfg.QC.Gatekeepers[0].Command)
	require.NotNil(t, cfg.Retry.LifecycleRetries)
	require.Equal(t, 2, *cfg.Retry.LifecycleRetries)
	require.Len(t, cfg.ToolUses, 1)
	require.Equal(t, "tool_finish", cfg.ToolUses[0].ToolID)
	require.Len(t, cfg.Fallbacks, 1)
	require.Equal(t, "worker.backup", cfg.Fallbacks[0].Target)
	require.Equal(t, []string{"qc_exhausted"}, cfg.Fallbacks[0].On)
}

func TestDynamicWorkerObjectQCMaxQCNegotiationRounds(t *testing.T) {
	decode := func(qcAttrs string) (*DynamicWorkerBlock, error) {
		t.Helper()
		return decodeDynamicWorkerHCL(t, fmt.Sprintf(`
dynamic_worker "verify" {
  workers = [{
    name          = "one"
    upstream      = source.repo
    sandbox       = sandbox.go_env
    harness       = harness.local
    model         = "gpt-5"
    system_prompt = "sys"
    qc = {
      criteria = { ok = "yes" }
      %s
    }
  }]
}
`, qcAttrs), nil)
	}

	defaults, err := decode("")
	require.NoError(t, err)
	require.Equal(t, DefaultMaxQCNegotiationRounds, defaults.DynamicWorkerConfig().Items[0].Config.QC.MaxQCNegotiationRounds)

	zero, err := decode("max_qc_negotiation_rounds = 0")
	require.NoError(t, err)
	require.Equal(t, 0, zero.DynamicWorkerConfig().Items[0].Config.QC.MaxQCNegotiationRounds)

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

func TestDynamicWorkerStructuredMemberUnknownKeyRejected(t *testing.T) {
	base := func(member string) string {
		return fmt.Sprintf(`
dynamic_worker "verify" {
  workers = [{
    name          = "one"
    upstream      = source.repo
    sandbox       = sandbox.go_env
    harness       = harness.local
    model         = "gpt-5"
    system_prompt = "sys"
    %s
  }]
}
`, member)
	}
	vars := map[string]cty.Value{
		"worker": cty.ObjectVal(map[string]cty.Value{
			"up": cty.ObjectVal(map[string]cty.Value{
				"artifact": cty.ObjectVal(map[string]cty.Value{
					"spec": artifactValue(Artifact{Name: "spec", Type: "file", Path: "docs/spec.md", Description: "spec"}),
				}),
			}),
		}),
	}
	cases := map[string]string{
		"artifacts":  `artifacts = { summary = { type = "file", path = "s.md", description = "d", bogus = 1 } }`,
		"imports":    `imports = { spec = { sources = [worker.up.artifact.spec], bogus = 1 } }`,
		"qc":         `qc = { criteria = { ok = "y" }, bogus = 1 }`,
		"gatekeeper": `qc = { gatekeepers = [{ name = "g", command = ["x"], bogus = 1 }] }`,
		"retry":      `retry = { bogus = 1 }`,
		"tool_uses":  `tool_uses = [{ name = "t", tool_id = "x", bogus = 1 }]`,
		"fallbacks":  `fallbacks = [{ name = "f", on = ["qc_exhausted"], target = worker.up, bogus = 1 }]`,
	}
	for name, member := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := decodeDynamicWorkerHCL(t, base(member), vars)
			require.Error(t, err)
		})
	}
}

func TestDynamicWorkerArtifactLocalsInPromptsAndCriteria(t *testing.T) {
	src := `
dynamic_worker "verify" {
  workers = [{
    name          = "one"
    upstream      = source.repo
    sandbox       = sandbox.go_env
    harness       = harness.local
    model         = "gpt-5"
    system_prompt = "Read ${artifact("summary").path} and ${import_artifact.spec.path}"
    prompt        = "Go"
    artifacts = {
      summary = { type = "file", path = "summary.md", description = "summary" }
    }
    imports = {
      spec = { desc = "spec", path = "in", sources = [worker.up.artifact.spec] }
    }
    qc = {
      criteria = { artifact_path = "verify ${artifact("summary").path}" }
    }
  }]
}
`
	vars := map[string]cty.Value{
		"worker": cty.ObjectVal(map[string]cty.Value{
			"up": cty.ObjectVal(map[string]cty.Value{
				"artifact": cty.ObjectVal(map[string]cty.Value{
					"spec": artifactValue(Artifact{Name: "spec", Type: "file", Path: "docs/spec.md", Description: "spec"}),
				}),
			}),
		}),
	}
	d, err := decodeDynamicWorkerHCL(t, src, vars)
	require.NoError(t, err)
	cfg := d.DynamicWorkerConfig().Items[0].Config
	require.Equal(t,
		"Read /.sofa/rw/artifacts/summary.md and /.sofa/ro/imports/in",
		cfg.SystemPrompt.AsString())
	require.NotNil(t, cfg.QC)
	criteria := cfg.QC.Criteria.AsValueMap()
	require.Equal(t, "verify /.sofa/rw/artifacts/summary.md", criteria["artifact_path"].AsString())
}

func TestDynamicWorkerHostSandboxArtifactPaths(t *testing.T) {
	src := func(sandboxRef string) string {
		return fmt.Sprintf(`
dynamic_worker "verify" {
  workers = [{
    name          = "one"
    upstream      = source.repo
    sandbox       = %s
    harness       = harness.local
    model         = "gpt-5"
    system_prompt = "Read ${artifact("summary").path} and ${import_artifact.spec.path}"
    artifacts = {
      summary = { type = "file", path = "summary.md", description = "summary" }
    }
    imports = {
      spec = { desc = "spec", path = "in", sources = [worker.up.artifact.spec] }
    }
  }]
}
`, sandboxRef)
	}
	vars := map[string]cty.Value{
		"sandbox": cty.ObjectVal(map[string]cty.Value{
			"host_dev": cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("sandbox.host_dev"),
				"kind":    cty.StringVal("sandbox"),
				"name":    cty.StringVal("host_dev"),
				"runtime": cty.StringVal("host"),
			}),
			"go_env": cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("sandbox.go_env"),
				"kind":    cty.StringVal("sandbox"),
				"name":    cty.StringVal("go_env"),
				"runtime": cty.StringVal("podman"),
			}),
		}),
		"worker": cty.ObjectVal(map[string]cty.Value{
			"up": cty.ObjectVal(map[string]cty.Value{
				"artifact": cty.ObjectVal(map[string]cty.Value{
					"spec": artifactValue(Artifact{Name: "spec", Type: "file", Path: "docs/spec.md", Description: "spec"}),
				}),
			}),
		}),
	}

	d, err := decodeDynamicWorkerHCL(t, src("sandbox.host_dev"), vars)
	require.NoError(t, err)
	require.Equal(t,
		"Read .sofa/artifacts/summary.md and .sofa/imports/in",
		d.DynamicWorkerConfig().Items[0].Config.SystemPrompt.AsString())

	d, err = decodeDynamicWorkerHCL(t, src("sandbox.go_env"), vars)
	require.NoError(t, err)
	require.Equal(t,
		"Read /.sofa/rw/artifacts/summary.md and /.sofa/ro/imports/in",
		d.DynamicWorkerConfig().Items[0].Config.SystemPrompt.AsString())
}

func TestDynamicWorkerSameNameStaticImport(t *testing.T) {
	src := `
dynamic_worker "verify" {
  workers = [{
    name          = "a"
    upstream      = worker.verify
    sandbox       = sandbox.go_env
    harness       = harness.local
    model         = "gpt-5"
    system_prompt = "sys"
    prompt        = "Read ${import_artifact.spec.path}"
    imports = {
      spec = { desc = "spec", sources = [worker.verify.artifact.spec] }
    }
  }]
}
`
	vars := map[string]cty.Value{
		"worker": cty.ObjectVal(map[string]cty.Value{
			"verify": cty.ObjectVal(map[string]cty.Value{
				"work_branch": cty.UnknownVal(cty.String),
				"commit_sha":  cty.UnknownVal(cty.String),
				"artifact": cty.ObjectVal(map[string]cty.Value{
					"spec": artifactValue(Artifact{Name: "spec", Type: "file", Path: "docs/spec.md", Description: "spec"}),
				}),
			}),
		}),
	}
	d, err := decodeDynamicWorkerHCL(t, src, vars)
	require.NoError(t, err)
	require.NoError(t, d.ExecuteDuringPlan())
}

func TestDynamicWorkerTerminateToolExposesResult(t *testing.T) {
	src := `
dynamic_worker "verify" {
  workers = [{
    name              = "one"
    upstream          = source.repo
    sandbox           = sandbox.go_env
    harness           = harness.local
    model             = "gpt-5"
    system_prompt     = "sys"
    terminate_tool_id = "tool_finish"
  }]
}
`
	d, err := decodeDynamicWorkerHCL(t, src, nil)
	require.NoError(t, err)
	require.NoError(t, d.ExecuteDuringPlan())
	itemType := d.Value().Type().AttributeType("workers").ElementType()
	require.True(t, itemType.HasAttribute("result"))
	require.True(t, itemType.AttributeType("result").Equals(cty.String))
}

func TestDynamicWorkerDeepCopyIsolation(t *testing.T) {
	src := fmt.Sprintf(`
dynamic_worker "verify" {
  parallelism = 2
  workers = [%s]
}
`, workerElement("one", `artifacts = { summary = { type = "file", path = "summary.md", description = "d" } }`))
	d, err := decodeDynamicWorkerHCL(t, src, nil)
	require.NoError(t, err)

	cfg1 := d.DynamicWorkerConfig()
	*cfg1.Parallelism = 99
	cfg1.Items[0].Config.Artifacts["extra"] = Artifact{Name: "extra"}

	cfg2 := d.DynamicWorkerConfig()
	require.Equal(t, 2, *cfg2.Parallelism)
	require.NotContains(t, cfg2.Items[0].Config.Artifacts, "extra")
}

func TestDynamicWorkerObjectAfterAcceptsActionReferences(t *testing.T) {
	src := fmt.Sprintf(`
dynamic_worker "implement" {
  workers = [
    %s,
  ]
}
`, workerElement("impl", `after = [action.tool.notify]`))

	d, err := decodeDynamicWorkerHCL(t, src, testActionRefVariables())
	require.NoError(t, err)
	require.NoError(t, d.ExecuteDuringPlan())

	workers := d.DynamicWorkerConfig().Workers
	require.Equal(t, 1, workers.LengthInt())
	after := workers.Index(cty.NumberIntVal(0)).GetAttr("after")
	require.True(t, after.Type().IsTupleType())
	require.Equal(t, 1, after.LengthInt())
	elem := after.Index(cty.NumberIntVal(0))
	require.Equal(t, "action", elem.GetAttr("kind").AsString())
	require.Equal(t, "action.tool.notify", elem.GetAttr("address").AsString())
}

func TestDynamicWorkerObjectAfterRejectsWrongKind(t *testing.T) {
	src := fmt.Sprintf(`
dynamic_worker "implement" {
  workers = [
    %s,
  ]
}
`, workerElement("impl", `after = [refs.worker]`))

	_, err := decodeDynamicWorkerHCL(t, src, testActionRefVariables())
	require.ErrorContains(t, err, `worker "impl" after element 0 must reference an action block`)
	require.ErrorContains(t, err, `"worker"`)
}

func TestDynamicWorkerObjectAfterRejectsMissingKind(t *testing.T) {
	src := fmt.Sprintf(`
dynamic_worker "implement" {
  workers = [
    %s,
  ]
}
`, workerElement("impl", `after = [{ address = "action.tool.notify" }]`))

	_, err := decodeDynamicWorkerHCL(t, src, testActionRefVariables())
	require.ErrorContains(t, err, `worker "impl" after element 0 must be an action block reference (missing kind)`)
}

func TestDecodeWorkerObjectRejectsRemovedHumanApproval(t *testing.T) {
	src := fmt.Sprintf(`
dynamic_worker "implement" {
  workers = [
    %s,
  ]
}
`, workerElement("impl", `human_approval = "required"`))

	_, err := decodeDynamicWorkerHCL(t, src, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), `unsupported argument "human_approval"`)
}

func TestDynamicWorkerQCRejectsSandbox(t *testing.T) {
	src := fmt.Sprintf(`
dynamic_worker "implement" {
  workers = [
    %s,
  ]
}
`, workerElement("slice-2", `qc = {
        sandbox  = sandbox.go_env
        criteria = { a = "b" }
      }`))

	_, err := decodeDynamicWorkerHCL(t, src, nil)
	require.ErrorContains(t, err, `unsupported argument "sandbox" in qc block`)
}

func TestDynamicWorkerElementTolerationsAccepted(t *testing.T) {
	src := fmt.Sprintf(`
dynamic_worker "d" {
  workers = [
    %s,
  ]
}
`, workerElement("a", `tolerations = ["gpu", "canary", "gpu"]`))

	d, err := decodeDynamicWorkerHCL(t, src, nil)
	require.NoError(t, err)
	cfg := d.DynamicWorkerConfig()
	require.Len(t, cfg.Items, 1)
	require.Equal(t, []string{"canary", "gpu"}, cfg.Items[0].Config.Tolerations)
}

func TestDynamicWorkerRejectsTopLevelTolerations(t *testing.T) {
	src := fmt.Sprintf(`
dynamic_worker "d" {
  tolerations = ["gpu"]
  workers = [
    %s,
  ]
}
`, workerElement("a", ""))

	_, err := decodeDynamicWorkerHCL(t, src, nil)
	require.ErrorContains(t, err, `unsupported argument "tolerations" in dynamic_worker block`)
}
