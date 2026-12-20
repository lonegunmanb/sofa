package spec

import (
	"fmt"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

type stubMergeRegistry struct {
	sourceURLs     map[string]string
	upstreamURLs   map[string][]string
	locals         map[string]hcl.Expression
	sourceBranches []SourceBranchInfo
	preserved      []PreservedBranchInfo
}

func (s *stubMergeRegistry) LookupSourceURL(name string) (string, bool) {
	u, ok := s.sourceURLs[name]
	return u, ok
}

func (s *stubMergeRegistry) SingleRootSourceURL() (string, int) {
	if len(s.sourceURLs) == 1 {
		for _, u := range s.sourceURLs {
			return u, 1
		}
	}
	return "", len(s.sourceURLs)
}

func (s *stubMergeRegistry) LookupUpstreamSourceURLs(address string) ([]string, bool) {
	u, ok := s.upstreamURLs[address]
	return u, ok
}

func (s *stubMergeRegistry) LookupVariableSourceURLs(name string) ([]string, bool) {
	return nil, false
}

func (s *stubMergeRegistry) LookupModuleOutputSourceURLs(moduleAddress, outputName string) ([]string, bool) {
	return nil, false
}

func (s *stubMergeRegistry) ResolveLocalExpr(name string) (hcl.Expression, bool) {
	e, ok := s.locals[name]
	return e, ok
}

func (s *stubMergeRegistry) SourceBranches() []SourceBranchInfo {
	return s.sourceBranches
}

func (s *stubMergeRegistry) PreservedKnownBranches() []PreservedBranchInfo {
	return s.preserved
}

type mergeTestConfig struct {
	*golden.BaseConfig
	*stubMergeRegistry
}

func decodeMergeHCL(t *testing.T, source string, variables map[string]cty.Value, reg *stubMergeRegistry) (*MergeBlock, error) {
	t.Helper()
	syntaxFile, diags := hclsyntax.ParseConfig([]byte(source), "merge.sofa.hcl", hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())
	writeFile, diags := hclwrite.ParseConfig([]byte(source), "merge.sofa.hcl", hcl.InitialPos)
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
	var cfg golden.Config = base
	if reg != nil {
		cfg = &mergeTestConfig{BaseConfig: base, stubMergeRegistry: reg}
	}
	m := &MergeBlock{
		BaseBlock: golden.NewBaseBlock(cfg, hb),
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
	const repoURL = "https://github.com/example/repo.git"
	const otherURL = "https://github.com/example/other.git"
	workerValue := func(name, url string) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{
			"address":     cty.StringVal("worker." + name),
			"kind":        cty.StringVal("worker"),
			"name":        cty.StringVal(name),
			"url":         cty.StringVal(url),
			"work_branch": cty.UnknownVal(cty.String),
			"commit_sha":  cty.UnknownVal(cty.String),
			"artifact":    cty.UnknownVal(cty.String),
		})
	}
	dynamicWorkerValue := func(name string) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{
			"address":       cty.StringVal("dynamic_worker." + name),
			"kind":          cty.StringVal("dynamic_worker"),
			"name":          cty.StringVal(name),
			"workers":       cty.UnknownVal(cty.DynamicPseudoType),
			"work_branches": cty.UnknownVal(cty.List(cty.String)),
		})
	}
	mergeValue := func(name, url string) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{
			"address":     cty.StringVal("merge." + name),
			"kind":        cty.StringVal("merge"),
			"name":        cty.StringVal(name),
			"url":         cty.StringVal(url),
			"work_branch": cty.UnknownVal(cty.String),
			"commit_sha":  cty.UnknownVal(cty.String),
		})
	}
	ctx.Variables["worker"] = cty.ObjectVal(map[string]cty.Value{
		"discover": workerValue("discover", repoURL),
		"a":        workerValue("a", repoURL),
		"b":        workerValue("b", repoURL),
		"c":        workerValue("c", repoURL),
		"d":        workerValue("d", repoURL),
		"e":        workerValue("e", repoURL),
		"review":   workerValue("review", otherURL),
	})
	ctx.Variables["dynamic_worker"] = cty.ObjectVal(map[string]cty.Value{
		"verify": dynamicWorkerValue("verify"),
	})
	serializedValue := func(name, url string) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{
			"address":       cty.StringVal("serialized_worker." + name),
			"kind":          cty.StringVal("serialized_worker"),
			"name":          cty.StringVal(name),
			"url":           cty.StringVal(url),
			"work_branch":   cty.UnknownVal(cty.String),
			"commit_sha":    cty.UnknownVal(cty.String),
			"workers":       cty.UnknownVal(cty.Map(cty.EmptyObject)),
			"work_branches": cty.UnknownVal(cty.List(cty.String)),
		})
	}
	ctx.Variables["merge"] = cty.ObjectVal(map[string]cty.Value{
		"pre": mergeValue("pre", repoURL),
	})
	ctx.Variables["serialized_worker"] = cty.ObjectVal(map[string]cty.Value{
		"impl": serializedValue("impl", repoURL),
	})
	sourceValue := func(name, url string) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{
			"address":    cty.StringVal("source." + name),
			"kind":       cty.StringVal("source"),
			"name":       cty.StringVal(name),
			"url":        cty.StringVal(url),
			"branch":     cty.StringVal("main"),
			"commit_sha": cty.UnknownVal(cty.String),
		})
	}
	ctx.Variables["source"] = cty.ObjectVal(map[string]cty.Value{
		"repo":    sourceValue("repo", "https://github.com/example/repo.git"),
		"project": sourceValue("project", "https://github.com/example/repo.git"),
		"other":   sourceValue("other", "https://github.com/example/other.git"),
	})
	for k, v := range variables {
		ctx.Variables[k] = v
	}
	err := m.Decode(hb, ctx)
	return m, err
}

