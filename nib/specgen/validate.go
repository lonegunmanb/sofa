package specgen

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"sort"
	"strings"
)

// Issue is one [SPEC00X] static validation finding, positioned precisely at
// file:line:col inside the spec source.
type Issue struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	Column  int    `json:"column"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// String renders the frozen `%s:%d:%d: [SPEC00X] <message>` shape.
func (i Issue) String() string {
	return fmt.Sprintf("%s:%d:%d: [%s] %s", i.File, i.Line, i.Column, i.Code, i.Message)
}

// Error implements error so findings can be returned as a single value.
func (i Issue) Error() string { return i.String() }

// Validate enforces [SPEC001]-[SPEC008] over a parsed spec.
func Validate(ir *ActorSpecIR) []Issue {
	if ir == nil || ir.parsed == nil {
		return nil
	}
	v := &validator{ir: ir, p: ir.parsed}
	for _, fn := range v.p.actionDecls {
		v.checkRestrictedSyntax(fn)
		v.checkGuardPositions(fn)
		v.checkOutcomeSwitches(fn)
		v.checkSingleFlightCutPoints(fn)
		v.checkStaleSnapshots(fn)
		v.checkSelfCallbacks(fn)
		v.checkModelBoundGuards(fn)
		v.checkDomainResp(fn)
	}
	v.dedupeAndSort()
	return v.issues
}

type validator struct {
	ir     *ActorSpecIR
	p      *parsedSpec
	issues []Issue
}

func (v *validator) report(pos token.Pos, code, format string, args ...any) {
	position := v.p.fset.Position(pos)
	v.issues = append(v.issues, Issue{
		File:    position.Filename,
		Line:    position.Line,
		Column:  position.Column,
		Code:    code,
		Message: fmt.Sprintf(format, args...),
	})
}

func (v *validator) dedupeAndSort() {
	seen := make(map[Issue]bool, len(v.issues))
	unique := v.issues[:0]
	for _, issue := range v.issues {
		if seen[issue] {
			continue
		}
		seen[issue] = true
		unique = append(unique, issue)
	}
	v.issues = unique
	sort.SliceStable(v.issues, func(i, j int) bool {
		if v.issues[i].File != v.issues[j].File {
			return v.issues[i].File < v.issues[j].File
		}
		if v.issues[i].Line != v.issues[j].Line {
			return v.issues[i].Line < v.issues[j].Line
		}
		if v.issues[i].Column != v.issues[j].Column {
			return v.issues[i].Column < v.issues[j].Column
		}
		return v.issues[i].Code < v.issues[j].Code
	})
}

// ctxMethod resolves `s.<method>` against this action's ctx parameter object.
func (v *validator) ctxMethod(roles *declRoles, call *ast.CallExpr) (string, bool) {
	ref, ok := v.p.resolveCall(call)
	if !ok || !roles.isCtx(ref.recv) {
		return "", false
	}
	return ref.method, true
}

func (v *validator) isEffectsCall(roles *declRoles, call *ast.CallExpr) bool {
	ref, ok := v.p.resolveCall(call)
	return ok && roles.isEffects(ref.recv)
}

func (v *validator) isDomainCall(roles *declRoles, call *ast.CallExpr) bool {
	ref, ok := v.p.resolveCall(call)
	return ok && roles.isDomain(ref.recv)
}

func (v *validator) actionFor(fn *ast.FuncDecl) (*ActionIR, bool) {
	for i := range v.ir.Actions {
		if v.ir.Actions[i].FuncName == fn.Name.Name {
			return &v.ir.Actions[i], true
		}
	}
	return nil, false
}

// ---------------------------------------------------------------------------
// [SPEC001] restricted AST nodes and single-level bounded range loops
// ---------------------------------------------------------------------------

func (v *validator) checkRestrictedSyntax(fn *ast.FuncDecl) {
	roles := v.p.rolesFor(fn)
	var stack []ast.Node
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			return true
		}
		switch node := n.(type) {
		case *ast.ForStmt:
			v.report(node.Pos(), "SPEC001", "`for` statements are forbidden in a spec action; use a single-level `for ... range` over a ctrl container")
		case *ast.GoStmt:
			v.report(node.Pos(), "SPEC001", "`go` statements are forbidden in a spec action")
		case *ast.DeferStmt:
			v.report(node.Pos(), "SPEC001", "`defer` statements are forbidden in a spec action")
		case *ast.FuncLit:
			v.report(node.Pos(), "SPEC001", "function literals (closures) are forbidden in a spec action")
		case *ast.SendStmt:
			v.report(node.Pos(), "SPEC001", "channel sends are forbidden in a spec action")
		case *ast.SelectStmt:
			v.report(node.Pos(), "SPEC001", "`select` statements are forbidden in a spec action")
		case *ast.BranchStmt:
			v.report(node.Pos(), "SPEC001", "`%s` is forbidden in a spec action", node.Tok.String())
		case *ast.RangeStmt:
			v.checkRangeStmt(roles, node, stack)
		}
		stack = append(stack, n)
		return true
	})
}

func (v *validator) checkRangeStmt(roles *declRoles, node *ast.RangeStmt, stack []ast.Node) {
	for _, ancestor := range stack {
		if _, nested := ancestor.(*ast.RangeStmt); nested {
			v.report(node.Pos(), "SPEC001", "nested `for ... range` loops are forbidden; only one bounded level over a ctrl container is allowed")
			break
		}
	}
	field, ok := v.p.ctrlFieldOf(roles, node.X)
	if !ok {
		v.report(node.X.Pos(), "SPEC001", "`for ... range` must iterate directly over ctrl.<Container>")
	} else if kind := v.p.ctrlFieldKind(field); kind != "map" && kind != "seq" {
		v.report(node.X.Pos(), "SPEC001", "`for ... range` target ctrl.%s is not a control-state container (map, slice or array)", field)
	}
	ast.Inspect(node.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if ok && v.isEffectsCall(roles, call) {
			v.report(call.Pos(), "SPEC001", "Effects calls are forbidden inside a bounded `for ... range` loop; only pure domain helpers, ctrl container writes and s.Emit are allowed")
		}
		return true
	})
}

// ---------------------------------------------------------------------------
// [SPEC002] s.Require / s.BranchRequire placement
// ---------------------------------------------------------------------------

func (v *validator) checkGuardPositions(fn *ast.FuncDecl) {
	roles := v.p.rolesFor(fn)
	v.checkGuardPlacement(roles, fn)
	v.checkGuardOrdering(roles, fn)
}

func (v *validator) checkGuardPlacement(roles *declRoles, fn *ast.FuncDecl) {
	var stack []ast.Node
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			return true
		}
		call, ok := n.(*ast.CallExpr)
		if ok {
			if method, isCtx := v.ctxMethod(roles, call); isCtx {
				switch method {
				case "Require":
					if !isTopLevelExprStmt(stack, fn) {
						v.report(call.Pos(), "SPEC002", "s.Require must be a top-level action statement")
					}
				case "BranchRequire":
					if !isFirstSwitchCaseStmt(stack) {
						v.report(call.Pos(), "SPEC002", "s.BranchRequire is only allowed as the first statement of a switch case")
					}
				}
			}
		}
		stack = append(stack, n)
		return true
	})
}

func (v *validator) checkGuardOrdering(roles *declRoles, fn *ast.FuncDecl) {
	seenState := false
	for _, stmt := range fn.Body.List {
		if call, ok := exprStmtCall(stmt); ok {
			if v.checkGuardOrder(roles, call, seenState) {
				continue
			}
		}
		if v.stmtTouchesState(roles, stmt) {
			seenState = true
		}
	}
}

func (v *validator) checkGuardOrder(roles *declRoles, call *ast.CallExpr, seenState bool) bool {
	method, isCtx := v.ctxMethod(roles, call)
	if !isCtx {
		return false
	}
	switch method {
	case "Require":
		if seenState || v.guardEvaluatesWork(roles, call) {
			v.report(call.Pos(), "SPEC002", "s.Require must precede every state mutation, Domain call and Effects call")
		}
		return true
	case "BranchRequire":
		if v.guardEvaluatesWork(roles, call) {
			v.report(call.Pos(), "SPEC002", "s.BranchRequire must not evaluate Domain or Effects calls before its own guard runs")
		}
		return true
	case "SingleFlight":
		return true
	}
	return false
}

// guardEvaluatesWork reports whether a guard condition itself runs a Domain or
// Effects call, which would execute before the guard is checked.
func (v *validator) guardEvaluatesWork(roles *declRoles, call *ast.CallExpr) bool {
	found := false
	for _, arg := range call.Args {
		ast.Inspect(arg, func(n ast.Node) bool {
			if found || n == nil {
				return false
			}
			inner, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if v.isDomainCall(roles, inner) || v.isEffectsCall(roles, inner) {
				found = true
				return false
			}
			return true
		})
	}
	return found
}

func exprStmtCall(stmt ast.Stmt) (*ast.CallExpr, bool) {
	exprStmt, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return nil, false
	}
	call, ok := exprStmt.X.(*ast.CallExpr)
	return call, ok
}

func isTopLevelExprStmt(stack []ast.Node, fn *ast.FuncDecl) bool {
	if len(stack) != 2 {
		return false
	}
	if stack[0] != ast.Node(fn.Body) {
		return false
	}
	_, ok := stack[1].(*ast.ExprStmt)
	return ok
}

func isFirstSwitchCaseStmt(stack []ast.Node) bool {
	if len(stack) < 2 {
		return false
	}
	stmt, ok := stack[len(stack)-1].(*ast.ExprStmt)
	if !ok {
		return false
	}
	clause, ok := stack[len(stack)-2].(*ast.CaseClause)
	if !ok {
		return false
	}
	return len(clause.Body) > 0 && clause.Body[0] == ast.Stmt(stmt)
}

// stmtTouchesState reports whether a statement mutates ctrl state, including
// indexed and pointer targets, increment/decrement forms and the container
// mutation primitives.
func (v *validator) stmtTouchesState(roles *declRoles, stmt ast.Stmt) bool {
	touched := false
	ast.Inspect(stmt, func(n ast.Node) bool {
		if touched || n == nil {
			return false
		}
		switch node := n.(type) {
		case *ast.AssignStmt:
			for _, target := range node.Lhs {
				if v.p.writesCtrl(roles, target) {
					touched = true
					return false
				}
			}
		case *ast.IncDecStmt:
			if v.p.writesCtrl(roles, node.X) {
				touched = true
				return false
			}
		case *ast.CallExpr:
			if v.isDomainCall(roles, node) || v.isEffectsCall(roles, node) {
				touched = true
				return false
			}
			if _, _, ok := v.p.containerOp(node, roles); ok {
				touched = true
				return false
			}
		}
		return true
	})
	return touched
}

// ---------------------------------------------------------------------------
// [SPEC003] exhaustive outcome switches
// ---------------------------------------------------------------------------

func (v *validator) checkOutcomeSwitches(fn *ast.FuncDecl) {
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switchStmt, ok := n.(*ast.SwitchStmt)
		if !ok || switchStmt.Tag == nil {
			return true
		}
		named, call, ok := v.p.outcomeFor(fn, switchStmt)
		if !ok {
			return true
		}
		v.requireExhaustive(switchStmt, named, v.p.outcomeTypeName(call))
		return true
	})
}

func (v *validator) requireExhaustive(switchStmt *ast.SwitchStmt, named *types.Named, typeName string) {
	declared := v.enumConstants(named)
	if declared == nil {
		v.report(switchStmt.Pos(), "SPEC003", "outcome type %s is not a named type declared in package %s", typeName, v.p.pkg.Name)
		return
	}
	seen := map[*types.Const]bool{}
	for _, clause := range switchStmt.Body.List {
		caseClause, ok := clause.(*ast.CaseClause)
		if !ok {
			continue
		}
		if caseClause.List == nil {
			v.report(caseClause.Pos(), "SPEC003", "`default:` is forbidden in an actorspec.Eval switch; every outcome must be handled explicitly")
			continue
		}
		for _, expr := range caseClause.List {
			constant, ok := v.caseConstant(expr)
			if !ok {
				v.report(expr.Pos(), "SPEC003", "case value %s is not a constant of the outcome enum", v.p.renderNode(expr))
				continue
			}
			if _, ok := declared[constant]; !ok {
				v.report(expr.Pos(), "SPEC003", "case value %s is not an outcome constant of type %s", v.p.renderNode(expr), typeName)
				continue
			}
			seen[constant] = true
		}
	}
	var missing []string
	for constant, name := range declared {
		if !seen[constant] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		v.report(switchStmt.Pos(), "SPEC003", "switch over %s is not exhaustive; missing case(s): %s", typeName, strings.Join(missing, ", "))
	}
}

// enumConstants returns every constant object of the named outcome type keyed
// by object identity, so a same-named constant from another package or type can
// never satisfy the rule.
func (v *validator) enumConstants(named *types.Named) map[*types.Const]string {
	if named == nil {
		return nil
	}
	var scope *types.Scope
	if named.Obj() != nil && named.Obj().Pkg() != nil {
		scope = named.Obj().Pkg().Scope()
	} else if v.p.pkg.Types != nil {
		scope = v.p.pkg.Types.Scope()
	}
	if scope == nil {
		return nil
	}
	out := map[*types.Const]string{}
	for _, candidate := range scope.Names() {
		constant, ok := scope.Lookup(candidate).(*types.Const)
		if !ok {
			continue
		}
		if types.Identical(constant.Type(), named) {
			out[constant] = candidate
		}
	}
	return out
}

func (v *validator) caseConstant(expr ast.Expr) (*types.Const, bool) {
	constant, ok := v.p.objectOf(expr).(*types.Const)
	return constant, ok
}

// ---------------------------------------------------------------------------
// [SPEC004] Effects cut points require s.SingleFlight()
// ---------------------------------------------------------------------------

func (v *validator) checkSingleFlightCutPoints(fn *ast.FuncDecl) {
	roles := v.p.rolesFor(fn)
	var effects []*ast.CallExpr
	var singleFlight *ast.CallExpr
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if v.isEffectsCall(roles, call) {
			effects = append(effects, call)
		}
		if method, isCtx := v.ctxMethod(roles, call); isCtx && method == "SingleFlight" {
			singleFlight = call
		}
		return true
	})
	if len(effects) == 0 {
		return
	}
	sort.SliceStable(effects, func(i, j int) bool { return effects[i].Pos() < effects[j].Pos() })
	// Evaluation order, not token order: the cut point is where the first
	// Effects call completes, so a state write whose value comes from that call
	// is already after the cut.
	cut := effects[0].End()
	if !v.hasStateWorkAfter(roles, fn, cut) {
		if singleFlight != nil && !isFirstTopLevelStmt(fn, singleFlight) {
			v.report(singleFlight.Pos(), "SPEC004", "s.SingleFlight() must be the first statement of %s", fn.Name.Name)
		}
		return
	}
	if singleFlight == nil {
		v.report(effects[0].Pos(), "SPEC004", "Effects cut point in %s is followed by more state work; declare s.SingleFlight() as the first statement", fn.Name.Name)
		return
	}
	if !isFirstTopLevelStmt(fn, singleFlight) {
		v.report(singleFlight.Pos(), "SPEC004", "s.SingleFlight() must be the first statement of %s", fn.Name.Name)
	}
}

// hasStateWorkAfter reports state work that completes after the cut point. An
// assignment completes at its statement end, so a ctrl write driven by an
// Effects result is correctly ordered after the cut, and an enclosing Domain
// call completes after its Effects argument has been evaluated.
func (v *validator) hasStateWorkAfter(roles *declRoles, fn *ast.FuncDecl, cut token.Pos) bool {
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		stateWork, descend := v.stateWorkAfterNode(roles, n, cut)
		if stateWork {
			found = true
			return false
		}
		return descend
	})
	return found
}

func (v *validator) stateWorkAfterNode(roles *declRoles, n ast.Node, cut token.Pos) (bool, bool) {
	switch node := n.(type) {
	case *ast.AssignStmt:
		return v.assignmentStateWorkAfter(roles, node, cut), true
	case *ast.IncDecStmt:
		return v.p.writesCtrl(roles, node.X) && node.End() >= cut, true
	case *ast.SelectorExpr:
		return roles.isCtrl(v.p.objectOf(node.X)) && node.End() > cut, true
	case *ast.Ident:
		return roles.isCtrl(v.p.objectOf(node)) && node.End() > cut, true
	case *ast.CallExpr:
		return v.callStateWorkAfter(roles, node, cut)
	}
	return false, true
}

func (v *validator) assignmentStateWorkAfter(roles *declRoles, node *ast.AssignStmt, cut token.Pos) bool {
	// A write completes after every right-hand side has been evaluated, so an
	// assignment that ends exactly at the cut point (its value *is* the Effects
	// call) is already past the cut.
	for _, target := range node.Lhs {
		if v.p.writesCtrl(roles, target) && node.End() >= cut {
			return true
		}
	}
	for _, value := range node.Rhs {
		if v.p.readsCtrl(roles, value) && value.End() > cut {
			return true
		}
	}
	return false
}

func (v *validator) callStateWorkAfter(roles *declRoles, node *ast.CallExpr, cut token.Pos) (bool, bool) {
	if node.End() <= cut {
		return false, true
	}
	if v.isDomainCall(roles, node) || v.isEffectsCall(roles, node) {
		return true, false
	}
	if method, isCtx := v.ctxMethod(roles, node); isCtx && (method == "ScheduleReminder" || method == "CancelReminder") {
		return true, false
	}
	if _, _, ok := v.p.containerOp(node, roles); ok {
		return true, false
	}
	return false, true
}

func isFirstTopLevelStmt(fn *ast.FuncDecl, call *ast.CallExpr) bool {
	if len(fn.Body.List) == 0 {
		return false
	}
	stmt, ok := fn.Body.List[0].(*ast.ExprStmt)
	if !ok {
		return false
	}
	target, ok := stmt.X.(*ast.CallExpr)
	return ok && target == call
}

// ---------------------------------------------------------------------------
// [SPEC005] stale ctrl snapshots escaping an Effects cut point
// ---------------------------------------------------------------------------

// snapshotState tracks the current value of every local binding across all
// Effects cut points of one action.
type snapshotState struct {
	taint    map[types.Object]token.Pos
	cuts     []token.Pos
	reported map[types.Object]bool
}

func (v *validator) checkStaleSnapshots(fn *ast.FuncDecl) {
	roles := v.p.rolesFor(fn)
	var cuts []token.Pos
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if ok && v.isEffectsCall(roles, call) {
			cuts = append(cuts, call.End())
		}
		return true
	})
	if len(cuts) == 0 {
		return
	}
	sort.SliceStable(cuts, func(i, j int) bool { return cuts[i] < cuts[j] })
	state := &snapshotState{
		taint:    map[types.Object]token.Pos{},
		cuts:     cuts,
		reported: map[types.Object]bool{},
	}
	v.walkSnapshots(fn.Body, roles, state)
}

// walkSnapshots visits statements and expressions in evaluation order,
// updating binding state on every declaration, assignment and refresh.
func (v *validator) walkSnapshots(node ast.Node, roles *declRoles, st *snapshotState) {
	if node == nil {
		return
	}
	switch n := node.(type) {
	case *ast.AssignStmt:
		for _, value := range n.Rhs {
			v.walkSnapshots(value, roles, st)
		}
		if len(n.Lhs) == len(n.Rhs) {
			for i := range n.Lhs {
				v.bindSnapshot(n.Lhs[i], n.Rhs[i], roles, st)
			}
		}
		return
	case *ast.DeclStmt:
		v.walkDecl(n, roles, st)
		return
	case *ast.IncDecStmt:
		v.walkSnapshots(n.X, roles, st)
		return
	case *ast.Ident:
		v.checkSnapshotUse(n, st)
		return
	}
	for _, child := range childNodes(node) {
		v.walkSnapshots(child, roles, st)
	}
}

func (v *validator) walkDecl(stmt *ast.DeclStmt, roles *declRoles, st *snapshotState) {
	gen, ok := stmt.Decl.(*ast.GenDecl)
	if !ok {
		return
	}
	for _, spec := range gen.Specs {
		valueSpec, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, value := range valueSpec.Values {
			v.walkSnapshots(value, roles, st)
		}
		if len(valueSpec.Names) != len(valueSpec.Values) {
			continue
		}
		for i := range valueSpec.Names {
			v.bindSnapshot(valueSpec.Names[i], valueSpec.Values[i], roles, st)
		}
	}
}

// bindSnapshot records the new value state of one binding: pinned, tainted or
// refreshed.
func (v *validator) bindSnapshot(target, value ast.Expr, roles *declRoles, st *snapshotState) {
	ident, ok := target.(*ast.Ident)
	if !ok || ident.Name == "_" {
		return
	}
	obj := v.p.info.Defs[ident]
	if obj == nil {
		obj = v.p.info.Uses[ident]
	}
	if obj == nil || roles.isCtrl(obj) || roles.isCtx(obj) {
		return
	}
	switch {
	case v.p.pinnedSnapshot(value):
		delete(st.taint, obj)
	case v.evalEffectsResult(roles, value):
		// The outcome of an Eval-wrapped Effects call is produced after the cut
		// point, so the generator reloads the envelope before binding it.
		delete(st.taint, obj)
	case v.p.readsCtrl(roles, value) || v.readsTaint(value, st):
		if _, exists := st.taint[obj]; !exists {
			st.taint[obj] = value.Pos()
		}
	default:
		// Refreshed from a clean value: the old snapshot no longer applies.
		delete(st.taint, obj)
	}
}

func (v *validator) readsTaint(node ast.Node, st *snapshotState) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		ident, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		if _, tainted := st.taint[v.p.info.Uses[ident]]; tainted {
			found = true
			return false
		}
		return true
	})
	return found
}

// pinnedSnapshot reports an immutable key: only an outermost call that resolves
// to the real actorspec.PinID exempts an expression.
func (p *parsedSpec) pinnedSnapshot(expr ast.Expr) bool {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			break
		}
		expr = paren.X
	}
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	ref, ok := p.resolveCall(call)
	return ok && ref.recv == nil && p.isActorspecFunc(ref, "PinID")
}

// evalEffectsResult reports whether expr is actorspec.Eval wrapping an Effects
// call: the value is produced across the cut, not snapshotted from ctrl.
func (v *validator) evalEffectsResult(roles *declRoles, expr ast.Expr) bool {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			break
		}
		expr = paren.X
	}
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	ref, ok := v.p.resolveCall(call)
	if !ok || ref.recv != nil || !v.p.isActorspecFunc(ref, "Eval") {
		return false
	}
	inner, ok := call.Args[0].(*ast.CallExpr)
	return ok && v.isEffectsCall(roles, inner)
}

func (v *validator) checkSnapshotUse(ident *ast.Ident, st *snapshotState) {
	obj := v.p.info.Uses[ident]
	if obj == nil {
		return
	}
	taintPos, tainted := st.taint[obj]
	if !tainted || st.reported[obj] {
		return
	}
	for _, cut := range st.cuts {
		if taintPos >= cut || cut > ident.Pos() {
			continue
		}
		st.reported[obj] = true
		line := v.p.fset.Position(taintPos).Line
		v.report(ident.Pos(), "SPEC005", "variable %q holds a ctrl snapshot taken at line %d which crossed an Effects cut point; re-read it from ctrl after LoadEnvelope or pin it with actorspec.PinID", ident.Name, line)
		return
	}
}

// childNodes returns the immediate children of an AST node.
func childNodes(node ast.Node) []ast.Node {
	var out []ast.Node
	ast.Inspect(node, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if n == node {
			return true
		}
		out = append(out, n)
		return false
	})
	return out
}

// ---------------------------------------------------------------------------
// [SPEC006] SingleFlight Effects must never call the owning actor back
// ---------------------------------------------------------------------------

func (v *validator) checkSelfCallbacks(fn *ast.FuncDecl) {
	action, ok := v.actionFor(fn)
	if !ok || !action.SingleFlight {
		return
	}
	roles := v.p.rolesFor(fn)
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		ref, ok := v.p.resolveCall(call)
		if !ok || !roles.isEffects(ref.recv) {
			return true
		}
		signature, ok := v.p.effectsTarget(ref)
		if !ok || signature.TargetActor == "" {
			return true
		}
		if !strings.EqualFold(signature.TargetActor, v.ir.Name) && !strings.EqualFold(signature.TargetActor, v.ir.ActorType) {
			return true
		}
		v.report(call.Pos(), "SPEC006", "Effects method %q targets the owning actor %q synchronously inside SingleFlight, which deadlocks non-reentrant daprd turn locks; use s.WakeSelf instead", signature.Name, v.ir.Name)
		return true
	})
}

// effectsTarget associates a resolved Effects method call with its lowered
// declaration, preferring object identity and falling back to the unique method
// name inside the Effects interface.
func (p *parsedSpec) effectsTarget(ref callRef) (MethodSignatureIR, bool) {
	if fn, ok := ref.callee.(*types.Func); ok {
		if signature, found := p.effectsTargets[fn]; found {
			return signature, true
		}
	}
	var (
		bestKey string
		best    MethodSignatureIR
		found   bool
	)
	for fn, signature := range p.effectsTargets {
		if signature.Name != ref.method {
			continue
		}
		key := ""
		if fn != nil {
			key = fn.FullName()
		}
		if !found || key < bestKey {
			bestKey = key
			best = signature
			found = true
		}
	}
	return best, found
}

// ---------------------------------------------------------------------------
// [SPEC007] model-only bounds must never appear in executable guards
// ---------------------------------------------------------------------------

func (v *validator) checkModelBoundGuards(fn *ast.FuncDecl) {
	roles := v.p.rolesFor(fn)
	bounds := map[string]bool{}
	for _, bound := range v.ir.ModelBounds {
		bounds[bound.Name] = true
	}
	inspect := func(expr ast.Expr) {
		if expr == nil {
			return
		}
		ast.Inspect(expr, func(n ast.Node) bool {
			ident, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			if _, declared := bounds[ident.Name]; !declared && !isModelBoundName(ident.Name) {
				return true
			}
			v.report(ident.Pos(), "SPEC007", "model bound %q must only appear in struct tla tags or //tla:bound directives, never in executable Go guards", ident.Name)
			return true
		})
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			if method, isCtx := v.ctxMethod(roles, node); isCtx && (method == "Require" || method == "BranchRequire") {
				for _, arg := range node.Args {
					inspect(arg)
				}
			}
		case *ast.IfStmt:
			inspect(node.Cond)
		}
		return true
	})
}

// ---------------------------------------------------------------------------
// [SPEC008] actorspec.DomainResp must forward a Domain mutation response
// ---------------------------------------------------------------------------

// checkDomainResp rejects a rich-response return that forwards nothing: the
// Go backend binds the value of the last Domain mutation, so a path that never
// crossed one has no response to return.
func (v *validator) checkDomainResp(fn *ast.FuncDecl) {
	action, ok := v.actionFor(fn)
	if !ok || !action.DomainResp {
		return
	}
	roles := v.p.rolesFor(fn)
	mutation, resp := v.domainRespPositions(fn, roles)
	extra := v.extraDomainRespReturn(fn)
	if resp == token.NoPos {
		return
	}
	if extra != token.NoPos {
		v.report(extra, "SPEC008", "actorspec.DomainResp must be the only returned value of %s", fn.Name.Name)
	}
	if mutation == token.NoPos || resp < mutation || strings.HasPrefix(fn.Name.Name, "Query_") {
		v.report(resp, "SPEC008", "actorspec.DomainResp in %s forwards no Domain mutation response; call a Domain mutation and return its response", fn.Name.Name)
	}
}

func (v *validator) domainRespPositions(fn *ast.FuncDecl, roles *declRoles) (token.Pos, token.Pos) {
	mutation := token.NoPos
	resp := token.NoPos
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		node, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		ref, ok := v.p.resolveCall(node)
		if !ok {
			return true
		}
		if roles.isDomain(ref.recv) && !strings.HasPrefix(fn.Name.Name, "Query_") && mutation == token.NoPos {
			mutation = node.Pos()
		}
		if ref.recv == nil && resp == token.NoPos && v.p.isActorspecFunc(ref, "DomainResp") {
			resp = node.Pos()
		}
		return true
	})
	return mutation, resp
}

func (v *validator) extraDomainRespReturn(fn *ast.FuncDecl) token.Pos {
	extra := token.NoPos
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		node, ok := n.(*ast.ReturnStmt)
		if !ok || extra != token.NoPos || len(node.Results) != 1 {
			return true
		}
		for _, result := range node.Results {
			if _, isResp := v.p.domainRespType(result); isResp && len(node.Results) != 1 {
				extra = node.Pos()
			}
		}
		return true
	})
	return extra
}

func isModelBoundName(name string) bool {
	for _, prefix := range []string{"MaxEpoch", "MaxNonce", "MaxDrainEpoch", "MaxQueue"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}
