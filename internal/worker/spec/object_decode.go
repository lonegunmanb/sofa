package spec

import (
	"fmt"
	"maps"
	"path"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// InheritedWorkerDefaults carries the module-unique singletons a workers element inherits
// when it omits sandbox, harness or model_provider, plus the evaluation context and owner
// block config reused by the synthesized worker block.
type InheritedWorkerDefaults struct {
	Ctx *hcl.EvalContext
	Cfg golden.Config

	Sandbox       cty.Value
	Harness       cty.Value
	ModelProvider cty.Value

	SandboxCandidates       int
	HarnessCandidates       int
	ModelProviderCandidates int
}

// WithContext rebinds the evaluation context, keeping the resolved singletons.
func (d InheritedWorkerDefaults) WithContext(ctx *hcl.EvalContext) InheritedWorkerDefaults {
	d.Ctx = ctx
	return d
}

// NamedWorkerItem is one decoded element of a dynamic_worker workers list.
type NamedWorkerItem struct {
	Name   string
	Config Config
	Value  cty.Value
	block  *WorkerBlock
}

// WorkerObjectOptions toggles element decoding modes. The zero value is the dynamic_worker
// behaviour; the serialized_worker fields are never enabled by dynamic_worker.
type WorkerObjectOptions struct {
	AllowOmitUpstream bool
	// DefaultUpstreamExpr is spliced verbatim into an element that omits `upstream`. Only
	// serialized_worker sets it, so a deferred module/local upstream stays deferred instead
	// of being replaced by a fabricated object.
	DefaultUpstreamExpr string
	// OwnerBlockType is recorded on the synthesized WorkerBlock. Empty means dynamic_worker.
	OwnerBlockType string
	// RejectElementUpstream makes an element that declares `upstream` (even as null) fail.
	RejectElementUpstream bool
}

func (o WorkerObjectOptions) ownerBlockType() string {
	if o.OwnerBlockType == "" {
		return "dynamic_worker"
	}
	return o.OwnerBlockType
}

// ResolveInheritedWorkerDefaults reads the module sandbox/harness/model_provider singletons
// from the golden evaluation context.
func ResolveInheritedWorkerDefaults(ctx *hcl.EvalContext) InheritedWorkerDefaults {
	defaults := InheritedWorkerDefaults{Ctx: ctx}
	defaults.Sandbox, defaults.SandboxCandidates = resolveModuleSingleton(ctx, "sandbox")
	defaults.Harness, defaults.HarnessCandidates = resolveModuleSingleton(ctx, "harness")
	defaults.ModelProvider, defaults.ModelProviderCandidates = resolveModuleSingleton(ctx, "model_provider")
	return defaults
}

func resolveModuleSingleton(ctx *hcl.EvalContext, name string) (cty.Value, int) {
	raw, ok := lookupEvalVariable(ctx, name)
	if !ok {
		return cty.NilVal, 0
	}
	unmarked, _ := raw.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() {
		return cty.NilVal, 0
	}
	if !unmarked.Type().IsObjectType() && !unmarked.Type().IsMapType() {
		return cty.NilVal, 0
	}
	count := unmarked.LengthInt()
	if count != 1 {
		return cty.NilVal, count
	}
	for _, only := range unmarked.AsValueMap() {
		return only, 1
	}
	return cty.NilVal, count
}

func lookupEvalVariable(ctx *hcl.EvalContext, name string) (cty.Value, bool) {
	for current := ctx; current != nil; current = current.Parent() {
		if current.Variables == nil {
			continue
		}
		if value, ok := current.Variables[name]; ok {
			return value, true
		}
	}
	return cty.NilVal, false
}

// DecodeWorkerObject decodes one workers element exactly like a top-level worker block.
func DecodeWorkerObject(val cty.Value, defaults InheritedWorkerDefaults, scope string) (NamedWorkerItem, error) {
	return DecodeWorkerObjectWithOptions(val, defaults, scope, WorkerObjectOptions{})
}

// DecodeWorkerObjects decodes every element of an already-evaluated workers list.
func DecodeWorkerObjects(listVal cty.Value, defaults InheritedWorkerDefaults, scope string) ([]NamedWorkerItem, error) {
	list, unknown, err := dynamicWorkerListValue(listVal, scope)
	if err != nil {
		return nil, err
	}
	if unknown {
		return nil, nil
	}
	return decodeWorkerListElements(list, defaults, scope)
}

// DecodeWorkerObjectWithOptions decodes one workers element, optionally allowing the
// upstream attribute to be omitted (serialized_worker only).
func DecodeWorkerObjectWithOptions(val cty.Value, defaults InheritedWorkerDefaults, scope string, opts WorkerObjectOptions) (NamedWorkerItem, error) {
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() {
		return NamedWorkerItem{}, fail("%s must be an object", scope)
	}
	if !unmarked.IsKnown() {
		return NamedWorkerItem{}, fail("%s must be known at plan time", scope)
	}
	if !unmarked.Type().IsObjectType() {
		return NamedWorkerItem{}, fail("%s must be an object", scope)
	}
	// Only the surface mark is removed so per-attribute sensitivity marks survive the
	// re-bind and the decoded config keeps them.
	shallow, _ := val.Unmark()
	attrs := shallow.AsValueMap()
	name, err := workerObjectName(attrs, scope)
	if err != nil {
		return NamedWorkerItem{}, err
	}
	if _, ok := attrs["upstream"]; !ok {
		if !opts.AllowOmitUpstream {
			return NamedWorkerItem{}, fail("worker %q upstream is required", name)
		}
		if strings.TrimSpace(opts.DefaultUpstreamExpr) == "" {
			return NamedWorkerItem{}, fail("worker %q upstream is required", name)
		}
	}
	if err := applyInheritedWorkerDefaults(name, attrs, defaults); err != nil {
		return NamedWorkerItem{}, err
	}
	binder := newWorkerObjectBinder(defaults.Ctx)
	rawExprs := map[string]string{}
	if _, ok := attrs["upstream"]; !ok && opts.AllowOmitUpstream {
		rawExprs["upstream"] = opts.DefaultUpstreamExpr
	}
	source, err := buildWorkerObjectSource(name, attrs, binder, rawExprs)
	if err != nil {
		return NamedWorkerItem{}, err
	}
	hb, err := parseWorkerObjectSource(source, name, opts.ownerBlockType())
	if err != nil {
		return NamedWorkerItem{}, err
	}
	worker := &WorkerBlock{
		BaseBlock:      golden.NewBaseBlock(defaults.Cfg, hb),
		ownerBlockType: opts.ownerBlockType(),
	}
	if err := worker.Decode(hb, binder.ctx); err != nil {
		return NamedWorkerItem{}, err
	}
	// The synthesized block has no per-element source expression; the dynamic block's own
	// workers_expr is re-evaluated at apply time instead.
	worker.planned.UpstreamExpr = ""
	worker.planned.DeferredExpression = ""
	cfg := worker.WorkerConfig()
	// Same reason: a deferred template rendered from the synthesized block would only
	// reference the bind variables used during decoding, which never exist at apply time.
	cfg.DeferredExpression = ""
	return NamedWorkerItem{Name: name, Config: cfg, Value: val, block: worker}, nil
}

func workerObjectName(attrs map[string]cty.Value, scope string) (string, error) {
	raw, ok := attrs["name"]
	if !ok {
		return "", fail("%s name is required", scope)
	}
	unmarked, _ := raw.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() || unmarked.Type() != cty.String {
		return "", fail("%s name must be a known string", scope)
	}
	name := strings.TrimSpace(unmarked.AsString())
	if name == "" {
		return "", fail("%s name must not be empty", scope)
	}
	return name, nil
}

func applyInheritedWorkerDefaults(name string, attrs map[string]cty.Value, defaults InheritedWorkerDefaults) error {
	for _, key := range []string{"sandbox", "harness"} {
		current, present := attrs[key]
		missing := !present
		if present {
			unmarked, _ := current.UnmarkDeep()
			missing = unmarked == cty.NilVal || unmarked.IsNull()
		}
		if !missing {
			continue
		}
		switch key {
		case "sandbox":
			if defaults.SandboxCandidates > 1 {
				return fail("worker %q must declare sandbox explicitly: the module declares %d sandbox blocks", name, defaults.SandboxCandidates)
			}
			if defaults.Sandbox == cty.NilVal {
				return fail("worker %q sandbox is required", name)
			}
			attrs[key] = defaults.Sandbox
		case "harness":
			if defaults.HarnessCandidates > 1 {
				return fail("worker %q must declare harness explicitly: the module declares %d harness blocks", name, defaults.HarnessCandidates)
			}
			if defaults.Harness == cty.NilVal {
				return fail("worker %q harness is required", name)
			}
			attrs[key] = defaults.Harness
		}
	}

	provider, present := attrs["model_provider"]
	if present {
		unmarked, _ := provider.UnmarkDeep()
		if unmarked != cty.NilVal && !unmarked.IsNull() {
			return nil
		}
		// An explicit null always opts out of the module default.
		return nil
	}
	if defaults.ModelProviderCandidates > 1 {
		return fail("worker %q must declare model_provider explicitly: the module declares %d model_provider blocks", name, defaults.ModelProviderCandidates)
	}
	if defaults.ModelProvider != cty.NilVal {
		attrs["model_provider"] = defaults.ModelProvider
	}
	return nil
}

// EvalWorkerList evaluates a workers expression and decodes its elements in list order.
// An expression whose value is unknown at plan time returns no items and no error; the
// caller keeps the source expression for apply-time evaluation.
//
// The expression is evaluated twice: a first pass with placeholder artifact locals learns
// the list shape, then the artifact()/import_artifact locals declared by those elements are
// bound so prompts, criteria and paths resolve against the real declarations.
func EvalWorkerList(ctx *hcl.EvalContext, expr hcl.Expression, defaults InheritedWorkerDefaults, scope string) ([]NamedWorkerItem, cty.Value, error) {
	if expr == nil {
		return nil, cty.NilVal, fail("%s workers is required", scope)
	}
	if defaults.Ctx == nil {
		defaults.Ctx = ctx
	}

	raw, diags := expr.Value(stubArtifactContext(ctx))
	if diags.HasErrors() {
		return nil, cty.NilVal, fail("%s workers: %w", scope, diags)
	}
	list, unknown, err := dynamicWorkerListValue(raw, scope)
	if err != nil {
		return nil, cty.NilVal, err
	}
	if unknown {
		return nil, raw, nil
	}

	locals, err := collectWorkerListLocals(list, defaults, scope)
	if err != nil {
		return nil, cty.NilVal, err
	}
	final, diags := expr.Value(artifactContext(ctx, locals.artifacts, locals.imports, locals.hostSandbox))
	if diags.HasErrors() {
		return nil, cty.NilVal, fail("%s workers: %w", scope, diags)
	}
	finalList, finalUnknown, err := dynamicWorkerListValue(final, scope)
	if err != nil {
		return nil, cty.NilVal, err
	}
	if finalUnknown {
		return nil, final, nil
	}

	items, err := decodeWorkerListElements(finalList, defaults, scope)
	if err != nil {
		return nil, cty.NilVal, err
	}
	return items, final, nil
}

// workerListLocals holds the plan-time values the artifact() function and the
// import_artifact object resolve to for one workers list.
type workerListLocals struct {
	artifacts   map[string]Artifact
	imports     map[string]cty.Value
	hostSandbox bool
}

// collectWorkerListLocals reads the artifacts/imports/sandbox members of every element
// straight from the evaluated list value. The elements are not decoded here, so a prompt
// that interpolates artifact() paths still resolves before the worker decoder runs.
func collectWorkerListLocals(listVal cty.Value, defaults InheritedWorkerDefaults, scope string) (workerListLocals, error) {
	locals := workerListLocals{
		artifacts:   map[string]Artifact{},
		imports:     map[string]cty.Value{},
		hostSandbox: true,
	}
	for it := listVal.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		value, _ := elem.UnmarkDeep()
		if value == cty.NilVal || value.IsNull() || !value.IsKnown() || !value.Type().IsObjectType() {
			continue
		}
		attrs := value.AsValueMap()
		sandbox := defaults.Sandbox
		if explicit, ok := attrs["sandbox"]; ok {
			unmarked, _ := explicit.UnmarkDeep()
			if unmarked != cty.NilVal && !unmarked.IsNull() {
				sandbox = explicit
			}
		}
		if sandbox != cty.NilVal && !SandboxRuntimeIsHost(sandbox) {
			locals.hostSandbox = false
		}
		if err := collectElementArtifacts(attrs["artifacts"], &locals, scope); err != nil {
			return locals, err
		}
		if err := collectElementImports(attrs["imports"], &locals, scope); err != nil {
			return locals, err
		}
	}
	return locals, nil
}

