// Package spec keeps the software-engineering Git branch primitives that stay in
// sofa and re-exports the domain-agnostic HCL validation primitives that moved to
// the nib substrate.
//
// Deprecated: every re-exported symbol below is a real Go type alias or a plain
// constant / variable / function forward to
// github.com/lonegunmanb/sofa/nib/spec. New code must import nib/spec directly;
// slice 191 deletes these re-exports. BranchRef / UpstreamSpec and their helpers
// are sofa-specific and remain declared in this package.
package spec

import (
	nibspec "github.com/lonegunmanb/sofa/nib/spec"

	"github.com/zclconf/go-cty/cty"
)

// MaxTaintsPerEntity bounds both a worker's taint set and a task's toleration set.
const MaxTaintsPerEntity = nibspec.MaxTaintsPerEntity

// TaintTokenPattern is the frozen taint/toleration token grammar.
var TaintTokenPattern = nibspec.TaintTokenPattern

type (
	// Condition is a saved HCL assertion evaluated against explicit variable bindings.
	Condition = nibspec.Condition
	// Issue describes a structured validation failure returned by a tool invocation.
	Issue = nibspec.Issue
	// ToolResponse is the standard typed envelope returned by Go tool invocations.
	ToolResponse[T any] = nibspec.ToolResponse[T]
)

// MarkSensitive marks a value using golden's canonical sensitivity marker.
func MarkSensitive(value cty.Value) cty.Value {
	return nibspec.MarkSensitive(value)
}

// IsSensitive reports whether a value or any nested value uses golden's
// canonical sensitivity marker.
func IsSensitive(value cty.Value) bool {
	return nibspec.IsSensitive(value)
}

// ValidateType rejects types that cannot provide a deterministic sofa contract:
// absent types, dynamic pseudo-types, and capsule types.
func ValidateType(valueType cty.Type) error {
	return nibspec.ValidateType(valueType)
}

// ValidateTaintToken applies the frozen taint/toleration token grammar.
func ValidateTaintToken(raw string) error {
	return nibspec.ValidateTaintToken(raw)
}

// NormalizeTaintSet validates, dedupes, and sorts a taint/toleration set ascending.
func NormalizeTaintSet(tokens []string) ([]string, error) {
	return nibspec.NormalizeTaintSet(tokens)
}

// ToleratesAll reports whether taskTolerations is a superset of (or equal to)
// workerTaints.
func ToleratesAll(taskTolerations, workerTaints []string) bool {
	return nibspec.ToleratesAll(taskTolerations, workerTaints)
}

// EvalTolerationsValue decodes a `tolerations` value into a normalized token set.
func EvalTolerationsValue(val cty.Value, scope string, allowUnknown bool) (tokens []string, known bool, err error) {
	return nibspec.EvalTolerationsValue(val, scope, allowUnknown)
}
