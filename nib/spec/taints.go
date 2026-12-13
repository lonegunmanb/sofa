package spec

import "github.com/lonegunmanb/sofa/nib/model"

// MaxTaintsPerEntity bounds both a worker's taint set and a task's toleration set.
const MaxTaintsPerEntity = model.MaxTaintsPerEntity

// TaintTokenPattern is the frozen taint/toleration token grammar.
var TaintTokenPattern = model.TaintTokenPattern

// ValidateTaintToken applies the frozen taint/toleration token grammar.
func ValidateTaintToken(raw string) error {
	return model.ValidateTaintToken(raw)
}

// NormalizeTaints validates, dedupes, and sorts a taint/toleration set ascending.
func NormalizeTaints(tokens []string) ([]string, error) {
	return model.NormalizeTaints(tokens)
}

// NormalizeTaintSet is the historical name for NormalizeTaints.
func NormalizeTaintSet(tokens []string) ([]string, error) {
	return model.NormalizeTaints(tokens)
}

// ToleratesAll reports whether taskTolerations is a superset of (or equal to) workerTaints.
// An untainted worker (len(workerTaints) == 0) is always schedulable.
func ToleratesAll(taskTolerations, workerTaints []string) bool {
	return model.ToleratesAll(taskTolerations, workerTaints)
}
