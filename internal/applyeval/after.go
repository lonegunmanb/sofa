package applyeval

import (
	"fmt"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/zclconf/go-cty/cty"
)

// AfterKindAction is the reference kind of action blocks inside a host's after chain.
const AfterKindAction = "action"

// AfterStepSpec is one resolved step of a host node's after chain.
type AfterStepSpec struct {
	Index   int    // 0-based position in the host's after list; preserved verbatim
	Kind    string // reference kind; "action" today, "trap" from Stage 8 slice 051
	Address string // canonical block address, e.g. action.github_pr.open or action.tool.notify[blue]
}

// AfterHost identifies the host whose after chain must be resolved.
// Instance is the workers element name and is used only for dynamic_worker.
type AfterHost struct {
	Node      plan.NodeSpec
	Instance  string
	AfterExpr string // optional raw `after` expression; refined/preferred over the stored value
}

// CallerState is the runtime host state injected into an action step's config
// as the `caller` object.
type CallerState struct {
	Kind       string
	Name       string
	URL        string
	WorkBranch string
	CommitSHA  string
	Result     *string
	Artifacts  map[string]ArtifactRuntimeState
}

// AfterStepOutput pairs a completed chain step with its typed action output.
type AfterStepOutput struct {
	Step   AfterStepSpec
	Output cty.Value
}

// EvalAfterChain resolves the ordered after chain of a worker, dynamic_worker
// instance, or merge host against the latest evaluation context.
func EvalAfterChain(ctx *hcl.EvalContext, host AfterHost) ([]AfterStepSpec, error) {
	if ctx == nil {
		return nil, fmt.Errorf("applyeval: eval context is nil")
	}

	scope, err := afterChainScope(host)
	if err != nil {
		return nil, err
	}

	afterVal, err := resolveAfterValue(ctx, scope, host)
	if err != nil {
		return nil, err
	}
	return normalizeAfterChain(scope, afterVal)
}

func afterChainScope(host AfterHost) (string, error) {
	nodeName := nodeSimpleName(host.Node, "")
	switch host.Node.Kind {
	case "worker":
		return fmt.Sprintf("worker %q", nodeName), nil
	case "merge":
		return fmt.Sprintf("merge %q", nodeName), nil
	case "dynamic_worker":
		if strings.TrimSpace(host.Instance) == "" {
			return "", fmt.Errorf("applyeval: dynamic_worker %q requires a workers instance name", nodeName)
		}
		return fmt.Sprintf("dynamic_worker %q workers element %q", nodeName, host.Instance), nil
	default:
		return "", fmt.Errorf("applyeval: node %q kind %q cannot host an after chain", host.Node.Address, host.Node.Kind)
	}
}

func resolveAfterValue(ctx *hcl.EvalContext, scope string, host AfterHost) (cty.Value, error) {
	if strings.TrimSpace(host.AfterExpr) != "" {
		expr, diags := hclsyntax.ParseExpression([]byte(host.AfterExpr), scope+" after", hcl.Pos{Line: 1, Column: 1})
		if diags.HasErrors() {
			return cty.NilVal, fmt.Errorf("applyeval: parse after expression for %s: %w", scope, diags)
		}
		afterVal, diags := expr.Value(ctx)
		if diags.HasErrors() {
			return cty.NilVal, fmt.Errorf("applyeval: evaluate after expression for %s: %w", scope, diags)
		}
		return afterVal, nil
	}

	switch host.Node.Kind {
	case "dynamic_worker":
		element := dynamicWorkerElementByName(host.Node, host.Instance)
		if element == cty.NilVal || element.IsNull() || !element.Type().IsObjectType() {
			return cty.NilVal, fmt.Errorf("applyeval: dynamic_worker %q has no workers element %q", nodeSimpleName(host.Node, ""), host.Instance)
		}
		if !hasAttr(element, "after") {
			return cty.NilVal, nil
		}
		return element.GetAttr("after"), nil
	default:
		if !hasAttr(host.Node.Config, "after") {
			return cty.NilVal, nil
		}
		return host.Node.Config.GetAttr("after"), nil
	}
}

