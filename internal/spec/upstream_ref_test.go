package spec

import (
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func testSourceValue() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address":    cty.StringVal("source.repo"),
		"kind":       cty.StringVal("source"),
		"name":       cty.StringVal("repo"),
		"url":        cty.StringVal("https://github.com/acme/repo.git"),
		"branch":     cty.StringVal("main"),
		"commit_sha": cty.UnknownVal(cty.String),
	})
}

func testWorkerValue() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address":     cty.StringVal("worker.plan"),
		"kind":        cty.StringVal("worker"),
		"name":        cty.StringVal("plan"),
		"url":         cty.StringVal("https://github.com/acme/repo.git"),
		"work_branch": cty.StringVal("sofa/worker/plan"),
		"commit_sha":  cty.StringVal("1111111111111111111111111111111111111111"),
	})
}

func testWorkerInstanceValue() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"work_branch": cty.UnknownVal(cty.String),
		"commit_sha":  cty.UnknownVal(cty.String),
	})
}

func testMergeValue() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address":     cty.StringVal("merge.integrate"),
		"kind":        cty.StringVal("merge"),
		"name":        cty.StringVal("integrate"),
		"url":         cty.StringVal("https://github.com/acme/repo.git"),
		"work_branch": cty.StringVal("sofa/merge/integrate"),
		"commit_sha":  cty.StringVal("2222222222222222222222222222222222222222"),
	})
}

func testSerializedWorkerValue() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address":       cty.StringVal("serialized_worker.impl"),
		"kind":          cty.StringVal("serialized_worker"),
		"name":          cty.StringVal("impl"),
		"url":           cty.StringVal("https://github.com/acme/repo.git"),
		"work_branch":   cty.StringVal("sofa/serialized_worker/impl"),
		"commit_sha":    cty.StringVal("3333333333333333333333333333333333333333"),
		"workers":       cty.UnknownVal(cty.Map(cty.EmptyObject)),
		"work_branches": cty.UnknownVal(cty.List(cty.String)),
	})
}

func parseExprForTest(t *testing.T, source string, variables map[string]cty.Value) (UpstreamSpec, ResolvedUpstream, bool, error) {
	t.Helper()
	expr, diags := hclsyntax.ParseExpression([]byte(source), "test.hcl", hcl.Pos{Line: 1, Column: 1})
	require.False(t, diags.HasErrors(), "%s", diags.Error())
	ctx := &hcl.EvalContext{Variables: variables}
	return ParseUpstreamExpr(expr, ctx, `worker "w"`)
}

func TestParseUpstreamValueAcceptsProducingBlocks(t *testing.T) {
	cases := []struct {
		name     string
		value    cty.Value
		expected ResolvedUpstream
	}{
		{
			name:  "source block",
			value: testSourceValue(),
			expected: ResolvedUpstream{
				URL:        "https://github.com/acme/repo.git",
				Ref:        "main",
				SourceAddr: "source.repo",
			},
		},
		{
			name:  "worker block",
			value: testWorkerValue(),
			expected: ResolvedUpstream{
				URL:        "https://github.com/acme/repo.git",
				Ref:        "sofa/worker/plan",
				CommitSHA:  "1111111111111111111111111111111111111111",
				SourceAddr: "worker.plan",
			},
		},
		{
			name:  "dynamic_worker instance element",
			value: testWorkerInstanceValue(),
			expected: ResolvedUpstream{
				Ref: "",
			},
		},
		{
			name:  "merge block",
			value: testMergeValue(),
			expected: ResolvedUpstream{
				URL:        "https://github.com/acme/repo.git",
				Ref:        "sofa/merge/integrate",
				CommitSHA:  "2222222222222222222222222222222222222222",
				SourceAddr: "merge.integrate",
			},
		},
		{
			name:  "serialized_worker block",
			value: testSerializedWorkerValue(),
			expected: ResolvedUpstream{
				URL:        "https://github.com/acme/repo.git",
				Ref:        "sofa/serialized_worker/impl",
				CommitSHA:  "3333333333333333333333333333333333333333",
				SourceAddr: "serialized_worker.impl",
			},
		},
		{
			name: "serialized_worker value before it ran",
			value: cty.ObjectVal(map[string]cty.Value{
				"address":       cty.StringVal("serialized_worker.impl"),
				"kind":          cty.StringVal("serialized_worker"),
				"name":          cty.StringVal("impl"),
				"url":           cty.StringVal("https://github.com/acme/repo.git"),
				"work_branch":   cty.UnknownVal(cty.String),
				"commit_sha":    cty.UnknownVal(cty.String),
				"workers":       cty.UnknownVal(cty.Map(cty.EmptyObject)),
				"work_branches": cty.UnknownVal(cty.List(cty.String)),
			}),
			expected: ResolvedUpstream{
				URL:        "https://github.com/acme/repo.git",
				SourceAddr: "serialized_worker.impl",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := ParseUpstreamValue(tc.value, `worker "w"`)
			require.NoError(t, err)
			require.Equal(t, tc.expected, resolved)
		})
	}
}