func TestMergeDefaultsAndValidSources(t *testing.T) {
	// Without gatekeeper, sandbox may be omitted; defaults apply.
	src := `
merge "integrate" {
  upstream = worker.discover
  sources      = dynamic_worker.verify
}
`
	m, err := decodeMergeHCL(t, src, nil, nil)
	require.NoError(t, err)
	require.True(t, m.Value().RawEquals(cty.DynamicVal))
	require.NoError(t, m.ExecuteDuringPlan())

	cfg := m.MergeConfig()
	require.Equal(t, "integrate", cfg.Name)
	require.Equal(t, "rebase", cfg.Strategy)
	require.Equal(t, 2, cfg.MaxReworks)
	require.False(t, cfg.MaxReworksSet, "dynamic_worker source keeps max_reworks omitted for apply-time resolution")
	require.True(t, cfg.Sandbox.IsNull())

	val := m.Value()
	require.Equal(t, "merge.integrate", val.GetAttr("address").AsString())
	require.Equal(t, "merge", val.GetAttr("kind").AsString())
	require.Equal(t, "integrate", val.GetAttr("name").AsString())
	require.True(t, val.Type().HasAttribute("work_branch"))
	require.True(t, val.Type().HasAttribute("commit_sha"))

	// Static non-empty block references, concat(), and max_reworks = 0 all pass.
	for _, sourcesExpr := range []string{
		`[worker.a, worker.b]`,
		`[worker.a, dynamic_worker.verify, merge.pre]`,
		`concat([worker.a], [dynamic_worker.verify])`,
	} {
		t.Run(sourcesExpr, func(t *testing.T) {
			s := fmt.Sprintf(`
merge "integrate" {
  upstream   = source.repo
  sources        = %s
  strategy       = "rebase"
  max_reworks    = 0
  sandbox        = sandbox.go_env

  gatekeeper "regression" {
    command = ["go", "test", "./...", "-count=1"]
  }
}
`, sourcesExpr)
			m2, err := decodeMergeHCL(t, s, nil, nil)
			require.NoError(t, err)
			require.NoError(t, m2.ExecuteDuringPlan())
			c2 := m2.MergeConfig()
			require.Equal(t, 0, c2.MaxReworks)
			require.True(t, c2.MaxReworksSet, "explicit max_reworks = 0 must be recorded as explicit")
			require.Len(t, c2.Gatekeepers, 1)

			// Deep copy isolation.
			c2.Gatekeepers[0].Command[0] = "mutated"
			c3 := m2.MergeConfig()
			require.Equal(t, "go", c3.Gatekeepers[0].Command[0])
		})
	}
}

