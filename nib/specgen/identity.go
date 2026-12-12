package specgen

import (
	"go/ast"
	"go/token"
	"go/types"
)

// declRoles binds one action's parameters to their go/types objects. Every
// role-dependent decision (lowering, range targets, guard positions, cut
// points, snapshots) resolves identifiers through these objects, so renaming a
// parameter, shadowing it with a local, or declaring different parameter names
// in different actions can never change the classification.
type declRoles struct {
	ctx  *types.Var
	ctrl *types.Var

	domains map[*types.Var]bool
	effects map[*types.Var]bool

	ctxName  string
	ctrlName string
}

func newDeclRoles() *declRoles {
	return &declRoles{
		domains: map[*types.Var]bool{},
		effects: map[*types.Var]bool{},
	}
}

func (r *declRoles) isCtx(obj types.Object) bool {
	v, ok := obj.(*types.Var)
	return ok && r.ctx != nil && v == r.ctx
}

func (r *declRoles) isCtrl(obj types.Object) bool {
	v, ok := obj.(*types.Var)
	return ok && r.ctrl != nil && v == r.ctrl
}

func (r *declRoles) isDomain(obj types.Object) bool {
	v, ok := obj.(*types.Var)
	return ok && r.domains[v]
}

func (r *declRoles) isEffects(obj types.Object) bool {
	v, ok := obj.(*types.Var)
	return ok && r.effects[v]
}

// objectOf resolves the go/types object an expression denotes. Selectors
// resolve through the selected identifier, so `s.Require` yields the *types.Func
// and `other.F` yields the field, never the receiver spelling.
func (p *parsedSpec) objectOf(expr ast.Expr) types.Object {
	switch node := expr.(type) {
	case *ast.Ident:
		if obj := p.info.Uses[node]; obj != nil {
			return obj
		}
		return p.info.Defs[node]
	case *ast.SelectorExpr:
		return p.info.Uses[node.Sel]
	case *ast.StarExpr:
		return p.objectOf(node.X)
	case *ast.ParenExpr:
		return p.objectOf(node.X)
	case *ast.IndexExpr:
		return p.objectOf(node.X)
	case *ast.IndexListExpr:
		return p.objectOf(node.X)
	}
	return nil
}

// callRef is one resolved call site.
type callRef struct {
	// pkg is set for package-qualified calls such as actorspec.PinID.
	pkg *types.Package
	// recv is the receiver object of a method call, nil otherwise.
	recv types.Object
	// recvName keeps the receiver spelling for human-readable IR fields.
	recvName string
	method   string
	callee   types.Object
}

// resolveCall resolves the callee of a call expression through go/types,
// unwrapping generic instantiation.
func (p *parsedSpec) resolveCall(call *ast.CallExpr) (callRef, bool) {
	fun := call.Fun
	switch node := fun.(type) {
	case *ast.IndexExpr:
		fun = node.X
	case *ast.IndexListExpr:
		fun = node.X
	}
	switch callee := fun.(type) {
	case *ast.SelectorExpr:
		ref := callRef{
			method:   callee.Sel.Name,
			recvName: identName(callee.X),
			callee:   p.info.Uses[callee.Sel],
		}
		if pkgName, ok := p.objectOf(callee.X).(*types.PkgName); ok {
			ref.pkg = pkgName.Imported()
		} else {
			ref.recv = p.objectOf(callee.X)
		}
		return ref, true
	case *ast.Ident:
		return callRef{method: callee.Name, callee: p.info.Uses[callee]}, true
	}
	return callRef{}, false
}

// isActorspecFunc reports whether a call invokes `actorspec.<name>` (any name
// when name is empty).
func (p *parsedSpec) isActorspecFunc(ref callRef, name string) bool {
	if ref.pkg == nil || !isActorspecImportPath(ref.pkg.Path()) {
		return false
	}
	return name == "" || ref.method == name
}

// ctrlFieldOf resolves `ctrl.Field` or `&ctrl.Field` to the field name. The
// root must resolve to this action's ctrl parameter object.
func (p *parsedSpec) ctrlFieldOf(roles *declRoles, expr ast.Expr) (string, bool) {
	switch node := expr.(type) {
	case *ast.ParenExpr:
		return p.ctrlFieldOf(roles, node.X)
	case *ast.UnaryExpr:
		if node.Op == token.AND {
			return p.ctrlFieldOf(roles, node.X)
		}
	case *ast.SelectorExpr:
		if roles.isCtrl(p.objectOf(node.X)) {
			return node.Sel.Name, true
		}
	}
	return "", false
}

// readsCtrl reports whether the expression or statement reads any ctrl field or
// the ctrl struct itself.
func (p *parsedSpec) readsCtrl(roles *declRoles, node ast.Node) bool {
	if node == nil {
		return false
	}
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		switch item := n.(type) {
		case *ast.SelectorExpr:
			if roles.isCtrl(p.objectOf(item.X)) {
				found = true
				return false
			}
		case *ast.Ident:
			if roles.isCtrl(p.objectOf(item)) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

// writesCtrl reports whether the expression denotes a ctrl-rooted assignable
// target such as ctrl.F, ctrl.Items[k], *ctrl.P or a nested combination.
func (p *parsedSpec) writesCtrl(roles *declRoles, expr ast.Expr) bool {
	switch node := expr.(type) {
	case *ast.Ident:
		return roles.isCtrl(p.objectOf(node))
	case *ast.SelectorExpr:
		return roles.isCtrl(p.objectOf(node.X))
	case *ast.IndexExpr:
		return p.writesCtrl(roles, node.X)
	case *ast.StarExpr:
		return p.writesCtrl(roles, node.X)
	case *ast.ParenExpr:
		return p.writesCtrl(roles, node.X)
	case *ast.UnaryExpr:
		return node.Op == token.AND && p.writesCtrl(roles, node.X)
	}
	return false
}
