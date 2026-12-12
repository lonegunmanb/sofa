package spec

import (
	"fmt"
	"regexp"
	"sort"

	"github.com/zclconf/go-cty/cty"
)

// MaxTaintsPerEntity bounds both a worker's taint set and a task's toleration set.
const MaxTaintsPerEntity = 64

// TaintTokenPattern is the frozen taint/toleration token grammar: an alphanumeric
// leading character followed by up to 127 alphanumerics or `.`, `_`, `:`, `/`, `-`.
var TaintTokenPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

// ValidateTaintToken applies the frozen taint/toleration token grammar.
func ValidateTaintToken(raw string) error {
	if raw == "" {
		return fmt.Errorf("taint/toleration token must not be empty")
	}
	if len(raw) > 128 {
		return fmt.Errorf("taint/toleration token %q exceeds 128 characters", raw)
	}
	if !TaintTokenPattern.MatchString(raw) {
		return fmt.Errorf("invalid taint/toleration token %q: must match %s", raw, TaintTokenPattern.String())
	}
	return nil
}

// NormalizeTaintSet validates, dedupes, and sorts a taint/toleration set ascending.
func NormalizeTaintSet(tokens []string) ([]string, error) {
	if len(tokens) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(tokens))
	for _, tok := range tokens {
		if err := ValidateTaintToken(tok); err != nil {
			return nil, err
		}
		seen[tok] = struct{}{}
	}
	if len(seen) > MaxTaintsPerEntity {
		return nil, fmt.Errorf(
			"taint/toleration set size %d exceeds maximum of %d entries",
			len(seen),
			MaxTaintsPerEntity,
		)
	}
	out := make([]string, 0, len(seen))
	for tok := range seen {
		out = append(out, tok)
	}
	sort.Strings(out)
	return out, nil
}

// ToleratesAll reports whether taskTolerations is a superset of (or equal to) workerTaints.
// An untainted worker (len(workerTaints) == 0) is always schedulable.
func ToleratesAll(taskTolerations, workerTaints []string) bool {
	if len(workerTaints) == 0 {
		return true
	}
	if len(taskTolerations) < len(workerTaints) {
		return false
	}
	allowed := make(map[string]struct{}, len(taskTolerations))
	for _, t := range taskTolerations {
		allowed[t] = struct{}{}
	}
	for _, required := range workerTaints {
		if _, ok := allowed[required]; !ok {
			return false
		}
	}
	return true
}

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
		if err := ValidateTaintToken(token); err != nil {
			return nil, false, fmt.Errorf("%s tolerations: %w", scope, err)
		}
		out = append(out, token)
	}
	if hasUnknown {
		return nil, false, nil
	}
	normalized, err := NormalizeTaintSet(out)
	if err != nil {
		return nil, false, err
	}
	return normalized, true, nil
}
