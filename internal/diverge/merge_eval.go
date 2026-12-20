package diverge

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	mergespec "github.com/lonegunmanb/sofa/internal/merge/spec"
	"github.com/lonegunmanb/sofa/internal/provider"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
)

// mergeSingletonBlocks are nested blocks that exist at most once and are merged
// per-attribute instead of being replaced as a group.
var mergeSingletonBlocks = map[string]struct{}{
	"qc":    {},
	"retry": {},
}

// mergeLabeledBlocks are contract-frozen declarations keyed by their single label: an override may
// change an existing declaration (which the contract guards then reject) or add a new one (also
// rejected), but it must never silently replace the whole group.
var mergeLabeledBlocks = map[string]struct{}{
	"artifact":        {},
	"import_artifact": {},
}

type bodyAttr struct {
	name string
	expr hclsyntax.Expression
	text string
	line int
	col  int
}

type bodyBlock struct {
	typeName string
	labels   []string
	text     string
	line     int
	col      int
	body     *parsedBody
}

type parsedBody struct {
	source string
	attrs  []bodyAttr
	blocks []bodyBlock
	// headerLine/headerCol locate the declaration header inside the parsed source (1-based).
	headerLine int
	headerCol  int
}

type renderedAttr struct {
	name string
	text string
}

type renderedBlock struct {
	text string
}

type mergedBody struct {
	attrs  []renderedAttr
	blocks []renderedBlock
}

// ApplyHCLOverride merges or replaces a node's HCL block with an operator supplied
// override, evaluating read-only `self` references, and returns the typed decode result.
func ApplyHCLOverride(req ApplyHCLOverrideRequest) ApplyHCLOverrideResult {
	result := ApplyHCLOverrideResult{}
	kind := resolveNodeKind(req.Kind, req.NodeAddr)
	if diags := validateOverrideKind(req.NodeAddr, kind); len(diags) > 0 {
		result.Diagnostics = diags
		return result
	}
	mode, diags := resolveOverrideMode(req.NodeAddr, req.Mode)
	if len(diags) > 0 {
		result.Diagnostics = append(result.Diagnostics, diags...)
		return result
	}

	name := overrideShortName(req, kind)
	originalBody, originalDiags := parseNodeSource(req.OriginalHCL, req.NodeAddr, kind, name)
	result.Diagnostics = append(result.Diagnostics, originalDiags...)
	if hasDiagnostics(originalDiags) {
		return result
	}

	merged := mergedBody{}
	if originalBody != nil && mode == OverrideModeMerge {
		merged = combineBodies(originalBody, nil, mode)
	}

	selfValue, originalWorker, originalItems, originalMerge, decodeDiags := prepareOriginalNode(req, kind, name)
	result.Diagnostics = append(result.Diagnostics, decodeDiags...)
	if hasDiagnostics(decodeDiags) {
		return result
	}

	overrideBody, overrideOffset, overrideDiags := prepareOverrideBody(
		req, kind, name, originalBody, originalWorker, originalItems, originalMerge,
	)
	result.Diagnostics = append(result.Diagnostics, overrideDiags...)
	if hasDiagnostics(overrideDiags) {
		return result
	}
	if overrideBody != nil {
		merged = combineBodies(originalBody, overrideBody, mode)
	}

	mergedHCL := renderNodeHCL(req, kind, name, originalBody, merged)
	result.MergedHCL = mergedHCL

	evalCtx := contextWithInherited(req.EvalCtx, req.Inherited)
	if selfValue != cty.NilVal {
		evalCtx = contextWithSelf(evalCtx, selfValue)
	}
	worker, items, mergeCfg, nodeDiags := decodeNodeHCL(req, kind, name, mergedHCL, evalCtx)
	result.Diagnostics = append(result.Diagnostics, nodeDiags...)
	if !hasDiagnostics(nodeDiags) {
		contractDiags := contractGuards(req, name, overrideBody, overrideOffset, originalWorker, originalItems, originalMerge, worker, items, mergeCfg)
		result.Diagnostics = append(result.Diagnostics, contractDiags...)
	}
	if hasDiagnostics(result.Diagnostics) {
		return result
	}

	result.Worker = worker
	result.DynamicWorkers = items
	result.Merge = mergeCfg
	return result
}

func validateOverrideKind(nodeAddr, kind string) []Diagnostic {
	switch kind {
	case "worker", "dynamic_worker", "merge":
		return nil
	default:
		return []Diagnostic{{
			NodeAddr: nodeAddr,
			Summary:  "unsupported node kind for HCL override",
			Detail:   fmt.Sprintf("kind %q is not editable through diverge; expected worker, dynamic_worker or merge", kind),
		}}
	}
}

func resolveOverrideMode(nodeAddr string, mode OverrideMode) (OverrideMode, []Diagnostic) {
	if mode == "" {
		mode = OverrideModeMerge
	}
	if mode == OverrideModeMerge || mode == OverrideModeReplace {
		return mode, nil
	}
	return mode, []Diagnostic{{
		NodeAddr: nodeAddr,
		Summary:  "unsupported override mode",
		Detail:   fmt.Sprintf("mode %q is not %q or %q", mode, OverrideModeMerge, OverrideModeReplace),
	}}
}

func prepareOriginalNode(
	req ApplyHCLOverrideRequest,
	kind, name string,
) (cty.Value, *workerspec.Config, []workerspec.NamedWorkerItem, *mergespec.Config, []Diagnostic) {
	if req.OriginalHCL == "" || strings.TrimSpace(req.OriginalHCL) == "" {
		return cty.NilVal, nil, nil, nil, nil
	}
	baseCtx := contextWithInherited(req.EvalCtx, req.Inherited)
	if req.Self != cty.NilVal {
		baseCtx = contextWithSelf(baseCtx, req.Self)
	}
	worker, items, mergeCfg, diags := decodeNodeHCL(req, kind, name, req.OriginalHCL, baseCtx)
	if hasDiagnostics(diags) {
		return cty.NilVal, nil, nil, nil, diags
	}
	selfValue := buildSelfValue(kind, req.ShortName, worker, items, mergeCfg, req.Self)
	return selfValue, worker, items, mergeCfg, diags
}

func prepareOverrideBody(
	req ApplyHCLOverrideRequest,
	kind, name string,
	originalBody *parsedBody,
	originalWorker *workerspec.Config,
	originalItems []workerspec.NamedWorkerItem,
	originalMerge *mergespec.Config,
) (*parsedBody, int, []Diagnostic) {
	if strings.TrimSpace(req.Override) == "" {
		return nil, 0, nil
	}
	wrapped, offset, wrapDiags := WrapInlineBodyIfNeeded(req.NodeAddr, kind, name, req.Override)
	if hasDiagnostics(wrapDiags) {
		return nil, offset, wrapDiags
	}
	overrideBody, parseDiags := parseOverrideBody(wrapped, offset, req.NodeAddr, kind, name, req.Override)
	if hasDiagnostics(parseDiags) {
		return nil, offset, parseDiags
	}
	guardDiags := overrideGuards(req, kind, name, wrapped, offset, overrideBody, originalBody, originalWorker, originalItems, originalMerge)
	selfDiags := validateSelfReferences(overrideBody, req.NodeAddr, offset)
	diags := slices.Concat(guardDiags, selfDiags)
	if hasDiagnostics(diags) {
		return nil, offset, diags
	}
	return overrideBody, offset, nil
}

func overrideShortName(req ApplyHCLOverrideRequest, kind string) string {
	name := strings.TrimSpace(req.ShortName)
	if name != "" {
		return name
	}
	if last := lastAddressSegment(req.NodeAddr); last != "" {
		return last
	}
	return kind
}

func lastAddressSegment(address string) string {
	address = strings.TrimSpace(address)
	if idx := strings.LastIndex(address, "."); idx >= 0 {
		return address[idx+1:]
	}
	return address
}

func hasDiagnostics(diags []Diagnostic) bool {
	for _, diag := range diags {
		if diag.Summary != "" {
			return true
		}
	}
	return false
}

