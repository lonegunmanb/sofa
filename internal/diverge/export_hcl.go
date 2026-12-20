package diverge

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/provider"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
)

// exportAttributeOrder keeps reverse-rendered HCL stable and readable.
var exportAttributeOrder = []string{
	"upstream",
	"sandbox",
	"harness",
	"model_provider",
	"model",
	"profile",
	"reasoning_effort",
	"permission",
	"system_prompt",
	"prompt",
	"writable_paths",
	"tolerations",
	"tool_ids",
	"mcp_tool_ids",
	"mcp_resource_ids",
	"terminate_tool_id",
	"tool_call_quota",
	"allowed_tools",
	"disallowed_tools",
	"skill_directories",
	"skills",
	"disabled_skills",
	"checkpoint_every_rounds",
	"checkpoint_every_tool_calls",
	"context_window",
	"auto_compact_token_limit",
	"read_only_call_cap",
	"checkpoint_interval",
	"max_protocol_attempts",
	"timeout",
	"after",
}

var qcExportAttributeOrder = []string{
	"criteria",
	"arbitrator",
	"harness",
	"model_provider",
	"model",
	"profile",
	"reasoning_effort",
	"permission",
	"context_window",
	"auto_compact_token_limit",
	"max_qc_rounds",
	"max_qc_negotiation_rounds",
	"max_gatekeeper_reworks",
	"tool_ids",
	"tool_call_quota",
	"allowed_tools",
	"disallowed_tools",
	"skill_directories",
	"skills",
	"disabled_skills",
}

// referenceAttributeSymbols maps reference-bearing attributes to their symbol list.
var referenceAttributeSymbols = map[string]func(AvailableSymbols) []string{
	"sandbox":          func(s AvailableSymbols) []string { return s.Sandboxes },
	"harness":          func(s AvailableSymbols) []string { return s.Harnesses },
	"model_provider":   func(s AvailableSymbols) []string { return s.ModelProviders },
	"tool_ids":         func(s AvailableSymbols) []string { return s.Tools },
	"mcp_tool_ids":     func(s AvailableSymbols) []string { return s.MCPTools },
	"mcp_resource_ids": func(s AvailableSymbols) []string { return s.MCPResources },
}

// ExportNodeHCL exports the editable HCL source for one planned node, or reverse-renders
// one expanded dynamic shard when req.DynamicItem is set.
func ExportNodeHCL(req ExportNodeHCLRequest) ExportNodeHCLResult {
	result := ExportNodeHCLResult{Symbols: req.Symbols}
	kind := resolveNodeKind(req.Kind, req.NodeAddr)
	if kind != "worker" && kind != "dynamic_worker" && kind != "merge" {
		result.Diagnostics = append(result.Diagnostics, Diagnostic{
			NodeAddr: req.NodeAddr,
			Summary:  "unsupported node kind for HCL export",
			Detail:   fmt.Sprintf("kind %q is not editable through diverge; expected worker, dynamic_worker or merge", kind),
		})
		return result
	}

	if kind == "dynamic_worker" && req.DynamicItem != nil {
		rendered, diags := renderDynamicShard(req, *req.DynamicItem)
		result.HCL = rendered
		result.Diagnostics = append(result.Diagnostics, diags...)
		return result
	}

	source := req.EffectiveOverride
	if strings.TrimSpace(source) == "" {
		source = req.OriginSource
	}
	if strings.TrimSpace(source) == "" {
		result.Diagnostics = append(result.Diagnostics, Diagnostic{
			NodeAddr: req.NodeAddr,
			Summary:  "node has no HCL source to export",
			Detail:   "neither a persisted override nor the original block source is available",
		})
		return result
	}

	source = rewriteSymbolLiterals(source, req.Symbols)
	result.HCL = string(hclwrite.Format([]byte(source)))
	return result
}

func resolveNodeKind(kind, nodeAddr string) string {
	if strings.TrimSpace(kind) != "" {
		return strings.TrimSpace(kind)
	}
	address := strings.TrimSpace(nodeAddr)
	if address == "" {
		return ""
	}
	for _, candidate := range []string{"dynamic_worker", "serialized_worker", "worker", "merge", "sandbox", "harness", "model_provider", "go_tool", "external_tool", "mcp_server"} {
		if strings.HasPrefix(address, candidate+".") {
			return candidate
		}
	}
	return ""
}

