// Package hookspurity implements a golang.org/x/tools/go/analysis analyzer that
// enforces the HP001-HP005 purity rules on actor, turn, harness, and worker
// domain packages: legacy internal/actor/*/domain plus the extracted
// nib/actor/*/domain, nib/session/*/domain, nib/harness/*/domain, and
// nib/worker/*/domain trees. It also checks the hand-written logic.go adapter
// file inside every first-party gen/<actor> package while leaving the sibling
// actor.go and effects.go files free to perform side effects.
//
// Actor domain packages are compiled twice: into production Go actor code and
// into a TLA+ model. Any concurrency, wall-clock, random or mutable-service-state
// impurity in the domain package would silently desynchronize the two, so the
// gate rejects it at analysis time.
package hookspurity

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

const (
	msgHP001 = "[HP001] concurrency primitive (%s) is forbidden in actor domain logic | FIX: keep domain calculation single-threaded; declare async coordination via Outcome branches and s.Emit in contracts/actors/*_spec.go."
	msgHP002 = "[HP002] forbidden I/O or runtime SDK import %q in actor domain package | FIX: strip direct Dapr/network/OS calls; return updated Domain state and Outcome enum so generated actor code executes persistence and messaging."
	msgHP003 = "[HP003] package-level mutable variable %q creates unpersisted shadow state | FIX: move persistent business data into the Domain state struct, or declare static constants as const."
	msgHP004 = "[HP004] non-deterministic call %s.%s breaks state-machine replayability | FIX: pass logical timestamps or epochs via request parameters rather than reading wall-clock time or random generators."
	msgHP005 = "[HP005] mutating or holding mutable receiver field %q in domain service creates unpersisted state lost on Actor deactivation | FIX: keep service receiver fields strictly read-only scalars (or *slog.Logger); store all mutable maps/slices/pointers in the Domain state struct."
)

// Analyzer reports HP001-HP005 violations in actor domain packages and
// generated actor logic.go adapters.
var Analyzer = &analysis.Analyzer{
	Name: "hookspurity",
	Doc:  "checks that actor, turn, harness, and worker domain packages (internal/actor/*/domain, nib/actor/*/domain, nib/session/*/domain, nib/harness/*/domain, and nib/worker/*/domain) and generated gen/<actor>/logic.go adapters stay deterministic and free of concurrency, external I/O and mutable service state (HP001-HP005)",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	targets, ok := targetFiles(pass)
	if !ok {
		return nil, nil
	}
	services := collectServiceTypes(pass)
	for _, file := range targets {
		checkConcurrencyImports(pass, file)
		checkForbiddenImports(pass, file)
		checkPackageVars(pass, file)
		checkNonDeterministicCalls(pass, file)
		checkConcurrencyNodes(pass, file)
		checkReceiverWrites(pass, file, services)
	}
	checkServiceFields(pass, services, targets)
	return nil, nil
}

// targetFiles selects the files the analyzer must inspect. Domain packages are
// checked as a whole; generated gen/<actor> packages are checked through their
// logic.go adapter only, so sibling actor.go and effects.go files stay exempt.
func targetFiles(pass *analysis.Pass) ([]*ast.File, bool) {
	if isTargetDomainPkg(pass.Pkg) {
		return pass.Files, true
	}
	if !isTargetAdapterPkg(pass.Pkg) {
		return nil, false
	}
	files := make([]*ast.File, 0, 1)
	for _, file := range pass.Files {
		if pass.Fset.File(file.Pos()) != nil &&
			filepath.Base(pass.Fset.Position(file.Pos()).Filename) == "logic.go" {
			files = append(files, file)
		}
	}
	if len(files) == 0 {
		return nil, false
	}
	return files, true
}

// isTargetDomainPkg matches both real module paths and analysistest GOPATH
// fixtures such as "sofa/internal/actor/bad/domain" or "sofa/nib/harness/bad/domain";
// a module prefix check would silently skip every fixture.
func isTargetDomainPkg(pkg *types.Package) bool {
	if pkg == nil || pkg.Name() != "domain" {
		return false
	}
	path := filepath.ToSlash(pkg.Path())
	if !strings.HasSuffix(path, "/domain") {
		return false
	}
	for _, scope := range targetDomainScopes {
		if strings.Contains(path, scope) {
			return true
		}
	}
	return false
}

