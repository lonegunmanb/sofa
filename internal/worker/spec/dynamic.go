package spec

import (
	"fmt"
	"maps"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	"github.com/zclconf/go-cty/cty"
)

var (
	dynamicWorkerAttributes = map[string]struct{}{
		"parallelism": {},
		"workers":     {},
	}
	// dynamicWorkerRemovedAttributes keeps the pre-047 grammar diagnosable: the removed
	// arguments are reported with an actionable message instead of a generic rejection.
	dynamicWorkerRemovedAttributes = map[string]string{
		"serial":           "serial",
		"for_each":         "for_each",
		"iterator":         "iterator",
		"content":          "content",
		"content_template": "content_template",
	}
)

// DynamicConfig is the planned form of a dynamic_worker block.
type DynamicConfig struct {
	Name        string
	Parallelism *int
	// Workers is the plan-time evaluated workers value. It may be unknown, in which case
	// WorkersExpr is re-evaluated at apply time.
	Workers     cty.Value
	WorkersExpr string
	Items       []NamedWorkerItem
	Inherited   InheritedWorkerDefaults
}

func (c DynamicConfig) Clone() DynamicConfig {
	cloned := c //nolint:tmgocheck // slice fields are deep-cloned via element Clone; remaining pointer and cty fields are immutable plan handles
	if c.Parallelism != nil {
		parallelism := *c.Parallelism
		cloned.Parallelism = &parallelism
	}
	if c.Items != nil {
		cloned.Items = make([]NamedWorkerItem, len(c.Items))
		for i, item := range c.Items {
			cloned.Items[i] = NamedWorkerItem{
				Name:   item.Name,
				Config: item.Config.Clone(),
				Value:  item.Value,
				block:  item.block,
			}
		}
	}
	return cloned
}

type DynamicWorkerBlock struct {
	*golden.BaseBlock
	planned      DynamicConfig
	plannedValue cty.Value
}

func (d *DynamicWorkerBlock) Type() string            { return "" }
func (d *DynamicWorkerBlock) BlockType() string       { return "dynamic_worker" }
func (d *DynamicWorkerBlock) AddressLength() int      { return 2 }
func (d *DynamicWorkerBlock) CanExecutePrePlan() bool { return false }

func (d *DynamicWorkerBlock) DynamicWorkerConfig() DynamicConfig {
	return d.planned.Clone()
}

func (d *DynamicWorkerBlock) Value() cty.Value {
	if d.plannedValue == cty.NilVal {
		return cty.DynamicVal
	}
	return d.plannedValue
}

func (d *DynamicWorkerBlock) Decode(block *golden.HclBlock, baseCtx *hcl.EvalContext) error {
	d.planned = DynamicConfig{}
	d.plannedValue = cty.NilVal

	if len(block.Labels) != 2 {
		return fail("dynamic_worker block must have exactly one name")
	}
	if err := validateSafeLabel(d.Name(), "dynamic_worker", false); err != nil {
		return err
	}
	scope := fmt.Sprintf("dynamic_worker %q", d.Name())

	if err := validateDynamicWorkerSchema(block, scope); err != nil {
		return err
	}

	parallelism, _, err := optionalWholeIntPtr(block, baseCtx, "parallelism", scope)
	if err != nil {
		return err
	}
	if parallelism != nil && *parallelism <= 0 {
		return fail("%s parallelism must be positive", scope)
	}

	workersAttr, ok := block.Attributes()["workers"]
	if !ok {
		return fail("%s workers is required", scope)
	}

	defaults := ResolveInheritedWorkerDefaults(baseCtx)
	if d.BaseBlock != nil {
		defaults.Cfg = d.Config()
	}
	items, workersVal, err := EvalWorkerList(baseCtx, workersAttr.Expr, defaults, scope)
	if err != nil {
		return err
	}

	d.planned = DynamicConfig{
		Name:        d.Name(),
		Parallelism: parallelism,
		Workers:     workersVal,
		WorkersExpr: workersAttr.ExprString(),
		Items:       items,
		Inherited:   defaults,
	}
	return nil
}

func (d *DynamicWorkerBlock) ExecuteDuringPlan() error {
	var registry ModuleRegistry
	if d.BaseBlock != nil {
		if cfg := d.Config(); cfg != nil {
			registry, _ = cfg.(ModuleRegistry)
		}
	}

	for i := range d.planned.Items {
		item := &d.planned.Items[i]
		if item.block == nil || registry == nil {
			continue
		}
		if err := item.block.validateModuleToolsAndMCP(registry); err != nil {
			return err
		}
		if err := item.block.validatePlannedQCArbitrator(registry); err != nil {
			return err
		}
		if err := item.block.validatePlannedReviseTriage(); err != nil {
			return err
		}
		sourceURL, err := item.block.resolveUpstreamSourceURL(registry)
		if err != nil {
			return err
		}
		item.block.planned.SourceURL = sourceURL
		item.Config = item.block.WorkerConfig()
		if len(item.block.planned.Fallbacks) > 0 {
			targets := make([]string, len(item.block.planned.Fallbacks))
			for j, fallback := range item.block.planned.Fallbacks {
				targets[j] = fallback.Target
			}
			if err := registry.ValidateWorkerFallbackTargets(d.Address(), targets); err != nil {
				return err
			}
		}
	}

	itemType := dynamicWorkerItemType(d.planned.Items, d.planned.Workers)
	d.plannedValue = cty.ObjectVal(map[string]cty.Value{
		"address":       cty.StringVal(d.Address()),
		"kind":          cty.StringVal("dynamic_worker"),
		"name":          cty.StringVal(d.Name()),
		"workers":       cty.UnknownVal(cty.Map(itemType)),
		"work_branches": cty.UnknownVal(cty.List(cty.String)),
	})
	return nil
}