// rewriteSymbolLiterals replaces simple quoted string literals that exactly match a module
// symbol with the symbol traversal, preserving comments and everything else in the source.
func rewriteSymbolLiterals(source string, symbols AvailableSymbols) string {
	if len(symbols.Sandboxes)+len(symbols.Harnesses)+len(symbols.ModelProviders)+len(symbols.Tools)+len(symbols.MCPTools)+len(symbols.MCPResources) == 0 {
		return source
	}
	syntaxFile, diags := hclsyntax.ParseConfig([]byte(source), "export.sofa.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		return source
	}
	body, ok := syntaxFile.Body.(*hclsyntax.Body)
	if !ok {
		return source
	}

	var replacements []literalReplacement

	var walk func(blockBody *hclsyntax.Body)
	walk = func(blockBody *hclsyntax.Body) {
		for name, attr := range blockBody.Attributes {
			resolve := referenceAttributeSymbols[name]
			if resolve == nil {
				continue
			}
			symbolSet := make(map[string]struct{})
			for _, symbol := range resolve(symbols) {
				symbolSet[symbol] = struct{}{}
			}
			collectLiteralReplacements(attr.Expr, symbolSet, &replacements)
		}
		for _, block := range blockBody.Blocks {
			walk(block.Body)
		}
	}
	walk(body)
	if len(replacements) == 0 {
		return source
	}

	sort.Slice(replacements, func(i, j int) bool { return replacements[i].start > replacements[j].start })
	rewritten := source
	for _, item := range replacements {
		if item.start < 0 || item.end > len(rewritten) || item.start >= item.end {
			continue
		}
		rewritten = rewritten[:item.start] + item.text + rewritten[item.end:]
	}
	return rewritten
}

type literalReplacement struct {
	start, end int
	text       string
}

func collectLiteralReplacements(expr hclsyntax.Expression, symbols map[string]struct{}, out *[]literalReplacement) {
	switch typed := expr.(type) {
	case *hclsyntax.TemplateExpr:
		if len(typed.Parts) != 1 {
			return
		}
		literal, ok := typed.Parts[0].(*hclsyntax.LiteralValueExpr)
		if !ok || literal.Val.IsNull() || !literal.Val.IsKnown() || !literal.Val.Type().Equals(cty.String) {
			return
		}
		value := literal.Val.AsString()
		if _, ok := symbols[value]; !ok {
			return
		}
		rng := expr.Range()
		*out = append(*out, literalReplacement{start: rng.Start.Byte, end: rng.End.Byte, text: value})
	case *hclsyntax.TupleConsExpr:
		for _, element := range typed.Exprs {
			collectLiteralReplacements(element, symbols, out)
		}
	}
}

// itemPresence captures which attributes/blocks a decoded shard actually declared.
type itemPresence struct {
	all         bool
	attrs       map[string]bool
	qc          bool
	qcAttrs     map[string]bool
	qcSensitive map[string]bool
	retry       bool
	artifacts   map[string]bool
	imports     map[string]bool
	fallbacks   bool
	toolUses    bool
	gatekeepers bool
}

func newItemPresence(item *workerspec.NamedWorkerItem) itemPresence {
	presence := itemPresence{attrs: map[string]bool{}, qcAttrs: map[string]bool{}, qcSensitive: map[string]bool{}}
	if itemIsUnknownOrNull(item) {
		presence.all = true
		return presence
	}
	unmarked, _ := item.Value.Unmark()
	values := unmarked.AsValueMap()
	for name := range values {
		presence.attrs[name] = true
	}
	if qcVal, ok := values["qc"]; ok {
		applyItemQCPresence(&presence, qcVal)
	}
	if _, ok := values["retry"]; ok {
		presence.retry = true
	}
	if val, ok := values["artifacts"]; ok {
		presence.artifacts = valueNameSet(val)
	}
	if val, ok := values["imports"]; ok {
		presence.imports = valueNameSet(val)
	}
	_, presence.fallbacks = values["fallbacks"]
	_, presence.toolUses = values["tool_uses"]
	presence.gatekeepers = presence.qcAttrs["gatekeepers"]
	return presence
}

func itemIsUnknownOrNull(item *workerspec.NamedWorkerItem) bool {
	return item == nil || item.Value == cty.NilVal || !item.Value.IsKnown() || item.Value.IsNull() || !item.Value.Type().IsObjectType()
}

