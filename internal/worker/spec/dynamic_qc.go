package spec

import (
	"fmt"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	"github.com/zclconf/go-cty/cty"
)

// dynamicReviseTriageDecl captures the original dynamic "revise_triage" declaration so the
// deferred expression can re-bind its iterator at apply time regardless of whether for_each
// was known during planning.
type dynamicReviseTriageDecl struct {
	iteratorName  string
	forEachExpr   string
	iteratorList  string
	setCollection bool
	content       *golden.HclBlock
}

type deferredReviseTriageMeta struct {
	unknown []*dynamicReviseTriageDecl
	known   *dynamicReviseTriageDecl
}

// prepareDynamicExpansion splits dynamic blocks whose for_each depends on a planning-time
// unknown value out of the block before Golden expands the remaining dynamic blocks. Golden
// iterates for_each collections without checking IsWhollyKnown, so an unknown collection
// would panic inside go-cty. Unknown dynamic revise_triage declarations are deferred instead.
func (w *WorkerBlock) prepareDynamicExpansion(
	block *golden.HclBlock,
	ctx *hcl.EvalContext,
) (*golden.HclBlock, *deferredReviseTriageMeta, error) {
	meta := &deferredReviseTriageMeta{}
	skipped := map[*golden.HclBlock]bool{}
	if err := w.scanDynamicBlocks(block, ctx, false, skipped, meta); err != nil {
		return nil, nil, err
	}
	if len(skipped) == 0 {
		return block, meta, nil
	}
	filtered, err := filterSkippedBlocks(block, skipped)
	if err != nil {
		return nil, nil, err
	}
	return filtered, meta, nil
}

func (w *WorkerBlock) scanDynamicBlocks(
	block *golden.HclBlock,
	ctx *hcl.EvalContext,
	inQC bool,
	skipped map[*golden.HclBlock]bool,
	meta *deferredReviseTriageMeta,
) error {
	for _, nested := range block.NestedBlocks() {
		if nested.Type == "dynamic" {
			if err := w.scanDynamicBlock(nested, ctx, inQC, skipped, meta); err != nil {
				return err
			}
			continue
		}
		if err := w.scanDynamicBlocks(nested, ctx, inQC || nested.Type == "qc", skipped, meta); err != nil {
			return err
		}
	}
	return nil
}