// WrapInlineBodyIfNeeded wraps a bare attribute/block list into a synthetic block so the
// override can be parsed as HCL. lineOffset is the number of synthetic lines prepended.
func WrapInlineBodyIfNeeded(nodeAddr, kind, shortName, rawHCL string) (string, int, []Diagnostic) {
	if strings.TrimSpace(rawHCL) == "" {
		return rawHCL, 0, nil
	}
	if file, diags := hclsyntax.ParseConfig([]byte(rawHCL), "override.sofa.hcl", hcl.InitialPos); !diags.HasErrors() {
		if body, ok := file.Body.(*hclsyntax.Body); ok {
			for _, block := range body.Blocks {
				switch block.Type {
				case "worker", "dynamic_worker", "merge":
					return rawHCL, 0, nil
				}
			}
		}
	}
	wrapped := fmt.Sprintf("%s %q {\n%s\n}\n", kind, shortName, rawHCL)
	return wrapped, 1, nil
}

func parseOverrideBody(source string, offset int, nodeAddr, kind, shortName, originalOverride string) (*parsedBody, []Diagnostic) {
	file, diags := hclsyntax.ParseConfig([]byte(source), "override.sofa.hcl", hcl.InitialPos)
	if file == nil {
		return nil, translateParseDiags(diags, nodeAddr, offset, source)
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return nil, []Diagnostic{{NodeAddr: nodeAddr, Summary: "failed to parse override"}}
	}
	if len(body.Blocks) == 1 {
		return parsedBodyOfBlock(body.Blocks[0], source), nil
	}
	if len(body.Blocks) > 1 {
		selected := selectOverrideBlock(body.Blocks, kind, shortName, nodeAddr)
		if selected == nil {
			return nil, []Diagnostic{{
				NodeAddr: nodeAddr,
				Summary:  "override does not target this node",
				Detail:   fmt.Sprintf("no %s block matches %q or %q", kind, shortName, nodeAddr),
				Line:     1,
				Column:   1,
			}}
		}
		return parsedBodyOfBlock(selected, source), nil
	}
	if len(body.Attributes) > 0 {
		return parsedBodyFromBody(body, source), nil
	}
	if diags.HasErrors() {
		return nil, translateParseDiags(diags, nodeAddr, offset, originalOverride)
	}
	return nil, []Diagnostic{{NodeAddr: nodeAddr, Summary: "override is empty"}}
}

func selectOverrideBlock(blocks hclsyntax.Blocks, kind, shortName, nodeAddr string) *hclsyntax.Block {
	for _, block := range blocks {
		if block.Type != kind {
			continue
		}
		for _, label := range block.Labels {
			if label == shortName || label == nodeAddr || lastAddressSegment(nodeAddr) == label {
				return block
			}
		}
	}
	return nil
}

func parseNodeSource(source, nodeAddr, kind, shortName string) (*parsedBody, []Diagnostic) {
	if strings.TrimSpace(source) == "" {
		return nil, nil
	}
	file, diags := hclsyntax.ParseConfig([]byte(source), "original.sofa.hcl", hcl.InitialPos)
	if file == nil {
		return nil, translateParseDiags(diags, nodeAddr, 0, source)
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return nil, []Diagnostic{{NodeAddr: nodeAddr, Summary: "failed to parse original node HCL"}}
	}
	if len(body.Blocks) == 1 {
		return parsedBodyOf(body.Blocks[0], source), nil
	}
	if len(body.Blocks) > 1 {
		selected := selectOverrideBlock(body.Blocks, kind, shortName, nodeAddr)
		if selected == nil {
			return nil, []Diagnostic{{
				NodeAddr: nodeAddr,
				Summary:  "original node HCL does not contain the expected block",
				Detail:   fmt.Sprintf("no %s block matches %q", kind, shortName),
			}}
		}
		return parsedBodyOf(selected, source), nil
	}
	return parsedBodyFromBody(body, source), nil
}

func translateParseDiags(diags hcl.Diagnostics, nodeAddr string, offset int, source string) []Diagnostic {
	result := make([]Diagnostic, 0, len(diags))
	for _, diag := range diags {
		if diag.Severity != hcl.DiagError {
			continue
		}
		position := diag.Subject
		if position == nil {
			position = diag.Context
		}
		line, column := 0, 0
		if position != nil {
			line = position.Start.Line - offset
			column = position.Start.Column
			if line < 1 {
				line = 1
			}
		}
		result = append(result, Diagnostic{
			NodeAddr: nodeAddr,
			Summary:  diag.Summary,
			Detail:   diag.Detail,
			Line:     line,
			Column:   column,
		})
	}
	if len(result) == 0 && len(diags) > 0 {
		result = append(result, Diagnostic{NodeAddr: nodeAddr, Summary: diags[0].Summary, Detail: diags[0].Detail})
	}
	return result
}

func parsedBodyFromBody(body *hclsyntax.Body, source string) *parsedBody {
	parsed := &parsedBody{source: source, headerLine: 1, headerCol: 1}
	names := make([]string, 0, len(body.Attributes))
	for name := range body.Attributes {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		return body.Attributes[names[i]].SrcRange.Start.Byte < body.Attributes[names[j]].SrcRange.Start.Byte
	})
	for _, name := range names {
		attr := body.Attributes[name]
		parsed.attrs = append(parsed.attrs, bodyAttr{
			name: name,
			expr: attr.Expr,
			text: sourceSlice(source, attr.Expr.Range()),
			line: attr.SrcRange.Start.Line,
			col:  attr.SrcRange.Start.Column,
		})
	}
	for _, block := range body.Blocks {
		parsed.blocks = append(parsed.blocks, bodyBlock{
			typeName: block.Type,
			labels:   append([]string(nil), block.Labels...),
			text:     sourceSlice(source, block.Range()),
			line:     block.TypeRange.Start.Line,
			col:      block.TypeRange.Start.Column,
			body:     parsedBodyOf(block, source),
		})
	}
	return parsed
}

func parsedBodyOf(block *hclsyntax.Block, source string) *parsedBody {
	return parsedBodyFromBody(block.Body, source)
}

// parsedBodyOfBlock parses a block body and records where the block header sits in source so
// contract diagnostics can fall back to it when the offending declaration was deleted.
func parsedBodyOfBlock(block *hclsyntax.Block, source string) *parsedBody {
	parsed := parsedBodyFromBody(block.Body, source)
	parsed.headerLine = block.TypeRange.Start.Line
	parsed.headerCol = block.TypeRange.Start.Column
	return parsed
}

func sourceSlice(source string, rng hcl.Range) string {
	start := rng.Start.Byte
	end := rng.End.Byte
	if start < 0 || end > len(source) || start >= end {
		return ""
	}
	return source[start:end]
}

// combineBodies merges override into original: attributes override per-name, singleton
// blocks merge per-attribute, repeated block groups are replaced as a whole.
func combineBodies(original, override *parsedBody, mode OverrideMode) mergedBody {
	if mode == OverrideModeReplace {
		return replacedBody(override)
	}
	merged := mergedBody{attrs: mergeBodyAttrs(original, override)}
	if original == nil {
		appendAllOverrideBlocks(&merged, override)
		return merged
	}
	blocks, emitted := mergeOriginalBlocks(original, override)
	merged.blocks = blocks
	appendOverrideBlocks(&merged, override, emitted)
	return merged
}

func replacedBody(override *parsedBody) mergedBody {
	merged := mergedBody{}
	if override == nil {
		return merged
	}
	for _, attr := range override.attrs {
		merged.attrs = append(merged.attrs, renderedAttr{name: attr.name, text: attr.text})
	}
	for _, block := range override.blocks {
		merged.blocks = append(merged.blocks, renderedBlock{text: block.text})
	}
	return merged
}

func mergeBodyAttrs(original, override *parsedBody) []renderedAttr {
	overrideAttrs := map[string]bodyAttr{}
	if override != nil {
		for _, attr := range override.attrs {
			overrideAttrs[attr.name] = attr
		}
	}
	var merged []renderedAttr
	if original != nil {
		for _, attr := range original.attrs {
			if _, replaced := overrideAttrs[attr.name]; replaced {
				continue
			}
			merged = append(merged, renderedAttr{name: attr.name, text: attr.text})
		}
	}
	if override != nil {
		for _, attr := range override.attrs {
			merged = append(merged, renderedAttr{name: attr.name, text: attr.text})
		}
	}
	return merged
}

