// Package nibboundary implements a golang.org/x/tools/go/analysis analyzer that
// enforces the one-way dependency boundary for the nib substrate packages:
//
//   - Any package under github.com/lonegunmanb/sofa/nib (including subpackages,
//     nib/internal/..., and external _test packages) MUST NOT import
//     sofa-private packages under internal/, cmd/, or tools/.
//
// This guarantees nib/ remains cleanly extractable into a standalone Go module
// and directly importable by downstream projects such as r42.
package nibboundary

import (
	"go/types"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

const (
	modulePrefix = "github.com/lonegunmanb/sofa/"
	msgNIB001    = "[NIB001] nib package must not import sofa-private package %q | FIX: move shared types/helpers into nib/ or inject sofa-specific behavior via an interface."
)

// Analyzer reports NIB001 violations when any nib/... package imports a
// sofa-private package (internal/..., cmd/..., or tools/...).
var Analyzer = &analysis.Analyzer{
	Name: "nibboundary",
	Doc:  "checks that nib/... packages never import sofa/internal/..., sofa/cmd/..., or sofa/tools/... (NIB001)",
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
			if isForbiddenImport(importPath) {
				pass.Reportf(spec.Pos(), msgNIB001, importPath)
			}
		}
	}
	return nil, nil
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
// nib/internal/...) and pkg/... are explicitly allowed.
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
