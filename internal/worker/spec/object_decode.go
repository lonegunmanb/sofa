package spec

import (
	"fmt"
	"maps"
	"reflect"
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

// WorkerObjectOptions toggles element decoding modes. AllowOmitUpstream is reserved for the
// serialized_worker slice and is never enabled by dynamic_worker.
type WorkerObjectOptions struct {
	AllowOmitUpstream bool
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
	attrs := unmarked.AsValueMap()
	name, err := workerObjectName(attrs, scope)
	if err != nil {
		return NamedWorkerItem{}, err
	}
	if _, ok := attrs["upstream"]; !ok && !opts.AllowOmitUpstream {
		return NamedWorkerItem{}, fail("worker %q upstream is required", name)
	}
	if err := applyInheritedWorkerDefaults(name, attrs, defaults); err != nil {
		return NamedWorkerItem{}, err
	}
	binder := newWorkerObjectBinder(defaults.Ctx)
	source, err := buildWorkerObjectSource(name, attrs, binder)
	if err != nil {
		return NamedWorkerItem{}, err
	}
	hb, err := parseWorkerObjectSource(source, name)
	if err != nil {
		return NamedWorkerItem{}, err
	}
	worker := &WorkerBlock{
		BaseBlock:      golden.NewBaseBlock(defaults.Cfg, hb),
		ownerBlockType: "dynamic_worker",
	}
	if err := worker.Decode(hb, binder.ctx); err != nil {
		return NamedWorkerItem{}, err
	}
	// The synthesized block has no per-element source expression; the dynamic block's own
	// workers_expr is re-evaluated at apply time instead.
	worker.planned.UpstreamExpr = ""
	return NamedWorkerItem{Name: name, Config: worker.WorkerConfig(), Value: val, block: worker}, nil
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
	items, err := decodeWorkerListElements(list, defaults, scope)
	if err != nil {
		return nil, cty.NilVal, err
	}
	artifacts, importPaths, hostSandbox, err := mergeInheritedArtifacts(items, scope)
	if err != nil {
		return nil, cty.NilVal, err
	}
	if len(artifacts) == 0 && len(importPaths) == 0 {
		return items, raw, nil
	}

	finalCtx := artifactContext(ctx, artifacts, importPaths, hostSandbox)
	final, diags := expr.Value(finalCtx)
	if diags.HasErrors() {
		return nil, cty.NilVal, fail("%s workers: %w", scope, diags)
	}
	finalList, finalUnknown, err := dynamicWorkerListValue(final, scope)
	if err != nil {
		return nil, cty.NilVal, err
	}
	if finalUnknown {
		return nil, raw, nil
	}
	items, err = decodeWorkerListElements(finalList, defaults, scope)
	if err != nil {
		return nil, cty.NilVal, err
	}
	return items, final, nil
}

func decodeWorkerListElements(listVal cty.Value, defaults InheritedWorkerDefaults, scope string) ([]NamedWorkerItem, error) {
	items := make([]NamedWorkerItem, 0, listVal.LengthInt())
	seen := make(map[string]struct{}, listVal.LengthInt())
	idx := 0
	for it := listVal.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		item, err := DecodeWorkerObject(elem, defaults, fmt.Sprintf("%s workers element %d", scope, idx))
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

func mergeInheritedArtifacts(items []NamedWorkerItem, scope string) (map[string]Artifact, map[string]cty.Value, bool, error) {
	artifacts := map[string]Artifact{}
	imports := map[string]cty.Value{}
	hostSandbox := len(items) > 0
	for _, item := range items {
		if item.block == nil {
			continue
		}
		if !SandboxRuntimeIsHost(item.block.planned.Sandbox) {
			hostSandbox = false
		}
		for name, artifact := range item.block.artifacts {
			if existing, ok := artifacts[name]; ok {
				if !reflect.DeepEqual(existing, artifact) {
					return nil, nil, false, fail("%s declares conflicting artifact %q across workers elements", scope, name)
				}
				continue
			}
			artifacts[name] = artifact
		}
		for name, imported := range item.block.importPaths {
			if existing, ok := imports[name]; ok {
				if !existing.RawEquals(imported) {
					return nil, nil, false, fail("%s declares conflicting import_artifact %q across workers elements", scope, name)
				}
				continue
			}
			imports[name] = imported
		}
	}
	return artifacts, imports, hostSandbox, nil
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