func appendAllOverrideBlocks(merged *mergedBody, override *parsedBody) {
	if override == nil {
		return
	}
	for _, block := range override.blocks {
		merged.blocks = append(merged.blocks, renderedBlock{text: block.text})
	}
}

func mergeOriginalBlocks(original, override *parsedBody) ([]renderedBlock, map[string]bool) {
	overrideByType := map[string][]bodyBlock{}
	if override != nil {
		for _, block := range override.blocks {
			key := blockTypeKey(block)
			overrideByType[key] = append(overrideByType[key], block)
		}
	}
	var blocks []renderedBlock
	emitted := map[string]bool{}
	for _, block := range original.blocks {
		key := blockTypeKey(block)
		replacements := overrideByType[key]
		if len(replacements) == 0 {
			blocks = append(blocks, renderedBlock{text: block.text})
			continue
		}
		if block.typeName != "dynamic" {
			if _, singleton := mergeSingletonBlocks[block.typeName]; singleton {
				if emitted[key] {
					continue
				}
				if len(replacements) == 1 && replacements[0].typeName == block.typeName {
					nested := combineBodies(block.body, replacements[0].body, OverrideModeMerge)
					blocks = append(blocks, renderedBlock{text: renderBlockText(block.typeName, block.labels, nested)})
					emitted[key] = true
					continue
				}
				// A dynamic declaration targeting a singleton replaces it atomically.
				continue
			}
			if _, labeled := mergeLabeledBlocks[block.typeName]; labeled {
				replaced := matchingLabeledBlocks(replacements, block)
				switch {
				case len(replaced) > 0:
					blocks = append(blocks, renderedBlock{text: replaced[0].text})
				case containsDynamicBlock(replacements):
					continue
				default:
					blocks = append(blocks, renderedBlock{text: block.text})
				}
				emitted[labelKey(block)] = true
				continue
			}
		}
		// Repeated block groups are replaced atomically by the override group.
	}
	return blocks, emitted
}

func blockTypeKey(block bodyBlock) string {
	if block.typeName == "dynamic" && len(block.labels) > 0 {
		return block.labels[0]
	}
	return block.typeName
}

func containsDynamicBlock(blocks []bodyBlock) bool {
	for _, block := range blocks {
		if block.typeName == "dynamic" {
			return true
		}
	}
	return false
}

func appendOverrideBlocks(merged *mergedBody, override *parsedBody, emitted map[string]bool) {
	if override == nil {
		return
	}
	for _, block := range override.blocks {
		if _, singleton := mergeSingletonBlocks[block.typeName]; singleton {
			if emitted[block.typeName] {
				continue
			}
			merged.blocks = append(merged.blocks, renderedBlock{text: block.text})
			emitted[block.typeName] = true
			continue
		}
		if _, labeled := mergeLabeledBlocks[block.typeName]; labeled {
			if emitted[labelKey(block)] {
				continue
			}
			emitted[labelKey(block)] = true
		}
		merged.blocks = append(merged.blocks, renderedBlock{text: block.text})
	}
}

func labelKey(block bodyBlock) string {
	if len(block.labels) == 0 {
		return block.typeName
	}
	return block.typeName + "." + block.labels[0]
}

func matchingLabeledBlocks(blocks []bodyBlock, target bodyBlock) []bodyBlock {
	if len(target.labels) == 0 {
		return nil
	}
	var matched []bodyBlock
	for _, block := range blocks {
		if len(block.labels) == 0 || block.labels[0] != target.labels[0] {
			continue
		}
		matched = append(matched, block)
	}
	return matched
}

func renderBlockText(kind string, labels []string, body mergedBody) string {
	var builder strings.Builder
	builder.WriteString(kind)
	for _, label := range labels {
		builder.WriteString(" ")
		builder.WriteString(strconv.Quote(label))
	}
	builder.WriteString(" {\n")
	for _, attr := range body.attrs {
		fmt.Fprintf(&builder, "  %s = %s\n", attr.name, attr.text)
	}
	for _, block := range body.blocks {
		builder.WriteString(block.text)
		builder.WriteString("\n")
	}
	builder.WriteString("}\n")
	return builder.String()
}

func renderNodeHCL(req ApplyHCLOverrideRequest, kind, shortName string, original *parsedBody, merged mergedBody) string {
	blockKind := kind
	labels := []string{shortName}
	if req.OriginalHCL != "" {
		if file, diags := hclsyntax.ParseConfig([]byte(req.OriginalHCL), "original.sofa.hcl", hcl.InitialPos); !diags.HasErrors() {
			if body, ok := file.Body.(*hclsyntax.Body); ok && len(body.Blocks) > 0 {
				selected := selectOverrideBlock(body.Blocks, kind, shortName, req.NodeAddr)
				if selected == nil {
					selected = body.Blocks[0]
				}
				blockKind = selected.Type
				if len(selected.Labels) > 0 {
					labels = append([]string(nil), selected.Labels...)
				}
			}
		}
	}
	return string(hclwrite.Format([]byte(renderBlockText(blockKind, labels, merged))))
}

func contextWithSelf(base *hcl.EvalContext, self cty.Value) *hcl.EvalContext {
	ctx := &hcl.EvalContext{Variables: map[string]cty.Value{}}
	if base != nil {
		ctx.Functions = base.Functions
		for name, value := range base.Variables {
			ctx.Variables[name] = value
		}
	}
	ctx.Variables["self"] = self
	return ctx
}

func contextWithInherited(base *hcl.EvalContext, inherited workerspec.InheritedWorkerDefaults) *hcl.EvalContext {
	if base == nil {
		base = golden.NewBasicConfig(".", "sofa", "sofa", nil, nil, nil).EmptyEvalContext()
	}
	ctx := &hcl.EvalContext{Variables: map[string]cty.Value{}, Functions: base.Functions}
	for name, value := range base.Variables {
		ctx.Variables[name] = value
	}
	inject := func(name string, value cty.Value) {
		if value == cty.NilVal || value.IsNull() || !value.IsKnown() {
			return
		}
		if _, exists := ctx.Variables[name]; exists {
			return
		}
		key := name
		if value.Type().IsObjectType() && value.Type().HasAttribute("name") {
			if attr := value.GetAttr("name"); attr.IsKnown() && !attr.IsNull() && attr.Type().Equals(cty.String) {
				key = attr.AsString()
			}
		}
		ctx.Variables[name] = cty.ObjectVal(map[string]cty.Value{key: value})
	}
	inject("sandbox", inherited.Sandbox)
	inject("harness", inherited.Harness)
	inject("model_provider", inherited.ModelProvider)
	if inherited.Ctx != nil {
		for name, value := range inherited.Ctx.Variables {
			if _, exists := ctx.Variables[name]; !exists {
				ctx.Variables[name] = value
			}
		}
	}
	return ctx
}