func normalizeAfterChain(scope string, afterVal cty.Value) ([]AfterStepSpec, error) {
	if afterVal == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := afterVal.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() {
		return nil, nil
	}
	if !unmarked.IsKnown() {
		return nil, fmt.Errorf("%s after must be wholly known during apply before the chain can run", scope)
	}
	if !unmarked.Type().IsTupleType() && !unmarked.Type().IsListType() {
		return nil, fmt.Errorf("%s after must be a list or tuple of action block references, got %s", scope, unmarked.Type().FriendlyName())
	}

	elements := unmarked.AsValueSlice()
	if len(elements) == 0 {
		return nil, nil
	}

	steps := make([]AfterStepSpec, 0, len(elements))
	for i, element := range elements {
		step, err := normalizeAfterElement(scope, i, element)
		if err != nil {
			return nil, err
		}
		steps = append(steps, step)
	}
	return steps, nil
}

func normalizeAfterElement(scope string, index int, element cty.Value) (AfterStepSpec, error) {
	unmarked := element
	if element != cty.NilVal {
		unmarked, _ = element.UnmarkDeep()
	}
	if unmarked == cty.NilVal || !unmarked.IsKnown() || unmarked.IsNull() ||
		(!unmarked.Type().IsObjectType() && !unmarked.Type().IsMapType()) {
		return AfterStepSpec{}, fmt.Errorf("%s after element %d must be an action block reference, got %s", scope, index, valueTypeName(unmarked))
	}

	kind, _ := afterStringElementAttr(unmarked, "kind")
	if kind != AfterKindAction {
		return AfterStepSpec{}, fmt.Errorf("%s after element %d must reference an action block, got kind %q", scope, index, kind)
	}
	address, _ := afterStringElementAttr(unmarked, "address")
	addr, ok := parseNodeAddress(address)
	if !ok || addr.kind != AfterKindAction || addr.typeLabel == "" {
		return AfterStepSpec{}, fmt.Errorf("%s after element %d has invalid action address %q", scope, index, address)
	}
	return AfterStepSpec{Index: index, Kind: kind, Address: address}, nil
}

// afterStringElementAttr reads a string attribute from an after element. Elements are
// normally objects, but HCL unifies a conditional with mixed action object types into
// map(string), so maps are accepted as well.
func afterStringElementAttr(val cty.Value, attr string) (string, bool) {
	if val == cty.NilVal || val.IsNull() || !val.IsKnown() {
		return "", false
	}
	var raw cty.Value
	switch {
	case val.Type().IsObjectType():
		if !val.Type().HasAttribute(attr) {
			return "", false
		}
		raw = val.GetAttr(attr)
	case val.Type().IsMapType():
		key := cty.StringVal(attr)
		if !val.HasIndex(key).True() {
			return "", false
		}
		raw = val.Index(key)
	default:
		return "", false
	}
	raw, _ = raw.UnmarkDeep()
	if raw == cty.NilVal || raw.IsNull() || !raw.IsKnown() || !raw.Type().Equals(cty.String) {
		return "", false
	}
	return raw.AsString(), true
}

// CallerValue renders CallerState as the `caller` cty object.
func CallerValue(c CallerState) cty.Value {
	result := cty.NullVal(cty.String)
	if c.Result != nil {
		result = cty.StringVal(*c.Result)
	}
	return cty.ObjectVal(map[string]cty.Value{
		"kind":        cty.StringVal(c.Kind),
		"name":        cty.StringVal(c.Name),
		"url":         cty.StringVal(c.URL),
		"work_branch": cty.StringVal(c.WorkBranch),
		"commit_sha":  cty.StringVal(c.CommitSHA),
		"result":      result,
		"artifact":    buildWorkerArtifactsObject(cty.NilVal, c.Artifacts, true),
	})
}

