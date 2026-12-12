package spec

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/tool/spec instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import spec "github.com/lonegunmanb/sofa/nib/tool/spec"

type Constraint = spec.Constraint

type ExternalToolBlock = spec.ExternalToolBlock

type ExternalToolConfig = spec.ExternalToolConfig

type GoToolBlock = spec.GoToolBlock

type GoToolConfig = spec.GoToolConfig

var JSONSchema = spec.JSONSchema

var NewConstraint = spec.NewConstraint

var NewConstraintWithDefaults = spec.NewConstraintWithDefaults
