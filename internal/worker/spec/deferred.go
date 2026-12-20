package spec

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
)

func buildDeferredExpression(
	block *golden.HclBlock,
	imports map[string]ImportArtifact,
	fallbacks []FallbackConfig,
	triageMeta *deferredReviseTriageMeta,
) (string, error) {
	var builder strings.Builder
	builder.WriteString("{\n")
	writeExprAttributes(&builder, block.Attributes(), workerAttributes, nil)
	writeDeferredRetry(&builder, block)
	writeDeferredArtifacts(&builder, block)
	writeDeferredImportArtifacts(&builder, block, imports)
	writeDeferredToolUses(&builder, block)
	writeDeferredQCSection(&builder, block, triageMeta)
	writeDeferredFallbacks(&builder, block, fallbacks)
	builder.WriteString("}\n")

	expr := builder.String()
	_, diags := hclsyntax.ParseExpression([]byte(expr), block.Range().Filename, block.Range().Start)
	if diags.HasErrors() {
		return "", diags
	}
	return expr, nil
}

func writeDeferredRetry(builder *strings.Builder, block *golden.HclBlock) {
	retryBlocks := nestedBlocksByType(block, "retry")
	builder.WriteString("retry = ")
	if len(retryBlocks) == 0 {
		builder.WriteString("null\n")
		return
	}
	writeDeferredObject(builder, retryBlocks[0], nil, nil)
}

func writeDeferredArtifacts(builder *strings.Builder, block *golden.HclBlock) {
	builder.WriteString("artifact = {\n")
	for _, art := range nestedBlocksByType(block, "artifact") {
		name := labelOf(art)
		fmt.Fprintf(builder, "%s = ", strconv.Quote(name))
		writeDeferredObject(builder, art, map[string]string{
			"name":      strconv.Quote(name),
			"required":  "false",
			"non_empty": "false",
		}, nil)
	}
	builder.WriteString("}\n")
}

func writeDeferredImportArtifacts(builder *strings.Builder, block *golden.HclBlock, imports map[string]ImportArtifact) {
	builder.WriteString("import_artifact = {\n")
	for _, imp := range nestedBlocksByType(block, "import_artifact") {
		name := labelOf(imp)
		effectivePath := ImportArtifact{Name: name}.ContainerPath()
		if resolved, ok := imports[name]; ok {
			effectivePath = resolved.ContainerPath()
		}
		fmt.Fprintf(builder, "%s = ", strconv.Quote(name))
		writeDeferredObject(builder, imp, nil, map[string]string{
			"path": strconv.Quote(effectivePath),
		})
	}
	builder.WriteString("}\n")
}

func writeDeferredToolUses(builder *strings.Builder, block *golden.HclBlock) {
	builder.WriteString("tool_use = {\n")
	for _, tu := range nestedBlocksByType(block, "tool_use") {
		name := labelOf(tu)
		fmt.Fprintf(builder, "%s = ", strconv.Quote(name))
		writeDeferredObject(builder, tu, map[string]string{
			"terminate": "false",
			"input":     "{}",
		}, nil)
	}
	builder.WriteString("}\n")
}

func writeDeferredQCSection(builder *strings.Builder, block *golden.HclBlock, triageMeta *deferredReviseTriageMeta) {
	qcBlocks := nestedBlocksByType(block, "qc")
	builder.WriteString("qc = ")
	if len(qcBlocks) == 0 {
		builder.WriteString("null\n")
		return
	}
	writeDeferredQC(builder, qcBlocks[0], triageMeta)
}

func writeDeferredFallbacks(builder *strings.Builder, block *golden.HclBlock, fallbacks []FallbackConfig) {
	fallbackTargets := make(map[string]string, len(fallbacks))
	for _, fb := range fallbacks {
		fallbackTargets[fb.Name] = fb.Target
	}
	builder.WriteString("fallback = {\n")
	for _, fb := range nestedBlocksByType(block, "fallback") {
		name := labelOf(fb)
		target := fallbackTargets[name]
		if target == "" {
			if attr, ok := fb.Attributes()["target"]; ok {
				if parsed, err := ParseFallbackTargetExpr(attr.Expr, attr.ExprString()); err == nil {
					target = parsed
				}
			}
		}
		fmt.Fprintf(builder, "%s = ", strconv.Quote(name))
		writeDeferredObject(builder, fb, map[string]string{
			"max_reworks": "2",
		}, map[string]string{
			"target": strconv.Quote(target),
		})
	}
	builder.WriteString("}\n")
}

