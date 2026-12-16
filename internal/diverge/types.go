// Package diverge implements self-contained node branching and Terraform-style HCL overrides.
package diverge

import (
	"fmt"
	"sort"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/sofa/internal/hcloverride"
	mergespec "github.com/lonegunmanb/sofa/internal/merge/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
)

// OverrideMode selects how a submitted override is combined with the original block.
//
// Deprecated: use hcloverride.OverrideMode instead.
type OverrideMode = hcloverride.OverrideMode

const (
	// OverrideModeMerge applies Terraform-style override semantics.
	//
	// Deprecated: use hcloverride.OverrideModeMerge instead.
	OverrideModeMerge = hcloverride.OverrideModeMerge
	// OverrideModeReplace treats the submitted block as the complete replacement.
	//
	// Deprecated: use hcloverride.OverrideModeReplace instead.
	OverrideModeReplace = hcloverride.OverrideModeReplace
)

// ParseOverrideMode normalizes a user supplied mode. An empty value defaults to merge.
//
// Deprecated: use hcloverride.ParseOverrideMode instead.
func ParseOverrideMode(raw string) (OverrideMode, error) { return hcloverride.ParseOverrideMode(raw) }

// Diagnostic is a structured, non-fatal override/export error.
//
// Deprecated: use hcloverride.Diagnostic instead.
type Diagnostic = hcloverride.Diagnostic

// AvailableSymbols lists the module-scope references an exported node may use.
//
// Deprecated: use hcloverride.AvailableSymbols instead.
type AvailableSymbols = hcloverride.AvailableSymbols

// selfAttributeNames is the read-only `self` snapshot surface exposed to overrides.
var selfAttributeNames = []string{
	"name",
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
	"timeout",
	"checkpoint_every_rounds",
	"checkpoint_every_tool_calls",
	"context_window",
	"auto_compact_token_limit",
	"read_only_call_cap",
	"checkpoint_interval",
	"max_protocol_attempts",
	"after",
	"qc",
	"retry",
	"tool_use",
	"tool_uses",
	"artifact",
	"artifacts",
	"import_artifact",
	"imports",
	"fallback",
	"fallbacks",
	"workers",
}

var selfAttributeSet = func() map[string]struct{} {
	set := make(map[string]struct{}, len(selfAttributeNames))
	for _, name := range selfAttributeNames {
		set[name] = struct{}{}
	}
	return set
}()

// SelfAttrs returns the documented `self.*` attribute references.
func SelfAttrs() []string {
	attrs := make([]string, 0, len(selfAttributeNames))
	for _, name := range selfAttributeNames {
		attrs = append(attrs, "self."+name)
	}
	attrs = append(attrs, "self.qc.criteria", "self.workers[0].prompt")
	return attrs
}

// SymbolsFromPlan derives the module symbols available to an exported node.
func SymbolsFromPlan(p *plan.Plan) AvailableSymbols {
	symbols := AvailableSymbols{SelfAttrs: SelfAttrs()}
	if p == nil {
		return symbols
	}

	nodes := p.Nodes()
	for _, node := range nodes {
		address := nodeSymbolAddress(node)
		if address == "" {
			continue
		}
		switch node.Kind {
		case "sandbox":
			symbols.Sandboxes = append(symbols.Sandboxes, address)
		case "harness":
			symbols.Harnesses = append(symbols.Harnesses, address)
		case "model_provider":
			symbols.ModelProviders = append(symbols.ModelProviders, address)
		case "go_tool", "external_tool":
			symbols.Tools = append(symbols.Tools, address+".id")
		case "mcp_server":
			symbols.MCPTools = append(symbols.MCPTools, mcpServerSymbols(node, address, "tool_ids")...)
			symbols.MCPResources = append(symbols.MCPResources, mcpServerSymbols(node, address, "resource_ids")...)
		case "arbitrator":
			symbols.Arbitrators = append(symbols.Arbitrators, address)
		}
	}

	for _, tool := range p.Tools() {
		address := tool.CanonicalAddress
		if address == "" {
			address = tool.Address
		}
		if address == "" {
			continue
		}
		symbols.Tools = append(symbols.Tools, address+".id")
	}

	symbols.Sandboxes = uniqueSorted(symbols.Sandboxes)
	symbols.Harnesses = uniqueSorted(symbols.Harnesses)
	symbols.ModelProviders = uniqueSorted(symbols.ModelProviders)
	symbols.Tools = uniqueSorted(symbols.Tools)
	symbols.MCPTools = uniqueSorted(symbols.MCPTools)
	symbols.MCPResources = uniqueSorted(symbols.MCPResources)
	symbols.Arbitrators = uniqueSorted(symbols.Arbitrators)
	return symbols
}

func nodeSymbolAddress(node plan.NodeSpec) string {
	if node.Config != cty.NilVal && node.Config.IsKnown() && !node.Config.IsNull() {
		if node.Config.Type().IsObjectType() && node.Config.Type().HasAttribute("address") {
			address := node.Config.GetAttr("address")
			if address.IsKnown() && !address.IsNull() && address.Type().Equals(cty.String) && address.AsString() != "" {
				return address.AsString()
			}
		}
	}
	if node.Address != "" {
		return node.Address
	}
	return node.CanonicalAddress
}

func mcpServerSymbols(node plan.NodeSpec, address, attribute string) []string {
	config := node.Config
	if config == cty.NilVal || config.IsNull() || !config.IsKnown() || !config.Type().IsObjectType() {
		return nil
	}
	if !config.Type().HasAttribute(attribute) {
		return nil
	}
	ids := config.GetAttr(attribute)
	if ids.IsNull() || !ids.IsKnown() || !ids.Type().IsObjectType() && !ids.Type().IsMapType() {
		return nil
	}
	symbols := make([]string, 0, len(ids.AsValueMap()))
	for name := range ids.AsValueMap() {
		symbols = append(symbols, fmt.Sprintf("%s.%s[%q]", address, attribute, name))
	}
	sort.Strings(symbols)
	return symbols
}

func uniqueSorted(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	sort.Strings(values)
	result := values[:0]
	var previous string
	for i, value := range values {
		if i == 0 || value != previous {
			result = append(result, value)
		}
		previous = value
	}
	return result
}

// ExportNodeHCLRequest asks for the editable HCL source of one planned node.
type ExportNodeHCLRequest struct {
	NodeAddr          string
	Kind              string
	ShortName         string
	OriginSource      string
	EffectiveOverride string
	ModulePrefix      string
	DynamicItem       *workerspec.NamedWorkerItem
	Symbols           AvailableSymbols
}

// ExportNodeHCLResult is the editable HCL plus the symbols it may reference.
type ExportNodeHCLResult struct {
	HCL         string
	Symbols     AvailableSymbols
	Diagnostics []Diagnostic
}

// ApplyHCLOverrideRequest merges (or replaces) an operator supplied override.
type ApplyHCLOverrideRequest struct {
	NodeAddr     string
	Kind         string
	ShortName    string
	ModulePrefix string
	OriginalHCL  string
	Override     string
	Mode         OverrideMode
	EvalCtx      *hcl.EvalContext
	Self         cty.Value
	Inherited    workerspec.InheritedWorkerDefaults
}

// ApplyHCLOverrideResult carries the merged HCL and the typed decode result.
// When Diagnostics is non-empty the typed result fields are nil.
type ApplyHCLOverrideResult struct {
	MergedHCL      string
	Worker         *workerspec.Config
	DynamicWorkers []workerspec.NamedWorkerItem
	Merge          *mergespec.Config
	Diagnostics    []Diagnostic
}