var targetDomainScopes = []string{
	"/internal/actor/",
	"/nib/actor/",
	"/nib/session/",
	"/nib/harness/",
	"/nib/worker/",
}

// isTargetAdapterPkg matches any first-party package directly below a gen
// directory, for example .../internal/worker/gen/admission or
// .../nib/worker/gen/workerstate. This is intentionally independent of the
// legacy domain allowlist so generated adapters placed anywhere in the root
// module reach the same gate. Deeper generated trees such as .../gen/merge/domain
// keep their existing domain package scope instead.
func isTargetAdapterPkg(pkg *types.Package) bool {
	if pkg == nil {
		return false
	}
	path := filepath.ToSlash(pkg.Path())
	parts := strings.Split(path, "/")
	if len(parts) < 2 || parts[len(parts)-2] != "gen" {
		return false
	}
	for _, part := range parts {
		if part == "vendor" {
			return false
		}
	}
	return parts[len(parts)-1] != ""
}

// HP001: concurrency primitives.

var concurrencyExactImports = map[string]bool{
	"sync":        true,
	"sync/atomic": true,
	// golang.org/x/sync and its subpackages are matched by prefix below.
}

func isConcurrencyImport(path string) bool {
	if concurrencyExactImports[path] {
		return true
	}
	return path == "golang.org/x/sync" || strings.HasPrefix(path, "golang.org/x/sync/")
}

func checkConcurrencyImports(pass *analysis.Pass, file *ast.File) {
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		if isConcurrencyImport(path) {
			pass.Reportf(spec.Pos(), msgHP001, fmt.Sprintf("import %q", path))
		}
	}
}

func checkConcurrencyNodes(pass *analysis.Pass, file *ast.File) {
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.GoStmt:
			pass.Reportf(node.Pos(), msgHP001, "goroutine (go statement)")
		case *ast.ChanType:
			pass.Reportf(node.Pos(), msgHP001, "channel type")
		case *ast.SendStmt:
			pass.Reportf(node.Pos(), msgHP001, "channel send")
		case *ast.UnaryExpr:
			if node.Op == token.ARROW {
				pass.Reportf(node.Pos(), msgHP001, "channel receive")
			}
		}
		return true
	})
}

// HP002: external I/O and runtime SDK imports.

var forbiddenExactImports = map[string]bool{
	"context":      true,
	"os":           true,
	"syscall":      true,
	"unsafe":       true,
	"reflect":      true,
	"net":          true,
	"io/ioutil":    true,
	"database/sql": true,
	"plugin":       true,
	"runtime":      true,
	"hash/maphash": true,
	"log":          true,
}

var forbiddenImportPrefixes = []string{
	"github.com/dapr",
	"os",
	"runtime",
	"io/fs",
	"path/filepath",
	"database",
	"net",
	"github.com/lonegunmanb/sofa/internal/actorrt",
	"github.com/lonegunmanb/sofa/internal/daprhost",
	"github.com/lonegunmanb/sofa/internal/actor/relay",
	"github.com/lonegunmanb/sofa/nib/actorrt",
	"github.com/lonegunmanb/sofa/nib/daprhost",
	"github.com/lonegunmanb/sofa/nib/actor/relay",
	"github.com/lonegunmanb/sofa/nib/turnrt",
}

// pureImportExceptions are pure value/algorithm packages that must stay
// importable: net/url and net/netip are value parsers, log/slog is the only
// accepted logger, and time functions are gated by HP004 instead.
var pureImportExceptions = map[string]bool{
	"net/url":       true,
	"net/netip":     true,
	"log/slog":      true,
	"time":          true,
	"cmp":           true,
	"errors":        true,
	"fmt":           true,
	"slices":        true,
	"maps":          true,
	"math":          true,
	"sort":          true,
	"strings":       true,
	"bytes":         true,
	"encoding/json": true,
	"crypto/sha256": true,
	"encoding/hex":  true,
}

