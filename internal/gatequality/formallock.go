package gatequality

import (
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// FormalLockViolation describes a positive //go:build formal test function
// that invokes TLC without checking proofs.lock.json.
type FormalLockViolation struct {
	File   string
	Line   int
	Func   string
	Reason string
}

// String formats one violation in standard file:line: message form.
func (v FormalLockViolation) String() string {
	return fmt.Sprintf("%s:%d: %s: %s", v.File, v.Line, v.Func, v.Reason)
}

// FormatFormalLockViolations renders a human-readable error message for one or
// more violations, or returns nil when violations is empty.
func FormatFormalLockViolations(violations []FormalLockViolation) error {
	if len(violations) == 0 {
		return nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "formal proof-lock gate failed (%d positive formal TLC test(s) missing proofs.lock.json check):\n", len(violations))
	for _, v := range violations {
		fmt.Fprintf(&sb, "  %s\n", v.String())
	}
	return fmt.Errorf("%s", strings.TrimRight(sb.String(), "\n"))
}

// CheckFormalLockGuard walks root and verifies that every positive
// //go:build formal *_test.go function that invokes TLC (directly or via
// same-package helpers) checks proofs.lock.json before running TLC.
func CheckFormalLockGuard(root string) ([]FormalLockViolation, error) {
	dirFiles := make(map[string][]string)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := d.Name()
		if d.IsDir() {
			if shouldSkipFormalWalkDir(name) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(name, "_test.go") {
			return nil
		}
		hasFormal, err := fileHasFormalBuildTag(path)
		if err != nil {
			return err
		}
		if !hasFormal {
			return nil
		}
		dir := filepath.Dir(path)
		dirFiles[dir] = append(dirFiles[dir], path)
		return nil
	})
	if err != nil {
		return nil, err
	}

	var violations []FormalLockViolation
	dirs := make([]string, 0, len(dirFiles))
	for dir := range dirFiles {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	for _, dir := range dirs {
		files := dirFiles[dir]
		sort.Strings(files)
		v, err := analyzeFormalPackageFiles(root, files)
		if err != nil {
			return nil, err
		}
		violations = append(violations, v...)
	}

	sort.Slice(violations, func(i, j int) bool {
		if violations[i].File != violations[j].File {
			return violations[i].File < violations[j].File
		}
		if violations[i].Line != violations[j].Line {
			return violations[i].Line < violations[j].Line
		}
		return violations[i].Func < violations[j].Func
	})
	return violations, nil
}

func shouldSkipFormalWalkDir(name string) bool {
	return name == ".git" ||
		name == ".agents" ||
		name == ".specify" ||
		name == "node_modules" ||
		name == "vendor" ||
		name == ".venv" ||
		name == "testdata" ||
		strings.HasPrefix(name, ".sofa") ||
		strings.HasPrefix(name, ".erya")
}

func fileHasFormalBuildTag(path string) (bool, error) {
	//nolint:gosec // G304: path is discovered by WalkDir under the repository root
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if strings.HasPrefix(trimmed, "package ") {
			break
		}
		if trimmed == "" || !strings.HasPrefix(trimmed, "//") {
			continue
		}
		if expr, parseErr := constraint.Parse(trimmed); parseErr == nil {
			if exprMentionsTag(expr, "formal") {
				return true, nil
			}
		}
	}
	return false, nil
}

func exprMentionsTag(expr constraint.Expr, target string) bool {
	switch e := expr.(type) {
	case *constraint.TagExpr:
		return e.Tag == target
	case *constraint.NotExpr:
		return exprMentionsTag(e.X, target)
	case *constraint.AndExpr:
		return exprMentionsTag(e.X, target) || exprMentionsTag(e.Y, target)
	case *constraint.OrExpr:
		return exprMentionsTag(e.X, target) || exprMentionsTag(e.Y, target)
	default:
		return false
	}
}

type formalFuncInfo struct {
	name            string
	file            string
	line            int
	isTest          bool
	directCalls     map[string]struct{}
	callsTLC        bool
	checksProofLock bool
	usesTestdata    bool
}

func analyzeFormalPackageFiles(root string, files []string) ([]FormalLockViolation, error) {
	fset := token.NewFileSet()
	funcs := make(map[string]*formalFuncInfo)

	for _, path := range files {
		if err := collectFormalFuncsFromFile(fset, root, path, funcs); err != nil {
			return nil, err
		}
	}

	var violations []FormalLockViolation
	for _, info := range funcs {
		if !info.isTest || isExemptFormalTestName(info.name) {
			continue
		}
		callsTLC, checksLock, usesTestdata := resolveFormalFuncProps(info.name, funcs)
		if callsTLC && !usesTestdata && !checksLock {
			violations = append(violations, FormalLockViolation{
				File:   info.file,
				Line:   info.line,
				Func:   info.name,
				Reason: "positive formal TLC test must check proofs.lock.json fingerprint (respecting SOFA_TLA_FORCE=1) before running TLC",
			})
		}
	}
	return violations, nil
}

