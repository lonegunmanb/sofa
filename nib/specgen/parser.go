package specgen

import (
	"errors"
	"fmt"
	"go/ast"
	"go/printer"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

const (
	// actorspecImportPath is the transitional marker package existing sofa spec
	// sources embed their Domain/Effects interfaces from.
	actorspecImportPath = "github.com/lonegunmanb/sofa/nib/actorspec"
	// nibActorspecImportPath is the public substrate marker package new spec
	// sources import after the Stage 12 extraction.
	nibActorspecImportPath = "github.com/lonegunmanb/sofa/nib/actorspec"
)

// isActorspecImportPath reports whether path is a recognized marker package.
func isActorspecImportPath(path string) bool {
	return path == actorspecImportPath || path == nibActorspecImportPath
}

// packageLoadMode is the frozen go/packages load mode from the slice 124
// blueprint: full syntax, full type information and type sizes.
const packageLoadMode = packages.NeedName |
	packages.NeedFiles |
	packages.NeedCompiledGoFiles |
	packages.NeedImports |
	packages.NeedTypes |
	packages.NeedTypesSizes |
	packages.NeedSyntax |
	packages.NeedTypesInfo

// parsedSpec carries the private parse context (fset/types/AST) that the
// validator needs. It never leaks into ActorSpecIR consumers.
type parsedSpec struct {
	fset *token.FileSet
	pkg  *packages.Package
	file *ast.File
	path string
	info *types.Info

	funcs map[string]*ast.FuncDecl

	// roles binds each action's parameters to their go/types objects so role
	// classification never depends on identifier spelling.
	roles map[*ast.FuncDecl]*declRoles

	ctrlType       string
	domainIface    string
	effectsIface   string
	effectsTargets map[*types.Func]MethodSignatureIR
	actionDecls    []*ast.FuncDecl
	// projectionTypes records typed projection structs returned by
	// actorspec.Eval[Proj](...) so their field shapes enter the IR.
	projectionTypes map[string]bool
}

// ParseFile loads the spec file at specPath (or the single `//sofa:actor` file
// inside a directory) and lowers it into ActorSpecIR. Go compile errors are
// reported verbatim so a broken spec never reaches the backends.
func ParseFile(specPath string) (*ActorSpecIR, error) {
	abs, err := resolveSpecPath(specPath)
	if err != nil {
		return nil, err
	}
	parsed, err := loadParsedSpec(abs)
	if err != nil {
		return nil, err
	}
	return buildIR(parsed)
}

// Check parses and validates a spec in one call.
func Check(specPath string) (*ActorSpecIR, []Issue, error) {
	ir, err := ParseFile(specPath)
	if err != nil {
		return nil, nil, err
	}
	return ir, Validate(ir), nil
}

// resolveSpecPath turns a file or directory argument into the absolute spec
// file path.
func resolveSpecPath(specPath string) (string, error) {
	if strings.TrimSpace(specPath) == "" {
		return "", errors.New("specgen: --spec path is empty")
	}
	abs, err := filepath.Abs(specPath)
	if err != nil {
		return "", fmt.Errorf("specgen: resolve %q: %w", specPath, err)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("specgen: %w", err)
	}
	if !st.IsDir() {
		return abs, nil
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return "", fmt.Errorf("specgen: read %s: %w", abs, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		candidate := filepath.Join(abs, name)
		//nolint:gosec // G304: candidate is a .go entry enumerated from the operator-supplied spec directory
		src, err := os.ReadFile(candidate)
		if err != nil {
			return "", fmt.Errorf("specgen: read %s: %w", candidate, err)
		}
		if strings.Contains(string(src), "//sofa:actor") {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("specgen: no //sofa:actor spec file found in %s", abs)
}

// loadParsedSpec loads the containing Go package and pins the requested file.
func loadParsedSpec(abs string) (*parsedSpec, error) {
	cfg := &packages.Config{
		Mode: packageLoadMode,
		Dir:  filepath.Dir(abs),
	}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		return nil, fmt.Errorf("specgen: load %s: %w", abs, err)
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("specgen: no Go package loaded for %s", abs)
	}
	pkg := pkgs[0]
	if len(pkg.Errors) > 0 {
		first := pkg.Errors[0]
		if first.Pos != "" {
			return nil, fmt.Errorf("specgen: %s: %s", first.Pos, first.Msg)
		}
		return nil, fmt.Errorf("specgen: %s: %s", abs, first.Msg)
	}
	if pkg.Types == nil || pkg.TypesInfo == nil || pkg.Fset == nil {
		return nil, fmt.Errorf("specgen: %s: package type information unavailable", abs)
	}
	var file *ast.File
	for _, syntax := range pkg.Syntax {
		if sameFilePath(pkg.Fset.Position(syntax.Pos()).Filename, abs) {
			file = syntax
			break
		}
	}
	if file == nil {
		return nil, fmt.Errorf("specgen: %s is not part of package %s", abs, pkg.PkgPath)
	}
	parsed := &parsedSpec{
		fset:  pkg.Fset,
		pkg:   pkg,
		file:  file,
		path:  abs,
		info:  pkg.TypesInfo,
		funcs: map[string]*ast.FuncDecl{},
		roles: map[*ast.FuncDecl]*declRoles{},
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || fn.Recv != nil {
			continue
		}
		parsed.funcs[fn.Name.Name] = fn
	}
	return parsed, nil
}

func sameFilePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return filepath.Clean(absA) == filepath.Clean(absB)
}

// buildIR translates the parsed package into the frozen intermediate
// representation.
func buildIR(p *parsedSpec) (*ActorSpecIR, error) {
	actorKV, err := p.actorDirective()
	if err != nil {
		return nil, err
	}
	ir := &ActorSpecIR{
		Name:       actorKV["name"],
		ActorType:  actorKV["type"],
		Package:    actorKV["package"],
		DomainType: actorKV["domain_type"],
		File:       p.path,
		parsed:     p,
	}
	// The directive is mandatory: a spec without it cannot be generated.
	if ir.Name == "" {
		return nil, p.errorf(p.file, "specgen: //sofa:actor directive is missing the name= field")
	}
	if ir.ActorType == "" {
		ir.ActorType = ir.Name
	}
	if ir.Package == "" {
		ir.Package = p.pkg.Name
	}
	switch ctor := actorKV["constructor"]; ctor {
	case "":
	case "manual":
		ir.ManualConstructor = true
	default:
		return nil, p.errorf(p.file, "specgen: //sofa:actor constructor=%s is unsupported (only constructor=manual is accepted)", ctor)
	}
	switch runtime := actorKV["runtime"]; runtime {
	case "", RuntimeActor:
		ir.Runtime = RuntimeActor
	case RuntimeMemory:
		ir.Runtime = RuntimeMemory
	default:
		return nil, p.errorf(p.file, "specgen: //sofa:actor runtime=%s is unsupported (only runtime=actor or runtime=memory is accepted)", runtime)
	}

	if err := p.collectFileDirectives(ir); err != nil {
		return nil, err
	}
	if err := p.collectParams(ir); err != nil {
		return nil, err
	}
	if err := p.collectCtrlFields(ir); err != nil {
		return nil, err
	}
	p.collectEnums(ir)
	p.collectStructs(ir)
	if err := p.collectInterfaces(ir); err != nil {
		return nil, err
	}
	ir.EffectsType = p.effectsIface
	if err := p.collectActions(ir); err != nil {
		return nil, err
	}
	p.collectPredicates(ir)
	p.collectImports(ir)
	// Qualified structs resolve through the qualifier map, so they are collected
	// after the imports the spec file declares.
	p.collectQualifiedStructs(ir)
	return ir, nil
}

// collectImports records the qualifier -> import path map of every package the
// spec file imports. The Go backend needs it to emit a complete, content-scanned
// import block for spec-declared types such as time.Duration or
// registry.WorkerDeadNotification, and to fail closed on an unresolvable
// qualifier instead of writing unbuildable Go.
func (p *parsedSpec) collectImports(ir *ActorSpecIR) {
	byPath := map[string]string{}
	if p.pkg.Types != nil {
		for _, imported := range p.pkg.Types.Imports() {
			byPath[imported.Path()] = imported.Name()
		}
	}
	out := map[string]string{}
	for _, spec := range p.file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		// internal/actorspec is a marker package the generated code must never
		// import (blueprint §3.1.2), so it never enters the resolution map.
		if isActorspecImportPath(path) {
			continue
		}
		qualifier := byPath[path]
		if spec.Name != nil {
			qualifier = spec.Name.Name
		}
		if qualifier == "" || qualifier == "_" || qualifier == "." {
			continue
		}
		out[qualifier] = path
	}
	if len(out) > 0 {
		ir.Imports = out
	}
}

// errorf renders a positioned parse error.
func (p *parsedSpec) errorf(node ast.Node, format string, args ...any) error {
	position := p.fset.Position(node.Pos())
	return fmt.Errorf("%s:%d:%d: %s", position.Filename, position.Line, position.Column, fmt.Sprintf(format, args...))
}

// lineCol returns the 1-based line and column of a position.
func (p *parsedSpec) lineCol(pos token.Pos) (int, int) {
	position := p.fset.Position(pos)
	return position.Line, position.Column
}

// actorDirective scans every comment group of the file for //sofa:actor.
func (p *parsedSpec) actorDirective() (map[string]string, error) {
	for _, group := range p.comments() {
		raw, ok := directive(group, "sofa:actor")
		if !ok {
			continue
		}
		kv, err := parseKVList(raw)
		if err != nil {
			return nil, p.errorf(group.List[0], "specgen: malformed //sofa:actor directive: %v", err)
		}
		return kv, nil
	}
	return nil, nil
}

// collectFileDirectives reads //tla:model_set and //tla:bound directives.
func (p *parsedSpec) collectFileDirectives(ir *ActorSpecIR) error {
	for _, comment := range p.comments() {
		if _, ok := directive(comment, "sofa:compose_only"); ok {
			ir.ComposeOnly = true
		}
		if raw, ok := directive(comment, "tla:model_set"); ok {
			set, err := p.parseModelSet(comment.List[0], raw)
			if err != nil {
				return err
			}
			ir.ModelSets = append(ir.ModelSets, set)
		}
		if raw, ok := directive(comment, "tla:bound"); ok {
			bound, err := p.parseModelBound(comment.List[0], raw)
			if err != nil {
				return err
			}
			ir.ModelBounds = append(ir.ModelBounds, bound)
		}
	}
	return nil
}

// comments returns every comment as its own single-line group so directives
// sharing a comment block are all discovered.
func (p *parsedSpec) comments() []*ast.CommentGroup {
	var out []*ast.CommentGroup
	for _, group := range p.file.Comments {
		for _, comment := range group.List {
			out = append(out, &ast.CommentGroup{List: []*ast.Comment{comment}})
		}
	}
	return out
}

func (p *parsedSpec) parseModelSet(node ast.Node, raw string) (ModelSetIR, error) {
	name, value, ok := strings.Cut(raw, "=")
	if !ok {
		return ModelSetIR{}, p.errorf(node, "specgen: //tla:model_set requires `Name = {a, b}`")
	}
	set := ModelSetIR{Name: strings.TrimSpace(name)}
	set.Line, set.Col = p.lineCol(node.Pos())
	values, err := parseModelSetLiteral(set.Name, value)
	if err != nil {
		return ModelSetIR{}, p.errorf(node, "%s", err)
	}
	set.Values = values
	return set, nil
}

// parseModelSetLiteral parses the value half of a `//tla:model_set Name = {a, b}`
// directive. It is shared with the cross-actor compose parser.
func parseModelSetLiteral(name, value string) ([]string, error) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "{") || !strings.HasSuffix(value, "}") {
		return nil, fmt.Errorf("specgen: //tla:model_set %s value must be a {a, b} set literal", name)
	}
	var values []string
	for _, item := range strings.Split(value[1:len(value)-1], ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if unquoted, err := strconv.Unquote(item); err == nil {
			item = unquoted
		}
		values = append(values, item)
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("specgen: //tla:model_set %s must declare at least one value", name)
	}
	return values, nil
}