func TestMergeMaxReworksDefaultsToStaticSourceBranchCount(t *testing.T) {
	cases := []struct {
		name     string
		sources  string
		want     int
		explicit bool
	}{
		{name: "two_branches_omitted", sources: "[worker.a, worker.b]", want: 2, explicit: false},
		{name: "three_branches_omitted", sources: "[worker.a, worker.b, worker.c]", want: 3, explicit: false},
		{name: "five_branches_omitted", sources: "[worker.a, worker.b, worker.c, worker.d, worker.e]", want: 5, explicit: false},
		{name: "explicit_zero", sources: "[worker.a, worker.b, worker.c]", want: 0, explicit: true},
		{name: "explicit_one", sources: "[worker.a, worker.b, worker.c]", want: 1, explicit: true},
		{name: "dynamic_worker_omitted", sources: "dynamic_worker.verify", want: 2, explicit: false},
		{name: "concat_with_dynamic_worker_omitted", sources: "concat([worker.a], [dynamic_worker.verify])", want: 2, explicit: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			maxAttr := ""
			if tc.explicit {
				maxAttr = fmt.Sprintf("\n  max_reworks = %d", tc.want)
			}
			src := fmt.Sprintf(`
merge "integrate" {
  upstream = source.repo
  sources  = %s%s
}
`, tc.sources, maxAttr)
			m, err := decodeMergeHCL(t, src, nil, nil)
			require.NoError(t, err)
			require.NoError(t, m.ExecuteDuringPlan())
			cfg := m.MergeConfig()
			require.Equal(t, tc.want, cfg.MaxReworks)
			require.Equal(t, tc.explicit, cfg.MaxReworksSet)
		})
	}
}

func TestSourceBranchCountUnknownExpandedDynamicItems(t *testing.T) {
	itemType := cty.Object(map[string]cty.Type{
		"work_branch": cty.String,
		"commit_sha":  cty.String,
		"url":         cty.String,
		"artifact":    cty.EmptyObject,
	})
	items := cty.ListVal([]cty.Value{
		cty.UnknownVal(itemType),
		cty.UnknownVal(itemType),
		cty.UnknownVal(itemType),
	})
	count, ok := SourceBranchCount(items)
	require.True(t, ok, "unknown expanded dynamic_worker items must still report cardinality")
	require.Equal(t, 3, count)

	workerType := cty.Object(map[string]cty.Type{
		"kind":        cty.String,
		"work_branch": cty.String,
		"commit_sha":  cty.String,
	})
	_, ok = SourceBranchCount(cty.ListVal([]cty.Value{cty.UnknownVal(workerType)}))
	require.False(t, ok, "unknown whole source objects must not be guessed as one item")

	// A set holding unknown items has unknown length because unknowns may
	// coalesce with known duplicates; provisional entries must not be counted.
	provisionalSet := cty.SetVal([]cty.Value{
		cty.UnknownVal(itemType),
		cty.UnknownVal(itemType),
		cty.UnknownVal(itemType),
		cty.UnknownVal(itemType),
	})
	_, ok = SourceBranchCount(provisionalSet)
	require.False(t, ok, "partially known sets must report unknown cardinality")

	// Once duplicates coalesce the set is wholly known and can be counted.
	known := cty.ObjectVal(map[string]cty.Value{
		"work_branch": cty.StringVal("sofa/run/fan.x"),
		"commit_sha":  cty.StringVal("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		"url":         cty.StringVal("https://github.com/example/sofa.git"),
		"artifact":    cty.EmptyObjectVal,
	})
	deduped := cty.SetVal([]cty.Value{known, known})
	count, ok = SourceBranchCount(deduped)
	require.True(t, ok)
	require.Equal(t, 1, count, "known set duplicates must coalesce before counting")
}

func TestSourceBranchCountStaticSetBlockReferences(t *testing.T) {
	ref := func(name string) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{
			"address":     cty.StringVal("worker." + name),
			"kind":        cty.StringVal("worker"),
			"name":        cty.StringVal(name),
			"work_branch": cty.UnknownVal(cty.String),
			"commit_sha":  cty.UnknownVal(cty.String),
		})
	}

	distinct := cty.SetVal([]cty.Value{ref("a"), ref("b"), ref("c")})
	require.False(t, distinct.Length().IsKnown())
	count, ok := SourceBranchCount(distinct)
	require.True(t, ok, "static block-reference sets have known distinct identities")
	require.Equal(t, 3, count)

	overlap := cty.SetVal([]cty.Value{ref("a"), ref("b"), ref("a"), ref("c")})
	count, ok = SourceBranchCount(overlap)
	require.True(t, ok)
	require.Equal(t, 3, count, "duplicate block references must count once")

	mixed := cty.SetVal([]cty.Value{
		ref("a"),
		cty.UnknownVal(ref("a").Type()),
	})
	_, ok = SourceBranchCount(mixed)
	require.False(t, ok, "sets containing unresolved expanded items keep unknown cardinality")
}