func collectFormalFuncsFromFile(fset *token.FileSet, root, path string, funcs map[string]*formalFuncInfo) error {
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	rel, relErr := filepath.Rel(root, path)
	if relErr != nil {
		rel = path
	}
	rel = filepath.ToSlash(rel)

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Body == nil || fn.Name == nil {
			continue
		}
		info := &formalFuncInfo{
			name:        fn.Name.Name,
			file:        rel,
			line:        fset.Position(fn.Pos()).Line,
			isTest:      isFormalTestFunc(fn),
			directCalls: make(map[string]struct{}),
		}
		inspectFormalFuncBody(fn.Body, info)
		funcs[info.name] = info
	}
	return nil
}

func isFormalTestFunc(fn *ast.FuncDecl) bool {
	if !strings.HasPrefix(fn.Name.Name, "Test") || fn.Type == nil || fn.Type.Params == nil {
		return false
	}
	return len(fn.Type.Params.List) == 1
}

func isExemptFormalTestName(name string) bool {
	lower := strings.ToLower(name)
	for _, token := range []string{
		"negcontrol",
		"negativecontrol",
		"mutant",
		"drift",
		"reject",
		"violation",
		"reachable",
		"witness",
	} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

func inspectFormalFuncBody(body *ast.BlockStmt, info *formalFuncInfo) {
	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			inspectFormalCallExpr(node, info)
		case *ast.SelectorExpr:
			inspectFormalSelectorExpr(node, info)
		case *ast.BasicLit:
			inspectFormalStringLit(node, info)
		}
		return true
	})
}

func inspectFormalCallExpr(call *ast.CallExpr, info *formalFuncInfo) {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		info.directCalls[fun.Name] = struct{}{}
		if isProofLockIdent(fun.Name) {
			info.checksProofLock = true
		}
	case *ast.SelectorExpr:
		sel := fun.Sel.Name
		if sel == "Verify" {
			info.callsTLC = true
		}
		if isProofLockIdent(sel) {
			info.checksProofLock = true
		}
	}
}

func inspectFormalSelectorExpr(sel *ast.SelectorExpr, info *formalFuncInfo) {
	if isProofLockIdent(sel.Sel.Name) {
		info.checksProofLock = true
	}
	ident, ok := sel.X.(*ast.Ident)
	if ok && ident.Name == "tlcrunner" && (sel.Sel.Name == "Runner" || sel.Sel.Name == "Verify") {
		info.callsTLC = true
	}
}

func inspectFormalStringLit(lit *ast.BasicLit, info *formalFuncInfo) {
	if lit.Kind != token.STRING {
		return
	}
	val, err := strconv.Unquote(lit.Value)
	if err != nil {
		return
	}
	if strings.Contains(val, "proofs.lock.json") {
		info.checksProofLock = true
	}
	if strings.Contains(val, "tlc2.TLC") {
		info.callsTLC = true
	}
	if strings.Contains(val, "testdata/") || strings.Contains(val, `testdata\`) {
		info.usesTestdata = true
	}
}

func isProofLockIdent(name string) bool {
	switch name {
	case "CheckProofLock",
		"ProofMatchesLock",
		"verifyProofLock",
		"shouldSkipWithProofLock",
		"LoadLock",
		"CheckModelDrift",
		"CheckDrift",
		"LockRelPath":
		return true
	}
	lower := strings.ToLower(name)
	return strings.Contains(lower, "prooflock") || strings.Contains(lower, "proofmatcheslock")
}

func resolveFormalFuncProps(start string, funcs map[string]*formalFuncInfo) (callsTLC, checksLock, usesTestdata bool) {
	visited := make(map[string]bool)
	var walk func(name string)
	walk = func(name string) {
		if visited[name] {
			return
		}
		visited[name] = true
		info, ok := funcs[name]
		if !ok {
			return
		}
		if info.callsTLC {
			callsTLC = true
		}
		if info.checksProofLock {
			checksLock = true
		}
		if info.usesTestdata {
			usesTestdata = true
		}
		for callee := range info.directCalls {
			walk(callee)
		}
	}
	walk(start)
	return callsTLC, checksLock, usesTestdata
}