func decodeNodeHCL(req ApplyHCLOverrideRequest, kind, shortName, source string, ctx *hcl.EvalContext) (*workerspec.Config, []workerspec.NamedWorkerItem, *mergespec.Config, []Diagnostic) {
	syntaxFile, syntaxDiags := hclsyntax.ParseConfig([]byte(source), "merged.sofa.hcl", hcl.InitialPos)
	if syntaxDiags.HasErrors() {
		return nil, nil, nil, translateParseDiags(syntaxDiags, req.NodeAddr, 0, source)
	}
	writeFile, writeDiags := hclwrite.ParseConfig([]byte(source), "merged.sofa.hcl", hcl.InitialPos)
	if writeDiags.HasErrors() {
		return nil, nil, nil, translateParseDiags(writeDiags, req.NodeAddr, 0, source)
	}
	syntaxBody := syntaxFile.Body.(*hclsyntax.Body)
	writeBlocks := writeFile.Body().Blocks()
	if len(syntaxBody.Blocks) != 1 || len(writeBlocks) != 1 {
		return nil, nil, nil, []Diagnostic{{
			NodeAddr: req.NodeAddr,
			Summary:  "merged override must contain exactly one block",
			Detail:   fmt.Sprintf("found %d blocks", len(syntaxBody.Blocks)),
		}}
	}
	syntaxBlock := syntaxBody.Blocks[0]
	labels := append([]string{""}, syntaxBlock.Labels...)
	cloned := &hclsyntax.Block{
		Type:            syntaxBlock.Type,
		Labels:          labels,
		Body:            syntaxBlock.Body,
		TypeRange:       syntaxBlock.TypeRange,
		LabelRanges:     syntaxBlock.LabelRanges,
		OpenBraceRange:  syntaxBlock.OpenBraceRange,
		CloseBraceRange: syntaxBlock.CloseBraceRange,
	}
	hb := golden.NewHclBlock(cloned, writeBlocks[0], nil)
	base := golden.NewBasicConfig(".", "sofa", "sofa", nil, nil, nil)

	switch kind {
	case "worker":
		block := &workerspec.WorkerBlock{BaseBlock: golden.NewBaseBlock(base, hb)}
		if err := block.Decode(hb, ctx); err != nil {
			return nil, nil, nil, decodeDiagnostic(req.NodeAddr, err)
		}
		cfg := block.WorkerConfig()
		if diags := validateOverrideQCArbitrator(&cfg, ctx, req.NodeAddr); len(diags) > 0 {
			return nil, nil, nil, diags
		}
		if diags := validateOverrideReviseTriage(&cfg, req.NodeAddr); len(diags) > 0 {
			return nil, nil, nil, diags
		}
		return &cfg, nil, nil, nil
	case "dynamic_worker":
		block := &workerspec.DynamicWorkerBlock{BaseBlock: golden.NewBaseBlock(base, hb)}
		if err := block.Decode(hb, ctx); err != nil {
			return nil, nil, nil, decodeDiagnostic(req.NodeAddr, err)
		}
		dynamic := block.DynamicWorkerConfig()
		for i := range dynamic.Items {
			if diags := validateOverrideQCArbitrator(&dynamic.Items[i].Config, ctx, req.NodeAddr); len(diags) > 0 {
				return nil, nil, nil, diags
			}
			if diags := validateOverrideReviseTriage(&dynamic.Items[i].Config, req.NodeAddr); len(diags) > 0 {
				return nil, nil, nil, diags
			}
		}
		return nil, dynamic.Items, nil, nil
	case "merge":
		block := &mergespec.MergeBlock{BaseBlock: golden.NewBaseBlock(base, hb)}
		if err := block.Decode(hb, ctx); err != nil {
			return nil, nil, nil, decodeDiagnostic(req.NodeAddr, err)
		}
		cfg := block.MergeConfig()
		return nil, nil, &cfg, nil
	default:
		return nil, nil, nil, []Diagnostic{{NodeAddr: req.NodeAddr, Summary: "unsupported node kind for HCL override"}}
	}
}

// validateOverrideQCArbitrator re-applies the frozen `qc.arbitrator` validation matrix to a
// diverge override. The override is decoded with a bare config (no module registry), so the
// arbitrator snapshot is resolved from the evaluation context instead.
func validateOverrideQCArbitrator(cfg *workerspec.Config, ctx *hcl.EvalContext, nodeAddr string) []Diagnostic {
	if cfg == nil || cfg.QC == nil || strings.TrimSpace(cfg.QC.ArbitratorAddr) == "" {
		return nil
	}
	if cfg.QC.ArbitratorConfig == nil || cfg.QC.ArbitratorConfig.DuoReview == nil {
		snapshot, ok := workerspec.LookupArbitratorConfig(ctx, cfg.QC.ArbitratorAddr)
		if !ok {
			return []Diagnostic{{
				NodeAddr: nodeAddr,
				Summary:  "failed to resolve qc arbitrator",
				Detail:   fmt.Sprintf("qc arbitrator %q is not declared", cfg.QC.ArbitratorAddr),
			}}
		}
		cfg.QC.ArbitratorConfig = snapshot
	}
	if err := workerspec.ValidateWorkerQCArbitrator(*cfg, nil); err != nil {
		return []Diagnostic{{
			NodeAddr: nodeAddr,
			Summary:  "failed to validate qc arbitrator",
			Detail:   err.Error(),
		}}
	}
	return nil
}

// validateOverrideReviseTriage re-applies the effective revise_triage validation to the
// fully merged override config so a qc explicit null provider or out-of-range bounds fails
// during diverge override decode.
func validateOverrideReviseTriage(cfg *workerspec.Config, nodeAddr string) []Diagnostic {
	if cfg == nil || cfg.QC == nil || cfg.QC.ReviseTriage == nil {
		return nil
	}
	if _, err := workerspec.EffectiveReviseTriageSettings(*cfg); err != nil {
		return []Diagnostic{{
			NodeAddr: nodeAddr,
			Summary:  "failed to validate qc revise_triage",
			Detail:   err.Error(),
		}}
	}
	return nil
}

func decodeDiagnostic(nodeAddr string, err error) []Diagnostic {
	return []Diagnostic{{
		NodeAddr: nodeAddr,
		Summary:  "failed to decode override HCL",
		Detail:   err.Error(),
		Line:     1,
		Column:   1,
	}}
}

// overrideGuards rejects override mutations that break the frozen node contract.
func overrideGuards(req ApplyHCLOverrideRequest, kind, shortName, wrapped string, offset int, override *parsedBody, originalBody *parsedBody, originalWorker *workerspec.Config, originalItems []workerspec.NamedWorkerItem, originalMerge *mergespec.Config) []Diagnostic {
	if override == nil {
		return nil
	}
	attrs := map[string]bodyAttr{}
	for _, attr := range override.attrs {
		attrs[attr.name] = attr
	}
	var diags []Diagnostic
	diags = append(diags, guardUpstreamReadOnly(req, attrs, wrapped, offset, originalBody)...)
	diags = append(diags, guardImmutableAttributes(req.NodeAddr, attrs, offset)...)
	diags = append(diags, guardTerminateToolID(req, attrs, offset, originalWorker)...)
	return diags
}

func guardUpstreamReadOnly(req ApplyHCLOverrideRequest, attrs map[string]bodyAttr, wrapped string, offset int, originalBody *parsedBody) []Diagnostic {
	attr, ok := attrs["upstream"]
	if !ok {
		return nil
	}
	readOnly := req.Mode != OverrideModeReplace
	if !readOnly {
		originalText := ""
		if originalBody != nil {
			for _, original := range originalBody.attrs {
				if original.name == "upstream" {
					originalText = strings.TrimSpace(original.text)
				}
			}
		}
		readOnly = originalText != "" && strings.TrimSpace(attr.text) != originalText
	}
	if !readOnly {
		return nil
	}
	line, column, found := firstMentionPosition(wrapped, "upstream")
	if !found {
		line, column = attr.line, attr.col
	}
	return []Diagnostic{{
		NodeAddr: req.NodeAddr,
		Summary:  "upstream is read-only",
		Detail:   "an override cannot change upstream; branch the node with `sofa diverge` instead",
		Line:     adjustLine(line, offset),
		Column:   column,
	}}
}

func guardImmutableAttributes(nodeAddr string, attrs map[string]bodyAttr, offset int) []Diagnostic {
	var diags []Diagnostic
	if attr, ok := attrs["depends_on"]; ok {
		diags = append(diags, Diagnostic{
			NodeAddr: nodeAddr,
			Summary:  "depends_on is read-only",
			Detail:   "depends_on is owned by the module DAG and cannot be overridden",
			Line:     adjustLine(attr.line, offset),
			Column:   attr.col,
		})
	}
	if attr, ok := attrs["for_each"]; ok {
		diags = append(diags, Diagnostic{
			NodeAddr: nodeAddr,
			Summary:  "for_each is not allowed on a node override",
			Detail:   "edit the dynamic_worker block to change shards; a single node override cannot add for_each",
			Line:     adjustLine(attr.line, offset),
			Column:   attr.col,
		})
	}
	if attr, ok := attrs["self"]; ok {
		diags = append(diags, Diagnostic{
			NodeAddr: nodeAddr,
			Summary:  "self is read-only",
			Detail:   "`self` is an immutable snapshot of the node being overridden and cannot be assigned",
			Line:     adjustLine(attr.line, offset),
			Column:   attr.col,
		})
	}
	return diags
}

