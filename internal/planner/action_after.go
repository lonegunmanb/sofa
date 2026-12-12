package planner

import (
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/lonegunmanb/golden"
)

const (
	actionBlockType = "action"
	trapBlockType   = "trap"
)

// afterBlockTypes are the block kinds whose runtime outputs are gated by the
// same `after` chain contract: they may be listed in `after`, and their
// outputs may only be read by a block listed later in that same chain.
var afterBlockTypes = map[string]struct{}{
	actionBlockType: {},
	trapBlockType:   {},
}

func isAfterBlockType(blockType string) bool {
	_, ok := afterBlockTypes[blockType]
	return ok
}

// afterActionChain is one statically-known `after` list together with the human
// readable scope used in diagnostics.
type afterActionChain struct {
	scope string
	exprs []hcl.Expression
}

// validateActionAfterChains enforces the plan-time `after = [...]` contract on
// the raw HCL AST: same-chain predecessor ordering (R1) and the ban on action
// or trap runtime-output reads outside `after` (R2). It runs before golden
// builds the DAG, so no golden capability is re-implemented here.
func validateActionAfterChains(blocks []*golden.HclBlock) error {
	index := afterBlocksByAddress(blocks)
	for _, block := range blocks {
		if block == nil {
			continue
		}
		for _, chain := range staticAfterChains(block) {
			if err := validateAfterChainOrdering(chain, index); err != nil {
				return err
			}
		}
		if err := rejectAfterOutputReadsOutsideAfter(block); err != nil {
			return err
		}
	}
	return nil
}

// afterBlocksByAddress indexes every aimable `action` and `trap` block by its
// chain address (`action.<type>.<name>` / `trap.<type>.<name>`).
func afterBlocksByAddress(blocks []*golden.HclBlock) map[string]*golden.HclBlock {
	index := make(map[string]*golden.HclBlock, len(blocks))
	for _, block := range blocks {
		if block == nil || !isAfterBlockType(block.Type) || len(block.Labels) != 2 {
			continue
		}
		index[block.Type+"."+block.Labels[0]+"."+block.Labels[1]] = block
	}
	return index
}

func hclBlockScope(block *golden.HclBlock) string {
	name := ""
	if len(block.Labels) > 0 {
		name = block.Labels[len(block.Labels)-1]
	}
	return fmt.Sprintf("%s %q", block.Type, name)
}

// staticAfterChains returns every statically-known `after` list of the block.
// Non-static shapes (comprehensions, function calls, references) are skipped
// silently so the runtime owner of the contract can report them.
func staticAfterChains(block *golden.HclBlock) []afterActionChain {
	switch block.Type {
	case "worker", "merge":
		return staticHostAfterChains(block)
	case "dynamic_worker":
		return staticDynamicWorkerAfterChains(block)
	default:
		return nil
	}
}

func staticHostAfterChains(block *golden.HclBlock) []afterActionChain {
	attr, ok := block.Attributes()["after"]
	if !ok || attr == nil || attr.Expr == nil {
		return nil
	}
	var chains []afterActionChain
	for _, exprs := range staticTupleBranches(attr.Expr) {
		chains = append(chains, afterActionChain{scope: hclBlockScope(block), exprs: exprs})
	}
	return chains
}

func staticDynamicWorkerAfterChains(block *golden.HclBlock) []afterActionChain {
	attr, ok := block.Attributes()["workers"]
	if !ok || attr == nil || attr.Expr == nil {
		return nil
	}
	var chains []afterActionChain
	for _, elements := range staticTupleBranches(attr.Expr) {
		for elementIndex, elementExpr := range elements {
			chains = append(chains, dynamicWorkerElementAfterChains(block, elementExpr, elementIndex)...)
		}
	}
	return chains
}

func dynamicWorkerElementAfterChains(block *golden.HclBlock, elementExpr hcl.Expression, elementIndex int) []afterActionChain {
	pairs, diags := hcl.ExprMap(elementExpr)
	if diags.HasErrors() {
		return nil
	}
	scope := fmt.Sprintf("dynamic_worker %q workers element %d", block.Labels[len(block.Labels)-1], elementIndex)
	var chains []afterActionChain
	for _, pair := range pairs {
		key, keyOK := staticObjectKey(pair.Key)
		if !keyOK || key != "after" {
			continue
		}
		for _, exprs := range staticTupleBranches(pair.Value) {
			chains = append(chains, afterActionChain{scope: scope, exprs: exprs})
		}
	}
	return chains
}

