package gotool

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/tool/gotool instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import gotool "github.com/lonegunmanb/sofa/nib/tool/gotool"

type Analysis = gotool.Analysis

var Analyze = gotool.Analyze

var AnalyzeWithDependencies = gotool.AnalyzeWithDependencies

var ValidateDependency = gotool.ValidateDependency