func guardTerminateToolID(req ApplyHCLOverrideRequest, attrs map[string]bodyAttr, offset int, originalWorker *workerspec.Config) []Diagnostic {
	attr, ok := attrs["terminate_tool_id"]
	if !ok || originalWorker == nil {
		return nil
	}
	locked := originalWorker.TerminateToolID
	value, valueDiags := attr.expr.Value(req.EvalCtx)
	changed := valueDiags.HasErrors() || !value.IsKnown() || value.IsNull() || !value.Type().Equals(cty.String)
	if !changed {
		changed = value.AsString() != locked
	}
	if !changed {
		return nil
	}
	return []Diagnostic{{
		NodeAddr: req.NodeAddr,
		Summary:  "terminate_tool_id is read-only",
		Detail:   "the terminating tool contract is frozen for an existing node",
		Line:     adjustLine(attr.line, offset),
		Column:   attr.col,
	}}
}

func adjustLine(line, offset int) int {
	line -= offset
	if line < 1 {
		return 1
	}
	return line
}

func firstMentionPosition(source, name string) (int, int, bool) {
	for index, line := range strings.Split(source, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//") {
			continue
		}
		searchAt := 0
		for {
			position := strings.Index(line[searchAt:], name)
			if position < 0 {
				break
			}
			position += searchAt
			beforeOK := position == 0 || !isIdentChar(line[position-1])
			after := position + len(name)
			afterOK := after >= len(line) || !isIdentChar(line[after])
			if beforeOK && afterOK && strings.HasPrefix(strings.TrimSpace(line[after:]), "=") {
				return index + 1, position + 1, true
			}
			searchAt = position + 1
		}
	}
	return 0, 0, false
}

func isIdentChar(char byte) bool {
	return char == '_' || char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9'
}

// validateSelfReferences rejects reads of unknown `self` attributes.
func validateSelfReferences(body *parsedBody, nodeAddr string, offset int) []Diagnostic {
	if body == nil {
		return nil
	}
	var diags []Diagnostic
	visit := func(expr hclsyntax.Expression) {
		traversalExpr, ok := expr.(*hclsyntax.ScopeTraversalExpr)
		if !ok || len(traversalExpr.Traversal) < 2 {
			return
		}
		if traversalExpr.Traversal.RootName() != "self" {
			return
		}
		attr, ok := traversalExpr.Traversal[1].(hcl.TraverseAttr)
		if !ok {
			return
		}
		if _, exists := selfAttributeSet[attr.Name]; exists {
			return
		}
		position := traversalExpr.Range().Start
		diags = append(diags, Diagnostic{
			NodeAddr: nodeAddr,
			Summary:  "unknown self attribute",
			Detail:   fmt.Sprintf("self.%s is not part of the read-only self snapshot", attr.Name),
			Line:     adjustLine(position.Line, offset),
			Column:   position.Column,
		})
	}
	for _, attr := range body.attrs {
		walkExpression(attr.expr, visit)
	}
	var walkBlocks func(blocks []bodyBlock)
	walkBlocks = func(blocks []bodyBlock) {
		for _, block := range blocks {
			if block.body == nil {
				continue
			}
			for _, attr := range block.body.attrs {
				walkExpression(attr.expr, visit)
			}
			walkBlocks(block.body.blocks)
		}
	}
	walkBlocks(body.blocks)
	return diags
}

func walkExpression(expr hclsyntax.Expression, visit func(hclsyntax.Expression)) {
	if expr == nil {
		return
	}
	visit(expr)
	switch typed := expr.(type) {
	case *hclsyntax.TemplateExpr:
		for _, part := range typed.Parts {
			walkExpression(part, visit)
		}
	case *hclsyntax.TemplateWrapExpr:
		walkExpression(typed.Wrapped, visit)
	case *hclsyntax.ParenthesesExpr:
		walkExpression(typed.Expression, visit)
	case *hclsyntax.FunctionCallExpr:
		for _, arg := range typed.Args {
			walkExpression(arg, visit)
		}
	case *hclsyntax.ConditionalExpr:
		walkExpression(typed.Condition, visit)
		walkExpression(typed.TrueResult, visit)
		walkExpression(typed.FalseResult, visit)
	case *hclsyntax.BinaryOpExpr:
		walkExpression(typed.LHS, visit)
		walkExpression(typed.RHS, visit)
	case *hclsyntax.UnaryOpExpr:
		walkExpression(typed.Val, visit)
	case *hclsyntax.TupleConsExpr:
		for _, item := range typed.Exprs {
			walkExpression(item, visit)
		}
	case *hclsyntax.ObjectConsExpr:
		for _, item := range typed.Items {
			walkExpression(item.KeyExpr, visit)
			walkExpression(item.ValueExpr, visit)
		}
	case *hclsyntax.ObjectConsKeyExpr:
		walkExpression(typed.Wrapped, visit)
	case *hclsyntax.IndexExpr:
		walkExpression(typed.Collection, visit)
		walkExpression(typed.Key, visit)
	case *hclsyntax.RelativeTraversalExpr:
		walkExpression(typed.Source, visit)
	case *hclsyntax.ForExpr:
		walkExpression(typed.CollExpr, visit)
		if typed.KeyExpr != nil {
			walkExpression(typed.KeyExpr, visit)
		}
		walkExpression(typed.ValExpr, visit)
		if typed.CondExpr != nil {
			walkExpression(typed.CondExpr, visit)
		}
	}
}

// buildSelfValue snapshots the already-planned node into the read-only `self` object.
func buildSelfValue(kind, shortName string, worker *workerspec.Config, items []workerspec.NamedWorkerItem, mergeCfg *mergespec.Config, override cty.Value) cty.Value {
	attrs := map[string]cty.Value{}
	switch {
	case worker != nil:
		fillWorkerSelf(attrs, worker, shortName)
		attrs["workers"] = cty.EmptyTupleVal
	case len(items) > 0:
		selected := items[0]
		for _, item := range items {
			if item.Name == shortName {
				selected = item
				break
			}
		}
		fillWorkerSelf(attrs, &selected.Config, selected.Name)
		workers := make([]cty.Value, 0, len(items))
		for i := range items {
			value := items[i].Value
			if value == cty.NilVal || value.IsNull() || !value.IsKnown() || !value.Type().IsObjectType() {
				fill := map[string]cty.Value{}
				fillWorkerSelf(fill, &items[i].Config, items[i].Name)
				value = cty.ObjectVal(fill)
			}
			workers = append(workers, value)
		}
		if len(workers) == 0 {
			attrs["workers"] = cty.EmptyTupleVal
		} else {
			attrs["workers"] = cty.TupleVal(workers)
		}
	case mergeCfg != nil:
		attrs["name"] = cty.StringVal(shortName)
		attrs["upstream"] = selfValueOrNull(mergeCfg.Upstream)
		attrs["sandbox"] = selfValueOrNull(mergeCfg.Sandbox)
		attrs["strategy"] = cty.StringVal(mergeCfg.Strategy)
		attrs["tolerations"] = stringListValue(mergeCfg.Tolerations)
		attrs["max_reworks"] = cty.NumberIntVal(int64(mergeCfg.MaxReworks))
		attrs["sources"] = selfValueOrNull(mergeCfg.Sources)
	}

	if override != cty.NilVal && override.IsKnown() && !override.IsNull() && override.Type().IsObjectType() {
		for name, value := range override.AsValueMap() {
			if value == cty.NilVal {
				continue
			}
			attrs[name] = value
		}
	}
	if len(attrs) == 0 {
		return cty.NilVal
	}
	return cty.ObjectVal(attrs)
}

