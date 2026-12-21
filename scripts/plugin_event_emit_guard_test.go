package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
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

type parsedPluginFile struct {
	path string
	fset *token.FileSet
	file *ast.File
}

func TestPluginEventEmitGuardControls(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		source     string
		violations bool
	}{
		{
			name: "inline event frame is rejected",
			source: `package sample

func run(stream interface{ Send(*harnessv2.PluginTurnFrame) error }) error {
	return stream.Send(&harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_Event{Event: nil}})
}
`,
			violations: true,
		},
		{
			name: "local event frame variable is rejected",
			source: `package sample

func run(stream interface{ Send(*harnessv2.PluginTurnFrame) error }) error {
	frame := &harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_Event{Event: nil}}
	return stream.Send(frame)
}
`,
			violations: true,
		},
		{
			name: "helper-returned event frame is rejected",
			source: `package sample

func eventFrame() *harnessv2.PluginTurnFrame {
	return &harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_Event{Event: nil}}
}

func run(stream interface{ Send(*harnessv2.PluginTurnFrame) error }) error {
	return stream.Send(eventFrame())
}
`,
			violations: true,
		},
		{
			name: "helper-local event frame is rejected",
			source: `package sample

func eventFrame() *harnessv2.PluginTurnFrame {
	frame := &harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_Event{Event: nil}}
	return frame
}

func run(stream interface{ SendMsg(*harnessv2.PluginTurnFrame) error }) error {
	frame := eventFrame()
	return stream.SendMsg(frame)
}
`,
			violations: true,
		},
		{
			name: "separately assigned event payload is rejected",
			source: `package sample

func run(stream interface{ Send(*harnessv2.PluginTurnFrame) error }) error {
	frame := &harnessv2.PluginTurnFrame{}
	frame.Payload = &harnessv2.PluginTurnFrame_Event{Event: nil}
	return stream.Send(frame)
}
`,
			violations: true,
		},
		{
			name: "conditionally assigned event payload is rejected",
			source: `package sample

func run(stream interface{ Send(*harnessv2.PluginTurnFrame) error }, cond bool) error {
	frame := &harnessv2.PluginTurnFrame{}
	if cond {
		frame.Payload = &harnessv2.PluginTurnFrame_Event{Event: nil}
	}
	return stream.Send(frame)
}
`,
			violations: true,
		},
		{
			name: "separately assigned turn result payload is allowed",
			source: `package sample

func run(stream interface{ Send(*harnessv2.PluginTurnFrame) error }) error {
	frame := &harnessv2.PluginTurnFrame{}
	frame.Payload = &harnessv2.PluginTurnFrame_TurnResult{TurnResult: nil}
	return stream.Send(frame)
}
`,
			violations: false,
		},
		{
			name: "safe terminal response helper is allowed",
			source: `package sample

func turnErrorFrame() *harnessv2.PluginTurnFrame {
	return &harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_TurnResult{TurnResult: nil}}
}

func run(stream interface{ Send(*harnessv2.PluginTurnFrame) error }) error {
	frame := turnErrorFrame()
	return stream.Send(frame)
}
`,
			violations: false,
		},
		{
			name: "inline turn result frame is allowed",
			source: `package sample

func run(stream interface{ Send(*harnessv2.PluginTurnFrame) error }) error {
	return stream.Send(&harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_TurnResult{TurnResult: nil}})
}
`,
			violations: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "sample.go")
			if err := os.WriteFile(path, []byte(tc.source), 0o600); err != nil {
				t.Fatalf("write sample: %v", err)
			}
			violations, err := directPluginEventSends(path)
			if err != nil {
				t.Fatalf("directPluginEventSends: %v", err)
			}
			if got := len(violations) > 0; got != tc.violations {
				t.Fatalf("violations = %v, want %v (%v)", got, tc.violations, violations)
			}
		})
	}
}

// directPluginEventSends parses the Go package containing path and reports
// every stream.Send / stream.SendMsg call in path that is not proven to carry
// only a safe non-event PluginTurnFrame response. Package-level helpers and
// local variable assignments are resolved, so inline constructors, local
// event frames, and frame-builder helpers returning PluginTurnFrame_Event are
// all rejected.
func directPluginEventSends(path string) ([]string, error) {
	parsed, err := parsePluginPackage(path)
	if err != nil {
		return nil, err
	}
	funcs := collectPackageFuncs(parsed)
	safeHelpers := safeFrameHelpers(funcs)
	var violations []string
	for _, pf := range parsed {
		if pf.path != path {
			continue
		}
		violations = append(violations, scanPluginStreamSends(pf, safeHelpers)...)
	}
	return violations, nil
}