func writeDeferredQC(builder *strings.Builder, block *golden.HclBlock, triageMeta *deferredReviseTriageMeta) {
	builder.WriteString("{\n")
	if _, ok := block.Attributes()["max_qc_rounds"]; !ok {
		fmt.Fprintf(builder, "max_qc_rounds = %d\n", DefaultMaxQCRounds)
	}
	if _, ok := block.Attributes()["max_qc_negotiation_rounds"]; !ok {
		// A configured arbitrator forbids negotiation, so the apply-time decode must never
		// observe a fabricated positive default; zero is the omitted-equivalent value.
		rounds := DefaultMaxQCNegotiationRounds
		if _, hasArbitrator := block.Attributes()["arbitrator"]; hasArbitrator {
			rounds = 0
		}
		fmt.Fprintf(builder, "max_qc_negotiation_rounds = %d\n", rounds)
		builder.WriteString("max_qc_negotiation_rounds_set = false\n")
	} else {
		builder.WriteString("max_qc_negotiation_rounds_set = true\n")
	}
	if _, ok := block.Attributes()["max_gatekeeper_reworks"]; !ok {
		fmt.Fprintf(builder, "max_gatekeeper_reworks = %d\n", DefaultMaxGatekeeperReworks)
		builder.WriteString("max_gatekeeper_reworks_set = false\n")
	} else {
		builder.WriteString("max_gatekeeper_reworks_set = true\n")
	}
	writeExprAttributes(builder, block.Attributes(), nil, nil)
	retryBlocks := nestedBlocksByType(block, "retry")
	builder.WriteString("retry = ")
	if len(retryBlocks) == 0 {
		builder.WriteString("null\n")
	} else {
		writeDeferredObject(builder, retryBlocks[0], nil, nil)
	}
	writeDeferredReviseTriage(builder, nestedBlocksByType(block, "revise_triage"), triageMeta)
	builder.WriteString("gatekeeper = {\n")
	for _, gk := range nestedBlocksByType(block, "gatekeeper") {
		name := labelOf(gk)
		fmt.Fprintf(builder, "%s = ", strconv.Quote(name))
		writeDeferredObject(builder, gk, map[string]string{
			"working_dir":            strconv.Quote("."),
			"timeout":                strconv.Quote("10m"),
			"expect_exit_code":       "0",
			"require_clean_worktree": "true",
		}, nil)
	}
	builder.WriteString("}\n")
	builder.WriteString("}\n")
}

func writeDeferredReviseTriage(builder *strings.Builder, reviseBlocks []*golden.HclBlock, meta *deferredReviseTriageMeta) {
	defaults := map[string]string{
		"timeout":                         strconv.Quote(defaultReviseTriageTimeoutText),
		"max_output_tokens":               strconv.Itoa(DefaultReviseTriageMaxOutputTokens),
		"max_consecutive_pedantic_rounds": strconv.Itoa(DefaultMaxConsecutivePedanticRounds),
	}
	if meta == nil || (meta.known == nil && len(meta.unknown) == 0) {
		if len(reviseBlocks) > 0 {
			builder.WriteString("revise_triage = ")
			writeDeferredObject(builder, reviseBlocks[0], defaults, nil)
		}
		return
	}
	if len(meta.unknown) == 0 && len(reviseBlocks) > 0 && !blockUsesIterator(reviseBlocks[0], meta.known.iteratorName) {
		builder.WriteString("revise_triage = ")
		writeDeferredObject(builder, reviseBlocks[0], defaults, nil)
		return
	}
	var parts []string
	for _, reviseBlock := range reviseBlocks {
		body := renderDeferredBlockObject(reviseBlock, defaults)
		if meta.known != nil && blockUsesIterator(reviseBlock, meta.known.iteratorName) {
			parts = append(parts, buildDynamicTriageList(meta.known, body))
			continue
		}
		parts = append(parts, "["+body+"]")
	}
	for _, decl := range meta.unknown {
		if decl == nil || decl.content == nil {
			continue
		}
		body := renderDeferredBlockObject(decl.content, defaults)
		parts = append(parts, buildDynamicTriageList(decl, body))
	}
	if len(parts) == 0 {
		return
	}
	builder.WriteString("revise_triage = ")
	if len(parts) == 1 {
		builder.WriteString(parts[0])
		builder.WriteString("\n")
		return
	}
	builder.WriteString("concat(")
	builder.WriteString(strings.Join(parts, ", "))
	builder.WriteString(")\n")
}