func isForbiddenImport(path string) bool {
	if pureImportExceptions[path] {
		return false
	}
	if forbiddenExactImports[path] {
		return true
	}
	for _, prefix := range forbiddenImportPrefixes {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

func checkForbiddenImports(pass *analysis.Pass, file *ast.File) {
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		if isForbiddenImport(path) {
			pass.Reportf(spec.Pos(), msgHP002, path)
		}
	}
}

// HP003: package-level mutable variables.

func checkPackageVars(pass *analysis.Pass, file *ast.File) {
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok || isSentinelError(pass, valueSpec) {
				continue
			}
			for _, name := range valueSpec.Names {
				if name.Name == "_" {
					continue
				}
				pass.Reportf(name.Pos(), msgHP003, name.Name)
			}
		}
	}
}

func isSentinelError(pass *analysis.Pass, spec *ast.ValueSpec) bool {
	if len(spec.Names) != 1 || len(spec.Values) != 1 {
		return false
	}
	call, ok := spec.Values[0].(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	fn := calleeFunc(pass, call.Fun)
	if fn == nil || fn.Pkg() == nil {
		return false
	}
	if fn.Pkg().Path() != "errors" || fn.Name() != "New" {
		return false
	}
	lit, ok := call.Args[0].(*ast.BasicLit)
	return ok && lit.Kind == token.STRING
}

func calleeFunc(pass *analysis.Pass, fun ast.Expr) *types.Func {
	switch f := fun.(type) {
	case *ast.Ident:
		fn, _ := pass.TypesInfo.Uses[f].(*types.Func)
		return fn
	case *ast.SelectorExpr:
		fn, _ := pass.TypesInfo.Uses[f.Sel].(*types.Func)
		return fn
	case *ast.ParenExpr:
		return calleeFunc(pass, f.X)
	}
	return nil
}

// HP004: physical clock, blocking sleeps and random sources.

var nonDeterministicTimeFuncs = map[string]bool{
	"Now":       true,
	"Since":     true,
	"Until":     true,
	"Sleep":     true,
	"After":     true,
	"Tick":      true,
	"NewTimer":  true,
	"NewTicker": true,
	"AfterFunc": true,
}

var nonDeterministicRandPkgs = map[string]bool{
	"math/rand":    true,
	"math/rand/v2": true,
	"crypto/rand":  true,
}

func checkNonDeterministicCalls(pass *analysis.Pass, file *ast.File) {
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			checkCryptoRandReaderCall(pass, node)
			return true
		case *ast.Ident:
			fn, ok := pass.TypesInfo.Uses[node].(*types.Func)
			if !ok || fn.Pkg() == nil {
				return true
			}
			path := fn.Pkg().Path()
			switch {
			case nonDeterministicRandPkgs[path]:
			case path == "time" && nonDeterministicTimeFuncs[fn.Name()] && isPackageLevelFunc(fn):
			default:
				return true
			}
			pass.Reportf(node.Pos(), msgHP004, path, fn.Name())
		}
		return true
	})
}

// checkCryptoRandReaderCall flags method calls on crypto/rand.Reader. The
// variable has static type io.Reader, so its Read method resolves to the io
// package and can only be recognised by the declaring object identity; plain
// io.Reader calls stay pure. The callee is unwrapped first so parenthesized
// spellings such as (rand.Reader.Read)(b) are covered, and the receiver may be
// either a package-qualified selector or a bare identifier from a dot-import.
func checkCryptoRandReaderCall(pass *analysis.Pass, call *ast.CallExpr) {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return
	}
	if !isCryptoRandReader(pass.TypesInfo.Uses[cryptoRandReaderReceiverIdent(sel.X)]) {
		return
	}
	pass.Reportf(sel.Sel.Pos(), msgHP004, "crypto/rand.Reader", sel.Sel.Name)
}

// cryptoRandReaderReceiverIdent returns the identifier that denotes the method
// receiver, unwrapping parentheses and drilling into a package-qualified
// selector (the Sel of rand.Reader).
func cryptoRandReaderReceiverIdent(recv ast.Expr) *ast.Ident {
	switch r := ast.Unparen(recv).(type) {
	case *ast.Ident:
		return r
	case *ast.SelectorExpr:
		return r.Sel
	}
	return nil
}