func applyItemQCPresence(presence *itemPresence, qcVal cty.Value) {
	presence.qc = true
	unmarkedQC, _ := qcVal.UnmarkDeep()
	if unmarkedQC == cty.NilVal || unmarkedQC.IsNull() || !unmarkedQC.IsKnown() || (!unmarkedQC.Type().IsObjectType() && !unmarkedQC.Type().IsMapType()) {
		return
	}
	for name, value := range unmarkedQC.AsValueMap() {
		presence.qcAttrs[name] = true
		if value != cty.NilVal && value.HasMarkDeep(golden.SensitiveMark) {
			presence.qcSensitive[name] = true
		}
	}
}

func valueNameSet(val cty.Value) map[string]bool {
	out := map[string]bool{}
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || !unmarked.IsKnown() || unmarked.IsNull() || (!unmarked.Type().IsObjectType() && !unmarked.Type().IsMapType()) {
		return out
	}
	for name := range unmarked.AsValueMap() {
		out[name] = true
	}
	return out
}

func (p itemPresence) has(name string) bool {
	if p.all {
		return true
	}
	return p.attrs[name]
}

func renderDynamicShard(req ExportNodeHCLRequest, item workerspec.NamedWorkerItem) (string, []Diagnostic) {
	presence := newItemPresence(&item)
	name := strings.TrimSpace(req.ShortName)
	if name == "" {
		name = strings.TrimSpace(item.Name)
	}
	if name == "" {
		return "", []Diagnostic{{
			NodeAddr: req.NodeAddr,
			Summary:  "dynamic shard has no name to export",
		}}
	}

	cfg := item.Config
	var body strings.Builder
	fmt.Fprintf(&body, "worker %s {\n", strconv.Quote(name))

	for _, attribute := range exportAttributeOrder {
		if !presence.has(attribute) {
			continue
		}
		expression, ok := shardAttributeExpression(attribute, &cfg, &item, &presence)
		if !ok {
			continue
		}
		fmt.Fprintf(&body, "  %s = %s\n", attribute, expression)
	}

	writeShardQC(&body, &cfg, &presence)
	writeShardRetry(&body, &cfg, &presence)
	writeShardArtifacts(&body, &cfg, &presence)
	writeShardImports(&body, &cfg, &presence)
	writeShardFallbacks(&body, &cfg, &presence)
	writeShardToolUses(&body, &cfg, &presence)

	body.WriteString("}\n")
	return string(hclwrite.Format([]byte(body.String()))), nil
}

func shardAttributeExpression(attribute string, cfg *workerspec.Config, item *workerspec.NamedWorkerItem, presence *itemPresence) (string, bool) {
	if shardAttributeSensitive(attribute, cfg, item) {
		return "self." + attribute + " # sensitive", true
	}
	if expression, ok := shardFallbackAttribute(attribute, cfg, item); ok {
		return expression, true
	}
	if expression, ok := shardStringAttribute(attribute, cfg, item); ok {
		return expression, true
	}
	if expression, ok := shardListAttribute(attribute, cfg, presence); ok {
		return expression, true
	}
	return shardScalarAttribute(attribute, cfg)
}

func shardFallbackAttribute(attribute string, cfg *workerspec.Config, item *workerspec.NamedWorkerItem) (string, bool) {
	switch attribute {
	case "upstream":
		return ctyExpressionWithFallback(cfg.Upstream, item, attribute)
	case "sandbox":
		return ctyExpressionWithFallback(cfg.Sandbox, item, attribute)
	case "harness":
		return ctyExpressionWithFallback(cfg.Harness, item, attribute)
	case "model_provider":
		return ctyExpressionWithFallback(cfg.ModelProvider, item, attribute)
	case "after":
		return ctyExpressionWithFallback(cfg.After, item, attribute)
	default:
		return "", false
	}
}