func parsePluginPackage(path string) ([]parsedPluginFile, error) {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	var parsed []parsedPluginFile
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		fullPath := filepath.Join(filepath.Dir(path), entry.Name())
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, fullPath, nil, 0)
		if err != nil {
			return nil, err
		}
		parsed = append(parsed, parsedPluginFile{path: fullPath, fset: fset, file: file})
	}
	return parsed, nil
}

func collectPackageFuncs(parsed []parsedPluginFile) map[string]*ast.FuncDecl {
	funcs := make(map[string]*ast.FuncDecl)
	for _, pf := range parsed {
		for _, decl := range pf.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			funcs[fn.Name.Name] = fn
		}
	}
	return funcs
}

func safeFrameHelpers(funcs map[string]*ast.FuncDecl) map[string]bool {
	safe := make(map[string]bool)
	for changed := true; changed; {
		changed = false
		for name, fn := range funcs {
			if safe[name] || !returnsPluginTurnFrame(fn) {
				continue
			}
			if functionReturnsSafeFrame(fn, safe) {
				safe[name] = true
				changed = true
			}
		}
	}
	return safe
}

func scanPluginStreamSends(pf parsedPluginFile, safeHelpers map[string]bool) []string {
	var violations []string
	for _, decl := range pf.file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		locals := functionLocalSafety(fn.Body, safeHelpers)
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if ok && len(call.Args) > 0 {
				if sel, selOK := call.Fun.(*ast.SelectorExpr); selOK && isSendMethod(sel.Sel.Name) {
					if !safeNonEventExpr(call.Args[0], locals, safeHelpers) {
						pos := pf.fset.Position(call.Pos())
						violations = append(violations, pos.String()+": stream.Send sends PluginTurnFrame event directly (bypasses TurnForwarder.EmitEvent)")
					}
				}
			}
			return true
		})
	}
	return violations
}

func isSendMethod(name string) bool {
	return name == "Send" || name == "SendMsg"
}

func returnsPluginTurnFrame(fn *ast.FuncDecl) bool {
	return frameResultIndex(fn) >= 0
}

func frameResultIndex(fn *ast.FuncDecl) int {
	if fn.Type.Results == nil {
		return -1
	}
	index := 0
	for _, field := range fn.Type.Results.List {
		count := len(field.Names)
		if count == 0 {
			count = 1
		}
		if isPluginTurnFrameType(field.Type) {
			return index
		}
		index += count
	}
	return -1
}

func isPluginTurnFrameType(expr ast.Expr) bool {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return isPluginTurnFrameType(t.X)
	case *ast.Ident:
		return t.Name == "PluginTurnFrame"
	case *ast.SelectorExpr:
		return t.Sel.Name == "PluginTurnFrame"
	}
	return false
}

func functionReturnsSafeFrame(fn *ast.FuncDecl, safeHelpers map[string]bool) bool {
	index := frameResultIndex(fn)
	if index < 0 {
		return false
	}
	locals := functionLocalSafety(fn.Body, safeHelpers)
	found := false
	safe := true
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		ret, ok := node.(*ast.ReturnStmt)
		if !ok {
			return true
		}
		found = true
		if len(ret.Results) == 0 {
			safe = false
			return false
		}
		exprIndex := index
		if len(ret.Results) == 1 && len(fn.Type.Results.List) == 1 {
			exprIndex = 0
		}
		if exprIndex >= len(ret.Results) || !safeNonEventExpr(ret.Results[exprIndex], locals, safeHelpers) {
			safe = false
			return false
		}
		return true
	})
	return found && safe
}

type localAssignment struct {
	pos    token.Pos
	names  []string
	fields []string
	values []ast.Expr
}

func functionLocalSafety(body *ast.BlockStmt, safeHelpers map[string]bool) map[string]bool {
	assignments := collectLocalAssignments(body)
	sort.SliceStable(assignments, func(i, j int) bool {
		return assignments[i].pos < assignments[j].pos
	})
	locals := make(map[string]bool)
	for _, assignment := range assignments {
		for i, name := range assignment.names {
			if name == "_" || name == "" {
				continue
			}
			safe := false
			if i < len(assignment.fields) && assignment.fields[i] != "" {
				// A field write mutates the variable in place; only a Payload
				// assignment proven non-event keeps the frame safe.
				if assignment.fields[i] == "Payload" && i < len(assignment.values) {
					safe = safePayloadExpr(assignment.values[i], locals, safeHelpers)
				}
			} else {
				switch {
				case i < len(assignment.values):
					safe = safeNonEventExpr(assignment.values[i], locals, safeHelpers)
				case len(assignment.values) == 1:
					safe = safeNonEventExpr(assignment.values[0], locals, safeHelpers)
				}
			}
			if previous, seen := locals[name]; seen {
				locals[name] = previous && safe
			} else {
				locals[name] = safe
			}
		}
	}
	return locals
}

