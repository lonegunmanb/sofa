package nibboundary_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"

	"github.com/lonegunmanb/sofa/tools/linters/nibboundary"
)

type fakeImporter struct{}

func (fakeImporter) Import(path string) (*types.Package, error) {
	return types.NewPackage(path, "fake"), nil
}

func runOnSource(t *testing.T, pkgPath, src string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", src, 0)
	if err != nil {
		t.Fatalf("parse source: %v", err)
	}
	pkgName := file.Name.Name
	pkg := types.NewPackage(pkgPath, pkgName)
	info := &types.Info{
		Types: make(map[ast.Expr]types.TypeAndValue),
		Defs:  make(map[*ast.Ident]types.Object),
		Uses:  make(map[*ast.Ident]types.Object),
	}
	cfg := types.Config{Importer: fakeImporter{}}
	if _, err := cfg.Check(pkgPath, fset, []*ast.File{file}, info); err != nil {
		t.Fatalf("type-check %s: %v", pkgPath, err)
	}

	var diags []string
	pass := &analysis.Pass{
		Analyzer:  nibboundary.Analyzer,
		Fset:      fset,
		Files:     []*ast.File{file},
		Pkg:       pkg,
		TypesInfo: info,
		Report: func(d analysis.Diagnostic) {
			diags = append(diags, d.Message)
		},
	}
	if _, err := nibboundary.Analyzer.Run(pass); err != nil {
		t.Fatalf("analyzer run failed: %v", err)
	}
	return diags
}

func TestNibBoundary_RejectsForbiddenImports(t *testing.T) {
	cases := []struct {
		name       string
		pkgPath    string
		pkgName    string
		importPath string
	}{
		{
			name:       "root nib imports sofa internal",
			pkgPath:    "github.com/lonegunmanb/sofa/nib",
			pkgName:    "nib",
			importPath: "github.com/lonegunmanb/sofa/internal/git",
		},
		{
			name:       "subpackage imports sofa internal",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/actor/node",
			pkgName:    "node",
			importPath: "github.com/lonegunmanb/sofa/internal/actor/merge",
		},
		{
			name:       "external test package in nib imports sofa internal",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/actor/node_test",
			pkgName:    "node_test",
			importPath: "github.com/lonegunmanb/sofa/internal/worker/runner",
		},
		{
			name:       "root nib_test imports sofa internal",
			pkgPath:    "github.com/lonegunmanb/sofa/nib_test",
			pkgName:    "nib_test",
			importPath: "github.com/lonegunmanb/sofa/internal/plan",
		},
		{
			name:       "nib imports sofa cmd",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/server",
			pkgName:    "server",
			importPath: "github.com/lonegunmanb/sofa/cmd/sofa",
		},
		{
			name:       "nib imports sofa tools",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/actorrt",
			pkgName:    "actorrt",
			importPath: "github.com/lonegunmanb/sofa/tools/linters/hookspurity",
		},
		{
			name:       "nib/internal subpackage imports sofa internal",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/internal/helper",
			pkgName:    "helper",
			importPath: "github.com/lonegunmanb/sofa/internal/blob",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := fmt.Sprintf("package %s\n\nimport _ %q\n", tc.pkgName, tc.importPath)
			diags := runOnSource(t, tc.pkgPath, src)
			if len(diags) != 1 {
				t.Fatalf("expected 1 diagnostic, got %d: %v", len(diags), diags)
			}
			if !strings.Contains(diags[0], "[NIB001]") || !strings.Contains(diags[0], tc.importPath) {
				t.Fatalf("unexpected diagnostic: %s", diags[0])
			}
		})
	}
}

func TestNibBoundary_AllowsValidImportsAndIgnoresNonNibPackages(t *testing.T) {
	cases := []struct {
		name       string
		pkgPath    string
		pkgName    string
		importPath string
	}{
		{
			name:       "nib imports sibling nib package",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/actor/node",
			pkgName:    "node",
			importPath: "github.com/lonegunmanb/sofa/nib/blob",
		},
		{
			name:       "nib imports nib/internal package",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/actor/node",
			pkgName:    "node",
			importPath: "github.com/lonegunmanb/sofa/nib/internal/wire",
		},
		{
			name:       "nib imports public pkg package",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/harness",
			pkgName:    "harness",
			importPath: "github.com/lonegunmanb/sofa/pkg/harnessplugin",
		},
		{
			name:       "nib imports stdlib",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/blob",
			pkgName:    "blob",
			importPath: "context",
		},
		{
			name:       "nib imports third-party module",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/daprhost",
			pkgName:    "daprhost",
			importPath: "github.com/dapr/go-sdk/actor",
		},
		{
			name:       "sofa internal package importing sofa internal is ignored",
			pkgPath:    "github.com/lonegunmanb/sofa/internal/actor/run",
			pkgName:    "run",
			importPath: "github.com/lonegunmanb/sofa/internal/git",
		},
		{
			name:       "sofa internal package named nib is not treated as top-level nib",
			pkgPath:    "github.com/lonegunmanb/sofa/internal/foo/nib",
			pkgName:    "nib",
			importPath: "github.com/lonegunmanb/sofa/internal/git",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := fmt.Sprintf("package %s\n\nimport _ %q\n", tc.pkgName, tc.importPath)
			diags := runOnSource(t, tc.pkgPath, src)
			if len(diags) != 0 {
				t.Fatalf("expected 0 diagnostics, got %d: %v", len(diags), diags)
			}
		})
	}
}