func TestMergeRejectsInvalidSourcesAndUnsupportedLLMFields(t *testing.T) {
	branchStringCases := []string{
		`[]`,
		`null`,
		`"feat/a"`,
		`["feat/a", "feat/b"]`,
		`[worker.a.work_branch]`,
		`dynamic_worker.verify.work_branches`,
		`concat(dynamic_worker.verify.work_branches, [worker.a])`,
	}
	for _, expr := range branchStringCases {
		t.Run("branch_strings_"+expr, func(t *testing.T) {
			src := fmt.Sprintf(`
merge "integrate" {
  upstream = source.repo
  sources      = %s
}
`, expr)
			_, err := decodeMergeHCL(t, src, nil, nil)
			require.Error(t, err)
			require.ErrorContains(t, err,
				`merge "integrate" sources must reference worker, dynamic_worker, merge, or serialized_worker blocks directly, not branch strings`)
		})
	}

	otherInvalid := []string{
		`[1, 2]`,
		`[true]`,
		`[null]`,
		`jsondecode(worker.discover.result)`,
	}
	for _, expr := range otherInvalid {
		t.Run("invalid_"+expr, func(t *testing.T) {
			src := fmt.Sprintf(`
merge "integrate" {
  upstream = source.repo
  sources      = %s
}
`, expr)
			_, err := decodeMergeHCL(t, src, nil, nil)
			require.Error(t, err)
		})
	}

	unsupported := []struct {
		name string
		body string
	}{
		{name: "model", body: `model = "gpt-5"`},
		{name: "prompt", body: `prompt = "fix conflicts"`},
		{name: "system_prompt", body: `system_prompt = "fix conflicts"`},
		{name: "harness", body: `harness = "local"`},
		{name: "model_provider", body: `model_provider = null`},
		{name: "conflict_resolution_attr", body: `conflict_resolution = "agent"`},
		{name: "conflict_resolution_block", body: `conflict_resolution {}`},
		{name: "qc_block", body: `qc { criteria = { a = "b" } }`},
		{name: "fallback_block", body: "fallback \"f\" {\n  on = [\"gatekeeper_exhausted\"]\n  target = worker.a\n}"},
		{name: "retry_block", body: `retry { lifecycle_retries = 1 }`},
	}
	for _, tc := range unsupported {
		t.Run("unsupported_"+tc.name, func(t *testing.T) {
			src := fmt.Sprintf(`
merge "integrate" {
  upstream = source.repo
  sources      = [worker.a]
  %s
}
`, tc.body)
			_, err := decodeMergeHCL(t, src, nil, nil)
			require.Error(t, err)
			require.Contains(t, err.Error(), "unsupported")
		})
	}
}

func TestMergeGatekeeperSandboxAndTargetBranchRejection(t *testing.T) {
	// Gatekeeper without sandbox fails; dynamic gatekeeper without sandbox fails.
	for _, gkBlock := range []string{
		`gatekeeper "test" { command = ["go", "test"] }`,
		`dynamic "gatekeeper" {
           for_each = toset(["test"])
           content "test" { command = ["go", "test"] }
         }`,
	} {
		src := fmt.Sprintf(`
merge "integrate" {
  upstream = source.repo
  sources      = [worker.a]
  %s
}
`, gkBlock)
		_, err := decodeMergeHCL(t, src, nil, nil)
		require.Error(t, err)
	}

	// merge.target_branch was removed: both a concrete value and null are rejected as
	// unknown arguments by golden block decoding. There is no deprecation warning path.
	for _, tb := range []string{`"main"`, `null`, `"integration/next"`} {
		src := fmt.Sprintf(`
merge "integrate" {
  upstream  = source.repo
  target_branch = %s
  sources       = [worker.a]
}
`, tb)
		_, err := decodeMergeHCL(t, src, nil, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), `unsupported argument "target_branch" in merge block`)
	}
}

