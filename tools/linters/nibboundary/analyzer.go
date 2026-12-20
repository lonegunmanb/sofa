// Package nibboundary implements a golang.org/x/tools/go/analysis analyzer that
// enforces the one-way dependency boundary for the nib substrate packages:
//
//   - Any package under github.com/lonegunmanb/sofa/nib (including subpackages,
//     nib/internal/..., and external _test packages) MUST NOT import
//     sofa-private packages under internal/, cmd/, or tools/.
//
//   - Any package under github.com/lonegunmanb/sofa/nib MUST NOT import any
//     package in the sofa module outside nib/ (including sofa/pkg/...) so the
//     substrate is physically extractable as a standalone module.
//
//   - Any package under github.com/lonegunmanb/sofa/nib MUST NOT import the
//     HCL/DAG toolchain (golden, hashicorp/hcl, zclconf/go-cty) so the
//     substrate stays a pure Go worker runtime.
//
// This guarantees nib/ remains cleanly extractable into a standalone Go module
// and directly importable by downstream projects such as r42.
package nibboundary

import (
	"go/ast"
	"go/types"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

const (
	modulePath   = "github.com/lonegunmanb/sofa"
	modulePrefix = "github.com/lonegunmanb/sofa/"
	msgNIB001    = "[NIB001] nib package must not import sofa-private package %q | FIX: move shared types/helpers into nib/ or inject sofa-specific behavior via an interface."
	msgNIB002    = "[NIB002] nib package must remain HCL/DAG-agnostic and must not import %q | FIX: move HCL/cty schema or evaluation logic to sofa/internal/ and pass pure Go DTOs or json.RawMessage into nib/."
	msgNIB003    = "[NIB003] nib package must be standalone and must not import non-nib sofa package %q | FIX: move shared types/helpers into nib/ (including nib/pkg/...); nib/ may only import packages under github.com/lonegunmanb/sofa/nib/."
)

// Analyzer reports NIB001 violations when any nib/... package imports a
// sofa-private package (internal/..., cmd/..., or tools/...).
var Analyzer = &analysis.Analyzer{
	Name: "nibboundary",
	Doc:  "checks that nib/... packages never import sofa/internal/..., sofa/cmd/..., sofa/tools/... (NIB001), outer sofa non-nib packages such as sofa/pkg/... (NIB003), or HCL/DAG packages (NIB002)",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	if !isTargetNibPkg(pass.Pkg) {
		return nil, nil
	}
	for _, file := range pass.Files {
		for _, spec := range file.Imports {
			importPath, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				continue
			}
			reportImport(pass, spec, importPath)
		}
	}
	return nil, nil
}

// reportImport applies each boundary rule independently so a file that mixes
// sofa-private and HCL/DAG imports receives one diagnostic per violation.
func reportImport(pass *analysis.Pass, spec *ast.ImportSpec, importPath string) {
	if isForbiddenImport(importPath) {
		pass.Reportf(spec.Pos(), msgNIB001, importPath)
		return
	}
	if isOuterSofaImport(importPath) {
		pass.Reportf(spec.Pos(), msgNIB003, importPath)
		return
	}
	if isHCLDAGImport(importPath) {
		pass.Reportf(spec.Pos(), msgNIB002, importPath)
	}
}

// isTargetNibPkg reports whether pkg lives under the top-level nib/ tree.
// External test packages (e.g. "github.com/lonegunmanb/sofa/nib/blob_test" or
// "github.com/lonegunmanb/sofa/nib_test") are included because nib tests must
// also stay decoupled from sofa/internal/... for future repo extraction.
func isTargetNibPkg(pkg *types.Package) bool {
	if pkg == nil {
		return false
	}
	p := filepath.ToSlash(pkg.Path())
	rel, ok := strings.CutPrefix(p, modulePrefix)
	if !ok {
		// Support GOPATH-style analysistest fixtures such as "sofa/nib/..." or "nib/...".
		if trimmed, hasSofa := strings.CutPrefix(p, "sofa/"); hasSofa {
			rel = trimmed
		} else {
			rel = p
		}
	}
	rel = strings.TrimSuffix(rel, "_test")
	return rel == "nib" || strings.HasPrefix(rel, "nib/")
}

var forbiddenRoots = []string{
	"internal",
	"cmd",
	"tools",
}

// isForbiddenImport reports whether importPath points to a sofa-private root
// (internal/..., cmd/..., or tools/...). Imports under nib/ (including
// nib/internal/...) are allowed here and evaluated by the outer-sofa and
// HCL/DAG rules separately.
func isForbiddenImport(importPath string) bool {
	p := filepath.ToSlash(importPath)
	rel, ok := strings.CutPrefix(p, modulePrefix)
	if !ok {
		trimmed, hasSofa := strings.CutPrefix(p, "sofa/")
		if !hasSofa {
			return false
		}
		rel = trimmed
	}
	for _, root := range forbiddenRoots {
		if rel == root || strings.HasPrefix(rel, root+"/") {
			return true
		}
	}
	return false
}

// isOuterSofaImport reports whether importPath resolves to a package in the
// sofa module that is NOT under nib/. This locks the [NIB003] standalone
// extraction boundary: nib/... may only import github.com/lonegunmanb/sofa/nib/...
// within its own module, never sofa/pkg/... or the bare module root. External
// modules such as github.com/lonegunmanb/nib/sdk/go are not part of sofa and
// remain allowed.
func isOuterSofaImport(importPath string) bool {
	p := filepath.ToSlash(importPath)
	if p == modulePath || p == "sofa" {
		return true
	}
	rel, ok := strings.CutPrefix(p, modulePrefix)
	if !ok {
		trimmed, hasSofa := strings.CutPrefix(p, "sofa/")
		if !hasSofa {
			return false
		}
		rel = trimmed
	}
	return rel != "nib" && !strings.HasPrefix(rel, "nib/")
}

// hclDAGRoots are the HCL/DAG toolchain roots that must never appear inside
// nib/. Matching is anchored on path boundaries so modules such as
// "github.com/hashicorp/hclog" are not mistaken for "github.com/hashicorp/hcl".
var hclDAGRoots = []string{
	"github.com/lonegunmanb/golden",
	"github.com/hashicorp/hcl",
	"github.com/zclconf/go-cty",
}

// isHCLDAGImport reports whether importPath is the HCL/DAG root itself or one of
// its subpackages.
func isHCLDAGImport(importPath string) bool {
	p := filepath.ToSlash(importPath)
	for _, root := range hclDAGRoots {
		if p == root || strings.HasPrefix(p, root+"/") {
			return true
		}
	}
	return false
}
