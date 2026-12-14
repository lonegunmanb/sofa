package run

import (
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/zclconf/go-cty/cty"
)

// collectSensitiveVarValues returns every string leaf of the compiled `var` object that carries the
// sensitive mark. Values are returned unmarked so the worker redactor can match raw secrets.
func collectSensitiveVarValues(planned *plan.Plan) []string {
	if planned == nil {
		return nil
	}
	variables, ok := planned.Context()["var"]
	if !ok {
		return nil
	}
	return collectSensitiveCTYStrings(variables)
}

// collectSensitiveCTYStrings walks objects, maps, lists, sets and tuples and gathers string leaves
// that are deeply marked sensitive, either directly or through an ancestor mark.
func collectSensitiveCTYStrings(value cty.Value) []string {
	return collectSensitiveLeaves(value, false)
}

func collectSensitiveLeaves(value cty.Value, inherited bool) []string {
	if !value.IsKnown() || value.IsNull() {
		return nil
	}
	// Only a mark on this value propagates to its children: HasMarkDeep also reports true for
	// unmarked ancestors of a marked leaf, which would leak unmarked siblings.
	sensitive := inherited || value.HasMark(golden.SensitiveMark)
	level := value
	if level.IsMarked() {
		// Unmark this level only, so children keep their own marks.
		level, _ = level.Unmark()
	}
	if !level.IsKnown() || level.IsNull() {
		return nil
	}

	valueType := level.Type()
	switch {
	case valueType == cty.String:
		if !sensitive {
			return nil
		}
		text := level.AsString()
		if text == "" {
			return nil
		}
		return []string{text}
	case valueType.IsObjectType(), valueType.IsMapType(), valueType.IsListType(),
		valueType.IsSetType(), valueType.IsTupleType():
		var values []string
		for iterator := level.ElementIterator(); iterator.Next(); {
			_, element := iterator.Element()
			values = append(values, collectSensitiveLeaves(element, sensitive)...)
		}
		return values
	default:
		return nil
	}
}
