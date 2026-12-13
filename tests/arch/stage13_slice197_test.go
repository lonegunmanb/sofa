package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	slice197SandboxSpec = "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	slice197Model       = "github.com/lonegunmanb/sofa/nib/model"
)

// TestSlice197RegistryAndRuntimeUseNibModelDevice pins the Stage 13 Slice 197
// boundary: the compatibility alias may remain in nib/sandbox/spec, but the
// registry and runtime type surfaces must name nib/model directly.
func TestSlice197RegistryAndRuntimeUseNibModelDevice(t *testing.T) {
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("locate repository root: %v", err)
	}

	for _, dir := range []string{
		"nib/actor/registry",
		"nib/actor/registry/domain",
		"nib/actor/gen/registry",
		"contracts/actors",
	} {
		assertNoSandboxSpecDeviceImport(t, root, dir)
	}
	assertNoSandboxSpecDeviceSelector(t, root, "nib/sandbox/runtime")
}

func assertNoSandboxSpecDeviceImport(t *testing.T, root, relDir string) {
	t.Helper()
	files := scanGoFiles(t, root, relDir)
	for _, path := range files {
		file := parseGoFile(t, path)
		for _, imported := range file.Imports {
			if unquoteImport(t, imported.Path.Value) == slice197SandboxSpec {
				t.Errorf("%s imports %s; use %s.AllocatedDevice directly",
					repoRelative(t, root, path), slice197SandboxSpec, slice197Model)
			}
		}
	}
}

func assertNoSandboxSpecDeviceSelector(t *testing.T, root, relDir string) {
	t.Helper()
	for _, path := range scanGoFiles(t, root, relDir) {
		file := parseGoFile(t, path)
		aliases := sandboxSpecImportAliases(file)
		if len(aliases) == 0 {
			continue
		}
		ast.Inspect(file, func(node ast.Node) bool {
			selector, ok := node.(*ast.SelectorExpr)
			if !ok || selector.Sel.Name != "AllocatedDevice" {
				return true
			}
			if identified, ok := selector.X.(*ast.Ident); ok && aliases[identified.Name] {
				t.Errorf("%s references %s.AllocatedDevice; use %s.AllocatedDevice directly",
					repoRelative(t, root, path), identified.Name, slice197Model)
			}
			return true
		})
	}
}

func sandboxSpecImportAliases(file *ast.File) map[string]bool {
	aliases := make(map[string]bool)
	for _, imported := range file.Imports {
		path, err := strconv.Unquote(imported.Path.Value)
		if err != nil || path != slice197SandboxSpec {
			continue
		}
		name := "spec"
		if imported.Name != nil {
			name = imported.Name.Name
		}
		aliases[name] = true
	}
	return aliases
}

func scanGoFiles(t *testing.T, root, relDir string) []string {
	t.Helper()
	dir := filepath.Join(root, relDir)
	var files []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		t.Fatalf("scan %s: %v", relDir, err)
	}
	return files
}

func parseGoFile(t *testing.T, path string) *ast.File {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return file
}

func unquoteImport(t *testing.T, value string) string {
	t.Helper()
	path, err := strconv.Unquote(value)
	if err != nil {
		t.Fatalf("unquote import %s: %v", value, err)
	}
	return path
}

func repoRelative(t *testing.T, root, path string) string {
	t.Helper()
	rel, err := filepath.Rel(root, path)
	if err != nil {
		t.Fatalf("relative path for %s: %v", path, err)
	}
	return filepath.ToSlash(rel)
}