func collectElementArtifacts(raw cty.Value, locals *workerListLocals, scope string) error {
	unmarked, _ := raw.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() {
		return nil
	}
	if !unmarked.Type().IsObjectType() && !unmarked.Type().IsMapType() {
		return nil
	}
	for name, member := range unmarked.AsValueMap() {
		artifact, ok := artifactFromMember(name, member)
		if !ok {
			continue
		}
		existing, declared := locals.artifacts[name]
		if declared {
			if existing != artifact {
				return fail("%s declares conflicting artifact %q across workers elements", scope, name)
			}
			continue
		}
		locals.artifacts[name] = artifact
	}
	return nil
}

func artifactFromMember(name string, member cty.Value) (Artifact, bool) {
	obj, _ := member.UnmarkDeep()
	if obj == cty.NilVal || obj.IsNull() || !obj.IsKnown() || !obj.Type().IsObjectType() {
		return Artifact{}, false
	}
	artifactType, ok := knownStringAttr(obj, "type")
	if !ok {
		return Artifact{}, false
	}
	rawPath, ok := knownStringAttr(obj, "path")
	if !ok {
		return Artifact{}, false
	}
	description, ok := knownStringAttr(obj, "description")
	if !ok {
		return Artifact{}, false
	}
	return Artifact{
		Name:        name,
		Type:        artifactType,
		Path:        path.Clean(rawPath),
		Description: description,
		Required:    knownBoolAttr(obj, "required"),
		NonEmpty:    knownBoolAttr(obj, "non_empty"),
	}, true
}