func (w *WorkerBlock) scanDynamicBlock(
	nested *golden.HclBlock,
	ctx *hcl.EvalContext,
	inQC bool,
	skipped map[*golden.HclBlock]bool,
	meta *deferredReviseTriageMeta,
) error {
	if len(nested.Labels) != 1 {
		return fail("worker dynamic block must declare a single target block label")
	}
	target := nested.Labels[0]
	forEachAttr, ok := nested.Attributes()["for_each"]
	if !ok {
		return fail("dynamic %q block must have for_each attribute", target)
	}
	value, diags := forEachAttr.Expr.Value(ctx)
	if diags.HasErrors() {
		return diags
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked == cty.NilVal || !unmarked.IsKnown() {
		if inQC && target == "revise_triage" {
			return deferDynamicReviseTriage(nested, target, forEachAttr.ExprString(), unmarked, meta, skipped)
		}
		return fail("dynamic %q block for_each must be known during planning", target)
	}
	if unmarked.IsNull() {
		return fail("dynamic %q block for_each must be known during planning", target)
	}
	if !unmarked.CanIterateElements() {
		return nil
	}
	if inQC && target == "revise_triage" {
		// A set whose cardinality is still unknown can deduplicate to a different size once
		// unknown members resolve, so defer it and enforce cardinality at apply. A singleton
		// whose sole member is unknown already has known cardinality and expands eagerly,
		// preserving Plan-time field validation. Golden cannot iterate a collection whose
		// sensitivity mark is attached to the collection itself, so defer marked collections
		// using the original expression tokens to preserve their marks.
		if value.IsMarked() || triageSetCardinalityUncertain(unmarked) {
			return deferDynamicReviseTriage(nested, target, forEachAttr.ExprString(), unmarked, meta, skipped)
		}
		if unmarked.LengthInt() == 1 {
			decl, err := newDynamicReviseTriageDecl(nested, target, forEachAttr.ExprString(), unmarked)
			if err != nil {
				return err
			}
			decl.iteratorList = knownIteratorList(unmarked)
			meta.known = decl
		}
	}
	return nil
}

func triageSetCardinalityUncertain(unmarked cty.Value) bool {
	return unmarked != cty.NilVal && unmarked.Type().IsSetType() && !unmarked.Length().IsKnown()
}

func deferDynamicReviseTriage(
	nested *golden.HclBlock,
	target string,
	forEachExpr string,
	unmarked cty.Value,
	meta *deferredReviseTriageMeta,
	skipped map[*golden.HclBlock]bool,
) error {
	decl, err := newDynamicReviseTriageDecl(nested, target, forEachExpr, unmarked)
	if err != nil {
		return err
	}
	meta.unknown = append(meta.unknown, decl)
	skipped[nested] = true
	return nil
}

func newDynamicReviseTriageDecl(
	nested *golden.HclBlock,
	target string,
	forEachExpr string,
	unmarked cty.Value,
) (*dynamicReviseTriageDecl, error) {
	decl, err := decodeDynamicReviseTriageDecl(nested, target)
	if err != nil {
		return nil, err
	}
	decl.forEachExpr = forEachExpr
	decl.setCollection = unmarked != cty.NilVal && unmarked.Type().IsSetType()
	return decl, nil
}

func knownIteratorList(unmarked cty.Value) string {
	iterator := unmarked.ElementIterator()
	if !iterator.Next() {
		return ""
	}
	key, value := iterator.Element()
	if !key.IsWhollyKnown() || !value.IsWhollyKnown() {
		return ""
	}
	return fmt.Sprintf("[{ key = %s, value = %s }]",
		strings.TrimSpace(string(hclwrite.TokensForValue(key).Bytes())),
		strings.TrimSpace(string(hclwrite.TokensForValue(value).Bytes())))
}

func decodeDynamicReviseTriageDecl(nested *golden.HclBlock, target string) (*dynamicReviseTriageDecl, error) {
	var content *golden.HclBlock
	for _, child := range nested.NestedBlocks() {
		if child.Type != "content" {
			return nil, fail("dynamic %q block should contain content block only", target)
		}
		if content != nil {
			return nil, fail("dynamic %q block must declare exactly one content block", target)
		}
		content = child
	}
	if content == nil {
		return nil, fail("dynamic %q block must declare a content block", target)
	}
	if err := decodeQCReviseTriageContent(content); err != nil {
		return nil, err
	}
	return &dynamicReviseTriageDecl{iteratorName: target, content: content}, nil
}

func decodeQCReviseTriageContent(content *golden.HclBlock) error {
	if len(content.Labels) != 0 {
		return fail("qc revise_triage block does not accept labels")
	}
	if err := validateNestedBlockSchema(content, "qc revise_triage", reviseTriageAllowedAttrs, nil); err != nil {
		return err
	}
	return nil
}

func filterSkippedBlocks(block *golden.HclBlock, skipped map[*golden.HclBlock]bool) (*golden.HclBlock, error) {
	rb, wb := filterBlockRecursive(block, skipped)
	if rb == nil || wb == nil {
		return nil, fail("failed to filter deferred dynamic blocks")
	}
	return golden.NewHclBlock(rb, wb, block.ForEach), nil
}

func filterBlockRecursive(block *golden.HclBlock, skipped map[*golden.HclBlock]bool) (*hclsyntax.Block, *hclwrite.Block) {
	rb := golden.CloneHclSyntaxBlock(block.Block)
	rb.Body.Blocks = nil
	wb := hclwrite.NewBlock(block.Type, block.Labels)
	attrs := block.Attributes()
	for _, name := range sortedAttrKeys(attrs) {
		if attr := attrs[name]; attr != nil {
			wb.Body().SetAttributeRaw(name, attr.ExprTokens())
		}
	}
	for _, nested := range block.NestedBlocks() {
		if skipped[nested] {
			continue
		}
		nrb, nwb := filterBlockRecursive(nested, skipped)
		rb.Body.Blocks = append(rb.Body.Blocks, nrb)
		wb.Body().AppendBlock(nwb)
	}
	return rb, wb
}
