package session

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestProductionFilesNeverInvokeGit pins the Slice 201 zero-Git acceptance criterion for the
// substrate: no production file in nib/session may spawn a process or hold a literal "git"
// command. Serving previous-epoch files and diffs is a sofa-host responsibility, implemented
// behind the Work protocol extension in internal/session.
func TestProductionFilesNeverInvokeGit(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read nib/session: %v", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		assertGitFreeFile(t, filepath.Clean(name))
	}
}

func assertGitFreeFile(t *testing.T, path string) {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	for _, imported := range file.Imports {
		if importPath, err := strconv.Unquote(imported.Path.Value); err == nil && importPath == "os/exec" {
			t.Errorf("%s imports os/exec; nib/session must stay Git-free and delegate process execution to the sofa host", path)
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		lit, ok := node.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		if value, err := strconv.Unquote(lit.Value); err == nil && value == "git" {
			t.Errorf("%s contains a literal \"git\" invocation; nib/session must stay Git-free", path)
		}
		return true
	})
}