func collectElementImports(raw cty.Value, locals *workerListLocals, scope string) error {
	unmarked, _ := raw.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() {
		return nil
	}
	if !unmarked.Type().IsObjectType() && !unmarked.Type().IsMapType() {
		return nil
	}
	for name, member := range unmarked.AsValueMap() {
		obj, _ := member.UnmarkDeep()
		if obj == cty.NilVal || obj.IsNull() || !obj.IsKnown() || !obj.Type().IsObjectType() {
			continue
		}
		imported := ImportArtifact{Name: name}
		if importedPath, ok := knownStringAttr(obj, "path"); ok {
			imported.Path = path.Clean(importedPath)
		}
		attrs := obj.AsValueMap()
		attrs["path"] = cty.StringVal(imported.ImportPath(locals.hostSandbox))
		value := cty.ObjectVal(attrs)
		if existing, declared := locals.imports[name]; declared {
			if !existing.RawEquals(value) {
				return fail("%s declares conflicting import_artifact %q across workers elements", scope, name)
			}
			continue
		}
		locals.imports[name] = value
	}
	return nil
}

func knownStringAttr(obj cty.Value, name string) (string, bool) {
	attr, ok := objectAttr(obj, name)
	if !ok {
		return "", false
	}
	value, _ := attr.UnmarkDeep()
	if value == cty.NilVal || value.IsNull() || !value.IsKnown() || !value.Type().Equals(cty.String) {
		return "", false
	}
	return value.AsString(), true
}

