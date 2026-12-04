package run

import (
	"testing"

	corespec "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/stretchr/testify/assert"
	"github.com/zclconf/go-cty/cty"
)

// TestCollectSensitiveCTYStringsFromPlanSnapshot proves the run actor forwards only the deeply
// marked string leaves of the compiled `var` object, unmarked, so the worker can redact them.
func TestCollectSensitiveCTYStringsFromPlanSnapshot(t *testing.T) {
	varVal := cty.ObjectVal(map[string]cty.Value{
		"plain":         cty.StringVal("plain-value"),
		"secret":        corespec.MarkSensitive(cty.StringVal("sk-live-secret")),
		"secret_number": corespec.MarkSensitive(cty.NumberIntVal(42)),
		"secret_list": corespec.MarkSensitive(cty.ListVal([]cty.Value{
			cty.StringVal("hidden-a"),
			cty.StringVal("hidden-b"),
		})),
		"secret_object": corespec.MarkSensitive(cty.ObjectVal(map[string]cty.Value{
			"nested_token": cty.StringVal("nested-secret"),
		})),
		"secret_map": corespec.MarkSensitive(cty.MapVal(map[string]cty.Value{
			"k": cty.StringVal("map-secret"),
		})),
		"null_secret":  corespec.MarkSensitive(cty.NullVal(cty.String)),
		"empty_secret": corespec.MarkSensitive(cty.StringVal("")),
		"unmarked_obj": cty.ObjectVal(map[string]cty.Value{
			"inner": cty.StringVal("public-value"),
		}),
	})

	got := collectSensitiveCTYStrings(varVal)

	assert.ElementsMatch(t,
		[]string{"sk-live-secret", "hidden-a", "hidden-b", "nested-secret", "map-secret"},
		got)
	assert.NotContains(t, got, "plain-value")
	assert.NotContains(t, got, "public-value")
}

// TestCollectSensitiveVarValuesWithoutVarsIsEmpty keeps plans authored without input variables safe.
func TestCollectSensitiveVarValuesWithoutVarsIsEmpty(t *testing.T) {
	assert.Empty(t, collectSensitiveVarValues(nil))
}

// TestCollectSensitiveCTYStringsHandlesMarksAndUnknowns guards the recursion contract: deep marks
// must be detected before UnmarkDeep, and null leaves must be skipped.
func TestCollectSensitiveCTYStringsHandlesMarksAndUnknowns(t *testing.T) {
	marked := cty.ObjectVal(map[string]cty.Value{
		"token": corespec.MarkSensitive(cty.StringVal("abc")),
	})
	assert.True(t, corespec.IsSensitive(marked))

	value := cty.ObjectVal(map[string]cty.Value{
		"known":  corespec.MarkSensitive(cty.StringVal("keep-me")),
		"null":   corespec.MarkSensitive(cty.NullVal(cty.String)),
		"object": marked,
	})
	assert.ElementsMatch(t, []string{"keep-me", "abc"}, collectSensitiveCTYStrings(value))

	assert.Empty(t, collectSensitiveCTYStrings(cty.NilVal))
	assert.Empty(t, collectSensitiveCTYStrings(cty.NullVal(cty.String)))
}