func TestMergeBlockRejectsRemovedHumanApproval(t *testing.T) {
	_, err := decodeMergeHCL(t, `
merge "integrate" {
  upstream       = source.repo
  sources        = [worker.a]
  human_approval = "required"
}`, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), `unsupported argument "human_approval" in merge block`)
}

func TestMergeUpstreamRejectsLegacyBasedSource(t *testing.T) {
	_, err := decodeMergeHCL(t, `
merge "integrate" {
  based_source  = worker.discover.work_branch
  sources       = [worker.a]
}`, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), `unsupported argument "based_source"`)
}

func TestMergeUpstreamIsRequired(t *testing.T) {
	_, err := decodeMergeHCL(t, `
merge "integrate" {
  sources = [worker.a]
}`, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "upstream is required")
}

func TestMergeUpstreamResolvesSourceBlock(t *testing.T) {
	m, err := decodeMergeHCL(t, `
merge "integrate" {
  upstream = source.repo
  sources  = [worker.a]
}`, nil, nil)
	require.NoError(t, err)
	cfg := m.MergeConfig()
	require.Equal(t, "https://github.com/example/repo.git", cfg.UpstreamURL)
	require.Equal(t, "main", cfg.UpstreamRef)
}

func TestMergeUpstreamFallbackObjectAccepted(t *testing.T) {
	m, err := decodeMergeHCL(t, `
merge "integrate" {
  upstream = { source = source.repo, ref = "v1.0.0" }
  sources  = [worker.a]
}`, nil, nil)
	require.NoError(t, err)
	cfg := m.MergeConfig()
	require.Equal(t, "https://github.com/example/repo.git", cfg.UpstreamURL)
	require.Equal(t, "v1.0.0", cfg.UpstreamRef)
}

func TestMergeValueExposesURL(t *testing.T) {
	m, err := decodeMergeHCL(t, `
merge "integrate" {
  upstream = source.repo
  sources  = [worker.a]
}`, nil, nil)
	require.NoError(t, err)
	require.NoError(t, m.ExecuteDuringPlan())
	val := m.Value()
	require.True(t, val.Type().HasAttribute("url"))
	require.Equal(t, "https://github.com/example/repo.git", val.GetAttr("url").AsString())
}

func TestMergeSourcesRejectMultipleDistinctRepositories(t *testing.T) {
	reg := &stubMergeRegistry{
		sourceURLs: map[string]string{
			"project": "https://github.com/example/repo.git",
			"other":   "https://github.com/example/other.git",
		},
		upstreamURLs: map[string][]string{
			"worker.review": {"https://github.com/example/other.git"},
		},
	}
	m, err := decodeMergeHCL(t, `
merge "integrate" {
  upstream = source.project
  sources  = [worker.a, worker.review]
}`, nil, reg)
	require.NoError(t, err)
	err = m.ExecuteDuringPlan()
	require.Error(t, err)
	require.ErrorContains(t, err, `merge "integrate" references multiple distinct source repositories`)
}

func mergeTestActionValue() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"kind":    cty.StringVal("action"),
		"address": cty.StringVal("action.github_pr.open"),
		"type":    cty.StringVal("github_pr"),
		"name":    cty.StringVal("open"),
	})
}

func mergeTestTrapValue() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"kind":    cty.StringVal("trap"),
		"address": cty.StringVal("trap.human.review"),
		"type":    cty.StringVal("human"),
		"name":    cty.StringVal("review"),
	})
}

func mergeTestActionVariables() map[string]cty.Value {
	return map[string]cty.Value{
		"action": cty.ObjectVal(map[string]cty.Value{
			"github_pr": cty.ObjectVal(map[string]cty.Value{
				"open": mergeTestActionValue(),
			}),
		}),
		"trap": cty.ObjectVal(map[string]cty.Value{
			"human": cty.ObjectVal(map[string]cty.Value{
				"review": mergeTestTrapValue(),
			}),
		}),
	}
}

func TestMergeAfterAcceptsActionReferences(t *testing.T) {
	src := `
merge "integrate" {
  upstream = source.repo
  sources  = dynamic_worker.verify
  after    = [action.github_pr.open]
}
`
	m, err := decodeMergeHCL(t, src, mergeTestActionVariables(), nil)
	require.NoError(t, err)

	cfg := m.MergeConfig()
	require.True(t, cfg.After.Type().IsTupleType())
	require.Equal(t, 1, cfg.After.LengthInt())
	elem := cfg.After.Index(cty.NumberIntVal(0))
	require.Equal(t, "action", elem.GetAttr("kind").AsString())
	require.Equal(t, "action.github_pr.open", elem.GetAttr("address").AsString())
	require.True(t, cfg.After.RawEquals(cty.TupleVal([]cty.Value{mergeTestActionValue()})))
}