func fillWorkerSelf(attrs map[string]cty.Value, cfg *workerspec.Config, name string) {
	if cfg == nil {
		return
	}
	attrs["name"] = cty.StringVal(name)
	attrs["upstream"] = selfValueOrNull(cfg.Upstream)
	attrs["sandbox"] = selfValueOrNull(cfg.Sandbox)
	attrs["harness"] = selfValueOrNull(cfg.Harness)
	attrs["model_provider"] = selfValueOrNull(cfg.ModelProvider)
	attrs["model"] = cty.StringVal(cfg.Model)
	attrs["profile"] = cty.StringVal(cfg.Profile)
	attrs["reasoning_effort"] = cty.StringVal(cfg.ReasoningEffort)
	attrs["permission"] = cty.StringVal(cfg.Permission)
	attrs["system_prompt"] = selfValueOrNull(cfg.SystemPrompt)
	attrs["prompt"] = selfValueOrNull(cfg.Prompt)
	attrs["writable_paths"] = optionalStringListValue(cfg.WritablePaths)
	attrs["tolerations"] = stringListValue(cfg.Tolerations)
	attrs["tool_ids"] = stringListValue(cfg.ToolIDs)
	attrs["mcp_tool_ids"] = stringListValue(cfg.MCPToolIDs)
	attrs["mcp_resource_ids"] = stringListValue(cfg.MCPResourceIDs)
	attrs["terminate_tool_id"] = cty.StringVal(cfg.TerminateToolID)
	attrs["tool_call_quota"] = intMapValue(cfg.ToolCallQuota)
	attrs["allowed_tools"] = stringListValue(cfg.AllowedTools)
	attrs["disallowed_tools"] = stringListValue(cfg.DisallowedTools)
	attrs["skill_directories"] = stringListValue(cfg.SkillDirectories)
	attrs["skills"] = stringListValue(cfg.Skills)
	attrs["disabled_skills"] = stringListValue(cfg.DisabledSkills)
	attrs["checkpoint_every_rounds"] = cty.NumberIntVal(int64(cfg.CheckpointRounds))
	attrs["checkpoint_every_tool_calls"] = cty.NumberIntVal(int64(cfg.CheckpointToolCalls))
	attrs["context_window"] = cty.NumberIntVal(cfg.ContextWindow)
	attrs["auto_compact_token_limit"] = cty.NumberIntVal(cfg.AutoCompactTokenLimit)
	attrs["read_only_call_cap"] = cty.NumberIntVal(int64(cfg.ReadOnlyCallCap))
	attrs["checkpoint_interval"] = cty.StringVal(cfg.CheckpointInterval.String())
	attrs["max_protocol_attempts"] = cty.NumberIntVal(int64(cfg.MaxProtocolAttempts))
	attrs["timeout"] = cty.StringVal(cfg.TimeoutRaw)
	attrs["after"] = selfValueOrNull(cfg.After)
	attrs["qc"] = qcSelfValue(cfg.QC)
	attrs["retry"] = retrySelfValue(cfg.Retry)
	fillWorkerToolUses(attrs, cfg.ToolUses)
	fillWorkerArtifacts(attrs, cfg.Artifacts)
	fillWorkerImports(attrs, cfg.Imports)
	fillWorkerFallbacks(attrs, cfg.Fallbacks)
}

func fillWorkerToolUses(attrs map[string]cty.Value, uses []workerspec.ToolUse) {
	toolUses := make([]cty.Value, 0, len(uses))
	for _, use := range uses {
		toolUses = append(toolUses, cty.ObjectVal(map[string]cty.Value{
			"name":      cty.StringVal(use.Name),
			"tool_id":   cty.StringVal(use.ToolID),
			"terminate": cty.BoolVal(use.Terminate),
			"input":     selfValueOrNull(use.Input),
		}))
	}
	if len(toolUses) == 0 {
		attrs["tool_uses"] = cty.EmptyTupleVal
		attrs["tool_use"] = cty.EmptyTupleVal
		return
	}
	tuple := cty.TupleVal(toolUses)
	attrs["tool_uses"] = tuple
	attrs["tool_use"] = tuple
}

func fillWorkerArtifacts(attrs map[string]cty.Value, specs map[string]workerspec.Artifact) {
	artifacts := map[string]cty.Value{}
	for artifactName, artifact := range specs {
		artifacts[artifactName] = cty.ObjectVal(map[string]cty.Value{
			"type":        cty.StringVal(artifact.Type),
			"path":        cty.StringVal(artifact.Path),
			"description": cty.StringVal(artifact.Description),
			"required":    cty.BoolVal(artifact.Required),
			"non_empty":   cty.BoolVal(artifact.NonEmpty),
		})
	}
	artifactValue := cty.EmptyObjectVal
	if len(artifacts) > 0 {
		artifactValue = cty.ObjectVal(artifacts)
	}
	attrs["artifacts"] = artifactValue
	attrs["artifact"] = artifactValue
}

func fillWorkerImports(attrs map[string]cty.Value, specs map[string]workerspec.ImportArtifact) {
	imports := map[string]cty.Value{}
	for importName, imported := range specs {
		imports[importName] = cty.ObjectVal(map[string]cty.Value{
			"path":    cty.StringVal(imported.Path),
			"desc":    cty.StringVal(imported.Desc),
			"sources": selfValueOrNull(imported.Sources),
		})
	}
	importValue := cty.EmptyObjectVal
	if len(imports) > 0 {
		importValue = cty.ObjectVal(imports)
	}
	attrs["imports"] = importValue
	attrs["import_artifact"] = importValue
}

func fillWorkerFallbacks(attrs map[string]cty.Value, specs []workerspec.FallbackConfig) {
	fallbacks := make([]cty.Value, 0, len(specs))
	for _, fallback := range specs {
		fallbacks = append(fallbacks, cty.ObjectVal(map[string]cty.Value{
			"name":        cty.StringVal(fallback.Name),
			"on":          stringListValue(fallback.On),
			"target":      cty.StringVal(fallback.Target),
			"max_reworks": cty.NumberIntVal(int64(fallback.MaxReworks)),
			"artifacts":   stringListValue(fallback.Artifacts),
		}))
	}
	if len(fallbacks) == 0 {
		attrs["fallbacks"] = cty.EmptyTupleVal
		attrs["fallback"] = cty.EmptyTupleVal
		return
	}
	tuple := cty.TupleVal(fallbacks)
	attrs["fallbacks"] = tuple
	attrs["fallback"] = tuple
}

func qcSelfValue(qc *workerspec.QCConfig) cty.Value {
	if qc == nil {
		return cty.EmptyObjectVal
	}
	gatekeepers := make([]cty.Value, 0, len(qc.Gatekeepers))
	for _, gatekeeper := range qc.Gatekeepers {
		gatekeepers = append(gatekeepers, cty.ObjectVal(map[string]cty.Value{
			"name":                   cty.StringVal(gatekeeper.Name),
			"command":                stringListValue(gatekeeper.Command),
			"working_dir":            cty.StringVal(gatekeeper.WorkingDir),
			"timeout":                cty.StringVal(gatekeeper.Timeout),
			"expect_exit_code":       cty.NumberIntVal(int64(gatekeeper.ExpectExitCode)),
			"require_clean_worktree": cty.BoolVal(gatekeeper.RequireCleanTree),
		}))
	}
	gatekeeperValue := cty.EmptyTupleVal
	if len(gatekeepers) > 0 {
		gatekeeperValue = cty.TupleVal(gatekeepers)
	}
	return cty.ObjectVal(map[string]cty.Value{
		"criteria":                  selfValueOrEmptyObject(qc.Criteria),
		"arbitrator":                arbitratorRefSelfValue(qc.ArbitratorAddr),
		"harness":                   selfValueOrNull(qc.Harness),
		"model_provider":            selfValueOrNull(qc.ModelProvider),
		"model":                     cty.StringVal(qc.Model),
		"profile":                   cty.StringVal(qc.Profile),
		"reasoning_effort":          cty.StringVal(qc.ReasoningEffort),
		"permission":                cty.StringVal(qc.Permission),
		"context_window":            cty.NumberIntVal(qc.ContextWindow),
		"auto_compact_token_limit":  cty.NumberIntVal(qc.AutoCompactTokenLimit),
		"max_qc_rounds":             cty.NumberIntVal(int64(qc.MaxQCRounds)),
		"max_qc_negotiation_rounds": cty.NumberIntVal(int64(qc.MaxQCNegotiationRounds)),
		"max_gatekeeper_reworks":    cty.NumberIntVal(int64(qc.MaxGatekeeperReworks)),
		"gatekeepers":               gatekeeperValue,
		"tool_ids":                  stringListValue(qc.ToolIDs),
		"tool_call_quota":           intMapValue(qc.ToolCallQuota),
		"allowed_tools":             stringListValue(qc.AllowedTools),
		"disallowed_tools":          stringListValue(qc.DisallowedTools),
		"skill_directories":         stringListValue(qc.SkillDirectories),
		"skills":                    stringListValue(qc.Skills),
		"disabled_skills":           stringListValue(qc.DisabledSkills),
		"retry":                     retrySelfValue(qc.Retry),
		"revise_triage":             reviseTriageSelfValue(qc.ReviseTriage),
	})
}