func (p *parsedSpec) parseModelBound(node ast.Node, raw string) (ModelBoundIR, error) {
	name, value, ok := strings.Cut(raw, "=")
	if !ok {
		return ModelBoundIR{}, p.errorf(node, "specgen: //tla:bound requires `Name = Int`")
	}
	bound := ModelBoundIR{Name: strings.TrimSpace(name)}
	bound.Line, bound.Col = p.lineCol(node.Pos())
	number, err := parseModelBoundValue(bound.Name, value)
	if err != nil {
		return ModelBoundIR{}, p.errorf(node, "%s", err)
	}
	bound.Value = number
	return bound, nil
}

// parseModelBoundValue parses the value half of a `//tla:bound Name = Int`
// directive. It is shared with the cross-actor compose parser.
func parseModelBoundValue(name, value string) (int, error) {
	if name == "" {
		return 0, fmt.Errorf("specgen: //tla:bound requires a bound name")
	}
	number, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || number <= 0 {
		return 0, fmt.Errorf("specgen: //tla:bound %s must be a positive integer", name)
	}
	return number, nil
}

// collectParams discovers the ctx/ctrl/domain/effects parameters and the ctrl
// struct type from the spec actions.
func (p *parsedSpec) collectParams(ir *ActorSpecIR) error {
	for _, decl := range p.file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || fn.Recv != nil {
			continue
		}
		_, hasRPC := directive(fn.Doc, "sofa:rpc")
		if !hasRPC && !isActionName(fn.Name.Name) {
			continue
		}
		p.actionDecls = append(p.actionDecls, fn)
		roles, err := p.classifyDeclParams(fn)
		if err != nil {
			return err
		}
		p.roles[fn] = roles
	}
	if len(p.actionDecls) == 0 {
		return p.errorf(p.file, "specgen: no //sofa:rpc action functions found in %s", p.path)
	}
	if p.ctrlType == "" {
		return p.errorf(p.file, "specgen: no *Ctrl control-state parameter found in any action")
	}
	ir.CtrlType = p.ctrlType
	return nil
}

func (p *parsedSpec) classifyDeclParams(fn *ast.FuncDecl) (*declRoles, error) {
	roles := newDeclRoles()
	if fn.Type.Params == nil {
		return nil, p.errorf(fn, "specgen: action %s has no parameters", fn.Name.Name)
	}
	for _, field := range fn.Type.Params.List {
		role := p.paramRole(field.Type)
		for _, name := range field.Names {
			obj, _ := p.info.Defs[name].(*types.Var)
			switch role {
			case RoleCtx:
				if roles.ctx == nil {
					roles.ctx, roles.ctxName = obj, name.Name
				}
			case RoleCtrl:
				if roles.ctrl == nil {
					roles.ctrl, roles.ctrlName = obj, name.Name
				}
				if p.ctrlType == "" {
					p.ctrlType = p.ctrlNamedType(field.Type)
				}
			case RoleDomain:
				roles.domains[obj] = true
				if iface := p.namedTypeName(field.Type); iface != "" && p.domainIface == "" {
					p.domainIface = iface
				}
			case RoleEffects:
				roles.effects[obj] = true
				if iface := p.namedTypeName(field.Type); iface != "" && p.effectsIface == "" {
					p.effectsIface = iface
				}
			}
		}
	}
	return roles, nil
}

// rolesFor returns the typed parameter bindings of one action.
func (p *parsedSpec) rolesFor(fn *ast.FuncDecl) *declRoles {
	if roles, ok := p.roles[fn]; ok {
		return roles
	}
	return newDeclRoles()
}

// paramRole classifies one parameter using go/types, never by parameter name.
func (p *parsedSpec) paramRole(expr ast.Expr) string {
	t := p.info.TypeOf(expr)
	if t == nil {
		return RoleRequest
	}
	base := t
	if ptr, ok := base.(*types.Pointer); ok {
		base = ptr.Elem()
	}
	base = types.Unalias(base)
	if named, ok := base.(*types.Named); ok {
		if obj := named.Obj(); obj.Pkg() != nil && isActorspecImportPath(obj.Pkg().Path()) && obj.Name() == "Ctx" {
			return RoleCtx
		}
	}
	if types.Implements(t, p.markerInterface("Domain")) {
		return RoleDomain
	}
	if types.Implements(t, p.markerInterface("Effects")) {
		return RoleEffects
	}
	if named, ok := base.(*types.Named); ok {
		if _, isStruct := named.Underlying().(*types.Struct); isStruct && strings.HasSuffix(named.Obj().Name(), "Ctrl") {
			return RoleCtrl
		}
	}
	return RoleRequest
}

// markerInterface resolves actorspec.Domain / actorspec.Effects from the loaded
// import graph, falling back to a synthesized marker signature.
func (p *parsedSpec) markerInterface(name string) *types.Interface {
	for _, path := range []string{actorspecImportPath, nibActorspecImportPath} {
		if imported, ok := p.pkg.Imports[path]; ok && imported.Types != nil {
			if obj, ok := imported.Types.Scope().Lookup(name).(*types.TypeName); ok {
				if iface, ok := obj.Type().Underlying().(*types.Interface); ok {
					return iface.Complete()
				}
			}
		}
	}
	fn := types.NewFunc(token.NoPos, p.pkg.Types, "IsActor"+name, types.NewSignatureType(nil, nil, nil, nil, nil, false))
	return types.NewInterfaceType([]*types.Func{fn}, nil).Complete()
}

func (p *parsedSpec) ctrlNamedType(expr ast.Expr) string {
	if ptr, ok := p.info.TypeOf(expr).(*types.Pointer); ok {
		if named, ok := ptr.Elem().(*types.Named); ok {
			return named.Obj().Name()
		}
	}
	return ""
}

func (p *parsedSpec) namedTypeName(expr ast.Expr) string {
	if named, ok := p.info.TypeOf(expr).(*types.Named); ok {
		return named.Obj().Name()
	}
	return ""
}