// staticTupleBranches unwraps the statically enumerable shapes of an expression
// that evaluates to a tuple: tuples, parentheses and conditionals (each branch
// independently, so element indexes stay per-branch).
func staticTupleBranches(expr hcl.Expression) [][]hcl.Expression {
	switch typed := expr.(type) {
	case *hclsyntax.TupleConsExpr:
		return [][]hcl.Expression{toHCLExpressions(typed.Exprs)}
	case *hclsyntax.ParenthesesExpr:
		return staticTupleBranches(typed.Expression)
	case *hclsyntax.ConditionalExpr:
		branches := staticTupleBranches(typed.TrueResult)
		return append(branches, staticTupleBranches(typed.FalseResult)...)
	default:
		return nil
	}
}

func toHCLExpressions(exprs []hclsyntax.Expression) []hcl.Expression {
	converted := make([]hcl.Expression, len(exprs))
	for i, expr := range exprs {
		converted[i] = expr
	}
	return converted
}

// validateAfterChainOrdering implements R1: a block may only read runtime
// outputs of action or trap blocks declared earlier in the same `after` list.
func validateAfterChainOrdering(chain afterActionChain, index map[string]*golden.HclBlock) error {
	addresses := make([]string, len(chain.exprs))
	for i, expr := range chain.exprs {
		addresses[i] = afterReferenceAddress(expr)
	}
	for i := range chain.exprs {
		address := addresses[i]
		if address == "" {
			continue
		}
		block := index[address]
		if block == nil {
			continue
		}
		for _, read := range afterBlockOutputReads(block) {
			if index[read] == nil {
				// Undeclared block: golden or 048e owns that diagnostic.
				continue
			}
			if actionChainContainsBefore(addresses, read, i) {
				continue
			}
			if later, ok := actionChainFirstAfter(addresses, read, i); ok {
				return fmt.Errorf(
					"%s after element %d (%s) reads %s output, but %s is declared later at position %d; %s must appear before position %d",
					chain.scope, i, address, read, read, later, read, i,
				)
			}
			if addresses[i] == read {
				return fmt.Errorf(
					"%s after element %d (%s) reads its own %s output; action outputs are only readable by actions listed before it in the same after list",
					chain.scope, i, address, read,
				)
			}
			return fmt.Errorf(
				"%s after element %d (%s) reads %s output, but %s is not listed in the same after list; add %s before position %d",
				chain.scope, i, address, read, read, read, i,
			)
		}
	}
	return nil
}

func actionChainContainsBefore(addresses []string, address string, position int) bool {
	for i := 0; i < position; i++ {
		if addresses[i] == address {
			return true
		}
	}
	return false
}

func actionChainFirstAfter(addresses []string, address string, position int) (int, bool) {
	for i := position + 1; i < len(addresses); i++ {
		if addresses[i] == address {
			return i, true
		}
	}
	return 0, false
}

// afterReferenceAddress resolves a bare `action.<type>.<name>` or
// `trap.<type>.<name>` block reference (optionally indexed for a for_each
// instance) to its chain key.
func afterReferenceAddress(expr hcl.Expression) string {
	traversal, diags := hcl.AbsTraversalForExpr(expr)
	if diags.HasErrors() {
		return ""
	}
	address, _ := afterAddressFromTraversal(traversal)
	return address
}

func afterAddressFromTraversal(traversal hcl.Traversal) (string, bool) {
	if len(traversal) < 3 {
		return "", false
	}
	root, ok := traversal[0].(hcl.TraverseRoot)
	if !ok || !isAfterBlockType(root.Name) {
		return "", false
	}
	blockType, ok := traversal[1].(hcl.TraverseAttr)
	if !ok {
		return "", false
	}
	name, ok := traversal[2].(hcl.TraverseAttr)
	if !ok {
		return "", false
	}
	return root.Name + "." + blockType.Name + "." + name.Name, true
}

// afterOutputReadAddress resolves a traversal that reads an action or trap
// runtime output, i.e. `<type>.<subtype>.<name>.<attr>` or
// `<type>.<subtype>.<name>[<key>].<attr>`.
func afterOutputReadAddress(traversal hcl.Traversal) (string, bool) {
	address, ok := afterAddressFromTraversal(traversal)
	if !ok || len(traversal) < 4 {
		return "", false
	}
	switch traversal[3].(type) {
	case hcl.TraverseAttr:
		return address, true
	case hcl.TraverseIndex:
		if len(traversal) < 5 {
			return "", false
		}
		if _, isAttr := traversal[4].(hcl.TraverseAttr); isAttr {
			return address, true
		}
	}
	return "", false
}