func reviseTriageSelfValue(rt *workerspec.QCReviseTriageSpec) cty.Value {
	if rt == nil {
		return cty.NullVal(cty.EmptyObject)
	}
	timeout := strings.TrimSpace(rt.Timeout)
	if timeout == "" {
		timeout = "60s"
	}
	tokens := rt.MaxOutputTokens
	if tokens == 0 {
		tokens = workerspec.DefaultReviseTriageMaxOutputTokens
	}
	guidance := cty.StringVal(rt.Guidance)
	if rt.GuidanceSensitive {
		guidance = guidance.Mark(golden.SensitiveMark)
	}
	return cty.ObjectVal(map[string]cty.Value{
		"model_provider":                  selfValueOrNull(rt.ModelProvider),
		"model":                           cty.StringVal(rt.Model),
		"reasoning_effort":                cty.StringVal(rt.ReasoningEffort),
		"timeout":                         cty.StringVal(timeout),
		"max_output_tokens":               cty.NumberIntVal(int64(tokens)),
		"max_consecutive_pedantic_rounds": cty.NumberIntVal(int64(rt.EffectiveMaxConsecutivePedanticRounds())),
		"guidance":                        guidance,
	})
}

// arbitratorRefSelfValue mirrors the frozen plan export shape of `qc.arbitrator`.
func arbitratorRefSelfValue(address string) cty.Value {
	if strings.TrimSpace(address) == "" {
		return cty.NullVal(cty.EmptyObject)
	}
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal(address),
		"kind":    cty.StringVal("arbitrator"),
	})
}

func retrySelfValue(retry provider.RetryOverride) cty.Value {
	attrs := map[string]cty.Value{}
	if retry.LifecycleRetries != nil {
		attrs["lifecycle_retries"] = cty.NumberIntVal(int64(*retry.LifecycleRetries))
	}
	if retry.ModelCallRetries != nil {
		attrs["model_call_retries"] = cty.NumberIntVal(int64(*retry.ModelCallRetries))
	}
	if retry.Interval != nil {
		attrs["interval_seconds"] = cty.NumberIntVal(int64(retry.Interval.Seconds()))
	}
	if retry.MaxInterval != nil {
		attrs["max_interval_seconds"] = cty.NumberIntVal(int64(retry.MaxInterval.Seconds()))
	}
	if len(retry.ErrorMessageRegex) > 0 {
		attrs["error_message_regex"] = stringListValue(retry.ErrorMessageRegex)
	}
	if len(attrs) == 0 {
		return cty.EmptyObjectVal
	}
	return cty.ObjectVal(attrs)
}

func selfValueOrNull(value cty.Value) cty.Value {
	if value == cty.NilVal {
		return cty.NullVal(cty.String)
	}
	if value.IsNull() && value.Type() == cty.DynamicPseudoType {
		return cty.NullVal(cty.String)
	}
	return value
}

func selfValueOrEmptyObject(value cty.Value) cty.Value {
	if value == cty.NilVal {
		return cty.EmptyObjectVal
	}
	if value.IsNull() && value.Type() == cty.DynamicPseudoType {
		return cty.EmptyObjectVal
	}
	return value
}

func stringListValue(values []string) cty.Value {
	if len(values) == 0 {
		return cty.ListValEmpty(cty.String)
	}
	result := make([]cty.Value, 0, len(values))
	for _, value := range values {
		result = append(result, cty.StringVal(value))
	}
	return cty.ListVal(result)
}

// optionalStringListValue preserves the nil-vs-empty tri-state: nil becomes a typed null,
// while an explicit empty slice stays an empty list.
func optionalStringListValue(values []string) cty.Value {
	if values == nil {
		return cty.NullVal(cty.List(cty.String))
	}
	return stringListValue(values)
}

func intMapValue(values map[string]int) cty.Value {
	if len(values) == 0 {
		return cty.EmptyObjectVal
	}
	result := map[string]cty.Value{}
	for name, value := range values {
		result[name] = cty.NumberIntVal(int64(value))
	}
	return cty.ObjectVal(result)
}

// contractGuards enforce frozen cross-node contracts after decoding. The override body (when
// present) is used to place each diagnostic on the offending declaration in the originally
// submitted text.
func contractGuards(req ApplyHCLOverrideRequest, shortName string, override *parsedBody, offset int, originalWorker *workerspec.Config, originalItems []workerspec.NamedWorkerItem, originalMerge *mergespec.Config, worker *workerspec.Config, items []workerspec.NamedWorkerItem, mergeCfg *mergespec.Config) []Diagnostic {
	var diags []Diagnostic
	if originalWorker != nil && worker != nil {
		diags = append(diags, workerContractGuards(req.NodeAddr, originalWorker, worker, override, offset)...)
	}
	if len(originalItems) > 0 && len(items) > 0 {
		byName := map[string]*workerspec.NamedWorkerItem{}
		for i := range items {
			byName[items[i].Name] = &items[i]
		}
		for i := range originalItems {
			merged, ok := byName[originalItems[i].Name]
			if !ok {
				continue
			}
			diags = append(diags, workerContractGuards(req.NodeAddr, &originalItems[i].Config, &merged.Config, override, offset)...)
		}
	}
	_ = originalMerge
	_ = mergeCfg
	_ = shortName
	return diags
}

func workerContractGuards(nodeAddr string, original, merged *workerspec.Config, override *parsedBody, offset int) []Diagnostic {
	var diags []Diagnostic
	diags = append(diags, artifactContractGuards(nodeAddr, original, merged, override, offset)...)
	diags = append(diags, importContractGuards(nodeAddr, original, merged, override, offset)...)
	diags = append(diags, addedArtifactGuards(nodeAddr, original, merged, override, offset)...)
	diags = append(diags, addedImportGuards(nodeAddr, original, merged, override, offset)...)
	diags = append(diags, terminatingToolGuards(nodeAddr, original, merged, override, offset)...)
	return diags
}

func artifactContractGuards(nodeAddr string, original, merged *workerspec.Config, override *parsedBody, offset int) []Diagnostic {
	var diags []Diagnostic
	for name, artifact := range original.Artifacts {
		mergedArtifact, exists := merged.Artifacts[name]
		if exists && mergedArtifact.Path == artifact.Path && mergedArtifact.Type == artifact.Type {
			continue
		}
		violated := ""
		if exists {
			if mergedArtifact.Type != artifact.Type {
				violated = "type"
			} else if mergedArtifact.Path != artifact.Path {
				violated = "path"
			}
		}
		line, column, anchored := declarationAnchor(override, offset, "artifact", name, violated)
		diags = append(diags, Diagnostic{
			NodeAddr: nodeAddr,
			Summary:  "artifact contract violated",
			Detail:   "artifact " + strconv.Quote(name) + " must keep its name, type and path; delete or rename it is not allowed by an override" + anchored,
			Line:     line,
			Column:   column,
		})
	}
	return diags
}

func importContractGuards(nodeAddr string, original, merged *workerspec.Config, override *parsedBody, offset int) []Diagnostic {
	var diags []Diagnostic
	for name, imported := range original.Imports {
		mergedImport, exists := merged.Imports[name]
		if exists && mergedImport.Path == imported.Path {
			continue
		}
		line, column, anchored := declarationAnchor(override, offset, "import_artifact", name, "path")
		diags = append(diags, Diagnostic{
			NodeAddr: nodeAddr,
			Summary:  "import_artifact contract violated",
			Detail:   "import_artifact " + strconv.Quote(name) + " must keep its name and path" + anchored,
			Line:     line,
			Column:   column,
		})
	}
	return diags
}

