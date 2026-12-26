package spec

import (
	"fmt"
	"maps"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/zclconf/go-cty/cty"
)

var (
	// serializedWorkerAttributes is the exact attribute set a serialized_worker block
	// accepts, meta attributes aside.
	serializedWorkerAttributes = map[string]struct{}{
		"upstream": {},
		"workers":  {},
	}
	// serializedWorkerRemovedAttributes makes the deliberately unsupported arguments
	// diagnosable instead of reporting a generic rejection.
	serializedWorkerRemovedAttributes = map[string]string{
		"parallelism": "does not accept parallelism; slices always run strictly one after another",
		"serial":      "does not accept serial; slices always run strictly one after another",
	}
)

// SerializedConfig is the planned form of a serialized_worker block.
type SerializedConfig struct {
	Name string
	// Upstream is the evaluated upstream object. It may be unknown/deferred, in which
	// case UpstreamExpr is re-evaluated at apply time.
	Upstream     cty.Value
	UpstreamExpr string
	UpstreamURL  string
	UpstreamRef  string
	UpstreamSHA  string
	// Workers is the plan-time evaluated workers value. It may be unknown, in which case
	// WorkersExpr is re-evaluated at apply time.
	Workers     cty.Value
	WorkersExpr string
	Items       []NamedWorkerItem
	Inherited   InheritedWorkerDefaults
}

func (c SerializedConfig) Clone() SerializedConfig {
	cloned := c //nolint:tmgocheck // slice fields are deep-cloned via element Clone; remaining pointer and cty fields are immutable plan handles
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

// SerializedWorkerBlock declares an ordered chain of worker slices that always run
// strictly one after another, each starting from the preceding slice's final commit.
type SerializedWorkerBlock struct {
	*golden.BaseBlock
	planned      SerializedConfig
	plannedValue cty.Value
}

var (
	_ golden.CustomDecode     = (*SerializedWorkerBlock)(nil)
	_ golden.PlanBlock        = (*SerializedWorkerBlock)(nil)
	_ golden.SingleValueBlock = (*SerializedWorkerBlock)(nil)
)

func (d *SerializedWorkerBlock) Type() string            { return "" }
func (d *SerializedWorkerBlock) BlockType() string       { return "serialized_worker" }
func (d *SerializedWorkerBlock) AddressLength() int      { return 2 }
func (d *SerializedWorkerBlock) CanExecutePrePlan() bool { return false }

func (d *SerializedWorkerBlock) SerializedWorkerConfig() SerializedConfig {
	return d.planned.Clone()
}

func (d *SerializedWorkerBlock) Value() cty.Value {
	if d.plannedValue == cty.NilVal {
		return cty.DynamicVal
	}
	return d.plannedValue
}

func (d *SerializedWorkerBlock) Decode(block *golden.HclBlock, baseCtx *hcl.EvalContext) error {
	d.planned = SerializedConfig{}
	d.plannedValue = cty.NilVal

	if len(block.Labels) != 2 {
		return fail("serialized_worker block must have exactly one name")
	}
	if err := validateSafeLabel(d.Name(), "serialized_worker", false); err != nil {
		return err
	}
	scope := fmt.Sprintf("serialized_worker %q", d.Name())

	if err := validateSerializedWorkerSchema(block, scope); err != nil {
		return err
	}

	upstreamAttr, ok := block.Attributes()["upstream"]
	if !ok {
		return fail("%s upstream is required", scope)
	}
	upstreamSpec, resolved, _, err := corespec.ParseUpstreamExpr(upstreamAttr.Expr, baseCtx, scope)
	if err != nil {
		return err
	}

	workersAttr, ok := block.Attributes()["workers"]
	if !ok {
		return fail("%s workers is required", scope)
	}

	defaults := ResolveInheritedWorkerDefaults(baseCtx)
	if d.BaseBlock != nil {
		defaults.Cfg = d.Config()
	}
	items, workersVal, err := EvalSerializedWorkerList(baseCtx, workersAttr.Expr, defaults, scope, upstreamAttr.ExprString())
	if err != nil {
		return err
	}

	d.planned = SerializedConfig{
		Name:         d.Name(),
		Upstream:     upstreamSpec.Value,
		UpstreamExpr: upstreamAttr.ExprString(),
		UpstreamURL:  resolved.URL,
		UpstreamRef:  resolved.Ref,
		UpstreamSHA:  resolved.CommitSHA,
		Workers:      workersVal,
		WorkersExpr:  workersAttr.ExprString(),
		Items:        items,
		Inherited:    defaults,
	}
	return nil
}

func (d *SerializedWorkerBlock) ExecuteDuringPlan() error {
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

	url := cty.UnknownVal(cty.String)
	if d.planned.UpstreamURL != "" {
		url = cty.StringVal(d.planned.UpstreamURL)
	}
	itemType := dynamicWorkerItemType(d.planned.Items, d.planned.Workers)
	d.plannedValue = cty.ObjectVal(map[string]cty.Value{
		"address":       cty.StringVal(d.Address()),
		"kind":          cty.StringVal("serialized_worker"),
		"name":          cty.StringVal(d.Name()),
		"url":           url,
		"work_branch":   cty.UnknownVal(cty.String),
		"commit_sha":    cty.UnknownVal(cty.String),
		"workers":       cty.UnknownVal(cty.Map(itemType)),
		"work_branches": cty.UnknownVal(cty.List(cty.String)),
	})
	return nil
}

func validateSerializedWorkerSchema(block *golden.HclBlock, scope string) error {
	attrs := block.Attributes()
	for _, name := range slices.Sorted(maps.Keys(attrs)) {
		if _, ok := serializedWorkerAttributes[name]; ok {
			continue
		}
		if golden.MetaAttributeNames.Contains(name) {
			continue
		}
		if message, ok := serializedWorkerRemovedAttributes[name]; ok {
			return fail("%s %s", scope, message)
		}
		return fail("unsupported argument %q in serialized_worker block", name)
	}
	for _, nested := range block.NestedBlocks() {
		if nested.Type == "dynamic" && len(nested.Labels) == 1 && nested.Labels[0] == "worker" {
			return fail(`%s no longer supports dynamic "worker" blocks; declare workers = [for ... : { ... }] instead`, scope)
		}
		if golden.MetaNestedBlockNames.Contains(nested.Type) {
			continue
		}
		return fail("unsupported block type %q in serialized_worker block", nested.Type)
	}
	return nil
}

// EvalSerializedWorkerList evaluates a serialized_worker workers expression and decodes
// its elements in index order. Every element must omit upstream: that attribute is
// inherited verbatim from the serialized_worker block so deferred module/local upstreams
// keep working and slices chain automatically.
func EvalSerializedWorkerList(
	ctx *hcl.EvalContext,
	expr hcl.Expression,
	defaults InheritedWorkerDefaults,
	scope, upstreamExpr string,
) ([]NamedWorkerItem, cty.Value, error) {
	if expr == nil {
		return nil, cty.NilVal, fail("%s workers is required", scope)
	}
	if defaults.Ctx == nil {
		defaults.Ctx = ctx
	}
	opts := WorkerObjectOptions{
		AllowOmitUpstream:     true,
		DefaultUpstreamExpr:   upstreamExpr,
		OwnerBlockType:        "serialized_worker",
		RejectElementUpstream: true,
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

	items, err := decodeWorkerListElementsWithOptions(finalList, defaults, scope, opts)
	if err != nil {
		return nil, cty.NilVal, err
	}
	return items, final, nil
}