// afterBlockOutputReads collects the distinct action or trap outputs read
// inside the block itself (outer attributes incl. meta attributes, plus nested
// blocks such as `config {}`, `retry {}`, `option {}` or `rework {}`), in
// deterministic order.
func afterBlockOutputReads(block *golden.HclBlock) []string {
	var reads []string
	seen := make(map[string]struct{})
	var collect func(current *golden.HclBlock)
	collect = func(current *golden.HclBlock) {
		for _, name := range sortedAttributeNames(current) {
			attr := current.Attributes()[name]
			if attr == nil || attr.Expr == nil {
				continue
			}
			for _, traversal := range attr.Expr.Variables() {
				address, ok := afterOutputReadAddress(traversal)
				if !ok {
					continue
				}
				if _, duplicate := seen[address]; duplicate {
					continue
				}
				seen[address] = struct{}{}
				reads = append(reads, address)
			}
		}
		for _, nested := range sortedNestedBlocks(current) {
			collect(nested)
		}
	}
	collect(block)
	return reads
}

// rejectAfterOutputReadsOutsideAfter implements R2: outside an action or trap
// block, the only legal mention of an action or trap is the bare block
// reference inside `after = [...]`.
func rejectAfterOutputReadsOutsideAfter(block *golden.HclBlock) error {
	if block == nil || isAfterBlockType(block.Type) {
		return nil
	}
	scope := hclBlockScope(block)
	if block.Type == "dynamic_worker" {
		if err := rejectAfterOutputReadsInDynamicWorkerElements(block, scope); err != nil {
			return err
		}
	}
	for _, name := range sortedAttributeNames(block) {
		if name == "after" {
			continue
		}
		if block.Type == "dynamic_worker" && name == "workers" {
			continue
		}
		if address, ok := firstAfterOutputRead(block.Attributes()[name].Expr); ok {
			return afterOutputReadOutsideAfterError(scope, name, address)
		}
	}
	for _, nested := range sortedNestedBlocks(block) {
		if err := rejectAfterOutputReadsInNestedBlock(nested, scope, nested.Type); err != nil {
			return err
		}
	}
	return nil
}

func rejectAfterOutputReadsInNestedBlock(block *golden.HclBlock, scope, path string) error {
	for _, name := range sortedAttributeNames(block) {
		if address, ok := firstAfterOutputRead(block.Attributes()[name].Expr); ok {
			return afterOutputReadOutsideAfterError(scope, path+"."+name, address)
		}
	}
	for _, nested := range sortedNestedBlocks(block) {
		if err := rejectAfterOutputReadsInNestedBlock(nested, scope, path+"."+nested.Type); err != nil {
			return err
		}
	}
	return nil
}

func rejectAfterOutputReadsInDynamicWorkerElements(block *golden.HclBlock, scope string) error {
	attr, ok := block.Attributes()["workers"]
	if !ok || attr == nil || attr.Expr == nil {
		return nil
	}
	for _, elements := range staticTupleBranches(attr.Expr) {
		for elementIndex, elementExpr := range elements {
			pairs, diags := hcl.ExprMap(elementExpr)
			if diags.HasErrors() {
				continue
			}
			for _, pair := range pairs {
				key, keyOK := staticObjectKey(pair.Key)
				if !keyOK || key == "after" {
					continue
				}
				if address, ok := firstAfterOutputRead(pair.Value); ok {
					return afterOutputReadOutsideAfterError(scope, fmt.Sprintf("workers element %d %s", elementIndex, key), address)
				}
			}
		}
	}
	return nil
}

func afterOutputReadOutsideAfterError(scope, path, address string) error {
	kind, _, _ := strings.Cut(address, ".")
	reader := "an action"
	if kind == trapBlockType {
		reader = "a block"
	}
	return fmt.Errorf(
		"%s %s reads %s output outside after; %s runtime outputs may only be read by %s listed later in the same after list",
		scope, path, address, kind, reader,
	)
}

func firstAfterOutputRead(expr hcl.Expression) (string, bool) {
	if expr == nil {
		return "", false
	}
	for _, traversal := range expr.Variables() {
		if address, ok := afterOutputReadAddress(traversal); ok {
			return address, true
		}
	}
	return "", false
}

func sortedAttributeNames(block *golden.HclBlock) []string {
	attributes := block.Attributes()
	names := make([]string, 0, len(attributes))
	for name := range attributes {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func sortedNestedBlocks(block *golden.HclBlock) []*golden.HclBlock {
	nested := block.NestedBlocks()
	sorted := append([]*golden.HclBlock(nil), nested...)
	sort.SliceStable(sorted, func(i, j int) bool {
		return blockSortKey(sorted[i]) < blockSortKey(sorted[j])
	})
	return sorted
}

func blockSortKey(block *golden.HclBlock) string {
	return block.Type + "." + fmt.Sprint(block.Labels)
}