// collectCtrlFields parses the *Ctrl struct fields and their tla tags.
func (p *parsedSpec) collectCtrlFields(ir *ActorSpecIR) error {
	spec := p.findTypeSpec(p.ctrlType)
	if spec == nil {
		return p.errorf(p.file, "specgen: control-state struct %s not found", p.ctrlType)
	}
	structType, ok := spec.Type.(*ast.StructType)
	if !ok {
		return p.errorf(spec, "specgen: control-state type %s must be a struct", p.ctrlType)
	}
	if structType.Fields == nil {
		return nil
	}
	for _, field := range structType.Fields.List {
		tagRaw := ""
		if field.Tag != nil {
			unquoted, err := strconv.Unquote(field.Tag.Value)
			if err != nil {
				return p.errorf(field, "specgen: invalid struct tag on %s", p.ctrlType)
			}
			tagRaw = unquoted
		}
		tlaTag := reflect.StructTag(tagRaw).Get("tla")
		attrs, err := splitTLATag(tlaTag)
		if err != nil {
			return p.errorf(field, "specgen: invalid tla tag %q: %v", tlaTag, err)
		}
		jsonTag := reflect.StructTag(tagRaw).Get("json")
		for _, name := range field.Names {
			line, col := p.lineCol(name.Pos())
			ir.CtrlFields = append(ir.CtrlFields, CtrlFieldIR{
				Name:     name.Name,
				GoType:   p.typeString(field.Type),
				TLATag:   tlaTag,
				TLAAttrs: attrs,
				JSONTag:  jsonTag,
				Line:     line,
				Col:      col,
			})
		}
	}
	return nil
}

// collectEnums records spec-local named enums together with their declared
// constants, in source order. The Go backend re-declares them verbatim so a
// generated actorspec.Eval switch keeps the spec's constant names.
func (p *parsedSpec) collectEnums(ir *ActorSpecIR) {
	collected, index := p.collectEnumTypes()
	p.collectEnumConsts(collected, index)
	for _, enum := range collected {
		if len(enum.Consts) == 0 {
			continue
		}
		ir.Enums = append(ir.Enums, enum)
	}
}

func (p *parsedSpec) collectEnumTypes() ([]EnumIR, map[string]int) {
	index := map[string]int{}
	var collected []EnumIR
	for _, decl := range p.file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			typeSpec, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			switch typeSpec.Type.(type) {
			case *ast.StructType, *ast.InterfaceType, *ast.MapType, *ast.ArrayType, *ast.ChanType, *ast.FuncType:
				continue
			}
			if _, dup := index[typeSpec.Name.Name]; dup {
				continue
			}
			index[typeSpec.Name.Name] = len(collected)
			collected = append(collected, EnumIR{Name: typeSpec.Name.Name, Underlying: p.renderNode(typeSpec.Type)})
		}
	}
	return collected, index
}

func (p *parsedSpec) collectEnumConsts(collected []EnumIR, index map[string]int) {
	for _, decl := range p.file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		inherited := ""
		for _, spec := range gen.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			typeName := inherited
			if valueSpec.Type != nil {
				typeName = identName(valueSpec.Type)
				inherited = typeName
			}
			position, ok := index[typeName]
			if !ok {
				continue
			}
			p.appendEnumConsts(&collected[position], valueSpec)
		}
	}
}

func (p *parsedSpec) appendEnumConsts(enum *EnumIR, valueSpec *ast.ValueSpec) {
	for i, name := range valueSpec.Names {
		value := ""
		if i < len(valueSpec.Values) {
			value = p.renderNode(valueSpec.Values[i])
		}
		line, col := p.lineCol(name.Pos())
		enum.Consts = append(enum.Consts, EnumConstIR{
			Name:  name.Name,
			Value: value,
			Line:  line,
			Col:   col,
		})
	}
}

// collectStructs records the field shape of every struct type declared in the
// spec file, in source order. The TLA+ backend needs them to model record
// values stored in ctrl containers; the Go backend ignores them because the
// spec-declared type is re-emitted verbatim by collectEnums/anonymous handling.
func (p *parsedSpec) collectStructs(ir *ActorSpecIR) {
	index := map[string]int{}
	for _, typeSpec := range p.typeSpecs() {
		structType, ok := typeSpec.Type.(*ast.StructType)
		if !ok {
			continue
		}
		if _, dup := index[typeSpec.Name.Name]; dup {
			continue
		}
		index[typeSpec.Name.Name] = len(ir.Structs)
		ir.Structs = append(ir.Structs, StructIR{Name: typeSpec.Name.Name, Fields: p.structFields(structType)})
	}
}

func (p *parsedSpec) typeSpecs() []*ast.TypeSpec {
	var out []*ast.TypeSpec
	for _, decl := range p.file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			typeSpec, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			out = append(out, typeSpec)
		}
	}
	return out
}

func (p *parsedSpec) structFields(structType *ast.StructType) []StructFieldIR {
	fields := make([]StructFieldIR, 0, len(structType.Fields.List))
	for _, field := range structType.Fields.List {
		typeName := p.renderNode(field.Type)
		ref := p.fieldHasReference(field.Type)
		for _, name := range field.Names {
			fields = append(fields, StructFieldIR{Name: name.Name, GoType: typeName, Ref: ref})
		}
	}
	return fields
}

func (p *parsedSpec) fieldHasReference(expr ast.Expr) bool {
	if p.info == nil {
		return true
	}
	typ := p.info.TypeOf(expr)
	if typ == nil {
		return true
	}
	return goTypeHasReference(typ, map[types.Type]bool{})
}

// collectQualifiedStructs records the field shape of every request and response
// struct an action binds through an imported package. A spec that points a
// //sofa:rpc binding straight at a frozen production protocol type never
// re-declares that type locally, so the TLA+ backend has to read the field list
// from the imported package instead of assuming the spec file owns it.
//
// The rendered Go type keeps only the base shape (string, int64, []string, ...)
// because that is exactly what the TLA+ backend inspects to pick a model set or
// a bound; a field whose shape is another imported struct stays a named type the
// backend fails closed on.
func (p *parsedSpec) collectQualifiedStructs(ir *ActorSpecIR) {
	index := make(map[string]bool, len(ir.Structs))
	for _, s := range ir.Structs {
		index[s.Name] = true
	}
	imported := map[string]*types.Package{}
	if p.pkg.Types != nil {
		for _, pkg := range p.pkg.Types.Imports() {
			imported[pkg.Path()] = pkg
		}
	}
	p.collectActionStructs(ir, index, imported)
	p.collectProjectionStructs(ir, index, imported)
}

func (p *parsedSpec) collectActionStructs(ir *ActorSpecIR, index map[string]bool, imported map[string]*types.Package) {
	for _, action := range ir.Actions {
		for _, binding := range []string{action.Req, action.Resp, action.CoalescedResp} {
			// The backend looks the struct up under the exact directive text, so
			// that is the name the field list is registered under.
			binding = strings.TrimSpace(binding)
			if binding == "" || index[binding] {
				continue
			}
			fields, found := resolveQualifiedStruct(ir, index, imported, binding)
			if !found {
				continue
			}
			index[binding] = true
			ir.Structs = append(ir.Structs, StructIR{Name: binding, Fields: fields})
		}
	}
}

func resolveQualifiedStruct(ir *ActorSpecIR, index map[string]bool, imported map[string]*types.Package, binding string) ([]StructFieldIR, bool) {
	for _, name := range qualifiedStructCandidates(binding) {
		if index[name] {
			continue
		}
		if fields, found := qualifiedStructFields(ir, imported, name); found {
			return fields, true
		}
	}
	return nil, false
}

func (p *parsedSpec) collectProjectionStructs(ir *ActorSpecIR, index map[string]bool, imported map[string]*types.Package) {
	projectionNames := make([]string, 0, len(p.projectionTypes))
	for name := range p.projectionTypes {
		projectionNames = append(projectionNames, name)
	}
	sort.Strings(projectionNames)
	for _, binding := range projectionNames {
		if binding == "" || index[binding] {
			continue
		}
		fields, found := qualifiedStructFields(ir, imported, binding)
		if !found {
			continue
		}
		index[binding] = true
		ir.Structs = append(ir.Structs, StructIR{Name: binding, Fields: fields})
	}
}

// qualifiedStructCandidates lists the spellings a binding may be looked up under:
// the raw directive text, the de-pointered form and, for a package-qualified
// type, the bare type name.
func qualifiedStructCandidates(binding string) []string {
	binding = strings.TrimSpace(binding)
	if binding == "" {
		return nil
	}
	out := []string{binding}
	trimmed := strings.TrimPrefix(binding, "*")
	if trimmed != binding {
		out = append(out, trimmed)
	}
	if _, name, ok := strings.Cut(trimmed, "."); ok {
		out = append(out, name)
	}
	return out
}

// qualifiedStructFields resolves one package-qualified struct name through the
// spec file's qualifier map and returns its field list.
func qualifiedStructFields(ir *ActorSpecIR, imported map[string]*types.Package, name string) ([]StructFieldIR, bool) {
	qualifier, typeName, ok := strings.Cut(name, ".")
	if !ok {
		return nil, false
	}
	path, ok := ir.Imports[qualifier]
	if !ok {
		return nil, false
	}
	pkg := imported[path]
	if pkg == nil {
		return nil, false
	}
	obj := pkg.Scope().Lookup(typeName)
	if obj == nil {
		return nil, false
	}
	// The binding may name a transitional type alias (type X = otherpkg.X)
	// rather than the frozen production struct, so the field list has to be read
	// through the alias hop instead of failing closed.
	unaliased := types.Unalias(obj.Type())
	named, ok := unaliased.(*types.Named)
	if !ok {
		return nil, false
	}
	st, ok := named.Underlying().(*types.Struct)
	if !ok {
		return nil, false
	}
	fields := make([]StructFieldIR, 0, st.NumFields())
	seen := make(map[string]bool, st.NumFields())
	for i := 0; i < st.NumFields(); i++ {
		field := st.Field(i)
		seen[field.Name()] = true
		fields = append(fields, StructFieldIR{
			Name:   field.Name(),
			GoType: types.TypeString(field.Type(), func(*types.Package) string { return "" }),
			Ref:    goTypeHasReference(field.Type(), map[types.Type]bool{}),
		})
	}
	for i := 0; i < named.NumMethods(); i++ {
		method := named.Method(i)
		if !method.Exported() || seen[method.Name()] {
			continue
		}
		sig, ok := method.Type().(*types.Signature)
		if !ok || sig.Params().Len() != 0 || sig.Results().Len() != 1 {
			continue
		}
		result := sig.Results().At(0).Type()
		fields = append(fields, StructFieldIR{
			Name:   method.Name(),
			GoType: types.TypeString(result, func(*types.Package) string { return "" }),
			Ref:    goTypeHasReference(result, map[types.Type]bool{}),
		})
	}
	return fields, true
}

