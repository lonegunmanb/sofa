package spec

import (
	"fmt"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/zclconf/go-cty/cty"
)

// EvalTolerationsValue decodes a `tolerations` value into a normalized token set.
//
// Plan-time callers pass allowUnknown=true so a value that references an upstream node's
// Apply-time output defers instead of failing; Apply-time callers pass false to require a
// wholly known, valid set. known=false with a nil error means "deferred".
func EvalTolerationsValue(val cty.Value, scope string, allowUnknown bool) (tokens []string, known bool, err error) {
	if val == cty.NilVal {
		return nil, true, nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return nil, true, nil
	}
	if !unmarked.IsKnown() {
		if allowUnknown {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%s tolerations must be wholly known", scope)
	}
	vt := unmarked.Type()
	if !vt.IsListType() && !vt.IsSetType() && !vt.IsTupleType() {
		return nil, false, fmt.Errorf("%s tolerations must be a list of strings", scope)
	}

	out := make([]string, 0, unmarked.LengthInt())
	hasUnknown := false
	for it := unmarked.ElementIterator(); it.Next(); {
		_, rawElem := it.Element()
		elem, _ := rawElem.UnmarkDeep()
		// Null must be checked before the type check: cty.NullVal(cty.String) has a
		// string type but AsString would panic. The unknown check must also precede
		// AsString for the same reason.
		if elem.IsNull() {
			return nil, false, fmt.Errorf("%s tolerations elements must not be null", scope)
		}
		if !elem.IsKnown() {
			if !allowUnknown {
				return nil, false, fmt.Errorf("%s tolerations must be wholly known", scope)
			}
			if !elem.Type().Equals(cty.String) && elem.Type() != cty.DynamicPseudoType {
				return nil, false, fmt.Errorf("%s tolerations elements must be strings", scope)
			}
			hasUnknown = true
			continue
		}
		if !elem.Type().Equals(cty.String) {
			return nil, false, fmt.Errorf("%s tolerations elements must be strings", scope)
		}
		token := elem.AsString()
		if err := model.ValidateTaintToken(token); err != nil {
			return nil, false, fmt.Errorf("%s tolerations: %w", scope, err)
		}
		out = append(out, token)
	}
	if hasUnknown {
		return nil, false, nil
	}
	normalized, err := model.NormalizeTaints(out)
	if err != nil {
		return nil, false, err
	}
	return normalized, true, nil
}