func addedArtifactGuards(nodeAddr string, original, merged *workerspec.Config, override *parsedBody, offset int) []Diagnostic {
	var diags []Diagnostic
	for name := range merged.Artifacts {
		if _, existed := original.Artifacts[name]; existed {
			continue
		}
		line, column := declarationAnchorPosition(override, offset, "artifact", name)
		diags = append(diags, Diagnostic{
			NodeAddr: nodeAddr,
			Summary:  "artifact contract violated",
			Detail:   "artifact " + strconv.Quote(name) + " cannot be added by an override; the node artifact contract is frozen",
			Line:     line,
			Column:   column,
		})
	}
	return diags
}

func addedImportGuards(nodeAddr string, original, merged *workerspec.Config, override *parsedBody, offset int) []Diagnostic {
	var diags []Diagnostic
	for name := range merged.Imports {
		if _, existed := original.Imports[name]; existed {
			continue
		}
		line, column := declarationAnchorPosition(override, offset, "import_artifact", name)
		diags = append(diags, Diagnostic{
			NodeAddr: nodeAddr,
			Summary:  "import_artifact contract violated",
			Detail:   "import_artifact " + strconv.Quote(name) + " cannot be added by an override; the node import contract is frozen",
			Line:     line,
			Column:   column,
		})
	}
	return diags
}

func terminatingToolGuards(nodeAddr string, original, merged *workerspec.Config, override *parsedBody, offset int) []Diagnostic {
	originalUse, originalHasUse := terminatingTool(original)
	originalTerminating := terminatingToolID(original)
	mergedUse, mergedHasUse := terminatingTool(merged)
	mergedTerminating := terminatingToolID(merged)
	switch {
	case originalTerminating != "" && mergedTerminating != originalTerminating:
		line, column, anchored := terminatingToolAnchor(override, offset, originalUse, originalHasUse)
		return []Diagnostic{{
			NodeAddr: nodeAddr,
			Summary:  "terminating tool_use contract violated",
			Detail:   "the override must keep the terminating tool " + strconv.Quote(originalTerminating) + anchored,
			Line:     line,
			Column:   column,
		}}
	case originalTerminating == "" && mergedHasUse && mergedTerminating != "":
		line, column, anchored := introducedTerminatingAnchor(override, offset, mergedUse)
		return []Diagnostic{{
			NodeAddr: nodeAddr,
			Summary:  "terminating tool_use contract violated",
			Detail:   "the override cannot introduce a terminating tool_use (" + strconv.Quote(mergedTerminating) + "); the terminating tool contract is frozen" + anchored,
			Line:     line,
			Column:   column,
		}}
	default:
		return nil
	}
}

// declarationAnchor finds where the override declares blockType with the given label and returns
// the position of the violated attribute (or of the block header when attribute is empty). When the
// declaration was deleted there is no offending token, so the override block header is used and the
// returned suffix says so.
func declarationAnchor(body *parsedBody, offset int, blockType, label, attribute string) (int, int, string) {
	if body != nil {
		for _, block := range body.blocks {
			if block.typeName != blockType {
				continue
			}
			if label != "" && (len(block.labels) == 0 || block.labels[0] != label) {
				continue
			}
			if attribute != "" && block.body != nil {
				for _, attr := range block.body.attrs {
					if attr.name == attribute {
						return adjustLine(attr.line, offset), attr.col, ""
					}
				}
			}
			return adjustLine(block.line, offset), block.col, ""
		}
	}
	line, column := overrideHeaderAnchor(body, offset)
	return line, column, "; no matching " + blockType + " declaration in the override, anchored at the override block header"
}

// declarationAnchorPosition returns only the position for an added declaration, anchored on the
// declaration header in the submitted override (the offending token for an addition is its header).
func declarationAnchorPosition(body *parsedBody, offset int, blockType, label string) (int, int) {
	if line, column, ok := blockPosition(body, offset, blockType, label); ok {
		return line, column
	}
	return overrideHeaderAnchor(body, offset)
}

// introducedTerminatingAnchor points at the override declaration that introduced a terminating
// tool: the `terminate_tool_id` attribute when present, else the matching tool_use block, else the
// first tool_use group, and finally the override block header.
func introducedTerminatingAnchor(body *parsedBody, offset int, introduced workerspec.ToolUse) (int, int, string) {
	if body != nil {
		if line, column, ok := terminateToolIDAttrAnchor(body, offset); ok {
			return line, column, ""
		}
		if introduced.Name != "" {
			if line, column, ok := blockPosition(body, offset, "tool_use", introduced.Name); ok {
				return line, column, ""
			}
		}
		if line, column, suffix, ok := introducedToolUseGroupAnchor(body, offset, introduced); ok {
			return line, column, suffix
		}
	}
	line, column := overrideHeaderAnchor(body, offset)
	return line, column, "; anchored at the override block header"
}

func terminateToolIDAttrAnchor(body *parsedBody, offset int) (int, int, bool) {
	for _, attr := range body.attrs {
		if attr.name == "terminate_tool_id" {
			return adjustLine(attr.line, offset), attr.col, true
		}
	}
	return 0, 0, false
}

func introducedToolUseGroupAnchor(body *parsedBody, offset int, introduced workerspec.ToolUse) (int, int, string, bool) {
	for _, block := range body.blocks {
		if block.typeName != "tool_use" {
			continue
		}
		if introduced.ToolID != "" && block.body != nil && blockMentionsToolID(block.body.attrs, introduced.ToolID) {
			return adjustLine(block.line, offset), block.col, "", true
		}
		return adjustLine(block.line, offset), block.col, "; anchored at the introduced tool_use group in the override", true
	}
	return 0, 0, "", false
}

func blockMentionsToolID(attrs []bodyAttr, toolID string) bool {
	for _, attr := range attrs {
		if attr.name == "tool_id" && strings.Contains(strings.TrimSpace(attr.text), strconv.Quote(toolID)) {
			return true
		}
	}
	return false
}

// terminatingToolAnchor points at the override tool_use that broke the terminating contract,
// falling back to the replaced tool_use group and finally to the override block header.
func terminatingToolAnchor(body *parsedBody, offset int, original workerspec.ToolUse, hasOriginal bool) (int, int, string) {
	if body != nil {
		if hasOriginal && original.Name != "" {
			if line, column, ok := blockPosition(body, offset, "tool_use", original.Name); ok {
				return line, column, ""
			}
		}
		for _, block := range body.blocks {
			if block.typeName == "tool_use" {
				return adjustLine(block.line, offset), block.col, "; anchored at the replaced tool_use group in the override"
			}
		}
	}
	line, column := overrideHeaderAnchor(body, offset)
	return line, column, "; anchored at the override block header"
}

func blockPosition(body *parsedBody, offset int, blockType, label string) (int, int, bool) {
	for _, block := range body.blocks {
		if block.typeName != blockType {
			continue
		}
		if label != "" && (len(block.labels) == 0 || block.labels[0] != label) {
			continue
		}
		return adjustLine(block.line, offset), block.col, true
	}
	return 0, 0, false
}

func overrideHeaderAnchor(body *parsedBody, offset int) (int, int) {
	if body == nil || body.headerLine < 1 || body.headerCol < 1 {
		return 1, 1
	}
	return adjustLine(body.headerLine, offset), body.headerCol
}

func terminatingTool(cfg *workerspec.Config) (workerspec.ToolUse, bool) {
	if cfg == nil {
		return workerspec.ToolUse{}, false
	}
	if cfg.TerminateToolID != "" {
		return workerspec.ToolUse{ToolID: cfg.TerminateToolID}, true
	}
	for _, use := range cfg.ToolUses {
		if use.Terminate {
			return use, true
		}
	}
	return workerspec.ToolUse{}, false
}

func terminatingToolID(cfg *workerspec.Config) string {
	use, ok := terminatingTool(cfg)
	if !ok {
		return ""
	}
	return use.ToolID
}