func knownBoolAttr(obj cty.Value, name string) bool {
	attr, ok := objectAttr(obj, name)
	if !ok {
		return false
	}
	value, _ := attr.UnmarkDeep()
	if value == cty.NilVal || value.IsNull() || !value.IsKnown() || !value.Type().Equals(cty.Bool) {
		return false
	}
	return value.True()
}

func objectAttr(obj cty.Value, name string) (cty.Value, bool) {
	if obj == cty.NilVal || !obj.IsKnown() || obj.IsNull() {
		return cty.NilVal, false
	}
	switch {
	case obj.Type().IsObjectType():
		if !obj.Type().HasAttribute(name) {
			return cty.NilVal, false
		}
		return obj.GetAttr(name), true
	case obj.Type().IsMapType():
		key := cty.StringVal(name)
		if !obj.HasIndex(key).True() {
			return cty.NilVal, false
		}
		return obj.Index(key), true
	default:
		return cty.NilVal, false
	}
}

func decodeWorkerListElements(listVal cty.Value, defaults InheritedWorkerDefaults, scope string) ([]NamedWorkerItem, error) {
	return decodeWorkerListElementsWithOptions(listVal, defaults, scope, WorkerObjectOptions{})
}

func decodeWorkerListElementsWithOptions(
	listVal cty.Value,
	defaults InheritedWorkerDefaults,
	scope string,
	opts WorkerObjectOptions,
) ([]NamedWorkerItem, error) {
	items := make([]NamedWorkerItem, 0, listVal.LengthInt())
	seen := make(map[string]struct{}, listVal.LengthInt())
	idx := 0
	for it := listVal.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		if opts.RejectElementUpstream {
			raw, _ := elem.UnmarkDeep()
			if raw != cty.NilVal && raw.Type().IsObjectType() {
				if _, present := raw.AsValueMap()["upstream"]; present {
					return nil, fail("%s workers[%d] must not set upstream; slices automatically chain from the preceding slice", scope, idx)
				}
			}
		}
		item, err := DecodeWorkerObjectWithOptions(elem, defaults, fmt.Sprintf("%s workers element %d", scope, idx), opts)
		if err != nil {
			return nil, err
		}
		if _, duplicate := seen[item.Name]; duplicate {
			return nil, fail("%s declares duplicate worker name %q", scope, item.Name)
		}
		seen[item.Name] = struct{}{}
		items = append(items, item)
		idx++
	}
	return items, nil
}