// isCryptoRandReader reports whether obj is the crypto/rand.Reader variable.
func isCryptoRandReader(obj types.Object) bool {
	v, ok := obj.(*types.Var)
	if !ok || v.Pkg() == nil {
		return false
	}
	return v.Pkg().Path() == "crypto/rand" && v.Name() == "Reader"
}

// isPackageLevelFunc distinguishes package-level functions from methods: the
// deterministic value methods time.Time.After/Before/Equal must stay pure even
// though "After" is also the name of the ambient time.After(d) channel factory.
func isPackageLevelFunc(fn *types.Func) bool {
	sig, ok := fn.Type().(*types.Signature)
	return ok && sig.Recv() == nil
}

// HP005: service receiver state.

// serviceTypes records every type that declares at least one pointer-receiver
// method. Types with only value receivers are persisted data state and may hold
// maps, slices and pointers. Discovery and field resolution go through go/types
// so that named underlying structs (`type Service Config`), grouped fields and
// parenthesized receivers behave like their canonical forms.
type serviceTypes struct {
	ordered []*types.TypeName
	set     map[*types.TypeName]bool
}

func (s serviceTypes) empty() bool { return len(s.ordered) == 0 }

// ownsPointerReceiver reports whether t is *T for a service type T.
func (s serviceTypes) ownsPointerReceiver(t types.Type) bool {
	ptr, ok := types.Unalias(t).(*types.Pointer)
	if !ok {
		return false
	}
	named, ok := types.Unalias(ptr.Elem()).(*types.Named)
	if !ok {
		return false
	}
	tn := named.Obj()
	return s.set[tn]
}

func collectServiceTypes(pass *analysis.Pass) serviceTypes {
	services := serviceTypes{set: map[*types.TypeName]bool{}}
	if pass.Pkg == nil {
		return services
	}
	scope := pass.Pkg.Scope()
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || tn.IsAlias() {
			continue
		}
		named, ok := types.Unalias(tn.Type()).(*types.Named)
		if !ok {
			continue
		}
		if hasPointerReceiverMethod(named) {
			services.ordered = append(services.ordered, tn)
			services.set[tn] = true
		}
	}
	return services
}

func hasPointerReceiverMethod(named *types.Named) bool {
	for i := 0; i < named.NumMethods(); i++ {
		sig, ok := named.Method(i).Type().(*types.Signature)
		if !ok || sig.Recv() == nil {
			continue
		}
		if _, isPtr := types.Unalias(sig.Recv().Type()).(*types.Pointer); isPtr {
			return true
		}
	}
	return false
}

func checkServiceFields(pass *analysis.Pass, services serviceTypes, targets []*ast.File) {
	if services.empty() {
		return
	}
	targetSet := map[*token.File]bool{}
	for _, file := range targets {
		if tf := pass.Fset.File(file.Pos()); tf != nil {
			targetSet[tf] = true
		}
	}
	// Deduplicate by field *object* identity rather than token.Pos. A named
	// underlying struct can be reached through several service types, and
	// those share one *types.Struct with identical *types.Var fields -- so
	// object identity reports each offending field exactly once. token.Pos
	// cannot do that: compiler export data collapses grouped fields onto one
	// line-only position, and a position key would silently drop the second.
	reported := map[*types.Var]bool{}
	for _, tn := range services.ordered {
		structType, ok := types.Unalias(tn.Type()).Underlying().(*types.Struct)
		if !ok {
			continue
		}
		for i := 0; i < structType.NumFields(); i++ {
			field := structType.Field(i)
			if isPureFieldType(field.Type(), map[types.Type]bool{}) {
				continue
			}
			pos := serviceFieldPosition(pass, tn, field)
			if len(targetSet) > 0 {
				tf := pass.Fset.File(pos)
				if tf == nil || !targetSet[tf] {
					continue
				}
			}
			if reported[field] {
				continue
			}
			reported[field] = true
			pass.Reportf(pos, msgHP005, field.Name())
		}
	}
}

// serviceFieldPosition prefers the offending field identifier. A field that
// comes from another package carries that dependency's export-data
// coordinates, which are lossy and point away from the code under review, so
// the diagnostic is anchored at the local service type declaration instead.
func serviceFieldPosition(pass *analysis.Pass, tn *types.TypeName, field *types.Var) token.Pos {
	if field.Pkg() == nil || tn.Pkg() == nil || field.Pkg() != tn.Pkg() {
		return tn.Pos()
	}
	if pass.Fset.File(field.Pos()) == nil {
		return tn.Pos()
	}
	return field.Pos()
}

