package run

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestLookupMergeMaxReworksBackwardCompatibilityAndResolvedCount(t *testing.T) {
	workerSource := func(name string) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{
			"address":     cty.StringVal("worker." + name),
			"kind":        cty.StringVal("worker"),
			"name":        cty.StringVal(name),
			"work_branch": cty.UnknownVal(cty.String),
			"commit_sha":  cty.UnknownVal(cty.String),
		})
	}
	buildPlan := func(config cty.Value) *plan.Plan {
		p, err := plan.New(plan.Args{Nodes: []plan.NodeSpec{{
			Address:          "merge.integrate",
			CanonicalAddress: "merge.integrate",
			Kind:             "merge",
			Config:           config,
		}}})
		require.NoError(t, err)
		return p
	}

	threeSources := cty.TupleVal([]cty.Value{workerSource("a"), workerSource("b"), workerSource("c")})
	archived := buildPlan(cty.ObjectVal(map[string]cty.Value{
		"sources": threeSources,
	}))
	assert.Equal(t, 3, lookupMergeMaxReworks(archived, "merge.integrate"), "archived plan omitting max_reworks derives planned branch count")

	noCount := buildPlan(cty.EmptyObjectVal)
	assert.Equal(t, 2, lookupMergeMaxReworks(noCount, "merge.integrate"), "fallback is 2 when no branch count is available")

	omittedDynamic := buildPlan(cty.ObjectVal(map[string]cty.Value{
		"sources":         cty.UnknownVal(cty.DynamicPseudoType),
		"max_reworks":     cty.NumberIntVal(2),
		"max_reworks_set": cty.BoolVal(false),
	}))
	assert.Equal(t, 2, lookupMergeMaxReworks(omittedDynamic, "merge.integrate"))
	rec := &nodeStateRecord{SourcesKnown: true, ExpectedSources: []string{"a", "b", "c", "d"}}
	assert.Equal(t, 4, effectiveMergeMaxReworks(omittedDynamic, "merge.integrate", rec), "resolved branch count wins over fallback for omitted max_reworks")
	stale := &nodeStateRecord{SourcesKnown: true, ExpectedSources: []string{"a", "b", "c", "d"}, MergeMaxReworksSet: true, MergeMaxReworks: 2}
	assert.Equal(t, 4, effectiveMergeMaxReworks(omittedDynamic, "merge.integrate", stale), "resolved branch count wins over stale omitted default")

	for _, explicit := range []int{0, 1} {
		p := buildPlan(cty.ObjectVal(map[string]cty.Value{
			"sources":         threeSources,
			"max_reworks":     cty.NumberIntVal(int64(explicit)),
			"max_reworks_set": cty.BoolVal(true),
		}))
		assert.Equal(t, explicit, lookupMergeMaxReworks(p, "merge.integrate"))
		assert.Equal(t, explicit, effectiveMergeMaxReworks(p, "merge.integrate", rec))
	}

	for _, legacy := range []int{0, 1, 2} {
		p := buildPlan(cty.ObjectVal(map[string]cty.Value{
			"sources":     threeSources,
			"max_reworks": cty.NumberIntVal(int64(legacy)),
		}))
		assert.Equal(t, legacy, lookupMergeMaxReworks(p, "merge.integrate"), "legacy numeric max_reworks %d without max_reworks_set is authoritative", legacy)
		assert.Equal(t, legacy, effectiveMergeMaxReworks(p, "merge.integrate", rec), "legacy numeric max_reworks %d must not be replaced by len(expected sources)", legacy)
	}

	streaming := &nodeStateRecord{SourcesKnown: false, MergeMaxReworksSet: true, MergeMaxReworks: 2}
	streamingPlan := buildPlan(cty.ObjectVal(map[string]cty.Value{
		"sources":         threeSources,
		"max_reworks":     cty.NumberIntVal(3),
		"max_reworks_set": cty.BoolVal(false),
	}))
	assert.Equal(t, 3, effectiveMergeMaxReworks(streamingPlan, "merge.integrate", streaming), "known planned cardinality must win during streaming even with stale fallback state")
}

func TestMaterializeMergeConfigOmittedOverrideClearsExplicitLimitWhileStreaming(t *testing.T) {
	base := MergePolicy{
		Name:             "integrate",
		MaxReworks:       0,
		MaxReworksSet:    true,
		BranchCount:      3,
		BranchCountKnown: true,
	}
	override := MergePolicy{
		Name:             "integrate",
		MaxReworks:       2,
		MaxReworksSet:    false,
		BranchCount:      3,
		BranchCountKnown: true,
	}
	got := materializeMergeConfig(base, override)
	assert.Equal(t, 3, got.MaxReworks, "null/omitted override must replace the old explicit limit with the known branch-count default")
	assert.False(t, got.MaxReworksSet, "null/omitted override must clear the explicit marker even while sources are unpublished")

	explicitOverride := MergePolicy{
		Name:          "integrate",
		MaxReworks:    0,
		MaxReworksSet: true,
	}
	gotExplicit := materializeMergeConfig(base, explicitOverride)
	assert.Equal(t, 0, gotExplicit.MaxReworks)
	assert.True(t, gotExplicit.MaxReworksSet)

	unknownCardinality := materializeMergeConfig(
		MergePolicy{Name: "integrate", MaxReworks: 0, MaxReworksSet: true},
		MergePolicy{Name: "integrate", MaxReworks: 2},
	)
	assert.Equal(t, 2, unknownCardinality.MaxReworks, "fallback 2 only when cardinality is genuinely unavailable")
	assert.False(t, unknownCardinality.MaxReworksSet)
}