// outcomeMethodEnum resolves a projection's Outcome() accessor result enum.
func outcomeMethodEnum(named *types.Named) (*types.Named, bool) {
	for i := 0; i < named.NumMethods(); i++ {
		method := named.Method(i)
		if method.Name() != "Outcome" {
			continue
		}
		sig, ok := method.Type().(*types.Signature)
		if !ok || sig.Params().Len() != 0 || sig.Results().Len() != 1 {
			continue
		}
		enum, ok := types.Unalias(sig.Results().At(0).Type()).(*types.Named)
		if !ok {
			return nil, true
		}
		return enum, true
	}
	return nil, false
}

// goTypeHasReference reports whether t can carry a reference-bearing value
// (map, slice, pointer, interface, channel or func) either directly or through
// nested struct fields. Plain scalars, named scalar enums and value-only
// structs stay false so scalar read-only projections remain zero-copy.
func goTypeHasReference(t types.Type, visiting map[types.Type]bool) bool {
	if t == nil {
		return true
	}
	t = types.Unalias(t)
	if visiting[t] {
		return false
	}
	visiting[t] = true
	defer delete(visiting, t)
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return false
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if goTypeHasReference(u.Field(i).Type(), visiting) {
				return true
			}
		}
		return false
	case *types.Array:
		return goTypeHasReference(u.Elem(), visiting)
	default:
		return true
	}
}

// findTypeSpec locates a type declaration in the file, then anywhere in the
// package.
func (p *parsedSpec) findTypeSpec(name string) *ast.TypeSpec {
	if spec := findTypeSpecInFile(p.file, name); spec != nil {
		return spec
	}
	for _, syntax := range p.pkg.Syntax {
		if spec := findTypeSpecInFile(syntax, name); spec != nil {
			return spec
		}
	}
	return nil
}

func findTypeSpecInFile(file *ast.File, name string) *ast.TypeSpec {
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			typeSpec, ok := spec.(*ast.TypeSpec)
			if ok && typeSpec.Name.Name == name {
				return typeSpec
			}
		}
	}
	return nil
}

// collectInterfaces reads Domain/Effects interface method signatures together
// with their //tla:rpc target annotations. Each interface keeps its own
// deduplication state so a Domain method sharing a name with an Effects method
// never discards the Effects annotation.
func (p *parsedSpec) collectInterfaces(ir *ActorSpecIR) error {
	if p.domainIface != "" {
		methods, err := p.interfaceMethods(p.domainIface, map[string]bool{}, 0)
		if err != nil {
			return err
		}
		ir.DomainMethods = append(ir.DomainMethods, methods...)
	}
	if p.effectsIface != "" {
		methods, err := p.interfaceMethods(p.effectsIface, map[string]bool{}, 0)
		if err != nil {
			return err
		}
		ir.EffectsMethods = append(ir.EffectsMethods, methods...)
	}
	p.effectsTargets = p.bindEffectsMethods(ir.EffectsMethods)
	return nil
}

// bindEffectsMethods maps the resolved *types.Func of every Effects interface
// method to its lowered signature so [SPEC006] can match calls by identity
// instead of by spelling.
func (p *parsedSpec) bindEffectsMethods(methods []MethodSignatureIR) map[*types.Func]MethodSignatureIR {
	byName := map[string]MethodSignatureIR{}
	for _, method := range methods {
		byName[method.Name] = method
	}
	out := map[*types.Func]MethodSignatureIR{}
	if p.pkg.Types == nil {
		return out
	}
	obj, ok := p.pkg.Types.Scope().Lookup(p.effectsIface).(*types.TypeName)
	if !ok {
		return out
	}
	iface, ok := obj.Type().Underlying().(*types.Interface)
	if !ok {
		return out
	}
	iface = iface.Complete()
	for i := 0; i < iface.NumMethods(); i++ {
		fn := iface.Method(i)
		if signature, ok := byName[fn.Name()]; ok {
			out[fn] = signature
		}
	}
	return out
}

// interfaceMethods collects the declared methods of one interface, recursing
// into embedded spec interfaces while preserving the declaring comment
// annotations.
func (p *parsedSpec) interfaceMethods(name string, seen map[string]bool, depth int) ([]MethodSignatureIR, error) {
	if depth > 8 {
		return nil, nil
	}
	spec := p.findTypeSpec(name)
	if spec == nil {
		// An embedded interface declared outside this package (actorspec.Domain
		// / actorspec.Effects) carries no target annotations.
		return nil, nil
	}
	iface, ok := spec.Type.(*ast.InterfaceType)
	if !ok || iface.Methods == nil {
		return nil, p.errorf(spec, "specgen: %s must be an interface type", name)
	}
	var out []MethodSignatureIR
	for _, method := range iface.Methods.List {
		fn, ok := method.Type.(*ast.FuncType)
		if !ok {
			// Embedded interface: recurse so its annotations are preserved.
			embedded, err := p.interfaceMethods(p.embeddedInterfaceName(method.Type), seen, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, embedded...)
			continue
		}
		sigs, err := p.interfaceMethodSigs(method, fn, seen)
		if err != nil {
			return nil, err
		}
		out = append(out, sigs...)
	}
	return out, nil
}

func (p *parsedSpec) interfaceMethodSigs(method *ast.Field, fn *ast.FuncType, seen map[string]bool) ([]MethodSignatureIR, error) {
	var out []MethodSignatureIR
	for _, ident := range method.Names {
		if seen[ident.Name] {
			continue
		}
		seen[ident.Name] = true
		line, col := p.lineCol(ident.Pos())
		sig := MethodSignatureIR{Name: ident.Name, Line: line, Col: col}
		sig.Params = p.fieldTypes(fn.Params)
		sig.Results = p.fieldTypes(fn.Results)
		if err := p.applyRPCDirective(method, ident.Name, &sig); err != nil {
			return nil, err
		}
		out = append(out, sig)
	}
	return out, nil
}

func (p *parsedSpec) applyRPCDirective(method *ast.Field, name string, sig *MethodSignatureIR) error {
	raw, ok := directive(method.Doc, "tla:rpc")
	if !ok {
		return nil
	}
	kv, err := parseKVList(raw)
	if err != nil {
		return p.errorf(method, "specgen: malformed //tla:rpc directive on %s: %v", name, err)
	}
	target, ok := kv["target"]
	if !ok {
		return nil
	}
	actor, methodName, found := strings.Cut(target, ".")
	if !found {
		return p.errorf(method, "specgen: //tla:rpc target=%q must be Actor.Method", target)
	}
	sig.TargetActor = actor
	sig.TargetMethod = methodName
	return nil
}

// embeddedInterfaceName reports the local type name of an embedded interface.
func (p *parsedSpec) embeddedInterfaceName(expr ast.Expr) string {
	switch node := expr.(type) {
	case *ast.Ident:
		return node.Name
	case *ast.SelectorExpr:
		return node.Sel.Name
	}
	return ""
}

func (p *parsedSpec) fieldTypes(fields *ast.FieldList) []string {
	if fields == nil {
		return nil
	}
	var out []string
	for _, field := range fields.List {
		count := len(field.Names)
		if count == 0 {
			count = 1
		}
		for i := 0; i < count; i++ {
			out = append(out, p.typeString(field.Type))
		}
	}
	return out
}

// collectActions lowers every action function into ActionIR.
func (p *parsedSpec) collectActions(ir *ActorSpecIR) error {
	for _, fn := range p.actionDecls {
		binding, err := p.actionBinding(fn)
		if err != nil {
			return err
		}
		action, err := p.buildAction(fn, binding)
		if err != nil {
			return err
		}
		ir.Actions = append(ir.Actions, action)
	}
	return nil
}

func (p *parsedSpec) actionBinding(fn *ast.FuncDecl) (RPCBindingIR, error) {
	raw, ok := directive(fn.Doc, "sofa:rpc")
	if !ok {
		return RPCBindingIR{}, p.errorf(fn, "specgen: action %s is missing a //sofa:rpc method binding directive", fn.Name.Name)
	}
	kv, err := parseKVList(raw)
	if err != nil {
		return RPCBindingIR{}, p.errorf(fn, "specgen: malformed //sofa:rpc directive: %v", err)
	}
	binding := RPCBindingIR{
		Method:        kv["method"],
		Req:           kv["req"],
		Resp:          kv["resp"],
		CoalescedResp: kv["coalesced_resp"],
		RetryReminder: kv["retry_reminder"],
		Reminder:      kv["reminder"],
	}
	rawReadOnly := kv["readonly"]
	if rawReadOnly == "" {
		rawReadOnly = kv["read_only"]
	}
	if rawReadOnly != "" {
		readOnly, parseErr := strconv.ParseBool(rawReadOnly)
		if parseErr != nil {
			return RPCBindingIR{}, p.errorf(fn, "specgen: //sofa:rpc readonly=%q on %s is not a boolean", rawReadOnly, fn.Name.Name)
		}
		binding.ReadOnly = readOnly
	}
	binding.Line, binding.Col = p.lineCol(fn.Pos())
	for _, required := range []string{"method", "req", "resp"} {
		if bindingField(&binding, required) == "" {
			return RPCBindingIR{}, p.errorf(fn, "specgen: //sofa:rpc on %s is missing %s=", fn.Name.Name, required)
		}
	}
	if !token.IsExported(binding.Method) {
		return RPCBindingIR{}, p.errorf(fn, "specgen: //sofa:rpc method=%q must be an exported name", binding.Method)
	}
	return binding, nil
}

