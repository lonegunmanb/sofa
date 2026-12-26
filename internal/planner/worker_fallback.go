package planner

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/lonegunmanb/golden"
	mergespec "github.com/lonegunmanb/sofa/internal/merge/spec"
	trapspec "github.com/lonegunmanb/sofa/internal/trap/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
)

// reworkCallerTarget is the normalized `rework` target of an omitted or explicit
// `target = caller` declaration.
const reworkCallerTarget = "caller"

func validateWorkerFallbacks(blocks []*golden.HclBlock) error {
	blockMap := map[string]*golden.HclBlock{}
	workers := map[string]*golden.HclBlock{}
	dynamicWorkers := map[string]*golden.HclBlock{}
	for _, block := range blocks {
		if block == nil || len(block.Labels) != 2 {
			continue
		}
		address := rawBlockAddress(block)
		blockMap[address] = block
		switch block.Type {
		case "worker":
			workers[address] = block
		case "dynamic_worker", "serialized_worker":
			dynamicWorkers[address] = block
		}
	}

	dependencies := make(map[string]map[string]struct{}, len(blockMap))
	for address, block := range blockMap {
		dependencies[address] = map[string]struct{}{}
		visit := func(traversal hcl.Traversal) {
			for _, target := range resolveInitTraversalTargets(traversal, blockMap) {
				if target != address {
					dependencies[address][target] = struct{}{}
				}
			}
		}
		switch block.Type {
		case "worker":
			walkPositiveBlockTraversals(block, true, visit)
		case "dynamic_worker", "serialized_worker":
			walkDynamicWorkerTraversals(block, visit)
		default:
			walkPositiveBlockTraversals(block, false, visit)
		}
	}

	for _, address := range slices.Sorted(maps.Keys(workers)) {
		block := workers[address]
		if err := validateBlockFallbacks(address, block, dependencies); err != nil {
			return err
		}
	}
	for _, address := range slices.Sorted(maps.Keys(dynamicWorkers)) {
		block := dynamicWorkers[address]
		workersAttr, ok := block.Attributes()["workers"]
		if !ok {
			continue
		}
		for _, target := range staticDynamicWorkerFallbackTargets(workersAttr.Expr) {
			if err := validateFallbackTarget(address, target, dependencies); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateBlockFallbacks(address string, block *golden.HclBlock, dependencies map[string]map[string]struct{}) error {
	for _, nested := range block.NestedBlocks() {
		if nested.Type != "fallback" {
			continue
		}
		targetAttr, ok := nested.Attributes()["target"]
		if !ok {
			continue
		}
		target, err := workerspec.ParseFallbackTargetExpr(targetAttr.Expr, targetAttr.ExprString())
		if err != nil {
			return fmt.Errorf("worker %s: %w", address, err)
		}
		if err := validateFallbackTarget(address, target, dependencies); err != nil {
			return err
		}
	}
	return nil
}

func validateFallbackTarget(address, target string, dependencies map[string]map[string]struct{}) error {
	baseTarget := baseWorkerAddress(target)
	if baseTarget == address {
		return fmt.Errorf("worker %s fallback target must not reference itself", address)
	}
	if !workerAncestor(address, baseTarget, dependencies, map[string]struct{}{}) {
		return fmt.Errorf("worker %s fallback target %s is not a positive ancestor", address, target)
	}
	return nil
}

// walkDynamicWorkerTraversals walks the references of a dynamic_worker block, excluding the
// fallback targets nested inside its workers elements so fallback ancestry stays meaningful.
func walkDynamicWorkerTraversals(block *golden.HclBlock, visit func(hcl.Traversal)) {
	if block == nil {
		return
	}
	for name, attr := range block.Attributes() {
		if name == "workers" {
			continue
		}
		for _, traversal := range attr.Expr.Variables() {
			visit(traversal)
		}
	}
	if workersAttr, ok := block.Attributes()["workers"]; ok {
		for _, traversal := range dynamicWorkerDependencyVariables(workersAttr.Expr) {
			visit(traversal)
		}
	}
	for _, nested := range block.NestedBlocks() {
		walkPositiveBlockTraversals(nested, true, visit)
	}
}

func dynamicWorkerDependencyVariables(expr hcl.Expression) []hcl.Traversal {
	if expr == nil {
		return nil
	}
	elements, diags := hcl.ExprList(expr)
	if diags.HasErrors() {
		return expr.Variables()
	}
	var result []hcl.Traversal
	for _, element := range elements {
		pairs, diags := hcl.ExprMap(element)
		if diags.HasErrors() {
			result = append(result, element.Variables()...)
			continue
		}
		for _, pair := range pairs {
			if key, ok := staticObjectKey(pair.Key); ok && key == "fallbacks" {
				continue
			}
			result = append(result, pair.Value.Variables()...)
		}
	}
	return result
}

// staticDynamicWorkerFallbackTargets extracts the statically visible fallback targets of a
// workers list expression. Expressions that cannot be analyzed statically (for example
// `[for ...]`) are validated after expansion instead.
func staticDynamicWorkerFallbackTargets(expr hcl.Expression) []string {
	if expr == nil {
		return nil
	}
	elements, diags := hcl.ExprList(expr)
	if diags.HasErrors() {
		return nil
	}
	var targets []string
	for _, element := range elements {
		targets = append(targets, fallbackTargetsFromElement(element)...)
	}
	return targets
}

func fallbackTargetsFromElement(element hcl.Expression) []string {
	pairs, diags := hcl.ExprMap(element)
	if diags.HasErrors() {
		return nil
	}
	var targets []string
	for _, pair := range pairs {
		if key, ok := staticObjectKey(pair.Key); !ok || key != "fallbacks" {
			continue
		}
		targets = append(targets, fallbackTargetsFromList(pair.Value)...)
	}
	return targets
}

func fallbackTargetsFromList(expr hcl.Expression) []string {
	fallbacks, diags := hcl.ExprList(expr)
	if diags.HasErrors() {
		return nil
	}
	var targets []string
	for _, fallback := range fallbacks {
		targets = append(targets, fallbackTargetsFromObject(fallback)...)
	}
	return targets
}

func fallbackTargetsFromObject(expr hcl.Expression) []string {
	fallbackPairs, diags := hcl.ExprMap(expr)
	if diags.HasErrors() {
		return nil
	}
	var targets []string
	for _, fallbackPair := range fallbackPairs {
		if key, ok := staticObjectKey(fallbackPair.Key); !ok || key != "target" {
			continue
		}
		if target, ok := staticFallbackTarget(fallbackPair.Value); ok {
			targets = append(targets, target)
		}
	}
	return targets
}

func staticFallbackTarget(expr hcl.Expression) (string, bool) {
	if traversal, diags := hcl.AbsTraversalForExpr(expr); !diags.HasErrors() {
		target, err := workerspec.ParseFallbackTargetExpr(&hclsyntax.ScopeTraversalExpr{
			Traversal: traversal,
			SrcRange:  expr.Range(),
		}, "")
		return target, err == nil
	}
	literal, ok := expr.(*hclsyntax.LiteralValueExpr)
	if !ok || !literal.Val.Type().Equals(cty.String) || literal.Val.IsNull() || !literal.Val.IsKnown() {
		return "", false
	}
	target, err := workerspec.ParseFallbackTargetExpr(expr, literal.Val.AsString())
	return target, err == nil
}

func staticObjectKey(expr hcl.Expression) (string, bool) {
	if wrapper, ok := expr.(*hclsyntax.ObjectConsKeyExpr); ok {
		if traversal, isTraversal := wrapper.Wrapped.(*hclsyntax.ScopeTraversalExpr); isTraversal && len(traversal.Traversal) == 1 {
			if root, isRoot := traversal.Traversal[0].(hcl.TraverseRoot); isRoot {
				return root.Name, true
			}
		}
		expr = wrapper.Wrapped
	}
	literal, ok := expr.(*hclsyntax.LiteralValueExpr)
	if !ok || !literal.Val.Type().Equals(cty.String) || literal.Val.IsNull() || !literal.Val.IsKnown() {
		return "", false
	}
	return literal.Val.AsString(), true
}

// ValidateWorkerFallbackTargets checks expanded fallback target existence and
// positive ancestry (including locals, depends_on, intermediate blocks, and
// for_each instances) after golden DAG expansion.
func (c *SofaConfig) ValidateWorkerFallbackTargets(workerAddress string, targets []string) error {
	vertices := c.GetVertices()
	baseToInstances := map[string][]string{}
	workerBlocks := map[string]*workerspec.WorkerBlock{}
	allBlocks := map[string]golden.Block{}

	for addr, v := range vertices {
		b, ok := v.(golden.Block)
		if !ok {
			continue
		}
		allBlocks[addr] = b
		base := baseWorkerAddress(addr)
		if base != addr {
			baseToInstances[base] = append(baseToInstances[base], addr)
		}
		if wb, isWorker := v.(*workerspec.WorkerBlock); isWorker {
			workerBlocks[addr] = wb
		}
	}

	dependencies := make(map[string]map[string]struct{}, len(allBlocks))
	for addr, b := range allBlocks {
		dependencies[addr] = map[string]struct{}{}
		visit := func(traversal hcl.Traversal) {
			for _, dep := range resolveExpandedTraversalTargets(traversal, allBlocks, baseToInstances) {
				if dep != addr {
					dependencies[addr][dep] = struct{}{}
				}
			}
		}
		switch b.(type) {
		case *workerspec.DynamicWorkerBlock, *workerspec.SerializedWorkerBlock:
			walkDynamicWorkerTraversals(b.HclBlock(), visit)
		case *workerspec.WorkerBlock:
			walkPositiveBlockTraversals(b.HclBlock(), true, visit)
		default:
			walkPositiveBlockTraversals(b.HclBlock(), false, visit)
		}
	}

	for _, target := range targets {
		if target == workerAddress {
			return fmt.Errorf("worker %s fallback target must not reference itself", workerAddress)
		}
		if _, exists := workerBlocks[target]; !exists {
			return fmt.Errorf("worker %s fallback target %s does not exist", workerAddress, target)
		}
		if !workerAncestor(workerAddress, target, dependencies, map[string]struct{}{}) {
			return fmt.Errorf("worker %s fallback target %s is not a positive ancestor", workerAddress, target)
		}
	}
	return nil
}

func walkPositiveBlockTraversals(block *golden.HclBlock, skipFallback bool, visit func(hcl.Traversal)) {
	if block == nil {
		return
	}
	for _, attr := range block.Attributes() {
		for _, traversal := range attr.Expr.Variables() {
			visit(traversal)
		}
	}
	for _, nested := range block.NestedBlocks() {
		if skipFallback && (nested.Type == "fallback" || (nested.Type == "dynamic" && len(nested.Labels) > 0 && nested.Labels[0] == "fallback")) {
			continue
		}
		walkPositiveBlockTraversals(nested, skipFallback, visit)
	}
}

func resolveInitTraversalTargets(traversal hcl.Traversal, blockMap map[string]*golden.HclBlock) []string {
	if len(traversal) < 2 {
		return nil
	}
	root := traversal.RootName()
	attr1, ok := traversal[1].(hcl.TraverseAttr)
	if !ok || attr1.Name == "" {
		return nil
	}
	var targets []string
	addr2 := root + "." + attr1.Name
	if _, exists := blockMap[addr2]; exists {
		targets = append(targets, addr2)
	}
	if len(traversal) >= 3 {
		if attr2Step, ok := traversal[2].(hcl.TraverseAttr); ok && attr2Step.Name != "" {
			addr3 := addr2 + "." + attr2Step.Name
			if _, exists := blockMap[addr3]; exists {
				targets = append(targets, addr3)
			}
		}
	}
	return targets
}

func resolveExpandedTraversalTargets(
	traversal hcl.Traversal,
	allBlocks map[string]golden.Block,
	baseToInstances map[string][]string,
) []string {
	if len(traversal) < 2 {
		return nil
	}
	root := traversal.RootName()
	attr1, ok := traversal[1].(hcl.TraverseAttr)
	if !ok || attr1.Name == "" {
		return nil
	}
	var candidates []string
	addr2 := root + "." + attr1.Name
	candidates = append(candidates, matchExpandedAddress(addr2, traversal, 2, allBlocks, baseToInstances)...)
	if len(traversal) >= 3 {
		if attr2Step, ok := traversal[2].(hcl.TraverseAttr); ok && attr2Step.Name != "" {
			addr3 := addr2 + "." + attr2Step.Name
			candidates = append(candidates, matchExpandedAddress(addr3, traversal, 3, allBlocks, baseToInstances)...)
		}
	}
	return candidates
}

func matchExpandedAddress(
	base string,
	traversal hcl.Traversal,
	indexPos int,
	allBlocks map[string]golden.Block,
	baseToInstances map[string][]string,
) []string {
	if len(traversal) > indexPos {
		if idx, ok := traversal[indexPos].(hcl.TraverseIndex); ok {
			key, _ := idx.Key.UnmarkDeep()
			if key.IsKnown() && !key.IsNull() && (key.Type().Equals(cty.String) || key.Type().Equals(cty.Number)) {
				instanceAddr := fmt.Sprintf("%s[%s]", base, golden.CtyValueToString(key))
				if _, exists := allBlocks[instanceAddr]; exists {
					return []string{instanceAddr}
				}
			}
		}
	}
	if _, exists := allBlocks[base]; exists {
		return []string{base}
	}
	return baseToInstances[base]
}

func rawBlockAddress(block *golden.HclBlock) string {
	if len(block.Labels) == 2 && block.Labels[0] == "" {
		return block.Type + "." + block.Labels[1]
	}
	return block.Type + "." + strings.Join(block.Labels, ".")
}

func baseWorkerAddress(address string) string {
	if idx := strings.IndexByte(address, '['); idx >= 0 {
		return address[:idx]
	}
	return address
}

func workerAncestor(
	current string,
	target string,
	dependencies map[string]map[string]struct{},
	visited map[string]struct{},
) bool {
	if _, seen := visited[current]; seen {
		return false
	}
	visited[current] = struct{}{}
	for dependency := range dependencies[current] {
		if dependency == target {
			return true
		}
		if workerAncestor(dependency, target, dependencies, visited) {
			return true
		}
	}
	return false
}

// afterChainReference is one decoded `after` element naming an action or trap block.
type afterChainReference struct {
	kind    string
	address string
}

// trapHostChain is one decoded `after` chain mounted on a `worker`, `dynamic_worker`, or
// `merge` block together with the host address used for rework ancestry checks.
type trapHostChain struct {
	address string
	kind    string
	refs    []afterChainReference
}

// validateTrapReworkChains enforces the plan-time `rework` routing rules: a trap mounted on a
// `merge` host may never default its target to the caller, and every explicit `worker.<name>`
// target must exist and be a positive ancestor of the host. Ancestry is delegated to
// ValidateWorkerFallbackTargets so golden's DAG walk is never re-implemented.
func (c *SofaConfig) validateTrapReworkChains() error {
	traps, hosts := c.collectTrapChains()
	for _, address := range sortedTrapHostAddresses(hosts) {
		if err := c.validateTrapHost(hosts[address], traps); err != nil {
			return err
		}
	}
	return nil
}

func (c *SofaConfig) collectTrapChains() (map[string]trapspec.TrapConfig, map[string]trapHostChain) {
	traps := map[string]trapspec.TrapConfig{}
	hosts := map[string]trapHostChain{}
	for address, vertex := range c.GetVertices() {
		block, ok := vertex.(golden.Block)
		if !ok {
			continue
		}
		if trapBlock, isTrap := vertex.(trapPlannedBlock); isTrap {
			planned := trapBlock.TrapConfig()
			traps[address] = planned
			if base := baseWorkerAddress(address); base != address {
				traps[base] = planned
			}
			continue
		}
		refs, ok := trapHostRefs(vertex)
		if !ok {
			continue
		}
		if len(refs) == 0 {
			refs = staticAfterChainReferences(block.HclBlock())
		}
		if len(refs) == 0 {
			continue
		}
		hosts[address] = trapHostChain{address: address, kind: block.BlockType(), refs: refs}
	}
	return traps, hosts
}

func trapHostRefs(vertex any) ([]afterChainReference, bool) {
	switch typed := vertex.(type) {
	case *mergespec.MergeBlock:
		return afterChainReferences(typed.MergeConfig().After), true
	case *workerspec.WorkerBlock:
		return afterChainReferences(typed.WorkerConfig().After), true
	case *workerspec.DynamicWorkerBlock:
		var refs []afterChainReference
		for _, item := range typed.DynamicWorkerConfig().Items {
			refs = append(refs, afterChainReferences(item.Config.After)...)
		}
		return refs, true
	default:
		return nil, false
	}
}

func (c *SofaConfig) validateTrapHost(host trapHostChain, traps map[string]trapspec.TrapConfig) error {
	for _, ref := range host.refs {
		if ref.kind != trapBlockType {
			continue
		}
		planned, ok := traps[ref.address]
		if !ok {
			continue
		}
		for _, rework := range planned.Reworks {
			if err := c.validateTrapRework(host, ref, rework); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *SofaConfig) validateTrapRework(host trapHostChain, ref afterChainReference, rework trapspec.ReworkConfig) error {
	if rework.Target == reworkCallerTarget {
		if host.kind != "merge" {
			return nil
		}
		return fmt.Errorf(
			"trap %s rework %q is mounted on %s and must declare an explicit target = worker.<name>; rework targets may only default to caller on worker or dynamic_worker hosts",
			ref.address,
			rework.Name,
			host.address,
		)
	}
	if !strings.HasPrefix(rework.Target, "worker.") {
		return nil
	}
	if err := c.validateReworkTargetAncestor(host.address, rework.Target); err != nil {
		return fmt.Errorf("trap %s rework %q: %w", ref.address, rework.Name, err)
	}
	return nil
}

// validateReworkTargetAncestor reuses the worker fallback ancestry walk for trap rework
// targets. It only adds trap-scoped wording; the ancestry rules stay in one place.
func (c *SofaConfig) validateReworkTargetAncestor(hostAddress, target string) error {
	if err := c.ValidateWorkerFallbackTargets(hostAddress, []string{target}); err != nil {
		return fmt.Errorf("trap rework target %s is not a positive ancestor of %s: %w", target, hostAddress, err)
	}
	return nil
}

// afterChainReferences extracts the known `<kind>`/`<address>` references from one decoded
// `after` value. Unknown values and unknown elements are skipped because they become known
// only at apply time.
func afterChainReferences(val cty.Value) []afterChainReference {
	if val == cty.NilVal {
		return nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() {
		return nil
	}
	valueType := unmarked.Type()
	if !valueType.IsTupleType() && !valueType.IsListType() && !valueType.IsSetType() {
		return nil
	}
	var refs []afterChainReference
	for _, element := range unmarked.AsValueSlice() {
		unmarkedElement, _ := element.UnmarkDeep()
		if !unmarkedElement.IsKnown() || unmarkedElement.IsNull() || !unmarkedElement.Type().IsObjectType() {
			continue
		}
		if !unmarkedElement.Type().HasAttribute("kind") || !unmarkedElement.Type().HasAttribute("address") {
			continue
		}
		kind := unmarkedElement.GetAttr("kind")
		address := unmarkedElement.GetAttr("address")
		if !kind.IsKnown() || kind.IsNull() || !kind.Type().Equals(cty.String) {
			continue
		}
		if !address.IsKnown() || address.IsNull() || !address.Type().Equals(cty.String) {
			continue
		}
		refs = append(refs, afterChainReference{kind: kind.AsString(), address: address.AsString()})
	}
	return refs
}

// staticAfterChainReferences is the AST fallback for hosts whose decoded `after` value is not
// available (for example an unchanged `workers` element that is only known at apply time).
func staticAfterChainReferences(block *golden.HclBlock) []afterChainReference {
	var refs []afterChainReference
	for _, chain := range staticAfterChains(block) {
		for _, expr := range chain.exprs {
			address := afterReferenceAddress(expr)
			if address == "" {
				continue
			}
			kind, _, _ := strings.Cut(address, ".")
			refs = append(refs, afterChainReference{kind: kind, address: address})
		}
	}
	return refs
}

func sortedTrapHostAddresses(hosts map[string]trapHostChain) []string {
	addresses := make([]string, 0, len(hosts))
	for address := range hosts {
		addresses = append(addresses, address)
	}
	sort.Strings(addresses)
	return addresses
}
