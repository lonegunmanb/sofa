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
	legacyImportPrefix   = "github.com/lonegunmanb/sofa/" + "internal/" + "legacy/"
	internalImportPrefix = "github.com/lonegunmanb/sofa/" + "internal/"
)

func TestSlice215bNoLegacyImportsOutsideLegacy(t *testing.T) {
	root := repoRootForSlice215b(t)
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
		if strings.HasPrefix(rel, "internal/legacy/") || entry.Name() == "alias_nib.go" {
			return nil
		}
		found, err := fileImportsPrefix(path, legacyImportPrefix)
		if err != nil {
			return err
		}
		if found {
			offenders = append(offenders, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
	if len(offenders) > 0 {
		t.Fatalf("non-legacy packages still import internal/legacy: %v", offenders)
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