// WorkerCaller builds the host state of a completed worker node.
func WorkerCaller(node plan.NodeSpec, res WorkerRuntimeResult) CallerState {
	name := nodeSimpleName(node, res.Name)
	return CallerState{
		Kind:       "worker",
		Name:       name,
		URL:        readStringAttr(node.Config, "source_url"),
		WorkBranch: res.WorkBranch,
		CommitSHA:  res.CommitSHA,
		Result:     res.Result,
		Artifacts:  res.Artifacts,
	}
}

// DynamicWorkerCaller builds the host state of one completed dynamic_worker instance.
func DynamicWorkerCaller(node plan.NodeSpec, instance string, res WorkerRuntimeResult) CallerState {
	url := readStringAttr(dynamicWorkerElementByName(node, instance), "source_url")
	if url == "" {
		url = readStringAttr(node.Config, "source_url")
	}
	return CallerState{
		Kind:       "dynamic_worker",
		Name:       instance,
		URL:        url,
		WorkBranch: res.WorkBranch,
		CommitSHA:  res.CommitSHA,
		Result:     res.Result,
		Artifacts:  res.Artifacts,
	}
}

// MergeCaller builds the host state of a completed merge node.
func MergeCaller(node plan.NodeSpec, res MergeRuntimeResult) CallerState {
	return CallerState{
		Kind:       "merge",
		Name:       nodeSimpleName(node, res.Name),
		URL:        readStringAttr(node.Config, "source_url"),
		WorkBranch: res.WorkBranch,
		CommitSHA:  res.CommitSHA,
	}
}

// EvalAfterStepConfig evaluates one after step's config {} body in a local
// context where caller and the step's same-chain predecessors are injected.
func EvalAfterStepConfig(
	ctx *hcl.EvalContext,
	planned *plan.Plan,
	step AfterStepSpec,
	caller CallerState,
	predecessors []AfterStepOutput,
) (cty.Value, error) {
	if ctx == nil {
		return cty.NilVal, fmt.Errorf("applyeval: eval context is nil")
	}
	if planned == nil {
		return cty.NilVal, fmt.Errorf("applyeval: plan is nil")
	}
	if step.Kind != AfterKindAction {
		return cty.NilVal, fmt.Errorf("applyeval: after step %q kind %q is not supported", step.Address, step.Kind)
	}

	actionNode, err := findActionNode(planned, step.Address)
	if err != nil {
		return cty.NilVal, err
	}
	if !readBoolAttr(actionNode.Config, "has_config", false) {
		return cty.EmptyObjectVal, nil
	}
	configExpr := readStringAttr(actionNode.Config, "config_expr")
	if strings.TrimSpace(configExpr) == "" {
		return cty.EmptyObjectVal, nil
	}

	expr, diags := hclsyntax.ParseExpression(
		[]byte("{\n"+configExpr+"\n}"),
		step.Address+".config",
		hcl.Pos{Line: 1, Column: 1},
	)
	if diags.HasErrors() {
		return cty.NilVal, fmt.Errorf("applyeval: parse config for after step %q: %w", step.Address, diags)
	}

	patchedAction, err := patchActionTree(step, ctx.Variables["action"], predecessors)
	if err != nil {
		return cty.NilVal, err
	}

	local := ctx.NewChild()
	local.Variables = map[string]cty.Value{
		"caller": CallerValue(caller),
		"action": patchedAction,
	}

	result, diags := expr.Value(local)
	if diags.HasErrors() {
		return cty.NilVal, fmt.Errorf("applyeval: evaluate config for after step %q: %w", step.Address, diags)
	}
	if result != cty.NilVal {
		result, _ = result.UnmarkDeep()
	}
	if result == cty.NilVal || !result.IsKnown() || result.IsNull() || !result.Type().IsObjectType() {
		return cty.NilVal, fmt.Errorf("applyeval: after step %q config did not evaluate to an object, got %s", step.Address, valueTypeName(result))
	}
	if !result.IsWhollyKnown() {
		return cty.NilVal, fmt.Errorf("applyeval: after step %q config is not wholly known; only caller and earlier after steps of this host are readable", step.Address)
	}
	return result, nil
}