func bindingField(binding *RPCBindingIR, name string) string {
	switch name {
	case "method":
		return binding.Method
	case "req":
		return binding.Req
	case "resp":
		return binding.Resp
	}
	return ""
}

// lowerCtx carries the per-action lowering context: the declaring function and
// its typed parameter bindings.
type lowerCtx struct {
	fn     *ast.FuncDecl
	roles  *declRoles
	action *ActionIR
}

// buildAction lowers one action function body.
func (p *parsedSpec) buildAction(fn *ast.FuncDecl, binding RPCBindingIR) (ActionIR, error) {
	line, col := p.lineCol(fn.Pos())
	action := ActionIR{
		FuncName:      fn.Name.Name,
		Method:        binding.Method,
		Req:           binding.Req,
		Resp:          binding.Resp,
		CoalescedResp: binding.CoalescedResp,
		RetryReminder: binding.RetryReminder,
		Reminder:      binding.Reminder,
		ReadOnly:      binding.ReadOnly,
		Line:          line,
		Col:           col,
	}
	for _, field := range fn.Type.Params.List {
		role := p.paramRole(field.Type)
		typeName := p.typeString(field.Type)
		for _, name := range field.Names {
			action.Params = append(action.Params, ParamIR{Name: name.Name, Type: typeName, Role: role})
		}
	}
	ctx := &lowerCtx{fn: fn, roles: p.rolesFor(fn), action: &action}
	stages, err := p.parseBlock(fn.Body.List, ctx)
	if err != nil {
		return ActionIR{}, err
	}
	action.Stages = stages
	p.collectCallIndex(ctx)
	for _, stage := range action.Stages {
		if stage.Kind == StageSingleFlight {
			action.SingleFlight = true
			break
		}
	}
	if action.ReadOnly || strings.HasPrefix(fn.Name.Name, "Query_") {
		if err := p.validateReadOnlyAction(fn, &action); err != nil {
			return ActionIR{}, err
		}
	}
	return action, nil
}

// validateReadOnlyAction rejects a readonly action that mutates state or calls
// effects. A read-only action may only delegate to one pure domain query,
// either as a single Query_ return or as one domain call followed by an
// actorspec.DomainResp return.
func (p *parsedSpec) validateReadOnlyAction(fn *ast.FuncDecl, action *ActionIR) error {
	if len(action.Assignments) > 0 || len(action.Ranges) > 0 || len(action.Switches) > 0 ||
		len(action.ContainerOps) > 0 || len(action.Emits) > 0 || len(action.WakeSelfs) > 0 ||
		len(action.Reminders) > 0 || len(action.EffectsCalls) > 0 || action.SingleFlight {
		return p.errorf(fn, "specgen: read-only action %s may not mutate state, emit, wake, schedule or call effects", fn.Name.Name)
	}
	if action.DomainResp && len(action.Stages) == 2 {
		call, ret := action.Stages[0], action.Stages[1]
		if call.Kind == StageDomainCall && call.Call != nil && ret.Kind == StageReturn && len(ret.Values) == 1 {
			return nil
		}
	}
	if len(action.Stages) == 1 {
		ret := action.Stages[0]
		if ret.Kind == StageReturn && len(ret.Values) == 1 {
			domName := ""
			for _, param := range action.Params {
				if param.Role == RoleDomain {
					domName = param.Name
				}
			}
			if method, outcome, ok := goDomainValueCall(domName, ret.Values[0]); ok && method != "" && outcome == "" {
				return nil
			}
		}
	}
	if isPureReadOnlyStages(action.Stages) {
		return nil
	}
	return p.errorf(fn, "specgen: read-only action %s must delegate to exactly one domain query", fn.Name.Name)
}

func (p *parsedSpec) parseBlock(stmts []ast.Stmt, ctx *lowerCtx) ([]StageIR, error) {
	out := make([]StageIR, 0, len(stmts))
	for _, stmt := range stmts {
		if _, empty := stmt.(*ast.EmptyStmt); empty {
			continue
		}
		stage, err := p.parseStmt(stmt, ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, stage)
	}
	return out, nil
}

func (p *parsedSpec) parseStmt(stmt ast.Stmt, ctx *lowerCtx) (StageIR, error) {
	line, col := p.lineCol(stmt.Pos())
	switch s := stmt.(type) {
	case *ast.ExprStmt:
		if call, ok := s.X.(*ast.CallExpr); ok {
			return p.parseCallStmt(call, ctx, line, col), nil
		}
		expr := p.expr(s.X)
		return StageIR{Kind: StageExpr, Expr: &expr, Line: line, Col: col}, nil
	case *ast.AssignStmt:
		return p.parseAssignParts(s.Lhs, s.Rhs, s.Tok.String(), s.Tok == token.DEFINE, ctx, line, col)
	case *ast.IncDecStmt:
		target := p.expr(s.X)
		return StageIR{Kind: StageIncDec, Expr: &target, Operator: s.Tok.String(), Line: line, Col: col}, nil
	case *ast.DeclStmt:
		return p.parseDecl(s, ctx, line, col)
	case *ast.IfStmt:
		return p.parseIfStmt(s, ctx, line, col)
	case *ast.SwitchStmt:
		return p.parseSwitch(s, ctx, line, col)
	case *ast.RangeStmt:
		bounded, err := p.parseRange(s, ctx, line, col)
		if err != nil {
			return StageIR{}, err
		}
		return StageIR{Kind: StageRange, Range: &bounded, Line: line, Col: col}, nil
	case *ast.ReturnStmt:
		return p.parseReturnStmt(s, ctx, line, col)
	case *ast.BlockStmt:
		body, err := p.parseBlock(s.List, ctx)
		if err != nil {
			return StageIR{}, err
		}
		return StageIR{Kind: StageBlock, Body: body, Line: line, Col: col}, nil
	case *ast.LabeledStmt:
		return p.parseStmt(s.Stmt, ctx)
	case *ast.ForStmt, *ast.GoStmt, *ast.DeferStmt, *ast.SelectStmt, *ast.SendStmt, *ast.BranchStmt:
		// Forbidden forms stay lowerable as opaque stages so [SPEC001] reports
		// them instead of a load error.
		return StageIR{Kind: StageOther, Line: line, Col: col}, nil
	}
	return StageIR{}, p.errorf(stmt, "specgen: unsupported statement %T in the restricted spec dialect", stmt)
}

func (p *parsedSpec) parseIfStmt(s *ast.IfStmt, ctx *lowerCtx, line, col int) (StageIR, error) {
	stage := StageIR{Kind: StageIf, Line: line, Col: col}
	if s.Init != nil {
		init, err := p.parseStmt(s.Init, ctx)
		if err != nil {
			return StageIR{}, err
		}
		stage.Init = []StageIR{init}
	}
	cond := p.expr(s.Cond)
	stage.Expr = &cond
	body, err := p.parseBlock(s.Body.List, ctx)
	if err != nil {
		return StageIR{}, err
	}
	stage.Body = body
	if s.Else != nil {
		elseStages, err := p.parseElse(s.Else, ctx)
		if err != nil {
			return StageIR{}, err
		}
		stage.Else = elseStages
	}
	return stage, nil
}

func (p *parsedSpec) parseElse(elseStmt ast.Stmt, ctx *lowerCtx) ([]StageIR, error) {
	if alt, ok := elseStmt.(*ast.BlockStmt); ok {
		return p.parseBlock(alt.List, ctx)
	}
	elseStage, err := p.parseStmt(elseStmt, ctx)
	if err != nil {
		return nil, err
	}
	return []StageIR{elseStage}, nil
}

func (p *parsedSpec) parseReturnStmt(s *ast.ReturnStmt, ctx *lowerCtx, line, col int) (StageIR, error) {
	ret := ReturnIR{Line: line, Col: col}
	for _, result := range s.Results {
		if typeName, ok := p.domainRespType(result); ok {
			ctx.action.DomainResp = true
			if ctx.action.DomainRespType == "" {
				ctx.action.DomainRespType = typeName
			}
		}
		ret.Values = append(ret.Values, p.expr(result))
	}
	ctx.action.Returns = append(ctx.action.Returns, ret)
	return StageIR{Kind: StageReturn, Values: ret.Values, Line: line, Col: col}, nil
}

