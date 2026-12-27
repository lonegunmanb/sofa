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
	"go/token"
	"go/types"
	"path/filepath"
	"regexp"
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
	msgNIB004    = "[NIB004] nib/session must remain sofa-QC-domain agnostic: forbidden %s %q | FIX: move sofa QC/negotiation policy to internal/session and inject it through SessionPolicy, LockedPhasePolicy, HandoffPolicy, or ExemptProtocolTools."
)

type domainLeakRule struct {
	name string
	re   *regexp.Regexp
}

var nibSessionDomainLeakRules = []domainLeakRule{
	{name: "sofa QC tool namespace", re: regexp.MustCompile(`(?i)sofa_qc`)},
	{name: "sofa arbitration tool namespace", re: regexp.MustCompile(`(?i)sofa_arbitrator`)},
	{name: "expert role literal", re: regexp.MustCompile(`(?i)^expert[12]$`)},
	{name: "negotiation domain identifier", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:negotiation[_-]?(?:tool|phase|round|state|gate|lock|policy|role|mode|budget|ledger|reason|only)|(?:hosttool|sofa|qc|worker)[_-]?negotiation|set[_-]?negotiation[_-]?only)`)},
	{name: "QC handoff symbol", re: regexp.MustCompile(`(?i)qchandoff`)},
	{name: "QC list-issues symbol", re: regexp.MustCompile(`(?i)qclist`)},
	{name: "QC completed outcome", re: regexp.MustCompile(`(?i)(outcomeqc|qc_completed|qccompleted)`)},
	{name: "QC canonical path symbol", re: regexp.MustCompile(`(?i)(qccanonical|canonicalqc|qcpath|resolveqcpath)`)},
	{name: "QC role helper", re: regexp.MustCompile(`(?i)(isreadonlyqc|isqchandoffrole|isqc)`)},
	{name: "QC boolean flag", re: regexp.MustCompile(`\bIsQC\b`)},
	{name: "QC namespace token", re: regexp.MustCompile(`(?i)sofa_qc_|/qc/|_qc_`)},
	{name: "QC-prefixed identifier", re: regexp.MustCompile(`(?i)\bqc[a-z0-9_]`)},
	{name: "standalone QC token", re: regexp.MustCompile(`(?i)\bqc\b`)},
	{name: "embedded QC identifier", re: regexp.MustCompile(`(?i)[a-z0-9]qc[a-z0-9]`)},
}

// Analyzer reports NIB001 violations when any nib/... package imports a
// sofa-private package (internal/..., cmd/..., or tools/...).
var Analyzer = &analysis.Analyzer{
	Name: "nibboundary",
	Doc:  "checks that nib/... packages never import sofa/internal/..., sofa/cmd/..., sofa/tools/... (NIB001), outer sofa non-nib packages such as sofa/pkg/... (NIB003), or HCL/DAG packages (NIB002), and that nib/... production files do not leak sofa-specific domain strings (SOFA_* env prefixes, sofa.* topics, sofa/ refs, /.sofa/ mount paths) or exported Sofa-branded identifiers (NIB004)",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	return runWithAllowlist(pass, defaultNIB004Allowlist())
}

func runWithAllowlist(pass *analysis.Pass, allowlist map[string]struct{}) (any, error) {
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
	reportNibSessionDomainLeakage(pass)
	reportNIB004DomainLeakage(pass, allowlist)
	return nil, nil
}

func reportNibSessionDomainLeakage(pass *analysis.Pass) {
	if !isNibSessionPkg(pass.Pkg) {
		return
	}
	for _, file := range pass.Files {
		if strings.HasSuffix(pass.Fset.Position(file.Pos()).Filename, "_test.go") {
			continue
		}
		scanNibSessionDomainFile(pass, file)
	}
}

func scanNibSessionDomainFile(pass *analysis.Pass, file *ast.File) {
	for _, group := range file.Comments {
		reportDomainLeakValue(pass, group.Pos(), "comment", group.Text())
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch typed := node.(type) {
		case *ast.Ident:
			reportDomainLeakValue(pass, typed.NamePos, "identifier", typed.Name)
		case *ast.BasicLit:
			if typed.Kind != token.STRING {
				return true
			}
			value := typed.Value
			if unquoted, err := strconv.Unquote(typed.Value); err == nil {
				value = unquoted
			}
			reportDomainLeakValue(pass, typed.ValuePos, "string literal", value)
		}
		return true
	})
}

func reportDomainLeakValue(pass *analysis.Pass, pos token.Pos, kind, value string) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return
	}
	for _, rule := range nibSessionDomainLeakRules {
		if !rule.re.MatchString(trimmed) {
			continue
		}
		pass.Reportf(pos, msgNIB004, kind, rule.name)
		return
	}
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
	rel := nibRelativePath(pkg)
	return rel == "nib" || strings.HasPrefix(rel, "nib/")
}

func isNibSessionPkg(pkg *types.Package) bool {
	rel := nibRelativePath(pkg)
	return rel == "nib/session" || strings.HasPrefix(rel, "nib/session/")
}

func nibRelativePath(pkg *types.Package) string {
	if pkg == nil {
		return ""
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
	return strings.TrimSuffix(rel, "_test")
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
