// Package spec is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain function
// forward to github.com/lonegunmanb/sofa/nib/tool/spec. New code must import
// nib/tool/spec directly; slice 191 deletes this package.
package spec

import (
	"github.com/hashicorp/hcl/v2/ext/typeexpr"
	nibspec "github.com/lonegunmanb/sofa/nib/tool/spec"
	"github.com/zclconf/go-cty/cty"
)

// Constraint pairs a concrete cty.Type with optional HCL attribute defaults.
type Constraint = nibspec.Constraint

// GoToolConfig is a deep-copied snapshot of a planned GoToolBlock.
type GoToolConfig = nibspec.GoToolConfig

// ExternalToolConfig is a deep-copied snapshot of a planned ExternalToolBlock.
type ExternalToolConfig = nibspec.ExternalToolConfig

// GoToolBlock represents an inline Go tool block (`go_tool "<name>"`).
type GoToolBlock = nibspec.GoToolBlock

// ExternalToolBlock represents an external JSON-protocol tool block (`external_tool "<name>"`).
type ExternalToolBlock = nibspec.ExternalToolBlock

// NewConstraint builds a Constraint without attribute defaults.
func NewConstraint(typeValue cty.Type) Constraint {
	return nibspec.NewConstraint(typeValue)
}

// NewConstraintWithDefaults builds a Constraint with HCL optional() defaults.
func NewConstraintWithDefaults(typeValue cty.Type, defaults *typeexpr.Defaults) Constraint {
	return nibspec.NewConstraintWithDefaults(typeValue, defaults)
}

// JSONSchema converts a validated cty.Type into a JSON Schema representation.
func JSONSchema(typeValue cty.Type) (map[string]any, error) {
	return nibspec.JSONSchema(typeValue)
}