func shardStringAttribute(attribute string, cfg *workerspec.Config, item *workerspec.NamedWorkerItem) (string, bool) {
	switch attribute {
	case "model":
		return nonEmptyStringExpression(cfg.Model)
	case "profile":
		return nonEmptyStringExpression(cfg.Profile)
	case "reasoning_effort":
		return nonEmptyStringExpression(cfg.ReasoningEffort)
	case "permission":
		return nonEmptyStringExpression(cfg.Permission)
	case "system_prompt":
		if expression, ok := ctyStringExpression(cfg.SystemPrompt); ok {
			return expression, ok
		}
		return ctyStringExpression(itemAttribute(item, attribute))
	case "prompt":
		if expression, ok := ctyStringExpression(cfg.Prompt); ok {
			return expression, ok
		}
		return ctyStringExpression(itemAttribute(item, attribute))
	case "terminate_tool_id":
		return nonEmptyStringExpression(cfg.TerminateToolID)
	case "timeout":
		return nonEmptyStringExpression(cfg.TimeoutRaw)
	default:
		return "", false
	}
}

func shardListAttribute(attribute string, cfg *workerspec.Config, presence *itemPresence) (string, bool) {
	switch attribute {
	case "writable_paths":
		return optionalStringListExpression(cfg.WritablePaths, presence.has(attribute))
	case "tolerations":
		return stringListExpression(cfg.Tolerations, presence.has(attribute))
	case "tool_ids":
		return stringListExpression(cfg.ToolIDs, presence.has(attribute))
	case "mcp_tool_ids":
		return stringListExpression(cfg.MCPToolIDs, presence.has(attribute))
	case "mcp_resource_ids":
		return stringListExpression(cfg.MCPResourceIDs, presence.has(attribute))
	case "allowed_tools":
		return stringListExpression(cfg.AllowedTools, presence.has(attribute))
	case "disallowed_tools":
		return stringListExpression(cfg.DisallowedTools, presence.has(attribute))
	case "skill_directories":
		return stringListExpression(cfg.SkillDirectories, presence.has(attribute))
	case "skills":
		return stringListExpression(cfg.Skills, presence.has(attribute))
	case "disabled_skills":
		return stringListExpression(cfg.DisabledSkills, presence.has(attribute))
	default:
		return "", false
	}
}

func shardScalarAttribute(attribute string, cfg *workerspec.Config) (string, bool) {
	switch attribute {
	case "tool_call_quota":
		return toolCallQuotaExpression(cfg.ToolCallQuota)
	case "checkpoint_every_rounds":
		return fmt.Sprintf("%d", cfg.CheckpointRounds), true
	case "checkpoint_every_tool_calls":
		return fmt.Sprintf("%d", cfg.CheckpointToolCalls), true
	case "context_window":
		if cfg.ContextWindow <= 0 {
			return "", false
		}
		return fmt.Sprintf("%d", cfg.ContextWindow), true
	case "auto_compact_token_limit":
		if cfg.AutoCompactTokenLimit <= 0 {
			return "", false
		}
		return fmt.Sprintf("%d", cfg.AutoCompactTokenLimit), true
	case "read_only_call_cap":
		if cfg.ReadOnlyCallCap <= 0 {
			return "", false
		}
		return fmt.Sprintf("%d", cfg.ReadOnlyCallCap), true
	case "checkpoint_interval":
		return strconv.Quote(cfg.CheckpointInterval.String()), true
	case "max_protocol_attempts":
		return fmt.Sprintf("%d", cfg.MaxProtocolAttempts), true
	default:
		return "", false
	}
}

func shardAttributeSensitive(attribute string, cfg *workerspec.Config, item *workerspec.NamedWorkerItem) bool {
	switch attribute {
	case "prompt":
		if cfg.Prompt != cty.NilVal && cfg.Prompt.HasMarkDeep(golden.SensitiveMark) {
			return true
		}
	case "system_prompt":
		if cfg.SystemPrompt != cty.NilVal && cfg.SystemPrompt.HasMarkDeep(golden.SensitiveMark) {
			return true
		}
	}
	if item == nil || item.Value == cty.NilVal || !item.Value.IsKnown() || item.Value.IsNull() || !item.Value.Type().IsObjectType() {
		return false
	}
	unmarked, _ := item.Value.Unmark()
	value, ok := unmarked.AsValueMap()[attribute]
	if !ok || value == cty.NilVal {
		return false
	}
	return value.HasMarkDeep(golden.SensitiveMark)
}