func renderDeferredBlockObject(block *golden.HclBlock, defaults map[string]string) string {
	var body strings.Builder
	writeDeferredObject(&body, block, defaults, nil)
	return strings.TrimSpace(body.String())
}

func buildDynamicTriageList(decl *dynamicReviseTriageDecl, objectBody string) string {
	if strings.TrimSpace(decl.iteratorList) != "" {
		return fmt.Sprintf("[for %s in %s : %s]", decl.iteratorName, decl.iteratorList, objectBody)
	}
	forEachExpr := strings.TrimSpace(decl.forEachExpr)
	var inner string
	if decl.setCollection {
		inner = fmt.Sprintf("[for __sofa_qc_value in (%s) : { key = __sofa_qc_value, value = __sofa_qc_value }]", forEachExpr)
	} else {
		inner = fmt.Sprintf("[for __sofa_qc_key, __sofa_qc_value in (%s) : { key = __sofa_qc_key, value = __sofa_qc_value }]", forEachExpr)
	}
	return fmt.Sprintf("[for %s in %s : %s]", decl.iteratorName, inner, objectBody)
}

func blockUsesIterator(block *golden.HclBlock, iterator string) bool {
	if block == nil {
		return false
	}
	for name, attr := range block.Attributes() {
		if golden.MetaAttributeNames.Contains(name) || attr == nil {
			continue
		}
		if lit, ok := attr.Expr.(*hclsyntax.LiteralValueExpr); ok && lit.SrcRange.Empty() && lit.Val.IsWhollyKnown() {
			continue
		}
		if exprUsesRootVariable(attr.ExprString(), iterator) {
			return true
		}
	}
	return false
}

func exprUsesRootVariable(exprSrc, name string) bool {
	expr, diags := hclsyntax.ParseExpression([]byte(exprSrc), "", hcl.Pos{Line: 1, Column: 1})
	if diags.HasErrors() {
		return strings.Contains(exprSrc, name)
	}
	for _, traversal := range expr.Variables() {
		if traversal.RootName() == name {
			return true
		}
	}
	return false
}

func writeDeferredObject(
	builder *strings.Builder,
	block *golden.HclBlock,
	defaults map[string]string,
	overrides map[string]string,
) {
	builder.WriteString("{\n")
	for _, name := range sortedAttrKeys(defaults) {
		if _, exists := block.Attributes()[name]; !exists {
			if _, overridden := overrides[name]; !overridden {
				fmt.Fprintf(builder, "%s = %s\n", name, defaults[name])
			}
		}
	}
	writeExprAttributes(builder, block.Attributes(), nil, overrides)
	for _, name := range sortedAttrKeys(overrides) {
		fmt.Fprintf(builder, "%s = %s\n", name, overrides[name])
	}
	builder.WriteString("}\n")
}

func writeExprAttributes(
	builder *strings.Builder,
	attrs map[string]*golden.HclAttribute,
	allowed map[string]struct{},
	overrides map[string]string,
) {
	for _, name := range sortedAttrKeys(attrs) {
		if golden.MetaAttributeNames.Contains(name) {
			continue
		}
		if allowed != nil {
			if _, ok := allowed[name]; !ok {
				continue
			}
		}
		if _, overridden := overrides[name]; overridden {
			continue
		}
		fmt.Fprintf(builder, "%s = %s\n", name, serializeAttrExpr(attrs[name]))
	}
}

func serializeAttrExpr(attr *golden.HclAttribute) string {
	if lit, ok := attr.Expr.(*hclsyntax.LiteralValueExpr); ok && lit.SrcRange.Empty() && lit.Val.IsWhollyKnown() {
		unmarked, _ := lit.Val.UnmarkDeep()
		return strings.TrimSpace(string(hclwrite.TokensForValue(unmarked).Bytes()))
	}
	return attr.ExprString()
}

func nestedBlocksByType(block *golden.HclBlock, blockType string) []*golden.HclBlock {
	var out []*golden.HclBlock
	for _, nested := range block.NestedBlocks() {
		if nested.Type == blockType {
			out = append(out, nested)
		}
	}
	return out
}

func labelOf(block *golden.HclBlock) string {
	if len(block.Labels) == 0 {
		return ""
	}
	return block.Labels[len(block.Labels)-1]
}

func sortedAttrKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