func dynamicWorkerListValue(raw cty.Value, scope string) (cty.Value, bool, error) {
	unmarked, _ := raw.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() {
		return cty.NilVal, false, fail("%s workers must not be null", scope)
	}
	if !unmarked.IsKnown() {
		return cty.NilVal, true, nil
	}
	t := unmarked.Type()
	if !t.IsListType() && !t.IsTupleType() {
		return cty.NilVal, false, fail("%s workers must be a list of objects; use [...] or [for ... : { ... }]", scope)
	}
	shallow, _ := raw.Unmark()
	for it := shallow.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		value, _ := elem.UnmarkDeep()
		if value == cty.NilVal || !value.IsKnown() {
			return cty.NilVal, true, nil
		}
	}
	return shallow, false, nil
}

func stubArtifactContext(ctx *hcl.EvalContext) *hcl.EvalContext {
	if ctx == nil {
		ctx = &hcl.EvalContext{}
	}
	child := ctx.NewChild()
	child.Functions = maps.Clone(ctx.Functions)
	if child.Functions == nil {
		child.Functions = make(map[string]function.Function, 1)
	}
	child.Functions["artifact"] = function.New(&function.Spec{
		Params: []function.Parameter{{Name: "name", Type: cty.String}},
		Type:   function.StaticReturnType(artifactValueType),
		Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
			return cty.UnknownVal(artifactValueType), nil
		},
	})
	child.Variables = map[string]cty.Value{"import_artifact": cty.DynamicVal}
	return child
}

func artifactContext(ctx *hcl.EvalContext, artifacts map[string]Artifact, imports map[string]cty.Value, hostSandbox bool) *hcl.EvalContext {
	if ctx == nil {
		ctx = &hcl.EvalContext{}
	}
	child := ctx.NewChild()
	child.Functions = maps.Clone(ctx.Functions)
	if child.Functions == nil {
		child.Functions = make(map[string]function.Function, 1)
	}
	child.Functions["artifact"] = function.New(&function.Spec{
		Params: []function.Parameter{{Name: "name", Type: cty.String}},
		Type:   function.StaticReturnType(artifactValueType),
		Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
			arg, _ := args[0].UnmarkDeep()
			if arg.IsNull() {
				return cty.NilVal, function.NewArgError(0, fail("artifact name must not be null"))
			}
			if !arg.IsKnown() {
				return cty.UnknownVal(artifactValueType), nil
			}
			name := strings.TrimSpace(arg.AsString())
			if name == "" {
				return cty.NilVal, function.NewArgError(0, fail("artifact name must not be empty"))
			}
			artifact, ok := artifacts[name]
			if !ok {
				return cty.NilVal, function.NewArgError(0, fail("artifact %q is not declared in the workers element", name))
			}
			return artifactValueForRuntime(artifact, hostSandbox), nil
		},
	})
	importObject := cty.EmptyObjectVal
	if len(imports) > 0 {
		importObject = cty.ObjectVal(maps.Clone(imports))
	}
	child.Variables = map[string]cty.Value{"import_artifact": importObject}
	return child
}
