// Package hcloverride owns the product-neutral vocabulary of operator HCL overrides: the
// merge/replace mode, the structured positional diagnostic, and the symbol catalog a host may
// advertise for an exported node.
package hcloverride

import (
	"fmt"
	"strings"
)

// OverrideMode selects how a submitted override is combined with the original block.
type OverrideMode string

const (
	// OverrideModeMerge applies Terraform-style override semantics: only the submitted
	// attributes/blocks change, everything else is preserved (CLI default).
	OverrideModeMerge OverrideMode = "merge"
	// OverrideModeReplace treats the submitted block as the complete replacement
	// (Web UI default).
	OverrideModeReplace OverrideMode = "replace"
)

// ParseOverrideMode normalizes a user supplied mode. An empty value defaults to merge.
func ParseOverrideMode(raw string) (OverrideMode, error) {
	switch OverrideMode(strings.ToLower(strings.TrimSpace(raw))) {
	case "", OverrideModeMerge:
		return OverrideModeMerge, nil
	case OverrideModeReplace:
		return OverrideModeReplace, nil
	default:
		return "", fmt.Errorf("unsupported override mode %q: expected %q or %q", raw, OverrideModeMerge, OverrideModeReplace)
	}
}

// Diagnostic is a structured, non-fatal override/export error. Line and Column are
// 1-based coordinates in the text the operator submitted (auto-wrap offsets removed).
type Diagnostic struct {
	NodeAddr string `json:"node_addr,omitempty"`
	Summary  string `json:"summary"`
	Detail   string `json:"detail,omitempty"`
	Line     int    `json:"line,omitempty"`
	Column   int    `json:"column,omitempty"`
}

// Error implements error.
func (d Diagnostic) Error() string {
	position := ""
	if d.Line > 0 {
		position = fmt.Sprintf(" at %d:%d", d.Line, d.Column)
	}
	if d.NodeAddr != "" {
		position = fmt.Sprintf("%s%s", d.NodeAddr, position)
	}
	if d.Detail != "" {
		return fmt.Sprintf("%s: %s (%s)", position, d.Summary, d.Detail)
	}
	return fmt.Sprintf("%s: %s", position, d.Summary)
}

// AvailableSymbols lists the module-scope references an exported node may use.
type AvailableSymbols struct {
	Sandboxes      []string `json:"sandboxes,omitempty"`
	Harnesses      []string `json:"harnesses,omitempty"`
	ModelProviders []string `json:"model_providers,omitempty"`
	Tools          []string `json:"tools,omitempty"`
	MCPTools       []string `json:"mcp_tools,omitempty"`
	MCPResources   []string `json:"mcp_resources,omitempty"`
	Arbitrators    []string `json:"arbitrators,omitempty"`
	SelfAttrs      []string `json:"self_attrs,omitempty"`
}
