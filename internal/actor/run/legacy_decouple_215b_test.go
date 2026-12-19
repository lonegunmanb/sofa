package run

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	legacyImportPrefix       = "github.com/lonegunmanb/sofa/" + "internal/" + "legacy/"
	legacyBridgeImportPrefix = "github.com/lonegunmanb/sofa/" + "internal/" + "legacy" + "bridge"
	internalImportPrefix     = "github.com/lonegunmanb/sofa/" + "internal/"
	legacyRelDir             = "internal/" + "legacy"
	legacyBridgeRelDir       = "internal/" + "legacy" + "bridge"
)

var removedLegacyAliasFiles = []string{
	"internal/action/runtime/alias_nib.go",
	"internal/git/alias_nib.go",
	"internal/worker/runner/alias_nib.go",
	"internal/cli/alias_nib.go",
	"internal/examples/minimal_domain/alias_nib.go",
	"internal/server/alias_nib.go",
}

func TestSlice215cNoLegacyStackOrAliases(t *testing.T) {
	root := repoRootForSlice215b(t)
	for _, removed := range append([]string{legacyRelDir, legacyBridgeRelDir}, removedLegacyAliasFiles...) {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(removed))); !os.IsNotExist(err) {
			t.Errorf("removed legacy path %s must not exist (stat err: %v)", removed, err)
		}
	}
	needle := "internal/" + "legacy"
	var offenders []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if entry.Name() == ".git" || entry.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(entry.Name(), ".go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if entry.Name() == "alias_nib.go" {
			offenders = append(offenders, rel)
			return nil
		}
		foundLegacy, err := fileImportsPrefix(path, legacyImportPrefix)
		if err != nil {
			return err
		}
		foundBridge, err := fileImportsPrefix(path, legacyBridgeImportPrefix)
		if err != nil {
			return err
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if foundLegacy || foundBridge || strings.Contains(string(raw), needle) {
			offenders = append(offenders, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
	if len(offenders) > 0 {
		t.Fatalf("source files must not reference the removed legacy stack: %v", offenders)
	}
}

func TestSlice215bNoNibInternalImports(t *testing.T) {
	root := repoRootForSlice215b(t)
	var offenders []string
	err := filepath.WalkDir(filepath.Join(root, "nib"), func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			return nil
		}
		found, err := fileImportsPrefix(path, internalImportPrefix)
		if err != nil {
			return err
		}
		if found {
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			offenders = append(offenders, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk nib: %v", err)
	}
	if len(offenders) > 0 {
		t.Fatalf("nib packages must not import sofa/internal: %v", offenders)
	}
}

func fileImportsPrefix(path, prefix string) (bool, error) {
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
	if err != nil {
		return false, err
	}
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return false, err
		}
		if strings.HasPrefix(importPath, prefix) {
			return true, nil
		}
	}
	return false, nil
}

func repoRootForSlice215b(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repo root %s missing go.mod: %v", root, err)
	}
	return root
}