func collectLocalAssignments(body *ast.BlockStmt) []localAssignment {
	var assignments []localAssignment
	ast.Inspect(body, func(node ast.Node) bool {
		switch stmt := node.(type) {
		case *ast.AssignStmt:
			values := stmt.Rhs
			names := make([]string, len(stmt.Lhs))
			fields := make([]string, len(stmt.Lhs))
			for i, lhs := range stmt.Lhs {
				switch target := lhs.(type) {
				case *ast.Ident:
					names[i] = target.Name
				case *ast.SelectorExpr:
					if base := selectorRootIdent(target); base != nil {
						names[i] = base.Name
						fields[i] = target.Sel.Name
					}
				}
			}
			assignments = append(assignments, localAssignment{pos: stmt.Pos(), names: names, fields: fields, values: values})
		case *ast.ValueSpec:
			names := make([]string, len(stmt.Names))
			for i, ident := range stmt.Names {
				names[i] = ident.Name
			}
			assignments = append(assignments, localAssignment{pos: stmt.Pos(), names: names, fields: make([]string, len(stmt.Names)), values: stmt.Values})
		}
		return true
	})
	return assignments
}

func selectorRootIdent(expr ast.Expr) *ast.Ident {
	switch e := expr.(type) {
	case *ast.Ident:
		return e
	case *ast.ParenExpr:
		return selectorRootIdent(e.X)
	case *ast.SelectorExpr:
		return selectorRootIdent(e.X)
	case *ast.StarExpr:
		return selectorRootIdent(e.X)
	case *ast.UnaryExpr:
		if e.Op == token.AND || e.Op == token.MUL {
			return selectorRootIdent(e.X)
		}
	}
	return nil
}

func safeNonEventExpr(expr ast.Expr, locals map[string]bool, safeHelpers map[string]bool) bool {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return safeNonEventExpr(e.X, locals, safeHelpers)
	case *ast.UnaryExpr:
		if e.Op != token.AND {
			return false
		}
		return safeNonEventExpr(e.X, locals, safeHelpers)
	case *ast.Ident:
		if e.Name == "nil" {
			return true
		}
		return locals[e.Name]
	case *ast.CallExpr:
		switch fun := e.Fun.(type) {
		case *ast.Ident:
			return safeHelpers[fun.Name]
		case *ast.SelectorExpr:
			return safeHelpers[fun.Sel.Name]
		}
		return false
	case *ast.CompositeLit:
		return safeFrameComposite(e, locals, safeHelpers)
	}
	return false
}

func safeFrameComposite(lit *ast.CompositeLit, locals map[string]bool, safeHelpers map[string]bool) bool {
	typeName := compositeTypeName(lit.Type)
	if typeName == "PluginTurnFrame_Event" {
		return false
	}
	if strings.HasPrefix(typeName, "PluginTurnFrame_") {
		return true
	}
	if typeName != "PluginTurnFrame" {
		return false
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			if !safePayloadExpr(elt, locals, safeHelpers) {
				return false
			}
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			return false
		}
		if key.Name == "Event" {
			return false
		}
		if key.Name == "Payload" && !safePayloadExpr(kv.Value, locals, safeHelpers) {
			return false
		}
	}
	return true
}

func safePayloadExpr(expr ast.Expr, locals map[string]bool, safeHelpers map[string]bool) bool {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return safePayloadExpr(e.X, locals, safeHelpers)
	case *ast.UnaryExpr:
		if e.Op != token.AND {
			return false
		}
		return safePayloadExpr(e.X, locals, safeHelpers)
	case *ast.CompositeLit:
		typeName := compositeTypeName(e.Type)
		if typeName == "PluginTurnFrame_Event" {
			return false
		}
		if strings.HasPrefix(typeName, "PluginTurnFrame_") {
			return true
		}
		return false
	case *ast.Ident:
		return e.Name == "nil" || locals[e.Name]
	case *ast.CallExpr:
		switch fun := e.Fun.(type) {
		case *ast.Ident:
			return safeHelpers[fun.Name]
		case *ast.SelectorExpr:
			return safeHelpers[fun.Sel.Name]
		}
		return false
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