func (p *parsedSpec) parseDecl(stmt *ast.DeclStmt, ctx *lowerCtx, line, col int) (StageIR, error) {
	gen, ok := stmt.Decl.(*ast.GenDecl)
	if !ok || gen.Tok != token.VAR {
		return StageIR{}, p.errorf(stmt, "specgen: only `var` declarations are supported in a spec action")
	}
	if len(gen.Specs) != 1 {
		return StageIR{}, p.errorf(stmt, "specgen: one `var` declaration per statement is supported in a spec action")
	}
	spec, ok := gen.Specs[0].(*ast.ValueSpec)
	if !ok {
		return StageIR{}, p.errorf(stmt, "specgen: unsupported declaration in a spec action")
	}
	if len(spec.Values) == 0 {
		return StageIR{}, p.errorf(spec, "specgen: `var %s` without an initializer is not supported in a spec action; assign a value", spec.Names[0].Name)
	}
	targets := make([]ast.Expr, 0, len(spec.Names))
	for _, name := range spec.Names {
		targets = append(targets, name)
	}
	return p.parseAssignParts(targets, spec.Values, token.ASSIGN.String(), true, ctx, line, col)
}

func (p *parsedSpec) parseAssignParts(targets, values []ast.Expr, operator string, declared bool, ctx *lowerCtx, line, col int) (StageIR, error) {
	stage := StageIR{Kind: StageAssign, Operator: operator, Declared: declared, Line: line, Col: col}
	for _, target := range targets {
		stage.Targets = append(stage.Targets, p.expr(target))
	}
	for _, value := range values {
		stage.Values = append(stage.Values, p.expr(value))
	}
	ctx.action.Assignments = append(ctx.action.Assignments, AssignIR{
		Targets:  stage.Targets,
		Operator: operator,
		Values:   stage.Values,
		Declared: declared,
		Line:     line,
		Col:      col,
	})
	if len(values) == 1 {
		if projType, ok := p.projectionTypeOfExpr(values[0]); ok {
			stage.ProjectionType = projType
			if p.projectionTypes == nil {
				p.projectionTypes = map[string]bool{}
			}
			p.projectionTypes[projType] = true
		}
		if call, ok := values[0].(*ast.CallExpr); ok {
			if op, field, ok := p.containerOp(call, ctx.roles); ok {
				stage.ContainerOp = op
				stage.Field = field
				if op == OpSeqPrepend && len(stage.Values) == 1 && stage.Values[0].Kind == ExprCall {
					p.normalizeSeqPrepend(stage.Values[0].Args, call, ctx.roles)
				}
			}
		}
	}
	return stage, nil
}

// projectionTypeOfExpr reports the rendered projection struct type when node is
// an actorspec.Eval[Proj](...) call whose result is a named struct carrying an
// Outcome field.
func (p *parsedSpec) projectionTypeOfExpr(node ast.Expr) (string, bool) {
	call, ok := node.(*ast.CallExpr)
	if !ok {
		return "", false
	}
	named, ok := p.projectionResult(call)
	if !ok {
		return "", false
	}
	return p.typeStringOf(named), true
}

// projectionResult resolves an actorspec.Eval[Proj](...) call whose result is a
// named struct type.
func (p *parsedSpec) projectionResult(call *ast.CallExpr) (*types.Named, bool) {
	if call == nil {
		return nil, false
	}
	ref, ok := p.resolveCall(call)
	if !ok || ref.recv != nil || !p.isActorspecFunc(ref, "Eval") {
		return nil, false
	}
	t := p.info.Types[call].Type
	if t == nil {
		return nil, false
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return nil, false
	}
	if _, ok := named.Underlying().(*types.Struct); !ok {
		return nil, false
	}
	return named, true
}

func (p *parsedSpec) parseSwitch(stmt *ast.SwitchStmt, ctx *lowerCtx, line, col int) (StageIR, error) {
	stage := StageIR{Kind: StageSwitch, Line: line, Col: col}
	record := SwitchIR{Line: line, Col: col}
	if stmt.Init != nil {
		init, err := p.parseStmt(stmt.Init, ctx)
		if err != nil {
			return StageIR{}, err
		}
		stage.Init = []StageIR{init}
		record.Init = stage.Init
	}
	if stmt.Tag != nil {
		tag := p.expr(stmt.Tag)
		stage.Expr = &tag
		record.Tag = tag
		if _, call, ok := p.outcomeFor(ctx.fn, stmt); ok {
			record.OutcomeType = p.outcomeTypeName(call)
		}
	}
	if stmt.Body != nil {
		for _, clause := range stmt.Body.List {
			caseClause, ok := clause.(*ast.CaseClause)
			if !ok {
				continue
			}
			caseLine, caseCol := p.lineCol(caseClause.Pos())
			entry := CaseIR{IsDefault: caseClause.List == nil, Line: caseLine, Col: caseCol}
			for _, value := range caseClause.List {
				entry.Values = append(entry.Values, p.expr(value))
			}
			body, err := p.parseBlock(caseClause.Body, ctx)
			if err != nil {
				return StageIR{}, err
			}
			entry.Body = body
			record.Cases = append(record.Cases, entry)
		}
	}
	stage.Cases = record.Cases
	ctx.action.Switches = append(ctx.action.Switches, record)
	return stage, nil
}

func (p *parsedSpec) parseRange(stmt *ast.RangeStmt, ctx *lowerCtx, line, col int) (RangeStmtIR, error) {
	bounded := RangeStmtIR{Line: line, Col: col}
	if key, ok := stmt.Key.(*ast.Ident); ok {
		bounded.KeyVar = key.Name
	}
	if value, ok := stmt.Value.(*ast.Ident); ok {
		bounded.ValVar = value.Name
	}
	if field, ok := p.ctrlFieldOf(ctx.roles, stmt.X); ok {
		bounded.Container = field
		bounded.Kind = p.ctrlFieldKind(field)
	}
	body, err := p.parseBlock(stmt.Body.List, ctx)
	if err != nil {
		return RangeStmtIR{}, err
	}
	bounded.Body = body
	ctx.action.Ranges = append(ctx.action.Ranges, bounded)
	return bounded, nil
}

// ctrlFieldKind reports "map", "seq" or "scalar" for a control-state field.
func (p *parsedSpec) ctrlFieldKind(field string) string {
	obj, ok := p.pkg.Types.Scope().Lookup(p.ctrlType).(*types.TypeName)
	if !ok {
		return ""
	}
	structType, ok := obj.Type().Underlying().(*types.Struct)
	if !ok {
		return ""
	}
	for i := 0; i < structType.NumFields(); i++ {
		if structType.Field(i).Name() != field {
			continue
		}
		switch structType.Field(i).Type().Underlying().(type) {
		case *types.Map:
			return "map"
		case *types.Slice, *types.Array:
			return "seq"
		}
		return "scalar"
	}
	return ""
}

func (p *parsedSpec) parseCallStmt(call *ast.CallExpr, ctx *lowerCtx, line, col int) StageIR {
	record := p.callIR(call, line, col)
	ref, ok := p.resolveCall(call)
	if !ok {
		expr := p.expr(call)
		return StageIR{Kind: StageExpr, Expr: &expr, Line: line, Col: col}
	}
	if ctx.roles.isCtx(ref.recv) {
		switch ref.method {
		case "Require":
			guard := GuardIR{Expr: firstArg(call, p), Line: line, Col: col}
			ctx.action.Requires = append(ctx.action.Requires, guard)
			return StageIR{Kind: StageRequire, Expr: &guard.Expr, Call: &record, Role: RoleCtx, Line: line, Col: col}
		case "BranchRequire":
			guard := GuardIR{Expr: firstArg(call, p), Line: line, Col: col}
			ctx.action.BranchRequires = append(ctx.action.BranchRequires, guard)
			return StageIR{Kind: StageBranchRequire, Expr: &guard.Expr, Call: &record, Role: RoleCtx, Line: line, Col: col}
		case "SingleFlight":
			return StageIR{Kind: StageSingleFlight, Call: &record, Role: RoleCtx, Line: line, Col: col}
		case "Emit":
			ctx.action.Emits = append(ctx.action.Emits, record)
			return StageIR{Kind: StageEmit, Call: &record, Role: RoleCtx, Line: line, Col: col}
		case "WakeSelf":
			ctx.action.WakeSelfs = append(ctx.action.WakeSelfs, record)
			return StageIR{Kind: StageWakeSelf, Call: &record, Role: RoleCtx, Line: line, Col: col}
		case "ScheduleReminder":
			ctx.action.Reminders = append(ctx.action.Reminders, record)
			return StageIR{Kind: StageScheduleReminder, Call: &record, Role: RoleCtx, Line: line, Col: col}
		case "CancelReminder":
			ctx.action.Reminders = append(ctx.action.Reminders, record)
			return StageIR{Kind: StageCancelReminder, Call: &record, Role: RoleCtx, Line: line, Col: col}
		}
		return StageIR{Kind: StageExpr, Call: &record, Role: RoleCtx, Line: line, Col: col}
	}
	if ctx.roles.isDomain(ref.recv) {
		return StageIR{Kind: StageDomainCall, Call: &record, Role: RoleDomain, Line: line, Col: col}
	}
	if ctx.roles.isEffects(ref.recv) {
		return StageIR{Kind: StageEffectsCall, Call: &record, Role: RoleEffects, Line: line, Col: col}
	}
	if op, field, ok := p.containerOp(call, ctx.roles); ok {
		if op == OpSeqPrepend {
			p.normalizeSeqPrepend(record.Args, call, ctx.roles)
		}
		return StageIR{Kind: StageContainerOp, Call: &record, ContainerOp: op, Field: field, Line: line, Col: col}
	}
	return StageIR{Kind: StageExpr, Call: &record, Line: line, Col: col}
}

