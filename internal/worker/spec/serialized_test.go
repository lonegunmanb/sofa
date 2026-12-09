package spec

import (
	"fmt"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func decodeSerializedWorkerHCL(t *testing.T, source string, variables map[string]cty.Value) (*SerializedWorkerBlock, error) {
	t.Helper()
	syntaxFile, diags := hclsyntax.ParseConfig([]byte(source), "serialized_worker.sofa.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())
	writeFile, diags := hclwrite.ParseConfig([]byte(source), "serialized_worker.sofa.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())

	syntaxBody := syntaxFile.Body.(*hclsyntax.Body)
	writeBlocks := writeFile.Body().Blocks()
	require.Len(t, syntaxBody.Blocks, 1)
	require.Len(t, writeBlocks, 1)

	sb := syntaxBody.Blocks[0]
	clonedSyntax := &hclsyntax.Block{
		Type:            sb.Type,
		Labels:          append([]string{""}, sb.Labels...),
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
	d := &SerializedWorkerBlock{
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

// serializedWorkerElement renders one `workers` list element without an upstream.
func serializedWorkerElement(name, extra string) string {
	return fmt.Sprintf(`{
      name            = %q
      sandbox         = sandbox.go_env
      harness         = harness.local
      model           = "gpt-5"
      system_prompt   = "sys"
      %s
    }`, name, extra)
}

func TestSerializedWorkerStaticListPreservesOrder(t *testing.T) {
	src := fmt.Sprintf(`
serialized_worker "implement" {
  upstream = source.repo
  workers = [
    %s,
    %s,
  ]
}
`, serializedWorkerElement("slice-2", `prompt = "do slice 2"`),
		serializedWorkerElement("slice-10", `prompt = "do slice 10"`))

	d, err := decodeSerializedWorkerHCL(t, src, nil)
	require.NoError(t, err)

	cfg := d.SerializedWorkerConfig()
	require.Equal(t, "implement", cfg.Name)
	require.Equal(t, "serialized_worker", d.BlockType())
	require.Equal(t, "", d.Type())
	require.Equal(t, 2, d.AddressLength())
	require.False(t, d.CanExecutePrePlan())
	require.Len(t, cfg.Items, 2)
	require.Equal(t, "slice-2", cfg.Items[0].Name)
	require.Equal(t, "slice-10", cfg.Items[1].Name)
	require.Equal(t, "https://example.com/acme/repo.git", cfg.UpstreamURL)
	require.Equal(t, "main", cfg.UpstreamRef)
	require.Contains(t, cfg.UpstreamExpr, "source.repo")
	require.True(t, cfg.Workers.IsKnown())
	require.Equal(t, 2, cfg.Workers.LengthInt())
	require.Contains(t, cfg.WorkersExpr, "slice-2")

	// Each element inherits the serialized upstream.
	require.Equal(t, "https://example.com/acme/repo.git", cfg.Items[0].Config.UpstreamURL)
	require.Equal(t, "main", cfg.Items[0].Config.UpstreamRef)

	require.NoError(t, d.ExecuteDuringPlan())
	val := d.Value()
	require.True(t, val.Type().IsObjectType())
	require.Equal(t, "serialized_worker", val.GetAttr("kind").AsString())
	require.Equal(t, "serialized_worker.implement", val.GetAttr("address").AsString())
	require.Equal(t, "implement", val.GetAttr("name").AsString())
	require.Equal(t, "https://example.com/acme/repo.git", val.GetAttr("url").AsString())
	require.False(t, val.GetAttr("work_branch").IsKnown())
	require.False(t, val.GetAttr("commit_sha").IsKnown())
	require.False(t, val.GetAttr("workers").IsKnown())
	require.False(t, val.GetAttr("work_branches").IsKnown())
	workersType := val.Type().AttributeType("workers")
	require.True(t, workersType.IsMapType())

	branchesType := val.GetAttr("work_branches").Type()
	require.True(t, branchesType.IsListType())
	require.True(t, branchesType.ElementType().Equals(cty.String))
}

func TestSerializedWorkerElementInheritsUpstream(t *testing.T) {
	src := fmt.Sprintf(`
serialized_worker "implement" {
  upstream = source.other
  workers = [
    %s,
    %s,
  ]
}
`, serializedWorkerElement("one", ""), serializedWorkerElement("two", ""))

	d, err := decodeSerializedWorkerHCL(t, src, nil)
	require.NoError(t, err)

	cfg := d.SerializedWorkerConfig()
	require.Len(t, cfg.Items, 2)
	for _, item := range cfg.Items {
		require.Equal(t, "https://example.com/acme/other.git", item.Config.UpstreamURL)
		require.Equal(t, "main", item.Config.UpstreamRef)
	}
	require.Equal(t, "https://example.com/acme/other.git", cfg.UpstreamURL)
	require.Equal(t, "main", cfg.UpstreamRef)
}

func TestSerializedWorkerInheritsDeferredUpstream(t *testing.T) {
	src := fmt.Sprintf(`
serialized_worker "implement" {
  upstream = module.repo.upstream
  workers = [
    %s,
  ]
}
`, serializedWorkerElement("one", ""))
	vars := map[string]cty.Value{
		"module": cty.ObjectVal(map[string]cty.Value{
			"repo": cty.ObjectVal(map[string]cty.Value{"upstream": cty.DynamicVal}),
		}),
	}

	d, err := decodeSerializedWorkerHCL(t, src, vars)
	require.NoError(t, err)

	cfg := d.SerializedWorkerConfig()
	require.Equal(t, "", cfg.UpstreamURL)
	require.Len(t, cfg.Items, 1)
	// A deferred upstream stays deferred; no placeholder URL or branch is fabricated.
	require.Equal(t, "", cfg.Items[0].Config.UpstreamURL)
	require.Equal(t, "", cfg.Items[0].Config.UpstreamRef)
}

func TestSerializedWorkerElementUpstreamRejected(t *testing.T) {
	src := fmt.Sprintf(`
serialized_worker "implement" {
  upstream = source.repo
  workers = [
    %s,
    {
      name          = "second"
      upstream      = source.repo
      sandbox       = sandbox.go_env
      harness       = harness.local
      model         = "gpt-5"
      system_prompt = "sys"
    },
  ]
}
`, serializedWorkerElement("first", ""))

	_, err := decodeSerializedWorkerHCL(t, src, nil)
	require.Error(t, err)
	require.EqualError(t, err,
		`serialized_worker "implement" workers[1] must not set upstream; slices automatically chain from the preceding slice`)
}

func TestSerializedWorkerElementNullUpstreamRejected(t *testing.T) {
	src := fmt.Sprintf(`
serialized_worker "implement" {
  upstream = source.repo
  workers = [
    {
      name          = "first"
      upstream      = null
      sandbox       = sandbox.go_env
      harness       = harness.local
      model         = "gpt-5"
      system_prompt = "sys"
    },
  ]
}
`)

	_, err := decodeSerializedWorkerHCL(t, src, nil)
	require.Error(t, err)
	require.EqualError(t, err,
		`serialized_worker "implement" workers[0] must not set upstream; slices automatically chain from the preceding slice`)
}

func TestSerializedWorkerRejectedGrammar(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "parallelism",
			src: `
serialized_worker "implement" {
  upstream    = source.repo
  parallelism = 2
  workers     = []
}
`,
			want: `serialized_worker "implement" does not accept parallelism; slices always run strictly one after another`,
		},
		{
			name: "serial",
			src: `
serialized_worker "implement" {
  upstream = source.repo
  serial   = true
  workers  = []
}
`,
			want: `serialized_worker "implement" does not accept serial; slices always run strictly one after another`,
		},
		{
			name: "unknown_attribute",
			src: `
serialized_worker "implement" {
  upstream = source.repo
  bogus    = 1
  workers  = []
}
`,
			want: `unsupported argument "bogus" in serialized_worker block`,
		},
		{
			name: "unknown_nested_block_qc",
			src: `
serialized_worker "implement" {
  upstream = source.repo
  workers  = []
  qc {
    command = "make lint"
  }
}
`,
			want: `unsupported block type "qc" in serialized_worker block`,
		},
		{
			name: "unknown_nested_block_fallback",
			src: `
serialized_worker "implement" {
  upstream = source.repo
  workers  = []
  fallback {
    target = "worker.other"
  }
}
`,
			want: `unsupported block type "fallback" in serialized_worker block`,
		},
		{
			name: "legacy_dynamic_worker",
			src: `
serialized_worker "implement" {
  upstream = source.repo
  dynamic "worker" {
    for_each = toset(["a"])
    content {
      name = "a"
    }
  }
}
`,
			want: `serialized_worker "implement" no longer supports dynamic "worker" blocks; declare workers = [for ... : { ... }] instead`,
		},
		{
			name: "missing_upstream",
			src: `
serialized_worker "implement" {
  workers = []
}
`,
			want: `serialized_worker "implement" upstream is required`,
		},
		{
			name: "missing_workers",
			src: `
serialized_worker "implement" {
  upstream = source.repo
}
`,
			want: `serialized_worker "implement" workers is required`,
		},
		{
			name: "null_workers",
			src: `
serialized_worker "implement" {
  upstream = source.repo
  workers  = null
}
`,
			want: `serialized_worker "implement" workers must not be null`,
		},
		{
			name: "map_workers",
			src: `
serialized_worker "implement" {
  upstream = source.repo
  workers  = { one = "x" }
}
`,
			want: `serialized_worker "implement" workers must be a list of objects; use [...] or [for ... : { ... }]`,
		},
		{
			name: "non_object_element",
			src: `
serialized_worker "implement" {
  upstream = source.repo
  workers  = [1]
}
`,
			want: `serialized_worker "implement" workers element 0 must be an object`,
		},
		{
			name: "empty_name",
			src: `
serialized_worker "implement" {
  upstream = source.repo
  workers  = [{
    name          = "   "
    sandbox       = sandbox.go_env
    harness       = harness.local
    model         = "gpt-5"
    system_prompt = "sys"
  }]
}
`,
			want: `serialized_worker "implement" workers element 0 name must not be empty`,
		},
		{
			name: "duplicate_name",
			src: fmt.Sprintf(`
serialized_worker "implement" {
  upstream = source.repo
  workers = [
    %s,
    %s,
  ]
}
`, serializedWorkerElement("one", ""), serializedWorkerElement("one", "")),
			want: `serialized_worker "implement" declares duplicate worker name "one"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeSerializedWorkerHCL(t, tc.src, nil)
			require.Error(t, err)
			require.EqualError(t, err, tc.want)
		})
	}
}

func TestSerializedWorkerAcceptsMetaAttributesAndPrecondition(t *testing.T) {
	src := fmt.Sprintf(`
serialized_worker "implement" {
  upstream   = source.repo
  for_each   = toset(["a", "b"])
  depends_on = [source.repo]
  precondition {
    condition     = length(local.slices) > 0
    error_message = "at least one slice is required"
  }
  workers = [
    %s,
  ]
}
`, serializedWorkerElement("one", ""))
	vars := map[string]cty.Value{
		"local": cty.ObjectVal(map[string]cty.Value{
			"slices": cty.ListVal([]cty.Value{cty.StringVal("a")}),
		}),
	}

	d, err := decodeSerializedWorkerHCL(t, src, vars)
	require.NoError(t, err)
	cfg := d.SerializedWorkerConfig()
	require.Len(t, cfg.Items, 1)
	require.Equal(t, "one", cfg.Items[0].Name)
}

func TestSerializedWorkerDeferredForExpression(t *testing.T) {
	src := `
serialized_worker "implement" {
  upstream = source.repo
  workers = [
    for key, prompt in local.slices : {
      name          = key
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

	d, err := decodeSerializedWorkerHCL(t, src, vars)
	require.NoError(t, err)
	cfg := d.SerializedWorkerConfig()
	require.Empty(t, cfg.Items)
	require.False(t, cfg.Workers.IsKnown())
	require.Contains(t, cfg.WorkersExpr, "for key, prompt")

	// Deferral must not fail planning; the values stay unknown until apply time.
	require.NoError(t, d.ExecuteDuringPlan())
	require.False(t, d.Value().GetAttr("workers").IsKnown())
	require.False(t, d.Value().GetAttr("work_branches").IsKnown())
}

func TestSerializedWorkerCloneIsDeep(t *testing.T) {
	src := fmt.Sprintf(`
serialized_worker "implement" {
  upstream = source.repo
  workers = [
    %s,
  ]
}
`, serializedWorkerElement("one", ""))

	d, err := decodeSerializedWorkerHCL(t, src, nil)
	require.NoError(t, err)

	cfg := d.SerializedWorkerConfig()
	require.Len(t, cfg.Items, 1)
	cfg.Items[0].Name = "mutated"
	cfg.Name = "mutated"

	again := d.SerializedWorkerConfig()
	require.Equal(t, "implement", again.Name)
	require.Equal(t, "one", again.Items[0].Name)
}

func TestSerializedWorkerQCRejectsSandbox(t *testing.T) {
	src := fmt.Sprintf(`
serialized_worker "implement" {
  upstream = source.repo
  workers = [
    %s,
  ]
}
`, serializedWorkerElement("slice-2", `qc = {
        sandbox  = sandbox.go_env
        criteria = { a = "b" }
      }`))

	_, err := decodeSerializedWorkerHCL(t, src, nil)
	require.ErrorContains(t, err, `unsupported argument "sandbox" in qc block`)
}

func TestSerializedWorkerElementTolerationsAccepted(t *testing.T) {
	src := fmt.Sprintf(`
serialized_worker "s" {
  upstream = source.repo
  workers = [
    %s,
  ]
}
`, serializedWorkerElement("a", `tolerations = ["gpu"]`))

	d, err := decodeSerializedWorkerHCL(t, src, nil)
	require.NoError(t, err)
	cfg := d.SerializedWorkerConfig()
	require.Len(t, cfg.Items, 1)
	require.Equal(t, []string{"gpu"}, cfg.Items[0].Config.Tolerations)
}

func TestSerializedWorkerRejectsTopLevelTolerations(t *testing.T) {
	src := fmt.Sprintf(`
serialized_worker "s" {
  upstream    = source.repo
  tolerations = ["gpu"]
  workers = [
    %s,
  ]
}
`, serializedWorkerElement("a", ""))

	_, err := decodeSerializedWorkerHCL(t, src, nil)
	require.ErrorContains(t, err, `unsupported argument "tolerations" in serialized_worker block`)
}
