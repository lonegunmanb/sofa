// Package applyeval evaluates HCL expressions and after-chain references at apply time.
package applyeval

import (
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/lonegunmanb/sofa/internal/plan"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	trapspec "github.com/lonegunmanb/sofa/internal/trap/spec"
	"github.com/zclconf/go-cty/cty"
)

// AfterKindAction is the reference kind of action blocks inside a host's after chain.
const AfterKindAction = "action"

// AfterKindTrap is the reference kind of trap blocks inside a host's after chain.
const AfterKindTrap = "trap"

// isAfterStepKind reports whether kind is a supported after step reference kind.
func isAfterStepKind(kind string) bool {
	return kind == AfterKindAction || kind == AfterKindTrap
}

// AfterStepSpec is one resolved step of a host node's after chain.
type AfterStepSpec struct {
	Index   int    // 0-based position in the host's after list; preserved verbatim
	Kind    string // reference kind: "action" or "trap"
	Address string // canonical block address, e.g. action.github_pr.open or trap.human.review[blue]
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
	case "serialized_worker":
		if strings.TrimSpace(host.Instance) == "" {
			return "", fmt.Errorf("applyeval: serialized_worker %q requires a workers instance name", nodeName)
		}
		return fmt.Sprintf("serialized_worker %q workers element %q", nodeName, host.Instance), nil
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
	case "dynamic_worker", "serialized_worker":
		element := dynamicWorkerElementByName(host.Node, host.Instance)
		if element == cty.NilVal || element.IsNull() || !element.Type().IsObjectType() {
			return cty.NilVal, fmt.Errorf("applyeval: %s %q has no workers element %q", host.Node.Kind, nodeSimpleName(host.Node, ""), host.Instance)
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
		return nil, fmt.Errorf("%s after must be a list or tuple of action or trap block references, got %s", scope, unmarked.Type().FriendlyName())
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
	if !isAfterStepKind(kind) {
		return AfterStepSpec{}, fmt.Errorf("%s after element %d must reference an action or trap block, got kind %q", scope, index, kind)
	}
	address, _ := afterStringElementAttr(unmarked, "address")
	addr, ok := parseNodeAddress(address)
	if !ok || addr.kind != kind || addr.typeLabel == "" {
		return AfterStepSpec{}, fmt.Errorf("%s after element %d has invalid %s address %q", scope, index, kind, address)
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

// SerializedWorkerCaller builds the host state of one completed serialized_worker slice.
// The slice publishes the chain's current (work_branch, commit_sha) pair, so a per-slice
// `after` step such as a PR merge always targets the slice's own commit.
//
// runtimeURL is the repository URL the RunActor resolved for this slice at dispatch time. It wins
// over the plan attributes because a deferred `upstream` (module output, artifact dependent
// local) is unknowable from the archived plan, while the actor already knows the real repository.
func SerializedWorkerCaller(node plan.NodeSpec, instance string, res WorkerRuntimeResult, runtimeURL string) CallerState {
	url := strings.TrimSpace(runtimeURL)
	if url == "" {
		url = readStringAttr(dynamicWorkerElementByName(node, instance), "source_url")
	}
	if url == "" {
		url = readStringAttr(node.Config, "source_url")
	}
	if url == "" {
		url = readStringAttr(node.Config, "url")
	}
	if url == "" && node.Config != cty.NilVal && node.Config.Type().IsObjectType() && node.Config.Type().HasAttribute("upstream") {
		url = readStringAttr(node.Config.GetAttr("upstream"), "url")
	}
	return CallerState{
		Kind:       "serialized_worker",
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

	switch step.Kind {
	case AfterKindAction:
		return evalActionStep(ctx, planned, step, caller, predecessors)
	case AfterKindTrap:
		return evalTrapStep(ctx, planned, step, caller, predecessors)
	default:
		return cty.NilVal, fmt.Errorf("applyeval: after step %q kind %q is not supported", step.Address, step.Kind)
	}
}

func evalActionStep(
	ctx *hcl.EvalContext,
	planned *plan.Plan,
	step AfterStepSpec,
	caller CallerState,
	predecessors []AfterStepOutput,
) (cty.Value, error) {
	actionNode, err := findAfterNode(planned, step)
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

	local, err := newAfterStepContext(ctx, step, caller, predecessors)
	if err != nil {
		return cty.NilVal, err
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

// evalTrapStep evaluates one trap after step. Every trap kind publishes its metadata;
// only human traps evaluate their prompt/bind_sha/artifacts expressions, because probe
// and github_pr input evaluation belongs to slice 052.
func evalTrapStep(
	ctx *hcl.EvalContext,
	planned *plan.Plan,
	step AfterStepSpec,
	caller CallerState,
	predecessors []AfterStepOutput,
) (cty.Value, error) {
	trapNode, err := findAfterNode(planned, step)
	if err != nil {
		return cty.NilVal, err
	}

	local, err := newAfterStepContext(ctx, step, caller, predecessors)
	if err != nil {
		return cty.NilVal, err
	}

	trapType := readStringAttr(trapNode.Config, "type")
	if trapType == "" {
		if addr, ok := parseNodeAddress(step.Address); ok {
			trapType = addr.typeLabel
		}
	}
	address := readStringAttr(trapNode.Config, "address")
	if address == "" {
		address = step.Address
	}
	attrs := map[string]cty.Value{
		"address": cty.StringVal(address),
		"kind":    cty.StringVal(AfterKindTrap),
		"type":    cty.StringVal(trapType),
		"name":    cty.StringVal(nodeSimpleName(trapNode, readStringAttr(trapNode.Config, "name"))),
	}
	if trapType != "human" {
		return cty.ObjectVal(attrs), nil
	}

	prompt, err := evalHumanTrapPrompt(local, trapNode, step)
	if err != nil {
		return cty.NilVal, err
	}
	attrs["prompt"] = prompt

	bindSHA, err := evalHumanTrapBindSHA(local, trapNode, step)
	if err != nil {
		return cty.NilVal, err
	}
	attrs["bind_sha"] = bindSHA

	artifacts, err := evalHumanTrapArtifacts(local, trapNode, step)
	if err != nil {
		return cty.NilVal, err
	}
	attrs["artifacts"] = artifacts

	return cty.ObjectVal(attrs), nil
}

func evalHumanTrapPrompt(local *hcl.EvalContext, trapNode plan.NodeSpec, step AfterStepSpec) (cty.Value, error) {
	promptExpr := readStringAttr(trapNode.Config, "prompt_expr")
	if strings.TrimSpace(promptExpr) == "" {
		prompt := readStringAttr(trapNode.Config, "prompt")
		if strings.TrimSpace(prompt) == "" {
			return cty.NilVal, fmt.Errorf("applyeval: after step %q prompt is not a known non-empty string", step.Address)
		}
		return cty.StringVal(prompt), nil
	}
	val, err := evalAfterExpression(local, promptExpr, "prompt", step)
	if err != nil {
		return cty.NilVal, err
	}
	if val == cty.NilVal || val.IsNull() || !val.IsKnown() || !val.Type().Equals(cty.String) || strings.TrimSpace(val.AsString()) == "" {
		return cty.NilVal, fmt.Errorf("applyeval: after step %q prompt is not a known non-empty string", step.Address)
	}
	return cty.StringVal(val.AsString()), nil
}

func evalHumanTrapBindSHA(local *hcl.EvalContext, trapNode plan.NodeSpec, step AfterStepSpec) (cty.Value, error) {
	bindExpr := readStringAttr(trapNode.Config, "bind_sha_expr")
	if strings.TrimSpace(bindExpr) == "" {
		return cty.NullVal(cty.String), nil
	}
	val, err := evalAfterExpression(local, bindExpr, "bind_sha", step)
	if err != nil {
		return cty.NilVal, err
	}
	if val == cty.NilVal || !val.IsKnown() || !val.Type().Equals(cty.String) {
		return cty.NilVal, fmt.Errorf("applyeval: after step %q bind_sha is not a known string or null", step.Address)
	}
	if val.IsNull() {
		return cty.NullVal(cty.String), nil
	}
	return cty.StringVal(val.AsString()), nil
}

func evalHumanTrapArtifacts(local *hcl.EvalContext, trapNode plan.NodeSpec, step AfterStepSpec) (cty.Value, error) {
	artifactsExpr := readStringAttr(trapNode.Config, "artifacts_expr")
	if strings.TrimSpace(artifactsExpr) == "" {
		return cty.EmptyTupleVal, nil
	}
	val, err := evalAfterExpression(local, artifactsExpr, "artifacts", step)
	if err != nil {
		return cty.NilVal, err
	}
	if val == cty.NilVal || val.IsNull() || !val.IsKnown() ||
		(!val.Type().IsTupleType() && !val.Type().IsListType() && !val.Type().IsSetType()) {
		return cty.NilVal, fmt.Errorf("applyeval: after step %q artifacts is not a known list of artifact objects", step.Address)
	}

	elements := make([]cty.Value, 0, val.LengthInt())
	iter := val.ElementIterator()
	for iter.Next() {
		_, rawElem := iter.Element()
		elem, ok := artifactsObject(rawElem)
		if !ok || strings.TrimSpace(readStringAttr(elem, "name")) == "" || strings.TrimSpace(readStringAttr(elem, "path")) == "" {
			return cty.NilVal, fmt.Errorf("applyeval: after step %q artifacts entry must be an object with non-empty string name and path", step.Address)
		}
		elements = append(elements, cty.ObjectVal(elem.AsValueMap()))
	}
	return cty.TupleVal(elements), nil
}

// artifactsObject normalizes one artifacts element to a known object value.
func artifactsObject(val cty.Value) (cty.Value, bool) {
	if val == cty.NilVal {
		return cty.NilVal, false
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() {
		return cty.NilVal, false
	}
	if unmarked.Type().IsObjectType() {
		if !unmarked.IsWhollyKnown() {
			return cty.NilVal, false
		}
		return unmarked, true
	}
	if unmarked.Type().IsMapType() {
		if !unmarked.IsWhollyKnown() {
			return cty.NilVal, false
		}
		return cty.ObjectVal(unmarked.AsValueMap()), true
	}
	return cty.NilVal, false
}

// evalAfterExpression parses and evaluates one trap attribute expression against the
// step-local context and returns an unmarked value.
func evalAfterExpression(local *hcl.EvalContext, source, field string, step AfterStepSpec) (cty.Value, error) {
	expr, diags := hclsyntax.ParseExpression([]byte(source), step.Address+"."+field, hcl.Pos{Line: 1, Column: 1})
	if diags.HasErrors() {
		return cty.NilVal, fmt.Errorf("applyeval: parse %s for after step %q: %w", field, step.Address, diags)
	}
	val, diags := expr.Value(local)
	if diags.HasErrors() {
		return cty.NilVal, fmt.Errorf("applyeval: evaluate %s for after step %q: %w", field, step.Address, diags)
	}
	if val != cty.NilVal {
		val, _ = val.UnmarkDeep()
	}
	return val, nil
}

// newAfterStepContext builds the step-local eval context: the caller state plus both the
// action and trap trees patched with this chain's earlier predecessor outputs.
func newAfterStepContext(
	ctx *hcl.EvalContext,
	step AfterStepSpec,
	caller CallerState,
	predecessors []AfterStepOutput,
) (*hcl.EvalContext, error) {
	if err := validateAfterPredecessors(step, predecessors); err != nil {
		return nil, err
	}

	actionVal := patchAfterRoot(ctx.Variables["action"], AfterKindAction, predecessors)
	trapVal := patchAfterRoot(ctx.Variables["trap"], AfterKindTrap, predecessors)

	local := ctx.NewChild()
	local.Variables = map[string]cty.Value{
		"caller": CallerValue(caller),
		"action": actionVal,
		"trap":   trapVal,
	}
	return local, nil
}

func validateAfterPredecessors(step AfterStepSpec, predecessors []AfterStepOutput) error {
	scope := fmt.Sprintf("after step %q", step.Address)
	for _, predecessor := range predecessors {
		if predecessor.Step.Index < 0 || predecessor.Step.Index >= step.Index {
			return fmt.Errorf("applyeval: after step %q received out-of-order predecessor at index %d", step.Address, predecessor.Step.Index)
		}
		addr, ok := parseNodeAddress(predecessor.Step.Address)
		if ok && isAfterStepKind(addr.kind) && addr.typeLabel != "" && predecessor.Step.Kind == addr.kind {
			continue
		}
		kind := predecessor.Step.Kind
		if !isAfterStepKind(kind) {
			kind = step.Kind
		}
		return fmt.Errorf("%s after element %d has invalid %s address %q", scope, predecessor.Step.Index, kind, predecessor.Step.Address)
	}
	return nil
}

// patchAfterRoot publishes one block root (action or trap) with the earlier chain steps of
// that same kind merged in. Predecessors of the other kind are ignored here; they were
// already validated by validateAfterPredecessors.
func patchAfterRoot(raw cty.Value, kind string, predecessors []AfterStepOutput) cty.Value {
	direct, indexed := splitAfterTree(raw, kind)

	byKind := map[string]map[string]map[string]cty.Value{kind: direct}
	indexedByKind := map[string]map[string]map[string]map[string]cty.Value{kind: indexed}

	for _, predecessor := range predecessors {
		if predecessor.Step.Kind != kind {
			continue
		}
		addr, ok := parseNodeAddress(predecessor.Step.Address)
		if !ok {
			continue
		}
		insertBlockValue(byKind, indexedByKind, addr, predecessor.Output)
	}

	merged := mergeKindValues(direct, indexed)
	if merged == nil {
		return cty.EmptyObjectVal
	}
	return cty.ObjectVal(merged)
}

func findAfterNode(planned *plan.Plan, step AfterStepSpec) (plan.NodeSpec, error) {
	for _, node := range planned.Nodes() {
		if node.Address != step.Address {
			continue
		}
		if node.Kind != step.Kind {
			return plan.NodeSpec{}, fmt.Errorf("applyeval: after step %q is not %s", step.Address, blockArticle(step.Kind))
		}
		return node, nil
	}
	return plan.NodeSpec{}, fmt.Errorf("applyeval: after step %q is not present in the plan", step.Address)
}

// blockArticle renders the article-correct block noun used by "is not ..." diagnostics.
func blockArticle(kind string) string {
	if kind == AfterKindTrap {
		return "a trap block"
	}
	return "an action block"
}

// splitAfterTree partitions one published block root into direct blocks and per-name
// instance trees, keyed by type label. Blocks of kind are recognized by their `kind` leaf;
// any other object/map level is treated as a for_each instance tree.
func splitAfterTree(raw cty.Value, kind string) (map[string]map[string]cty.Value, map[string]map[string]map[string]cty.Value) {
	direct := make(map[string]map[string]cty.Value)
	indexed := make(map[string]map[string]map[string]cty.Value)
	if raw == cty.NilVal {
		return direct, indexed
	}
	unmarked, _ := raw.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().IsObjectType() {
		return direct, indexed
	}
	for typeLabel, typeVal := range unmarked.AsValueMap() {
		collectAfterTypeEntries(kind, typeLabel, typeVal, direct, indexed)
	}
	return direct, indexed
}

func collectAfterTypeEntries(
	kind, typeLabel string,
	typeVal cty.Value,
	direct map[string]map[string]cty.Value,
	indexed map[string]map[string]map[string]cty.Value,
) {
	typeVal, _ = typeVal.UnmarkDeep()
	if typeVal == cty.NilVal || typeVal.IsNull() || !typeVal.IsKnown() || !typeVal.Type().IsObjectType() {
		return
	}
	for name, nameVal := range typeVal.AsValueMap() {
		collectAfterNameEntry(kind, typeLabel, name, nameVal, direct, indexed)
	}
}

func collectAfterNameEntry(
	kind, typeLabel, name string,
	nameVal cty.Value,
	direct map[string]map[string]cty.Value,
	indexed map[string]map[string]map[string]cty.Value,
) {
	if nameVal != cty.NilVal {
		nameVal, _ = nameVal.UnmarkDeep()
	}
	if nameVal == cty.NilVal || nameVal.IsNull() || !nameVal.IsKnown() {
		return
	}
	if hasAttr(nameVal, "kind") && readStringAttr(nameVal, "kind") == kind {
		setDirect(direct, typeLabel, name, nameVal)
		return
	}
	if !nameVal.Type().IsObjectType() && !nameVal.Type().IsMapType() {
		setDirect(direct, typeLabel, name, nameVal)
		return
	}
	instances := make(map[string]cty.Value, nameVal.LengthInt())
	for key, instanceVal := range nameVal.AsValueMap() {
		instances[key] = instanceVal
	}
	if indexed[typeLabel] == nil {
		indexed[typeLabel] = make(map[string]map[string]cty.Value)
	}
	indexed[typeLabel][name] = instances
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

// PollTrapEvalInput is the arm-time input of a polling trap (`probe` or `github_pr`) after
// step. Planned is the trap node spec as exported by the planner, so the static fields are
// copied verbatim and only the deferred expressions are re-evaluated here.
type PollTrapEvalInput struct {
	Planned      plan.NodeSpec
	Step         AfterStepSpec
	Caller       CallerState
	Predecessors []AfterStepOutput
}

// EvalPollTrapConfig evaluates the deferred attributes of a polling trap after step and
// copies its plan-time static fields, producing the config the frozen trap runtime polls
// with. It performs no I/O and never publishes a value: polling traps keep the
// `trap.<type>.<name>` reference shape produced by evalTrapStep.
func EvalPollTrapConfig(ctx *hcl.EvalContext, in PollTrapEvalInput) (trapspec.TrapConfig, error) {
	if ctx == nil {
		return trapspec.TrapConfig{}, fmt.Errorf("applyeval: eval context is nil")
	}
	local, err := newAfterStepContext(ctx, in.Step, in.Caller, in.Predecessors)
	if err != nil {
		return trapspec.TrapConfig{}, err
	}

	cfg := trapspec.TrapConfig{
		Address:         readStringAttr(in.Planned.Config, "address"),
		Type:            readStringAttr(in.Planned.Config, "type"),
		Name:            readStringAttr(in.Planned.Config, "name"),
		Tool:            readStringAttr(in.Planned.Config, "tool"),
		EnvRefs:         readStringMapAttr(in.Planned.Config, "env_refs"),
		PassOn:          readStringSliceAttr(in.Planned.Config, "pass_on"),
		Reworks:         decodePollTrapReworks(readAttrValue(in.Planned.Config, "reworks")),
		Options:         decodePollTrapOptions(readAttrValue(in.Planned.Config, "options")),
		ChecksFailFast:  readBoolAttr(in.Planned.Config, "checks_fail_fast", false),
		Timeout:         readDurationPtrAttr(in.Planned.Config, "timeout_nanoseconds"),
		TimeoutRaw:      readStringAttr(in.Planned.Config, "timeout_raw"),
		PollInterval:    readDurationPtrAttr(in.Planned.Config, "poll_interval_nanoseconds"),
		PollIntervalRaw: readStringAttr(in.Planned.Config, "poll_interval_raw"),
		Duration:        readDurationPtrAttr(in.Planned.Config, "duration_nanoseconds"),
		DurationRaw:     readStringAttr(in.Planned.Config, "duration_raw"),
		InputExpr:       readStringAttr(in.Planned.Config, "input_expr"),
		SourceExpr:      readStringAttr(in.Planned.Config, "source_expr"),
		PRNumberExpr:    readStringAttr(in.Planned.Config, "pr_number_expr"),
		PromptExpr:      readStringAttr(in.Planned.Config, "prompt_expr"),
		BindSHAExpr:     readStringAttr(in.Planned.Config, "bind_sha_expr"),
		ArtifactsExpr:   readStringAttr(in.Planned.Config, "artifacts_expr"),
	}
	if cfg.Address == "" {
		cfg.Address = in.Step.Address
	}
	if cfg.Type == "" {
		if addr, ok := parseNodeAddress(in.Step.Address); ok {
			cfg.Type = addr.typeLabel
		}
	}
	if cfg.Name == "" {
		cfg.Name = nodeSimpleName(in.Planned, cfg.Name)
	}

	cfg.Sandbox = readAttrValue(in.Planned.Config, "sandbox")
	cfg.Artifacts = readAttrValue(in.Planned.Config, "artifacts")
	cfg.Prompt = readAttrValue(in.Planned.Config, "prompt")
	cfg.BindSHA = readAttrValue(in.Planned.Config, "bind_sha")

	if cfg.Input, err = evalPollTrapObject(local, in, "input", cfg.InputExpr); err != nil {
		return trapspec.TrapConfig{}, err
	}
	if cfg.Source, err = evalPollTrapObject(local, in, "source", cfg.SourceExpr); err != nil {
		return trapspec.TrapConfig{}, err
	}
	if cfg.PRNumber, err = evalPollTrapNumber(local, in, cfg.PRNumberExpr); err != nil {
		return trapspec.TrapConfig{}, err
	}
	return cfg, nil
}

// evalPollTrapObject evaluates one optional object-valued trap expression. An empty source
// keeps the planner-evaluated value; a present source must evaluate to a known object or null.
func evalPollTrapObject(local *hcl.EvalContext, in PollTrapEvalInput, field, source string) (cty.Value, error) {
	static := readAttrValue(in.Planned.Config, field)
	if strings.TrimSpace(source) == "" {
		return static, nil
	}
	val, err := evalAfterExpression(local, source, field, in.Step)
	if err != nil {
		return cty.NilVal, err
	}
	if val == cty.NilVal || val.IsNull() {
		return cty.NullVal(cty.EmptyObject), nil
	}
	if !val.IsKnown() || !val.IsWhollyKnown() {
		return cty.NilVal, fmt.Errorf("applyeval: after step %q %s is not wholly known", in.Step.Address, field)
	}
	if !val.Type().IsObjectType() && !val.Type().IsMapType() {
		return cty.NilVal, fmt.Errorf("applyeval: after step %q %s must evaluate to an object, got %s", in.Step.Address, field, valueTypeName(val))
	}
	return val, nil
}

// evalPollTrapNumber evaluates the optional `pr_number` expression.
func evalPollTrapNumber(local *hcl.EvalContext, in PollTrapEvalInput, source string) (cty.Value, error) {
	static := readAttrValue(in.Planned.Config, "pr_number")
	if strings.TrimSpace(source) == "" {
		return static, nil
	}
	val, err := evalAfterExpression(local, source, "pr_number", in.Step)
	if err != nil {
		return cty.NilVal, err
	}
	if val == cty.NilVal || val.IsNull() {
		return cty.NullVal(cty.Number), nil
	}
	if !val.IsKnown() || !val.IsWhollyKnown() || !val.Type().Equals(cty.Number) {
		return cty.NilVal, fmt.Errorf("applyeval: after step %q pr_number must evaluate to a number, got %s", in.Step.Address, valueTypeName(val))
	}
	return val, nil
}

// EvalAfterActionTolerations resolves the `tolerations` of one action after step. An
// empty `tolerations_expr` returns the plan-time static list; otherwise the recorded
// expression is re-evaluated against the caller and this chain's predecessors, and the
// resulting token set must be wholly known and valid.
func EvalAfterActionTolerations(
	baseCtx *hcl.EvalContext,
	currentPlan *plan.Plan,
	step AfterStepSpec,
	caller CallerState,
	predecessors []AfterStepOutput,
) ([]string, error) {
	return evalAfterTolerations(baseCtx, currentPlan, step, caller, predecessors)
}

// EvalPollTrapTolerations resolves the `tolerations` of one polling trap after step with
// the same static/deferred semantics as EvalAfterActionTolerations.
func EvalPollTrapTolerations(
	baseCtx *hcl.EvalContext,
	currentPlan *plan.Plan,
	step AfterStepSpec,
	caller CallerState,
	predecessors []AfterStepOutput,
) ([]string, error) {
	return evalAfterTolerations(baseCtx, currentPlan, step, caller, predecessors)
}

func evalAfterTolerations(
	baseCtx *hcl.EvalContext,
	currentPlan *plan.Plan,
	step AfterStepSpec,
	caller CallerState,
	predecessors []AfterStepOutput,
) ([]string, error) {
	if baseCtx == nil {
		return nil, fmt.Errorf("applyeval: eval context is nil")
	}
	if currentPlan == nil {
		return nil, fmt.Errorf("applyeval: plan is nil")
	}
	node, err := findAfterNode(currentPlan, step)
	if err != nil {
		return nil, err
	}
	source := readStringAttr(node.Config, "tolerations_expr")
	static := readStringSliceAttr(node.Config, "tolerations")
	if strings.TrimSpace(source) == "" {
		return static, nil
	}
	local, err := newAfterStepContext(baseCtx, step, caller, predecessors)
	if err != nil {
		return nil, err
	}
	val, err := evalAfterExpression(local, source, "tolerations", step)
	if err != nil {
		return nil, err
	}
	tokens, _, err := corespec.EvalTolerationsValue(val, step.Address+" tolerations", false)
	if err != nil {
		return nil, err
	}
	return tokens, nil
}

// readAttrValue returns one attribute value or cty.NilVal when present as unknown/null-free
// absence is impossible to distinguish at this layer.
func readAttrValue(val cty.Value, attr string) cty.Value {
	if !hasAttr(val, attr) {
		return cty.NilVal
	}
	raw, _ := val.GetAttr(attr).UnmarkDeep()
	return raw
}

// readStringMapAttr reads an object/map-of-string attribute, returning nil when absent. The
// planner exports `env_refs` as a `cty.MapVal` (internal/planner/export.go stringMapVal), so a
// map type must be accepted exactly like an object type or every declared env ref is dropped.
func readStringMapAttr(val cty.Value, attr string) map[string]string {
	raw := readAttrValue(val, attr)
	if raw == cty.NilVal || raw.IsNull() || !raw.IsKnown() {
		return nil
	}
	if !raw.Type().IsObjectType() && !raw.Type().IsMapType() {
		return nil
	}
	if raw.LengthInt() == 0 {
		return nil
	}
	out := make(map[string]string, raw.LengthInt())
	for name, item := range raw.AsValueMap() {
		item, _ = item.UnmarkDeep()
		if item == cty.NilVal || item.IsNull() || !item.IsKnown() || !item.Type().Equals(cty.String) {
			continue
		}
		out[name] = item.AsString()
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// readDurationPtrAttr reads a number-of-nanoseconds attribute as a *time.Duration.
func readDurationPtrAttr(val cty.Value, attr string) *time.Duration {
	nanos, ok := readOptionalInt64Attr(val, attr)
	if !ok {
		return nil
	}
	duration := time.Duration(nanos)
	return &duration
}

// decodePollTrapReworks converts the planned `reworks` list into rework configs.
func decodePollTrapReworks(val cty.Value) []trapspec.ReworkConfig {
	if val == cty.NilVal || val.IsNull() || !val.IsKnown() || !val.CanIterateElements() {
		return nil
	}
	var out []trapspec.ReworkConfig
	for it := val.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		elem, _ = elem.UnmarkDeep()
		if elem == cty.NilVal || elem.IsNull() || !elem.IsKnown() || !elem.Type().IsObjectType() {
			continue
		}
		rework := trapspec.ReworkConfig{
			Name:          readStringAttr(elem, "name"),
			On:            readStringSliceAttr(elem, "on"),
			Target:        readStringAttr(elem, "target"),
			TargetRaw:     readStringAttr(elem, "target_raw"),
			MaxReworks:    trapspec.DefaultMaxReworks,
			MaxReworksSet: readBoolAttr(elem, "max_reworks_set", false),
		}
		if rework.MaxReworksSet {
			if maxReworks, ok := readOptionalIntAttr(elem, "max_reworks"); ok && maxReworks > 0 {
				rework.MaxReworks = maxReworks
			}
		}
		out = append(out, rework)
	}
	return out
}

// decodePollTrapOptions converts the planned `options` list into trap options.
func decodePollTrapOptions(val cty.Value) []trapspec.TrapOption {
	if val == cty.NilVal || val.IsNull() || !val.IsKnown() || !val.CanIterateElements() {
		return nil
	}
	var out []trapspec.TrapOption
	for it := val.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		elem, _ = elem.UnmarkDeep()
		if elem == cty.NilVal || elem.IsNull() || !elem.IsKnown() || !elem.Type().IsObjectType() {
			continue
		}
		out = append(out, trapspec.TrapOption{
			ID:              readStringAttr(elem, "id"),
			Label:           readStringAttr(elem, "label"),
			RequireFeedback: readBoolAttr(elem, "require_feedback", false),
		})
	}
	return out
}