// collectCallIndex rebuilds the flat Domain/Effects/container index in source
// order from the same complete walk, including calls nested inside expressions
// such as an Eval argument, an if condition or a range body.
func (p *parsedSpec) collectCallIndex(ctx *lowerCtx) {
	action := ctx.action
	action.DomainCalls = nil
	action.EffectsCalls = nil
	action.ContainerOps = nil
	ast.Inspect(ctx.fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		ref, ok := p.resolveCall(call)
		if !ok {
			return true
		}
		line, col := p.lineCol(call.Pos())
		record := p.callIR(call, line, col)
		switch {
		case ctx.roles.isEffects(ref.recv):
			action.EffectsCalls = append(action.EffectsCalls, record)
		case ctx.roles.isDomain(ref.recv):
			action.DomainCalls = append(action.DomainCalls, record)
		}
		if _, _, ok := p.containerOp(call, ctx.roles); ok {
			action.ContainerOps = append(action.ContainerOps, record)
		}
		return true
	})
}

// containerOp reports whether a call is one of the copy/mutation container
// primitives and which ctrl container field it touches. Both the callee package
// and the container root are resolved by identity.
func (p *parsedSpec) containerOp(call *ast.CallExpr, roles *declRoles) (string, string, bool) {
	ref, ok := p.resolveCall(call)
	if !ok || ref.recv != nil || !p.isActorspecFunc(ref, "") {
		return "", "", false
	}
	op, known := containerOpNames[ref.method]
	if !known || len(call.Args) == 0 {
		return "", "", false
	}
	if field, ok := p.ctrlFieldOf(roles, call.Args[0]); ok {
		return op, field, true
	}
	// actorspec.SeqPrepend keeps its idiomatic item-first Go signature, so the
	// mutated control sequence may be the second argument.
	if op == OpSeqPrepend && len(call.Args) == 2 {
		if field, ok := p.ctrlFieldOf(roles, call.Args[1]); ok {
			return op, field, true
		}
	}
	return "", "", false
}

// normalizeSeqPrepend reorders an item-first actorspec.SeqPrepend call into the
// container-first argument order every container-write backend expects.
func (p *parsedSpec) normalizeSeqPrepend(args []ExprIR, call *ast.CallExpr, roles *declRoles) {
	if len(args) != 2 || len(call.Args) != 2 {
		return
	}
	if _, ok := p.ctrlFieldOf(roles, call.Args[0]); ok {
		return
	}
	args[0], args[1] = args[1], args[0]
}

var containerOpNames = map[string]string{
	"SetAdd":     OpSetAdd,
	"SetDel":     OpSetDel,
	"MapSet":     OpMapSet,
	"MapDelete":  OpMapDelete,
	"MapReset":   OpMapReset,
	"SeqAppend":  OpSeqAppend,
	"SeqPrepend": OpSeqPrepend,
	"SeqRemove":  OpSeqRemove,
	"SeqTail":    OpSeqTail,
}

func (p *parsedSpec) callIR(call *ast.CallExpr, line, col int) CallIR {
	ref, _ := p.resolveCall(call)
	record := CallIR{Receiver: ref.recvName, Method: ref.method, Line: line, Col: col}
	for _, arg := range call.Args {
		record.Args = append(record.Args, p.expr(arg))
	}
	return record
}

func identName(expr ast.Expr) string {
	switch node := expr.(type) {
	case *ast.Ident:
		return node.Name
	case *ast.SelectorExpr:
		return node.Sel.Name
	}
	return ""
}

func firstArg(call *ast.CallExpr, p *parsedSpec) ExprIR {
	if len(call.Args) == 0 {
		return ExprIR{Kind: ExprIdent, Name: ""}
	}
	return p.expr(call.Args[0])
}

// isActionName reports whether a function name must carry a //sofa:rpc
// directive. The "On" prefix is deliberately never stripped: OnWorkerDead stays
// OnWorkerDead.
func isActionName(name string) bool {
	return strings.HasPrefix(name, "On") || strings.HasPrefix(name, "Query_")
}

// collectPredicates lowers Inv_* safety and Live_* liveness assertions.
func (p *parsedSpec) collectPredicates(ir *ActorSpecIR) {
	for _, decl := range p.file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || fn.Recv != nil {
			continue
		}
		name := fn.Name.Name
		if !strings.HasPrefix(name, "Inv_") && !strings.HasPrefix(name, "Live_") {
			continue
		}
		line, col := p.lineCol(fn.Pos())
		predicate := PredicateIR{Name: name, Line: line, Col: col}
		if len(fn.Body.List) == 1 {
			if ret, ok := fn.Body.List[0].(*ast.ReturnStmt); ok && len(ret.Results) == 1 {
				expr := p.expr(ret.Results[0])
				predicate.Expr = &expr
			}
		}
		if strings.HasPrefix(name, "Inv_") {
			ir.Invariants = append(ir.Invariants, predicate)
		} else {
			ir.Liveness = append(ir.Liveness, predicate)
		}
	}
}

// expr lowers one Go expression into ExprIR.
func (p *parsedSpec) expr(node ast.Expr) ExprIR {
	line, col := p.lineCol(node.Pos())
	switch e := node.(type) {
	case *ast.Ident:
		return ExprIR{Kind: ExprIdent, Name: e.Name, Line: line, Col: col}
	case *ast.BasicLit:
		return ExprIR{Kind: ExprLiteral, Value: e.Value, Line: line, Col: col}
	case *ast.SelectorExpr:
		inner := p.expr(e.X)
		return ExprIR{Kind: ExprSelector, Name: e.Sel.Name, X: &inner, Line: line, Col: col}
	case *ast.CallExpr:
		fn := p.expr(e.Fun)
		out := ExprIR{Kind: ExprCall, X: &fn, Ellipsis: e.Ellipsis.IsValid(), Line: line, Col: col}
		for _, arg := range e.Args {
			out.Args = append(out.Args, p.expr(arg))
		}
		return out
	case *ast.BinaryExpr:
		left := p.expr(e.X)
		right := p.expr(e.Y)
		return ExprIR{Kind: ExprBinary, Op: e.Op.String(), X: &left, Y: &right, Line: line, Col: col}
	case *ast.UnaryExpr:
		inner := p.expr(e.X)
		return ExprIR{Kind: ExprUnary, Op: e.Op.String(), X: &inner, Line: line, Col: col}
	case *ast.ParenExpr:
		inner := p.expr(e.X)
		return ExprIR{Kind: ExprParen, X: &inner, Line: line, Col: col}
	case *ast.IndexExpr:
		base := p.expr(e.X)
		index := p.expr(e.Index)
		return ExprIR{Kind: ExprIndex, X: &base, Y: &index, Line: line, Col: col}
	case *ast.SliceExpr:
		base := p.expr(e.X)
		out := ExprIR{Kind: ExprSlice, X: &base, Line: line, Col: col}
		if e.Low != nil {
			low := p.expr(e.Low)
			out.Low = &low
		}
		if e.High != nil {
			high := p.expr(e.High)
			out.High = &high
		}
		if e.Max != nil {
			max := p.expr(e.Max)
			out.Max = &max
		}
		return out
	case *ast.StarExpr:
		inner := p.expr(e.X)
		return ExprIR{Kind: ExprStar, X: &inner, Line: line, Col: col}
	case *ast.KeyValueExpr:
		key := p.expr(e.Key)
		value := p.expr(e.Value)
		return ExprIR{Kind: ExprKeyValue, X: &key, Y: &value, Line: line, Col: col}
	case *ast.CompositeLit:
		out := ExprIR{Kind: ExprCompositeLit, Line: line, Col: col}
		if e.Type != nil {
			typ := p.expr(e.Type)
			out.X = &typ
		}
		for _, elt := range e.Elts {
			out.Args = append(out.Args, p.expr(elt))
		}
		return out
	case *ast.FuncLit:
		return p.funcLitExpr(e, line, col)
	}
	return ExprIR{Kind: ExprOther, Value: p.renderNode(node), Line: line, Col: col}
}

func (p *parsedSpec) funcLitExpr(e *ast.FuncLit, line, col int) ExprIR {
	if e.Body == nil || len(e.Body.List) != 1 {
		return ExprIR{Kind: ExprOther, Value: p.renderNode(e), Line: line, Col: col}
	}
	ret, ok := e.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return ExprIR{Kind: ExprOther, Value: p.renderNode(e), Line: line, Col: col}
	}
	body := p.expr(ret.Results[0])
	out := ExprIR{Kind: ExprFuncLit, X: &body, Line: line, Col: col}
	if e.Type != nil && e.Type.Params != nil {
		for _, field := range e.Type.Params.List {
			paramType := p.typeString(field.Type)
			if paramType == "" {
				paramType = p.renderNode(field.Type)
			}
			for _, name := range field.Names {
				out.FuncParams = append(out.FuncParams, FuncParamIR{Name: name.Name, Type: paramType})
			}
		}
	}
	return out
}

func (p *parsedSpec) renderNode(node ast.Node) string {
	var sb strings.Builder
	if err := printer.Fprint(&sb, p.fset, node); err != nil {
		return ""
	}
	return sb.String()
}

// typeString renders a Go type as written, without package paths for the spec
// package itself.
// importAlias reports the alias the spec file declares for an import path so
// the generated code can keep reusing the spec's own qualifier spelling.
func (p *parsedSpec) importAlias(path string) (string, bool) {
	for _, spec := range p.file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil || importPath != path || spec.Name == nil {
			continue
		}
		switch spec.Name.Name {
		case "", "_", ".":
			return "", false
		}
		return spec.Name.Name, true
	}
	return "", false
}

