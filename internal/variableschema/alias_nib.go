package variableschema

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/variableschema instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import variableschema "github.com/lonegunmanb/sofa/nib/variableschema"

type Document = variableschema.Document

var FormatText = variableschema.FormatText

var Inspect = variableschema.Inspect

var Marshal = variableschema.Marshal

type Variable = variableschema.Variable

const Version = variableschema.Version