func itemAttribute(item *workerspec.NamedWorkerItem, name string) cty.Value {
	if item == nil || item.Value == cty.NilVal || !item.Value.IsKnown() || item.Value.IsNull() || !item.Value.Type().IsObjectType() {
		return cty.NilVal
	}
	unmarked, _ := item.Value.Unmark()
	value, ok := unmarked.AsValueMap()[name]
	if !ok {
		return cty.NilVal
	}
	return value
}

func ctyExpressionWithFallback(value cty.Value, item *workerspec.NamedWorkerItem, name string) (string, bool) {
	if expression, ok := ctyExpression(value); ok {
		return expression, true
	}
	return ctyExpression(itemAttribute(item, name))
}

func nonEmptyStringExpression(value string) (string, bool) {
	if strings.TrimSpace(value) == "" {
		return "", false
	}
	return strconv.Quote(value), true
}

// literalStringExpression renders value as an HCL quoted string literal, escaping
// template interpolation and directive markers so literal text round-trips.
func literalStringExpression(value string) (string, bool) {
	if strings.TrimSpace(value) == "" {
		return "", false
	}
	return string(hclwrite.TokensForValue(cty.StringVal(value)).Bytes()), true
}

func stringListExpression(values []string, declared bool) (string, bool) {
	if len(values) == 0 {
		if !declared {
			return "", false
		}
		return "[]", true
	}
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, strconv.Quote(value))
	}
	return "[" + strings.Join(quoted, ", ") + "]", true
}

// optionalStringListExpression preserves the nil-vs-empty tri-state: a nil value renders null
// when the attribute was present and is omitted when it was absent, while an explicit empty
// slice renders [].
func optionalStringListExpression(values []string, declared bool) (string, bool) {
	if values == nil {
		if !declared {
			return "", false
		}
		return "null", true
	}
	return stringListExpression(values, declared)
}

func ctyStringExpression(value cty.Value) (string, bool) {
	if value == cty.NilVal {
		return "", false
	}
	if value.IsNull() {
		return "null", value.IsKnown()
	}
	if !value.IsKnown() || !value.Type().Equals(cty.String) {
		return "", false
	}
	return quoteOrHeredoc(value.AsString()), true
}

