package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPluginHarnessEventsGoThroughTurnForwarder guards Layer 3 of Issue #146:
// plugin production code under plugins/sofa-harness-{codex,copilot}/internal/
// must emit SessionEvents via the nib TurnForwarder choke point (which applies
// ScrubSessionEvent) instead of sending a PluginTurnFrame carrying an Event
// directly on the gRPC stream. nib/sdk/go and _test.go files are exempt.
func TestPluginHarnessEventsGoThroughTurnForwarder(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)
	plugins := []string{
		filepath.Join(root, "plugins", "sofa-harness-codex", "internal"),
		filepath.Join(root, "plugins", "sofa-harness-copilot", "internal"),
	}

	var violations []string
	for _, dir := range plugins {
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			found, err := directPluginEventSends(path)
			if err != nil {
				return err
			}
			violations = append(violations, found...)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	if len(violations) > 0 {
		t.Fatalf("plugin production code bypasses TurnForwarder.EmitEvent:\n%s", strings.Join(violations, "\n"))
	}
}

// directPluginEventSends parses one Go file and reports every stream.Send(...)
// call whose argument directly constructs a PluginTurnFrame carrying an Event
// (PluginTurnFrame_Event) payload.
func directPluginEventSends(path string) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, err
	}
	var violations []string
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !isSendMethod(sel.Sel.Name) {
			return true
		}
		if containsPluginEventFrame(call.Args[0]) {
			pos := fset.Position(call.Pos())
			violations = append(violations, pos.String()+": stream.Send sends PluginTurnFrame event directly")
		}
		return true
	})
	return violations, nil
}

func isSendMethod(name string) bool {
	return name == "Send" || name == "SendMsg"
}

func containsPluginEventFrame(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.UnaryExpr:
		return containsPluginEventFrame(e.X)
	case *ast.ParenExpr:
		return containsPluginEventFrame(e.X)
	case *ast.CompositeLit:
		typeName := compositeTypeName(e.Type)
		if typeName == "PluginTurnFrame_Event" {
			return true
		}
		if typeName == "PluginTurnFrame" {
			for _, elt := range e.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, ok := kv.Key.(*ast.Ident)
				if !ok {
					continue
				}
				if (key.Name == "Payload" || key.Name == "Event") && containsPluginEventFrame(kv.Value) {
					return true
				}
			}
		}
	}
	return false
}

func compositeTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		return t.Sel.Name
	case *ast.StarExpr:
		return compositeTypeName(t.X)
	case *ast.ArrayType:
		return compositeTypeName(t.Elt)
	}
	return ""
}