func TestMergeAfterAcceptsMixedActionAndTrapReferences(t *testing.T) {
	src := `
merge "integrate" {
  upstream = source.repo
  sources  = dynamic_worker.verify
  after    = [action.github_pr.open, trap.human.review]
}
`
	m, err := decodeMergeHCL(t, src, mergeTestActionVariables(), nil)
	require.NoError(t, err)

	cfg := m.MergeConfig()
	require.True(t, cfg.After.Type().IsTupleType())
	require.Equal(t, 2, cfg.After.LengthInt())
	require.True(t, cfg.After.RawEquals(cty.TupleVal([]cty.Value{
		mergeTestActionValue(),
		mergeTestTrapValue(),
	})))
}

func TestMergeAfterOmittedAndEmpty(t *testing.T) {
	base := `
merge "integrate" {
  upstream = source.repo
  sources  = dynamic_worker.verify
%s}
`

	m, err := decodeMergeHCL(t, fmt.Sprintf(base, ""), mergeTestActionVariables(), nil)
	require.NoError(t, err)
	require.Equal(t, cty.NilVal, m.MergeConfig().After)

	m, err = decodeMergeHCL(t, fmt.Sprintf(base, "  after    = null\n"), mergeTestActionVariables(), nil)
	require.NoError(t, err)
	require.Equal(t, cty.NilVal, m.MergeConfig().After)

	for _, expr := range []string{"[]", "tolist([])"} {
		m, err = decodeMergeHCL(t, fmt.Sprintf(base, "  after    = "+expr+"\n"), mergeTestActionVariables(), nil)
		require.NoError(t, err, expr)
		after := m.MergeConfig().After
		require.True(t, after.IsKnown(), expr)
		require.Equal(t, 0, after.LengthInt(), expr)
		require.True(t, after.RawEquals(cty.EmptyTupleVal), expr)
	}
}

func TestMergeAfterRejectsNonList(t *testing.T) {
	src := `
merge "integrate" {
  upstream = source.repo
  sources  = dynamic_worker.verify
  after    = "action.github_pr.open"
}
`
	_, err := decodeMergeHCL(t, src, mergeTestActionVariables(), nil)
	require.ErrorContains(t, err, `merge "integrate" after must be a list or tuple of action or trap block references, got string`)
}

func TestMergeAfterRejectsWrongKind(t *testing.T) {
	src := `
merge "integrate" {
  upstream = source.repo
  sources  = dynamic_worker.verify
  after    = [worker.discover]
}
`
	_, err := decodeMergeHCL(t, src, mergeTestActionVariables(), nil)
	require.ErrorContains(t, err, `merge "integrate" after element 0 must reference an action block`)
	require.ErrorContains(t, err, `"worker"`)
}

func TestMergeAfterRejectsMissingKind(t *testing.T) {
	src := `
merge "integrate" {
  upstream = source.repo
  sources  = dynamic_worker.verify
  after    = [{ address = "action.github_pr.open" }]
}
`
	_, err := decodeMergeHCL(t, src, mergeTestActionVariables(), nil)
	require.ErrorContains(t, err, `merge "integrate" after element 0 must be an action block reference (missing kind)`)
}

func TestMergeAfterRejectsEmptyAddress(t *testing.T) {
	src := `
merge "integrate" {
  upstream = source.repo
  sources  = dynamic_worker.verify
  after    = [{ kind = "action", address = "" }]
}
`
	_, err := decodeMergeHCL(t, src, mergeTestActionVariables(), nil)
	require.ErrorContains(t, err, `merge "integrate" after element 0 reference address must be a non-empty string`)
}

func TestMergeAcceptsSerializedWorkerSources(t *testing.T) {
	src := `
merge "integrate" {
  upstream = serialized_worker.impl
  sources  = [worker.a, serialized_worker.impl]
}
`
	m, err := decodeMergeHCL(t, src, nil, nil)
	require.NoError(t, err)
	cfg := m.MergeConfig()
	require.Equal(t, "https://github.com/example/repo.git", cfg.UpstreamURL)

	unmarked, _ := cfg.Sources.UnmarkDeep()
	require.True(t, unmarked.IsKnown())
	require.Equal(t, 2, unmarked.LengthInt())
}