func isPureFieldType(t types.Type, visiting map[types.Type]bool) bool {
	if t == nil {
		return true
	}
	if visiting[t] {
		return true
	}
	visiting[t] = true
	defer delete(visiting, t)

	switch u := t.Underlying().(type) {
	case *types.Basic:
		return true
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if !isPureFieldType(u.Field(i).Type(), visiting) {
				return false
			}
		}
		return true
	case *types.Pointer:
		return isSlogLoggerPointer(u)
	default:
		return false
	}
}

func isSlogLoggerPointer(p *types.Pointer) bool {
	named, ok := types.Unalias(p.Elem()).(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj.Pkg() != nil && obj.Pkg().Path() == "log/slog" && obj.Name() == "Logger"
}

func checkReceiverWrites(pass *analysis.Pass, file *ast.File, services serviceTypes) {
	for _, decl := range file.Decls {
		recvObj, body, ok := receiverBody(pass, decl, services)
		if !ok {
			continue
		}
		inspectReceiverWrites(pass, body, recvObj)
	}
}

func receiverBody(pass *analysis.Pass, decl ast.Decl, services serviceTypes) (types.Object, *ast.BlockStmt, bool) {
	fn, ok := decl.(*ast.FuncDecl)
	if !ok || fn.Recv == nil || len(fn.Recv.List) == 0 || fn.Body == nil {
		return nil, nil, false
	}
	recv := fn.Recv.List[0]
	if len(recv.Names) == 0 {
		return nil, nil, false
	}
	recvObj := pass.TypesInfo.Defs[recv.Names[0]]
	if recvObj == nil || !services.ownsPointerReceiver(recvObj.Type()) {
		return nil, nil, false
	}
	return recvObj, fn.Body, true
}

func inspectReceiverWrites(pass *analysis.Pass, body *ast.BlockStmt, recvObj types.Object) {
	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range node.Lhs {
				reportReceiverWrite(pass, lhs, recvObj)
			}
		case *ast.IncDecStmt:
			reportReceiverWrite(pass, node.X, recvObj)
		case *ast.UnaryExpr:
			if node.Op == token.AND {
				reportReceiverWrite(pass, node.X, recvObj)
			}
		case *ast.RangeStmt:
			reportRangeWrites(pass, node, recvObj)
		}
		return true
	})
}

func reportRangeWrites(pass *analysis.Pass, node *ast.RangeStmt, recvObj types.Object) {
	if node.Tok != token.ASSIGN {
		return
	}
	if node.Key != nil {
		reportReceiverWrite(pass, node.Key, recvObj)
	}
	if node.Value != nil {
		reportReceiverWrite(pass, node.Value, recvObj)
	}
}

func reportReceiverWrite(pass *analysis.Pass, expr ast.Expr, recvObj types.Object) {
	root, path := rootIdent(expr)
	if root == nil {
		return
	}
	if obj := pass.TypesInfo.Uses[root]; obj == nil || obj != recvObj {
		return
	}
	name := path
	if name == "" {
		name = root.Name
	}
	pass.Reportf(expr.Pos(), msgHP005, name)
}

// rootIdent strips parentheses, dereferences, indexing and selector chains,
// returning the base identifier and the accumulated field path.
func rootIdent(expr ast.Expr) (*ast.Ident, string) {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return rootIdent(e.X)
	case *ast.StarExpr:
		return rootIdent(e.X)
	case *ast.IndexExpr:
		return rootIdent(e.X)
	case *ast.IndexListExpr:
		return rootIdent(e.X)
	case *ast.SliceExpr:
		return rootIdent(e.X)
	case *ast.SelectorExpr:
		root, path := rootIdent(e.X)
		if root == nil {
			return nil, ""
		}
		if path == "" {
			return root, e.Sel.Name
		}
		return root, path + "." + e.Sel.Name
	case *ast.Ident:
		return e, ""
	}
	return nil, ""
}