// ctyExpression renders a planned value, preferring a module symbol when the value
// carries a known address attribute.
func ctyExpression(value cty.Value) (string, bool) {
	if value == cty.NilVal {
		return "", false
	}
	if value.IsNull() {
		return "null", true
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.Type().IsObjectType() && unmarked.Type().HasAttribute("address") {
		address := unmarked.GetAttr("address")
		if address.IsKnown() && !address.IsNull() && address.Type().Equals(cty.String) && strings.TrimSpace(address.AsString()) != "" {
			return address.AsString(), true
		}
	}
	if !unmarked.IsWhollyKnown() {
		return "", false
	}
	return string(hclwrite.TokensForValue(unmarked).Bytes()), true
}

func quoteOrHeredoc(value string) string {
	if !strings.Contains(value, "\n") {
		return strconv.Quote(value)
	}
	content := strings.TrimSuffix(value, "\n")
	marker := "EOT"
	for strings.Contains("\n"+content+"\n", "\n"+marker+"\n") {
		marker += "X"
	}
	return "<<-" + marker + "\n" + content + "\n" + marker
}

func writeShardQC(body *strings.Builder, cfg *workerspec.Config, presence *itemPresence) {
	if !presence.qc || cfg.QC == nil {
		return
	}
	body.WriteString("  qc {\n")
	qc := cfg.QC
	for _, attribute := range qcExportAttributeOrder {
		if !presence.qcAttrs[attribute] && !presence.all {
			continue
		}
		if qcAttributeSensitive(attribute, cfg, presence) {
			fmt.Fprintf(body, "    %s = self.qc.%s # sensitive\n", attribute, attribute)
			continue
		}
		var expression string
		var ok bool
		switch attribute {
		case "criteria":
			if qc.Criteria == cty.NilVal || qc.Criteria.IsNull() || qc.Criteria.LengthInt() == 0 {
				continue
			}
			expression = string(hclwrite.TokensForValue(mustUnmarkDeep(qc.Criteria)).Bytes())
			ok = true
		case "arbitrator":
			if strings.TrimSpace(qc.ArbitratorAddr) == "" {
				continue
			}
			expression = qc.ArbitratorAddr
			ok = true
		case "harness":
			expression, ok = ctyExpression(qc.Harness)
		case "model_provider":
			expression, ok = ctyExpression(qc.ModelProvider)
		case "model":
			expression, ok = nonEmptyStringExpression(qc.Model)
		case "profile":
			expression, ok = nonEmptyStringExpression(qc.Profile)
		case "reasoning_effort":
			expression, ok = nonEmptyStringExpression(qc.ReasoningEffort)
		case "permission":
			expression, ok = nonEmptyStringExpression(qc.Permission)
		case "max_qc_rounds":
			expression, ok = fmt.Sprintf("%d", qc.MaxQCRounds), true
		case "max_qc_negotiation_rounds":
			if qc.ArbitratorAddr != "" && qc.MaxQCNegotiationRounds == 0 {
				// Zero is the arbitrator-forced value; omit it to keep the export byte-identical
				// to the original `max_qc_negotiation_rounds`-free source.
				continue
			}
			expression, ok = fmt.Sprintf("%d", qc.MaxQCNegotiationRounds), true
		case "max_gatekeeper_reworks":
			expression, ok = fmt.Sprintf("%d", qc.MaxGatekeeperReworks), true
		case "tool_ids":
			expression, ok = stringListExpression(qc.ToolIDs, true)
		case "tool_call_quota":
			expression, ok = toolCallQuotaExpression(qc.ToolCallQuota)
		case "allowed_tools":
			expression, ok = stringListExpression(qc.AllowedTools, true)
		case "disallowed_tools":
			expression, ok = stringListExpression(qc.DisallowedTools, true)
		case "skill_directories":
			expression, ok = stringListExpression(qc.SkillDirectories, true)
		case "skills":
			expression, ok = stringListExpression(qc.Skills, true)
		case "disabled_skills":
			expression, ok = stringListExpression(qc.DisabledSkills, true)
		default:
			expression, ok = qcWindowExpression(attribute, qc)
		}
		if ok {
			fmt.Fprintf(body, "    %s = %s\n", attribute, expression)
		}
	}
	writeShardQCSuffix(body, qc, presence)
}

func writeShardQCSuffix(body *strings.Builder, qc *workerspec.QCConfig, presence *itemPresence) {
	if presence.gatekeepers || presence.all {
		for _, gatekeeper := range qc.Gatekeepers {
			writeShardGatekeeper(body, gatekeeper)
		}
	}
	if presence.qcAttrs["retry"] || presence.all {
		writeShardRetryBlock(body, "    ", qc.Retry)
	}
	if (presence.qcAttrs["revise_triage"] || presence.all) && qc.ReviseTriage != nil {
		writeShardReviseTriage(body, qc.ReviseTriage)
	}
	body.WriteString("  }\n")
}

func writeShardReviseTriage(body *strings.Builder, rt *workerspec.QCReviseTriageSpec) {
	body.WriteString("    revise_triage {\n")
	if rt.ModelProviderSet {
		if expression, ok := ctyExpression(rt.ModelProvider); ok {
			fmt.Fprintf(body, "      model_provider = %s\n", expression)
		}
	}
	if expression, ok := nonEmptyStringExpression(rt.Model); ok {
		fmt.Fprintf(body, "      model = %s\n", expression)
	}
	if expression, ok := nonEmptyStringExpression(rt.ReasoningEffort); ok {
		fmt.Fprintf(body, "      reasoning_effort = %s\n", expression)
	}
	if rt.GuidanceSensitive {
		// Never disclose a sensitive guidance value in exported HCL; reference the
		// self snapshot which carries the marked value.
		body.WriteString("      guidance = self.qc.revise_triage.guidance # sensitive\n")
	} else if expression, ok := literalStringExpression(rt.Guidance); ok {
		fmt.Fprintf(body, "      guidance = %s\n", expression)
	}
	timeout := strings.TrimSpace(rt.Timeout)
	if timeout == "" {
		timeout = "60s"
	}
	fmt.Fprintf(body, "      timeout = %s\n", strconv.Quote(timeout))
	tokens := rt.MaxOutputTokens
	if tokens == 0 {
		tokens = workerspec.DefaultReviseTriageMaxOutputTokens
	}
	fmt.Fprintf(body, "      max_output_tokens = %d\n", tokens)
	fmt.Fprintf(body, "      max_consecutive_pedantic_rounds = %d\n", rt.EffectiveMaxConsecutivePedanticRounds())
	body.WriteString("    }\n")
}

func qcWindowExpression(attribute string, qc *workerspec.QCConfig) (string, bool) {
	switch attribute {
	case "context_window":
		if qc.ContextWindow <= 0 {
			return "", false
		}
		return fmt.Sprintf("%d", qc.ContextWindow), true
	case "auto_compact_token_limit":
		if qc.AutoCompactTokenLimit <= 0 {
			return "", false
		}
		return fmt.Sprintf("%d", qc.AutoCompactTokenLimit), true
	default:
		return "", false
	}
}

func qcAttributeSensitive(attribute string, cfg *workerspec.Config, presence *itemPresence) bool {
	if cfg.QC == nil {
		return false
	}
	var values []cty.Value
	switch attribute {
	case "criteria":
		values = append(values, cfg.QC.Criteria)
	case "harness":
		values = append(values, cfg.QC.Harness)
	case "model_provider":
		values = append(values, cfg.QC.ModelProvider)
	}
	for _, value := range values {
		if value != cty.NilVal && value.HasMarkDeep(golden.SensitiveMark) {
			return true
		}
	}
	if presence != nil && presence.qcSensitive != nil && presence.qcSensitive[attribute] {
		return true
	}
	return false
}

func toolCallQuotaExpression(quota map[string]int) (string, bool) {
	if len(quota) == 0 {
		return "{}", true
	}
	names := make([]string, 0, len(quota))
	for name := range quota {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, fmt.Sprintf("%s = %d", strconv.Quote(name), quota[name]))
	}
	return "{ " + strings.Join(parts, ", ") + " }", true
}