func TestMergeRejectsMalformedSerializedWorkerSources(t *testing.T) {
	vars := map[string]cty.Value{
		"serialized_worker": cty.ObjectVal(map[string]cty.Value{
			"impl": cty.ObjectVal(map[string]cty.Value{
				"kind": cty.StringVal("serialized_worker"),
			}),
		}),
	}
	src := `
merge "integrate" {
  upstream = source.repo
  sources  = [worker.a, serialized_worker.impl]
}
`
	_, err := decodeMergeHCL(t, src, vars, nil)
	require.Error(t, err)
	require.ErrorContains(t, err, "must reference a serialized_worker block")
}

func TestMergeStrategyAcceptedValues(t *testing.T) {
	cases := []struct {
		name     string
		attr     string
		expected string
	}{
		{name: "default omitted", attr: "", expected: "rebase"},
		{name: "rebase", attr: `  strategy = "rebase"`, expected: "rebase"},
		{name: "merge", attr: `  strategy = "merge"`, expected: "merge"},
		{name: "squash", attr: `  strategy = "squash"`, expected: "squash"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := fmt.Sprintf(`
merge "integrate" {
  upstream = source.repo
  sources  = [worker.a]
%s
}
`, tc.attr)
			m, err := decodeMergeHCL(t, src, nil, nil)
			require.NoError(t, err)
			require.NoError(t, m.ExecuteDuringPlan())
			require.Equal(t, tc.expected, m.MergeConfig().Strategy)
		})
	}
}

func TestMergeStrategyRejectsUnknownValue(t *testing.T) {
	src := `
merge "integrate" {
  upstream = source.repo
  sources  = [worker.a]
  strategy = "fast-forward"
}
`
	_, err := decodeMergeHCL(t, src, nil, nil)
	require.Error(t, err)
	require.ErrorContains(t, err, `strategy must be one of "rebase", "merge", or "squash"`)
}

func TestMergeTolerationsStaticNormalizationAndValidation(t *testing.T) {
	src := `
merge "integrate" {
  upstream    = worker.discover
  sources     = [worker.a, worker.b]
  tolerations = ["merge-node", "gpu", "merge-node"]
}
`
	m, err := decodeMergeHCL(t, src, nil, nil)
	require.NoError(t, err)
	cfg := m.MergeConfig()
	require.Equal(t, []string{"gpu", "merge-node"}, cfg.Tolerations)
	require.Contains(t, cfg.TolerationsExpr, "merge-node")

	invalid := `
merge "integrate" {
  upstream    = worker.discover
  sources     = [worker.a, worker.b]
  tolerations = ["bad taint!"]
}
`
	_, err = decodeMergeHCL(t, invalid, nil, nil)
	require.ErrorContains(t, err, "invalid taint/toleration token")
}

func TestMergeTolerationsDeferUpstreamRuntimeResult(t *testing.T) {
	src := `
merge "integrate" {
  upstream    = worker.discover
  sources     = [worker.a, worker.b]
  tolerations = [worker.a.result]
}
`
	workerWithResult := func(name, url string) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{
			"address":     cty.StringVal("worker." + name),
			"kind":        cty.StringVal("worker"),
			"name":        cty.StringVal(name),
			"url":         cty.StringVal(url),
			"work_branch": cty.UnknownVal(cty.String),
			"commit_sha":  cty.UnknownVal(cty.String),
			"result":      cty.UnknownVal(cty.String),
		})
	}
	m, err := decodeMergeHCL(t, src, map[string]cty.Value{
		"worker": cty.ObjectVal(map[string]cty.Value{
			"discover": workerWithResult("discover", "https://github.com/example/repo.git"),
			"a":        workerWithResult("a", "https://github.com/example/repo.git"),
			"b":        workerWithResult("b", "https://github.com/example/repo.git"),
		}),
	}, nil)
	require.NoError(t, err, "Apply-time unknown merge tolerations must not fail the plan")
	cfg := m.MergeConfig()
	require.Empty(t, cfg.Tolerations)
	require.Contains(t, cfg.TolerationsExpr, "worker.a.result")
}