func (p *parsedSpec) typeString(node ast.Expr) string {
	typ := p.info.TypeOf(node)
	if typ == nil {
		return p.renderNode(node)
	}
	return p.typeStringOf(typ)
}

func (p *parsedSpec) typeStringOf(typ types.Type) string {
	if typ == nil {
		return ""
	}
	return types.TypeString(typ, func(pkg *types.Package) string {
		if pkg == nil || (p.pkg.Types != nil && pkg.Path() == p.pkg.Types.Path()) {
			return ""
		}
		// The generated code reuses the spec file's own import aliases, so a
		// spec that aliases a package (regtypes ".../internal/actor/registry")
		// keeps that alias through parsing, generation and the import block.
		if alias, ok := p.importAlias(pkg.Path()); ok {
			return alias
		}
		return pkg.Name()
	})
}

// outcomeCall resolves the actorspec.Eval call a switch tag carries a result
// from. ok reports that the tag really is an Eval outcome; named is nil when
// the result type is not a named enum of the spec package.
func (p *parsedSpec) outcomeFor(fn *ast.FuncDecl, sw *ast.SwitchStmt) (*types.Named, *ast.CallExpr, bool) {
	if sw == nil || sw.Tag == nil || fn == nil {
		return nil, nil, false
	}
	switch tag := sw.Tag.(type) {
	case *ast.CallExpr:
		if method, ok := tag.Fun.(*ast.SelectorExpr); ok && method.Sel.Name == "Outcome" && len(tag.Args) == 0 {
			if base, ok := method.X.(*ast.Ident); ok {
				if call := p.evalBindingFor(fn, sw, base); call != nil {
					if _, isProj := p.projectionResult(call); isProj {
						named, ok := p.evalOutcome(call)
						return named, call, ok
					}
				}
			}
		}
		named, ok := p.evalOutcome(tag)
		return named, tag, ok
	case *ast.Ident:
		call := p.evalBindingFor(fn, sw, tag)
		if call == nil {
			return nil, nil, false
		}
		named, ok := p.evalOutcome(call)
		return named, call, ok
	case *ast.SelectorExpr:
		if tag.Sel.Name != "Outcome" {
			return nil, nil, false
		}
		base, ok := tag.X.(*ast.Ident)
		if !ok {
			return nil, nil, false
		}
		call := p.evalBindingFor(fn, sw, base)
		if call == nil {
			return nil, nil, false
		}
		if _, ok := p.projectionResult(call); !ok {
			return nil, nil, false
		}
		named, ok := p.evalOutcome(call)
		return named, call, ok
	}
	return nil, nil, false
}

// evalBindingFor finds the assignment or declaration that binds the switch tag
// object before the switch. Binding is by go/types object identity, so a
// shadowing local can never stand in for the real outcome variable, and an
// assignment appearing after the switch can never satisfy the rule.
func (p *parsedSpec) evalBindingFor(fn *ast.FuncDecl, sw *ast.SwitchStmt, tag *ast.Ident) *ast.CallExpr {
	obj := p.info.Uses[tag]
	if obj == nil {
		return nil
	}
	// A `switch outcome := actorspec.Eval(...); outcome` binds its own tag in
	// the switch initializer.
	if assign, ok := sw.Init.(*ast.AssignStmt); ok {
		if call := p.bindingCall(assign, obj); call != nil {
			return call
		}
	}
	var best *ast.AssignStmt
	var bestCall *ast.CallExpr
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || assign.Pos() > sw.Pos() {
			return true
		}
		if call := p.bindingCall(assign, obj); call != nil && (best == nil || assign.Pos() > best.Pos()) {
			best, bestCall = assign, call
		}
		return true
	})
	return bestCall
}

// bindingCall returns the call expression an assignment binds to the given
// object, or nil when the assignment binds a different object.
func (p *parsedSpec) bindingCall(assign *ast.AssignStmt, obj types.Object) *ast.CallExpr {
	if len(assign.Lhs) != len(assign.Rhs) {
		return nil
	}
	for i, target := range assign.Lhs {
		ident, ok := target.(*ast.Ident)
		if !ok {
			continue
		}
		if p.info.Defs[ident] != obj && p.info.Uses[ident] != obj {
			continue
		}
		call, ok := assign.Rhs[i].(*ast.CallExpr)
		if !ok {
			continue
		}
		return call
	}
	return nil
}

// evalOutcome resolves an actorspec.Eval[TOut](...) call and returns the
// outcome enum named type it switches over: either TOut itself when TOut is a
// named enum, or TOut.Outcome when TOut is a typed projection struct.
func (p *parsedSpec) evalOutcome(call *ast.CallExpr) (*types.Named, bool) {
	ref, ok := p.resolveCall(call)
	if !ok || ref.recv != nil || !p.isActorspecFunc(ref, "Eval") {
		return nil, false
	}
	t := p.info.Types[call].Type
	if t == nil {
		return nil, false
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return nil, false
	}
	if st, isStruct := named.Underlying().(*types.Struct); isStruct {
		for i := 0; i < st.NumFields(); i++ {
			field := st.Field(i)
			if field.Name() != "Outcome" {
				continue
			}
			enum, ok := types.Unalias(field.Type()).(*types.Named)
			if !ok {
				return nil, true
			}
			return enum, true
		}
		if enum, ok := outcomeMethodEnum(named); ok {
			return enum, true
		}
		return nil, true
	}
	return named, true
}

// outcomeTypeName renders the outcome enum name of one Eval call.
func (p *parsedSpec) outcomeTypeName(call *ast.CallExpr) string {
	if call == nil {
		return ""
	}
	if enum, ok := p.evalOutcome(call); ok && enum != nil {
		return p.typeStringOf(enum)
	}
	t := p.info.Types[call].Type
	if t == nil {
		return ""
	}
	return p.typeStringOf(t)
}

// domainRespType reports the TResp of an `actorspec.DomainResp[TResp]()` return
// marker, which forwards the rich response the last Domain mutation produced.
func (p *parsedSpec) domainRespType(e ast.Expr) (string, bool) {
	call, ok := e.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return "", false
	}
	ref, ok := p.resolveCall(call)
	if !ok || ref.recv != nil || !p.isActorspecFunc(ref, "DomainResp") {
		return "", false
	}
	if index, ok := call.Fun.(*ast.IndexExpr); ok {
		return p.renderNode(index.Index), true
	}
	return "", true
}

// directive returns the payload of `//<name> ...` inside a comment group.
func directive(group *ast.CommentGroup, name string) (string, bool) {
	if group == nil {
		return "", false
	}
	prefix := "//" + name
	for _, comment := range group.List {
		text := strings.TrimSpace(comment.Text)
		if !strings.HasPrefix(text, prefix) {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(text, prefix))
		if strings.HasPrefix(rest, "=") {
			rest = strings.TrimSpace(rest[1:])
		}
		return rest, true
	}
	return "", false
}

// parseKVList parses `key=value` pairs where values may be double quoted.
func parseKVList(raw string) (map[string]string, error) {
	out := map[string]string{}
	i := 0
	for i < len(raw) {
		i = skipKVSpace(raw, i)
		if i >= len(raw) {
			break
		}
		start := i
		for i < len(raw) && raw[i] != '=' && raw[i] != ' ' && raw[i] != '\t' {
			i++
		}
		key := raw[start:i]
		if key == "" || i >= len(raw) || raw[i] != '=' {
			return nil, fmt.Errorf("token %q is not key=value", key)
		}
		i++
		value, next, err := parseKVValue(raw, i, key)
		if err != nil {
			return nil, err
		}
		i = next
		out[key] = value
	}
	return out, nil
}

func skipKVSpace(raw string, i int) int {
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
		i++
	}
	return i
}

func parseKVValue(raw string, i int, key string) (string, int, error) {
	if i < len(raw) && raw[i] == '"' {
		return parseQuotedKVValue(raw, i+1, key)
	}
	start := i
	for i < len(raw) && raw[i] != ' ' && raw[i] != '\t' {
		i++
	}
	return raw[start:i], i, nil
}

func parseQuotedKVValue(raw string, i int, key string) (string, int, error) {
	var sb strings.Builder
	for i < len(raw) {
		switch raw[i] {
		case '\\':
			if i+1 < len(raw) {
				i++
				sb.WriteByte(raw[i])
				i++
				continue
			}
			i++
		case '"':
			return sb.String(), i + 1, nil
		default:
			sb.WriteByte(raw[i])
			i++
		}
	}
	return "", 0, fmt.Errorf("value for %q has an unterminated quote", key)
}

// splitTLATag splits a `tla:"..."` tag value on top-level commas only, so
// braces and brackets can carry their own comma-separated value lists.
func splitTLATag(raw string) (map[string]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var entries []string
	depth := 0
	start := 0
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth < 0 {
				return nil, fmt.Errorf("unbalanced closing bracket at offset %d", i)
			}
		case ',':
			if depth == 0 {
				entries = append(entries, raw[start:i])
				start = i + 1
			}
		}
	}
	if depth != 0 {
		return nil, errors.New("unbalanced brackets")
	}
	entries = append(entries, raw[start:])
	out := map[string]string{}
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, fmt.Errorf("entry %q is missing '='", entry)
		}
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, fmt.Errorf("entry %q has an empty key", entry)
		}
		out[key] = strings.TrimSpace(value)
	}
	return out, nil
}