func writeShardGatekeeper(body *strings.Builder, gatekeeper workerspec.GatekeeperConfig) {
	fmt.Fprintf(body, "    gatekeeper %s {\n", strconv.Quote(gatekeeper.Name))
	if len(gatekeeper.Command) > 0 {
		quoted := make([]string, 0, len(gatekeeper.Command))
		for _, part := range gatekeeper.Command {
			quoted = append(quoted, strconv.Quote(part))
		}
		fmt.Fprintf(body, "      command = [%s]\n", strings.Join(quoted, ", "))
	}
	if gatekeeper.WorkingDir != "" {
		fmt.Fprintf(body, "      working_dir = %s\n", strconv.Quote(gatekeeper.WorkingDir))
	}
	if gatekeeper.Timeout != "" {
		fmt.Fprintf(body, "      timeout = %s\n", strconv.Quote(gatekeeper.Timeout))
	}
	fmt.Fprintf(body, "      expect_exit_code = %d\n", gatekeeper.ExpectExitCode)
	fmt.Fprintf(body, "      require_clean_worktree = %t\n", gatekeeper.RequireCleanTree)
	body.WriteString("    }\n")
}

func writeShardRetry(body *strings.Builder, cfg *workerspec.Config, presence *itemPresence) {
	if !presence.retry {
		return
	}
	writeShardRetryBlock(body, "  ", cfg.Retry)
}

func writeShardRetryBlock(body *strings.Builder, indent string, retry provider.RetryOverride) {
	if retry.LifecycleRetries == nil && retry.ModelCallRetries == nil && retry.Interval == nil && retry.MaxInterval == nil && len(retry.ErrorMessageRegex) == 0 {
		return
	}
	fmt.Fprintf(body, "%sretry {\n", indent)
	attributeIndent := indent + "  "
	if retry.LifecycleRetries != nil {
		fmt.Fprintf(body, "%slifecycle_retries = %d\n", attributeIndent, *retry.LifecycleRetries)
	}
	if retry.ModelCallRetries != nil {
		fmt.Fprintf(body, "%smodel_call_retries = %d\n", attributeIndent, *retry.ModelCallRetries)
	}
	if retry.Interval != nil {
		fmt.Fprintf(body, "%sinterval_seconds = %g\n", attributeIndent, retry.Interval.Seconds())
	}
	if retry.MaxInterval != nil {
		fmt.Fprintf(body, "%smax_interval_seconds = %g\n", attributeIndent, retry.MaxInterval.Seconds())
	}
	if len(retry.ErrorMessageRegex) > 0 {
		quoted := make([]string, 0, len(retry.ErrorMessageRegex))
		for _, pattern := range retry.ErrorMessageRegex {
			quoted = append(quoted, strconv.Quote(pattern))
		}
		fmt.Fprintf(body, "%serror_message_regex = [%s]\n", attributeIndent, strings.Join(quoted, ", "))
	}
	fmt.Fprintf(body, "%s}\n", indent)
}