func TestParseUpstreamValueAcceptsFallbackObject(t *testing.T) {
	for _, ref := range []string{"release/1.0", "v1.2.0"} {
		value := cty.ObjectVal(map[string]cty.Value{
			"source": testSourceValue(),
			"ref":    cty.StringVal(ref),
		})
		resolved, err := ParseUpstreamValue(value, `worker "w"`)
		require.NoError(t, err)
		require.Equal(t, "https://github.com/acme/repo.git", resolved.URL)
		require.Equal(t, ref, resolved.Ref)
		require.Empty(t, resolved.CommitSHA)
		require.Equal(t, "source.repo", resolved.SourceAddr)
	}
}

func TestParseUpstreamValueRejectsInvalidValues(t *testing.T) {
	cases := []struct {
		name     string
		value    cty.Value
		contains string
	}{
		{name: "null", value: cty.NullVal(cty.DynamicPseudoType), contains: "must not be null"},
		{name: "bare branch string", value: cty.StringVal("main"), contains: "not a branch name"},
		{name: "legacy source branch string", value: cty.StringVal("main"), contains: "upstream = source.<name> instead of upstream = source.<name>.branch"},
		{name: "number", value: cty.NumberIntVal(1), contains: "must be a block reference"},
		{name: "bool", value: cty.True, contains: "must be a block reference"},
		{name: "list", value: cty.ListVal([]cty.Value{cty.StringVal("main")}), contains: "must be a block reference"},
		{
			name:     "sandbox block",
			value:    cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("sandbox.local"), "kind": cty.StringVal("sandbox")}),
			contains: "does not produce upstream work",
		},
		{
			name:     "harness block",
			value:    cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("harness.copilot"), "kind": cty.StringVal("harness")}),
			contains: "does not produce upstream work",
		},
		{
			name:     "model_provider block",
			value:    cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("model_provider.openai"), "kind": cty.StringVal("model_provider")}),
			contains: "does not produce upstream work",
		},
		{
			name:     "preserve block",
			value:    cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("preserve.x"), "kind": cty.StringVal("preserve")}),
			contains: "does not produce upstream work",
		},
		{
			name: "whole dynamic_worker block",
			value: cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("dynamic_worker.fan"),
				"kind":    cty.StringVal("dynamic_worker"),
				"name":    cty.StringVal("fan"),
				"workers": cty.MapVal(map[string]cty.Value{"a": testWorkerInstanceValue()}),
			}),
			contains: `upstream = dynamic_worker.fan.workers["<key>"]`,
		},
		{
			name:     "unknown kind",
			value:    cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("gatekeeper.g"), "kind": cty.StringVal("gatekeeper")}),
			contains: "code-producing block",
		},
		{
			name: "fallback missing ref",
			value: cty.ObjectVal(map[string]cty.Value{
				"source": testSourceValue(),
			}),
			contains: `missing required key "ref"`,
		},
		{
			name: "fallback missing source",
			value: cty.ObjectVal(map[string]cty.Value{
				"ref": cty.StringVal("main"),
			}),
			contains: `missing required key "source"`,
		},
		{
			name: "fallback extra key",
			value: cty.ObjectVal(map[string]cty.Value{
				"source": testSourceValue(),
				"ref":    cty.StringVal("main"),
				"extra":  cty.StringVal("nope"),
			}),
			contains: `unexpected key "extra"`,
		},
		{
			name: "fallback source is not a source block",
			value: cty.ObjectVal(map[string]cty.Value{
				"source": cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("worker.plan"), "kind": cty.StringVal("worker")}),
				"ref":    cty.StringVal("main"),
			}),
			contains: "upstream fallback source must reference a source block",
		},
		{
			name: "malformed merge object",
			value: cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("merge.integrate"),
				"kind":    cty.StringVal("merge"),
			}),
			contains: "is malformed",
		},
		{
			name: "malformed serialized_worker object",
			value: cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("serialized_worker.impl"),
				"kind":    cty.StringVal("serialized_worker"),
				"name":    cty.StringVal("impl"),
				"url":     cty.StringVal("https://github.com/acme/repo.git"),
			}),
			contains: "is malformed",
		},
		{
			name: "serialized_worker object missing commit_sha",
			value: cty.ObjectVal(map[string]cty.Value{
				"address":     cty.StringVal("serialized_worker.impl"),
				"kind":        cty.StringVal("serialized_worker"),
				"name":        cty.StringVal("impl"),
				"url":         cty.StringVal("https://github.com/acme/repo.git"),
				"work_branch": cty.StringVal("sofa/serialized_worker/impl"),
			}),
			contains: "is malformed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseUpstreamValue(tc.value, `worker "w"`)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.contains)
		})
	}
}

