// Package gotool is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain function
// forward to github.com/lonegunmanb/sofa/nib/tool/gotool. New code must import
// nib/tool/gotool directly; slice 191 deletes this package.
package gotool

import nibgotool "github.com/lonegunmanb/sofa/nib/tool/gotool"

// Analysis captures the Plan-time cty contract derived from an inline Go tool.
type Analysis = nibgotool.Analysis

// Analyze performs pure offline AST analysis on inline Go tool source without dependencies.
func Analyze(source string) (Analysis, error) {
	return nibgotool.Analyze(source)
}

// AnalyzeWithDependencies performs pure offline AST analysis on inline Go tool source and dependencies.
func AnalyzeWithDependencies(source string, dependencies []string) (Analysis, error) {
	return nibgotool.AnalyzeWithDependencies(source, dependencies)
}

// ValidateDependency validates a Go module@version declaration offline.
func ValidateDependency(dependency string) error {
	return nibgotool.ValidateDependency(dependency)
}
