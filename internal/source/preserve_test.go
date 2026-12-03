package source

import (
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestPreserveBlockAcceptsKnownAndUnknownStringBranches(t *testing.T) {
	t.Run("known", func(t *testing.T) {
		block := decodePreserveBlock(t, `
preserve "delivery" {
  url    = "https://github.com/example/repo.git"
  branch = "release/v1"
}
`, nil)
		require.NoError(t, block.ExecuteDuringPlan())

		value := block.Value()
		require.Equal(t, "preserve.delivery", value.GetAttr("address").AsString())
		require.Equal(t, "preserve", value.GetAttr("kind").AsString())
		require.Equal(t, "release/v1", value.GetAttr("branch").AsString())
		require.Equal(t, `"release/v1"`, value.GetAttr("branch_expr").AsString())
	})

	t.Run("unknown string", func(t *testing.T) {
		ctx := &hcl.EvalContext{
			Variables: map[string]cty.Value{
				"worker": cty.ObjectVal(map[string]cty.Value{
					"implement": cty.ObjectVal(map[string]cty.Value{
						"work_branch": cty.UnknownVal(cty.String),
					}),
				}),
			},
		}
		block := decodePreserveBlock(t, `
preserve "delivery" {
  url    = "https://github.com/example/repo.git"
  branch = worker.implement.work_branch
}
`, ctx)
		require.NoError(t, block.ExecuteDuringPlan())

		branch := block.Value().GetAttr("branch")
		require.False(t, branch.IsKnown())
		require.True(t, branch.Type().Equals(cty.String))
		require.Equal(t, "worker.implement.work_branch", block.Value().GetAttr("branch_expr").AsString())
	})
}

func TestPreserveBlockRejectsInvalidBranchesAndURLs(t *testing.T) {
	tests := []struct {
		name string
		hcl  string
		ctx  *hcl.EvalContext
		want string
	}{
		{
			name: "invalid known branch",
			hcl: `
preserve "delivery" {
  url    = "https://github.com/example/repo.git"
  branch = "bad..branch"
}`,
			want: "branch",
		},
		{
			name: "unknown number",
			hcl: `
preserve "delivery" {
  url    = "https://github.com/example/repo.git"
  branch = worker.implement.work_branch
}`,
			ctx: &hcl.EvalContext{Variables: map[string]cty.Value{
				"worker": cty.ObjectVal(map[string]cty.Value{
					"implement": cty.ObjectVal(map[string]cty.Value{
						"work_branch": cty.UnknownVal(cty.Number),
					}),
				}),
			}},
			want: "must be a string",
		},
		{
			name: "null branch",
			hcl: `
preserve "delivery" {
  url    = "https://github.com/example/repo.git"
  branch = null
}`,
			want: "must not be null",
		},
		{
			name: "unknown url",
			hcl: `
preserve "delivery" {
  url    = repository.url
  branch = "main"
}`,
			ctx: &hcl.EvalContext{Variables: map[string]cty.Value{
				"repository": cty.ObjectVal(map[string]cty.Value{
					"url": cty.UnknownVal(cty.String),
				}),
			}},
			want: "url must be a known",
		},
		{
			name: "missing url",
			hcl: `
preserve "delivery" {
  branch = "main"
}`,
			want: "url",
		},
		{
			name: "missing branch",
			hcl: `
preserve "delivery" {
  url = "https://github.com/example/repo.git"
}`,
			want: "branch",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block, err := parsePreserveBlock(t, tt.hcl)
			require.NoError(t, err)
			err = block.Decode(block.HclBlock(), tt.ctx)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestPreserveBlockRejectsUnknownSchema(t *testing.T) {
	tests := []struct {
		name string
		hcl  string
		want string
	}{
		{
			name: "unknown attribute",
			hcl: `
preserve "delivery" {
  url     = "https://github.com/example/repo.git"
  branch  = "main"
  unknown = true
}`,
			want: "unknown attribute",
		},
		{
			name: "unsupported nested block",
			hcl: `
preserve "delivery" {
  url    = "https://github.com/example/repo.git"
  branch = "main"
  unsupported {}
}`,
			want: "unsupported nested block",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block, err := parsePreserveBlock(t, tt.hcl)
			require.NoError(t, err)
			err = block.Decode(block.HclBlock(), nil)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestPreserveBlockUpstreamShorthand(t *testing.T) {
	const repoURL = "https://github.com/example/repo.git"

	t.Run("derives url and branch from worker", func(t *testing.T) {
		block := decodePreserveBlock(t, `
preserve "keep" {
  upstream = worker.impl
}
`, preserveUpstreamContext())
		require.NoError(t, block.ExecuteDuringPlan())

		require.Equal(t, repoURL, block.URL)
		require.False(t, block.Branch.Value.IsKnown())
		require.Equal(t, "worker.impl.work_branch", block.Branch.Expression)

		cfg := block.PreserveConfig()
		require.Equal(t, repoURL, cfg.URL)
		require.Equal(t, "worker.impl.work_branch", cfg.BranchExpr)
		require.Equal(t, "worker.impl", cfg.UpstreamExpr)
		require.False(t, cfg.Upstream.IsNull())

		value := block.Value()
		require.Equal(t, "preserve.keep", value.GetAttr("address").AsString())
		require.Equal(t, repoURL, value.GetAttr("url").AsString())
		require.Equal(t, "worker.impl.work_branch", value.GetAttr("branch_expr").AsString())
	})

	t.Run("derives from merge block", func(t *testing.T) {
		block := decodePreserveBlock(t, `
preserve "keep" {
  upstream = merge.pre
}
`, preserveUpstreamContext())
		require.NoError(t, block.ExecuteDuringPlan())
		require.Equal(t, repoURL, block.URL)
		require.Equal(t, "merge.pre.work_branch", block.Branch.Expression)
	})

	t.Run("derives from serialized_worker block", func(t *testing.T) {
		block := decodePreserveBlock(t, `
preserve "keep" {
  upstream = serialized_worker.impl
}
`, preserveUpstreamContext())
		require.NoError(t, block.ExecuteDuringPlan())
		require.Equal(t, repoURL, block.URL)
		require.Equal(t, "serialized_worker.impl.work_branch", block.Branch.Expression)
	})

	t.Run("known work branch is validated", func(t *testing.T) {
		block := decodePreserveBlock(t, `
preserve "keep" {
  upstream = worker.fixed
}
`, preserveUpstreamContext())
		require.NoError(t, block.ExecuteDuringPlan())
		require.True(t, block.Branch.Value.IsKnown())
		require.Equal(t, "feat/fixed", block.Branch.Value.AsString())
	})

	t.Run("explicit matching url is accepted", func(t *testing.T) {
		block := decodePreserveBlock(t, `
preserve "keep" {
  url      = "https://github.com/example/repo.git"
  upstream = worker.impl
}
`, preserveUpstreamContext())
		require.NoError(t, block.ExecuteDuringPlan())
		require.Equal(t, repoURL, block.URL)
	})
}

func TestPreserveBlockUpstreamRejections(t *testing.T) {
	tests := []struct {
		name string
		hcl  string
		want string
	}{
		{
			name: "branch and upstream together",
			hcl: `
preserve "keep" {
  branch   = "main"
  upstream = worker.impl
}`,
			want: `preserve "keep" cannot set both branch and upstream`,
		},
		{
			name: "neither branch nor upstream",
			hcl: `
preserve "keep" {
  url = "https://github.com/example/repo.git"
}`,
			want: "branch",
		},
		{
			name: "source block",
			hcl: `
preserve "keep" {
  upstream = source.repo
}`,
			want: "source block",
		},
		{
			name: "fallback literal",
			hcl: `
preserve "keep" {
  upstream = { source = source.repo, ref = "v1.0.0" }
}`,
			want: "fallback",
		},
		{
			name: "dynamic_worker block",
			hcl: `
preserve "keep" {
  upstream = dynamic_worker.impl
}`,
			want: "dynamic_worker",
		},
		{
			name: "mismatched explicit url",
			hcl: `
preserve "keep" {
  url      = "https://github.com/example/other.git"
  upstream = worker.impl
}`,
			want: "url",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block, err := parsePreserveBlock(t, tt.hcl)
			require.NoError(t, err)
			err = block.Decode(block.HclBlock(), preserveUpstreamContext())
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func preserveUpstreamContext() *hcl.EvalContext {
	const repoURL = "https://github.com/example/repo.git"
	workerValue := func(name string, workBranch cty.Value) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{
			"address":     cty.StringVal("worker." + name),
			"kind":        cty.StringVal("worker"),
			"name":        cty.StringVal(name),
			"url":         cty.StringVal(repoURL),
			"work_branch": workBranch,
			"commit_sha":  cty.UnknownVal(cty.String),
			"artifact":    cty.UnknownVal(cty.String),
		})
	}
	return &hcl.EvalContext{Variables: map[string]cty.Value{
		"worker": cty.ObjectVal(map[string]cty.Value{
			"impl":  workerValue("impl", cty.UnknownVal(cty.String)),
			"fixed": workerValue("fixed", cty.StringVal("feat/fixed")),
		}),
		"merge": cty.ObjectVal(map[string]cty.Value{
			"pre": cty.ObjectVal(map[string]cty.Value{
				"address":     cty.StringVal("merge.pre"),
				"kind":        cty.StringVal("merge"),
				"name":        cty.StringVal("pre"),
				"url":         cty.StringVal(repoURL),
				"work_branch": cty.UnknownVal(cty.String),
				"commit_sha":  cty.UnknownVal(cty.String),
			}),
		}),
		"dynamic_worker": cty.ObjectVal(map[string]cty.Value{
			"impl": cty.ObjectVal(map[string]cty.Value{
				"address":       cty.StringVal("dynamic_worker.impl"),
				"kind":          cty.StringVal("dynamic_worker"),
				"name":          cty.StringVal("impl"),
				"workers":       cty.UnknownVal(cty.DynamicPseudoType),
				"work_branches": cty.UnknownVal(cty.List(cty.String)),
			}),
		}),
		"serialized_worker": cty.ObjectVal(map[string]cty.Value{
			"impl": cty.ObjectVal(map[string]cty.Value{
				"address":       cty.StringVal("serialized_worker.impl"),
				"kind":          cty.StringVal("serialized_worker"),
				"name":          cty.StringVal("impl"),
				"url":           cty.StringVal(repoURL),
				"work_branch":   cty.UnknownVal(cty.String),
				"commit_sha":    cty.UnknownVal(cty.String),
				"workers":       cty.UnknownVal(cty.Map(cty.EmptyObject)),
				"work_branches": cty.UnknownVal(cty.List(cty.String)),
			}),
		}),
		"source": cty.ObjectVal(map[string]cty.Value{
			"repo": cty.ObjectVal(map[string]cty.Value{
				"address":    cty.StringVal("source.repo"),
				"kind":       cty.StringVal("source"),
				"name":       cty.StringVal("repo"),
				"url":        cty.StringVal(repoURL),
				"branch":     cty.StringVal("main"),
				"commit_sha": cty.UnknownVal(cty.String),
			}),
		}),
	}}
}

func decodePreserveBlock(t *testing.T, source string, ctx *hcl.EvalContext) *PreserveBlock {
	t.Helper()
	block, err := parsePreserveBlock(t, source)
	require.NoError(t, err)
	require.NoError(t, block.Decode(block.HclBlock(), ctx))
	return block
}

func parsePreserveBlock(t *testing.T, source string) (*PreserveBlock, error) {
	t.Helper()
	golden.RegisterBlock(&PreserveBlock{})
	syntaxFile, diags := hclsyntax.ParseConfig([]byte(source), "preserve.sofa.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())
	writeFile, diags := hclwrite.ParseConfig([]byte(source), "preserve.sofa.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())
	syntaxBody := syntaxFile.Body.(*hclsyntax.Body)
	blocks := golden.AsHclBlocks(syntaxBody.Blocks, writeFile.Body().Blocks())
	require.Len(t, blocks, 1)
	return &PreserveBlock{
		BaseBlock: golden.NewBaseBlock(nil, blocks[0]),
	}, nil
}