func findActionNode(planned *plan.Plan, address string) (plan.NodeSpec, error) {
	for _, node := range planned.Nodes() {
		if node.Address != address {
			continue
		}
		if node.Kind != "action" {
			return plan.NodeSpec{}, fmt.Errorf("applyeval: after step %q is not an action block", address)
		}
		return node, nil
	}
	return plan.NodeSpec{}, fmt.Errorf("applyeval: after step %q is not present in the plan", address)
}

func patchActionTree(step AfterStepSpec, rawAction cty.Value, predecessors []AfterStepOutput) (cty.Value, error) {
	direct, indexed := splitActionTree(rawAction)

	byKind := map[string]map[string]map[string]cty.Value{AfterKindAction: direct}
	indexedByKind := map[string]map[string]map[string]map[string]cty.Value{AfterKindAction: indexed}

	for _, predecessor := range predecessors {
		if predecessor.Step.Index < 0 || predecessor.Step.Index >= step.Index {
			return cty.NilVal, fmt.Errorf("applyeval: after step %q received out-of-order predecessor at index %d", step.Address, predecessor.Step.Index)
		}
		addr, ok := parseNodeAddress(predecessor.Step.Address)
		if !ok || addr.kind != AfterKindAction || addr.typeLabel == "" {
			return cty.NilVal, fmt.Errorf("%s after element %d has invalid action address %q",
				fmt.Sprintf("after step %q", step.Address), predecessor.Step.Index, predecessor.Step.Address)
		}
		insertBlockValue(byKind, indexedByKind, addr, predecessor.Output)
	}

	merged := mergeKindValues(direct, indexed)
	if merged == nil {
		return cty.EmptyObjectVal, nil
	}
	return cty.ObjectVal(merged), nil
}

// splitActionTree partitions the published `action` root into direct action blocks and
// per-name instance trees, keyed by type label.
func splitActionTree(rawAction cty.Value) (map[string]map[string]cty.Value, map[string]map[string]map[string]cty.Value) {
	direct := make(map[string]map[string]cty.Value)
	indexed := make(map[string]map[string]map[string]cty.Value)
	if rawAction == cty.NilVal {
		return direct, indexed
	}
	unmarked, _ := rawAction.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().IsObjectType() {
		return direct, indexed
	}

	for typeLabel, typeVal := range unmarked.AsValueMap() {
		typeVal, _ = typeVal.UnmarkDeep()
		if typeVal == cty.NilVal || typeVal.IsNull() || !typeVal.IsKnown() || !typeVal.Type().IsObjectType() {
			continue
		}
		for name, nameVal := range typeVal.AsValueMap() {
			if nameVal != cty.NilVal {
				nameVal, _ = nameVal.UnmarkDeep()
			}
			if nameVal == cty.NilVal || nameVal.IsNull() || !nameVal.IsKnown() {
				continue
			}
			if hasAttr(nameVal, "kind") && readStringAttr(nameVal, "kind") == AfterKindAction {
				setDirect(direct, typeLabel, name, nameVal)
				continue
			}
			if nameVal.Type().IsObjectType() || nameVal.Type().IsMapType() {
				instances := make(map[string]cty.Value, nameVal.LengthInt())
				for key, instanceVal := range nameVal.AsValueMap() {
					instances[key] = instanceVal
				}
				if indexed[typeLabel] == nil {
					indexed[typeLabel] = make(map[string]map[string]cty.Value)
				}
				indexed[typeLabel][name] = instances
				continue
			}
			setDirect(direct, typeLabel, name, nameVal)
		}
	}
	return direct, indexed
}

func setDirect(direct map[string]map[string]cty.Value, typeLabel, name string, val cty.Value) {
	if direct[typeLabel] == nil {
		direct[typeLabel] = make(map[string]cty.Value)
	}
	direct[typeLabel][name] = val
}

func valueTypeName(val cty.Value) string {
	if val == cty.NilVal {
		return "dynamic"
	}
	return val.Type().FriendlyName()
}