func validateDynamicWorkerSchema(block *golden.HclBlock, scope string) error {
	attrs := block.Attributes()
	for _, name := range slices.Sorted(maps.Keys(attrs)) {
		if _, ok := dynamicWorkerAttributes[name]; ok {
			continue
		}
		if golden.MetaAttributeNames.Contains(name) {
			continue
		}
		if removed, ok := dynamicWorkerRemovedAttributes[name]; ok {
			switch removed {
			case "serial":
				return fail("%s no longer supports serial; declare workers = list(object) with parallelism instead", scope)
			case "content", "content_template":
				return fail("%s no longer supports %q; every workers element is the worker body", scope, removed)
			default:
				return fail("%s no longer supports %q; declare workers = [for ... : { ... }] instead", scope, removed)
			}
		}
		return fail("unsupported argument %q in dynamic_worker block", name)
	}
	for _, nested := range block.NestedBlocks() {
		if nested.Type == "dynamic" && len(nested.Labels) == 1 && nested.Labels[0] == "worker" {
			return fail(`%s no longer supports dynamic "worker" blocks; declare workers = [for ... : { ... }] instead`, scope)
		}
		if golden.MetaNestedBlockNames.Contains(nested.Type) {
			continue
		}
		return fail("unsupported block type %q in dynamic_worker block", nested.Type)
	}
	return nil
}

// dynamicWorkerItemType projects the runtime item type of dynamic_worker.<name>.workers.
// When the plan decoded the elements the union of their declared artifacts is authoritative;
// otherwise the type of the evaluated (and possibly unknown) workers value is inspected.
func dynamicWorkerItemType(items []NamedWorkerItem, workers cty.Value) cty.Type {
	artifactNames := map[string]struct{}{}
	hasResult := false
	for _, item := range items {
		for name := range item.Config.Artifacts {
			artifactNames[name] = struct{}{}
		}
		if item.block != nil && item.block.hasTerminatingTool() {
			hasResult = true
		}
	}
	if len(items) == 0 {
		hints, resultHint, ok := dynamicWorkerTypeHints(workers)
		if ok {
			for name := range hints {
				artifactNames[name] = struct{}{}
			}
			hasResult = hasResult || resultHint
		}
	}

	artifactType := cty.EmptyObject
	if len(artifactNames) > 0 {
		attrs := make(map[string]cty.Type, len(artifactNames))
		for name := range artifactNames {
			attrs[name] = artifactValueType
		}
		artifactType = cty.Object(attrs)
	}
	itemAttrs := map[string]cty.Type{
		"work_branch": cty.String,
		"commit_sha":  cty.String,
		"url":         cty.String,
		"artifact":    artifactType,
	}
	if hasResult {
		itemAttrs["result"] = cty.String
	}
	return cty.Object(itemAttrs)
}

// dynamicWorkerTypeHints derives artifact names and terminating-tool presence from the type
// of the evaluated workers value, which stays known even when the list itself is deferred.
func dynamicWorkerTypeHints(workers cty.Value) (map[string]struct{}, bool, bool) {
	if workers == cty.NilVal {
		return nil, false, false
	}
	unmarked, _ := workers.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() {
		return nil, false, false
	}
	var elementTypes []cty.Type
	switch {
	case unmarked.Type().IsTupleType():
		elementTypes = unmarked.Type().TupleElementTypes()
	case unmarked.Type().IsListType():
		elementTypes = []cty.Type{unmarked.Type().ElementType()}
	default:
		return nil, false, false
	}
	names := map[string]struct{}{}
	hasResult := false
	for _, elementType := range elementTypes {
		if !elementType.IsObjectType() {
			continue
		}
		attributeTypes := elementType.AttributeTypes()
		if artifactsType, ok := attributeTypes["artifacts"]; ok && artifactsType.IsObjectType() {
			for name := range artifactsType.AttributeTypes() {
				names[name] = struct{}{}
			}
		}
		if _, ok := attributeTypes["terminate_tool_id"]; ok {
			hasResult = true
		}
		if _, ok := attributeTypes["tool_uses"]; ok {
			hasResult = true
		}
	}
	return names, hasResult, true
}