func writeShardArtifacts(body *strings.Builder, cfg *workerspec.Config, presence *itemPresence) {
	names := make([]string, 0, len(cfg.Artifacts))
	for name := range cfg.Artifacts {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if presence.artifacts != nil && !presence.artifacts[name] {
			continue
		}
		artifact := cfg.Artifacts[name]
		fmt.Fprintf(body, "  artifact %s {\n", strconv.Quote(name))
		fmt.Fprintf(body, "    type = %s\n", strconv.Quote(artifact.Type))
		fmt.Fprintf(body, "    path = %s\n", strconv.Quote(artifact.Path))
		fmt.Fprintf(body, "    description = %s\n", quoteOrHeredoc(artifact.Description))
		if artifact.Required {
			body.WriteString("    required = true\n")
		}
		if artifact.NonEmpty {
			body.WriteString("    non_empty = true\n")
		}
		body.WriteString("  }\n")
	}
}

func writeShardImports(body *strings.Builder, cfg *workerspec.Config, presence *itemPresence) {
	names := make([]string, 0, len(cfg.Imports))
	for name := range cfg.Imports {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if presence.imports != nil && !presence.imports[name] {
			continue
		}
		imported := cfg.Imports[name]
		fmt.Fprintf(body, "  import_artifact %s {\n", strconv.Quote(name))
		if imported.Desc != "" {
			fmt.Fprintf(body, "    desc = %s\n", quoteOrHeredoc(imported.Desc))
		}
		if imported.Sources != cty.NilVal {
			sources, ok := ctyExpression(imported.Sources)
			if ok {
				fmt.Fprintf(body, "    sources = %s\n", sources)
			}
		}
		if imported.Path != "" {
			fmt.Fprintf(body, "    path = %s\n", strconv.Quote(imported.Path))
		}
		body.WriteString("  }\n")
	}
}

func writeShardFallbacks(body *strings.Builder, cfg *workerspec.Config, presence *itemPresence) {
	if !presence.fallbacks {
		return
	}
	for _, fallback := range cfg.Fallbacks {
		fmt.Fprintf(body, "  fallback %s {\n", strconv.Quote(fallback.Name))
		if len(fallback.On) > 0 {
			quoted := make([]string, 0, len(fallback.On))
			for _, trigger := range fallback.On {
				quoted = append(quoted, strconv.Quote(trigger))
			}
			fmt.Fprintf(body, "    on = [%s]\n", strings.Join(quoted, ", "))
		}
		if fallback.Target != "" {
			fmt.Fprintf(body, "    target = %s\n", strconv.Quote(fallback.Target))
		}
		if fallback.MaxReworks > 0 {
			fmt.Fprintf(body, "    max_reworks = %d\n", fallback.MaxReworks)
		}
		if len(fallback.Artifacts) > 0 {
			quoted := make([]string, 0, len(fallback.Artifacts))
			for _, name := range fallback.Artifacts {
				quoted = append(quoted, strconv.Quote(name))
			}
			fmt.Fprintf(body, "    artifacts = [%s]\n", strings.Join(quoted, ", "))
		}
		body.WriteString("  }\n")
	}
}

func writeShardToolUses(body *strings.Builder, cfg *workerspec.Config, presence *itemPresence) {
	if !presence.toolUses {
		return
	}
	for _, use := range cfg.ToolUses {
		fmt.Fprintf(body, "  tool_use %s {\n", strconv.Quote(use.Name))
		fmt.Fprintf(body, "    tool_id = %s\n", strconv.Quote(use.ToolID))
		if use.Terminate {
			body.WriteString("    terminate = true\n")
		}
		if use.Input != cty.NilVal && use.Input.IsKnown() && !use.Input.IsNull() {
			input := string(hclwrite.TokensForValue(mustUnmarkDeep(use.Input)).Bytes())
			fmt.Fprintf(body, "    input = %s\n", input)
		}
		body.WriteString("  }\n")
	}
}

func mustUnmarkDeep(value cty.Value) cty.Value {
	unmarked, _ := value.UnmarkDeep()
	return unmarked
}