func TestParseUpstreamValueRejectsInvalidFallbackRefs(t *testing.T) {
	for _, ref := range []string{"", "  ", "..", "-release", "release.lock", "@{"} {
		value := cty.ObjectVal(map[string]cty.Value{
			"source": testSourceValue(),
			"ref":    cty.StringVal(ref),
		})
		_, err := ParseUpstreamValue(value, `worker "w"`)
		require.Error(t, err, "ref %q must be rejected", ref)
		require.Contains(t, err.Error(), "upstream ref")
	}
}

func TestParseUpstreamValueRequiresFallbackSourceURL(t *testing.T) {
	source := cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("source.repo"),
		"kind":    cty.StringVal("source"),
		"url":     cty.UnknownVal(cty.String),
		"branch":  cty.StringVal("main"),
	})
	value := cty.ObjectVal(map[string]cty.Value{
		"source": source,
		"ref":    cty.StringVal("v1.2.0"),
	})
	_, err := ParseUpstreamValue(value, `worker "w"`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "upstream fallback source url must be a known non-empty string")
}

func TestParseUpstreamExprAcceptsKnownObject(t *testing.T) {
	upstreamSpec, resolved, deferred, err := parseExprForTest(t, "source.repo", map[string]cty.Value{
		"source": cty.ObjectVal(map[string]cty.Value{"repo": testSourceValue()}),
	})
	require.NoError(t, err)
	require.False(t, deferred)
	require.Equal(t, "https://github.com/acme/repo.git", upstreamSpec.URL)
	require.Equal(t, "main", resolved.Ref)
	require.Empty(t, upstreamSpec.Expression)
}

func TestParseUpstreamExprDefersModuleOutput(t *testing.T) {
	upstreamSpec, resolved, deferred, err := parseExprForTest(t, "module.front.out", map[string]cty.Value{
		"module": cty.ObjectVal(map[string]cty.Value{
			"front": cty.ObjectVal(map[string]cty.Value{"out": cty.UnknownVal(cty.String)}),
		}),
	})
	require.NoError(t, err)
	require.True(t, deferred)
	require.Equal(t, "module.front.out", upstreamSpec.Expression)
	require.False(t, upstreamSpec.Value.IsKnown())
	require.Equal(t, ResolvedUpstream{}, resolved)
}

func TestParseUpstreamExprDefersLocalComposition(t *testing.T) {
	_, _, deferred, err := parseExprForTest(t, "local.upstream", map[string]cty.Value{
		"local": cty.ObjectVal(map[string]cty.Value{"upstream": cty.UnknownVal(cty.DynamicPseudoType)}),
	})
	require.NoError(t, err)
	require.True(t, deferred)
}

func TestParseUpstreamExprRejectsUnknownWorkerAttribute(t *testing.T) {
	_, _, _, err := parseExprForTest(t, "worker.plan.upstream", map[string]cty.Value{
		"worker": cty.ObjectVal(map[string]cty.Value{
			"plan": cty.ObjectVal(map[string]cty.Value{"upstream": cty.UnknownVal(cty.String)}),
		}),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "module or local")
}

func TestParseUpstreamExprRejectsBareString(t *testing.T) {
	_, _, _, err := parseExprForTest(t, `"main"`, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not a branch name")
}

func TestValidateBlockReferenceAcceptsMatchingKind(t *testing.T) {
	require.NoError(t, ValidateBlockReference(testSourceValue(), "source", "source"))
}

func TestValidateBlockReferenceRejectsMismatchedKind(t *testing.T) {
	err := ValidateBlockReference(testSourceValue(), "worker", "upstream")
	require.Error(t, err)
	require.Contains(t, err.Error(), `must reference a worker block (got "source")`)

	require.Error(t, ValidateBlockReference(cty.NilVal, "source", "source"))
	require.Error(t, ValidateBlockReference(cty.NullVal(cty.DynamicPseudoType), "source", "source"))
	require.Error(t, ValidateBlockReference(cty.StringVal("main"), "source", "source"))
}
