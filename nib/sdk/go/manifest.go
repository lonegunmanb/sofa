package sdk

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"google.golang.org/protobuf/proto"
)

// ProtocolVersion is the nib.harness.v2 wire protocol version implemented by
// this SDK. CapabilitiesBuilder always reports this value.
const ProtocolVersion = 2

// DefaultHostToolNamespace is the fallback MCP namespace for host-side tools
// when OpenSessionRequest.host_tool_namespace is empty.
const DefaultHostToolNamespace = "nib_host"

var (
	// ErrNoBuiltinTools is returned when a capabilities manifest declares no
	// builtin tools.
	ErrNoBuiltinTools = errors.New("sdk: capabilities must declare at least one builtin tool")
	// ErrDuplicatePipe is returned when the same pipe is registered twice.
	ErrDuplicatePipe = errors.New("sdk: pipe already registered")
	// ErrPipeClosed is returned when pushing to a closed PipeChannel.
	ErrPipeClosed = errors.New("sdk: pipe channel closed")
	// ErrNilPipeRegistration is returned for nil pipe registration arguments.
	ErrNilPipeRegistration = errors.New("sdk: nil pipe registration")
)

// HostToolNamespace resolves how a plugin exposes host-side tools to its
// underlying SDK. It never hardcodes a vendor namespace; an unset value falls
// back to DefaultHostToolNamespace.
type HostToolNamespace string

// ResolveHostToolNamespace trims raw and falls back to
// DefaultHostToolNamespace when raw is empty or whitespace-only.
func ResolveHostToolNamespace(raw string) HostToolNamespace {
	return HostToolNamespace(strings.TrimSpace(raw))
}

// Name returns the effective namespace, defaulting zero/blank values.
func (n HostToolNamespace) Name() string {
	ns := strings.TrimSpace(string(n))
	if ns == "" {
		return DefaultHostToolNamespace
	}
	return ns
}

// Prefix returns the canonical MCP tool prefix mcp__<ns>__.
func (n HostToolNamespace) Prefix() string {
	return "mcp__" + n.Name() + "__"
}

// LegacyPrefix returns the single-underscore MCP tool prefix mcp_<ns>_.
func (n HostToolNamespace) LegacyPrefix() string {
	return "mcp_" + n.Name() + "_"
}

// MCPToolName generates the canonical mcp__<ns>__<tool> name. It is idempotent
// for names that already carry this namespace's canonical or legacy prefix so
// a tool is never double-wrapped.
func (n HostToolNamespace) MCPToolName(tool string) string {
	trimmed := strings.TrimSpace(tool)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, n.Prefix()) || strings.HasPrefix(trimmed, n.LegacyPrefix()) {
		return trimmed
	}
	return n.Prefix() + trimmed
}

// IsHostTool reports whether toolName is a host tool in this namespace.
func (n HostToolNamespace) IsHostTool(toolName string) bool {
	_, ok := n.StripHostTool(toolName)
	return ok
}

// StripHostTool strips exactly one host-tool prefix and returns the tool name.
// It accepts mcp__<ns>__<tool> and the legacy mcp_<ns>_<tool> spelling to match
// SDKs that normalize MCP server separators differently. Names that are already
// nested MCP names (double-wrapped or belonging to another MCP server) are
// rejected to prevent double interception.
func (n HostToolNamespace) StripHostTool(toolName string) (string, bool) {
	trimmed := strings.TrimSpace(toolName)
	for _, prefix := range []string{n.Prefix(), n.LegacyPrefix()} {
		rest, ok := strings.CutPrefix(trimmed, prefix)
		if !ok {
			continue
		}
		if rest == "" || n.isNestedMCPToolName(rest) {
			return "", false
		}
		return rest, true
	}
	return "", false
}

// isNestedMCPToolName reports whether name is itself an MCP-wrapped tool (such
// as mcp__<server>__<tool>) or already carries this namespace's prefix. Bare
// host tool names that merely begin with mcp_ (for example mcp_status or
// mcp__status) are valid tool names and are not nested wrappers.
func (n HostToolNamespace) isNestedMCPToolName(name string) bool {
	if strings.HasPrefix(name, n.Prefix()) || strings.HasPrefix(name, n.LegacyPrefix()) {
		return true
	}
	rest, ok := strings.CutPrefix(name, "mcp__")
	if !ok {
		return false
	}
	sep := strings.Index(rest, "__")
	return sep > 0 && sep+2 < len(rest)
}

// CapabilitiesBuilder assembles a GetCapabilitiesResponse and enforces the
// v2 protocol version plus manifest startup self-checks.
type CapabilitiesBuilder struct {
	HarnessName             string
	HarnessVersion          string
	SupportedProviderTypes  []string
	SupportsSessionResume   bool
	SupportsMcpServers      bool
	SupportsMcpResources    bool
	SupportsSkills          bool
	SupportsSessionFork     bool
	DenyFeedbackMode        harnessv2.DenyFeedbackMode
	SupportsPostToolContext bool
	BuiltinTools            []*harnessv2.BuiltinToolSpec
}

// Build validates the manifest and returns a defensive copy with
// protocol_version locked to ProtocolVersion.
func (b CapabilitiesBuilder) Build() (*harnessv2.GetCapabilitiesResponse, error) {
	tools, err := validatedBuiltinTools(b.BuiltinTools)
	if err != nil {
		return nil, err
	}
	return &harnessv2.GetCapabilitiesResponse{
		HarnessName:             b.HarnessName,
		HarnessVersion:          b.HarnessVersion,
		ProtocolVersion:         ProtocolVersion,
		SupportedProviderTypes:  slices.Clone(b.SupportedProviderTypes),
		SupportsSessionResume:   b.SupportsSessionResume,
		SupportsMcpServers:      b.SupportsMcpServers,
		SupportsMcpResources:    b.SupportsMcpResources,
		SupportsSkills:          b.SupportsSkills,
		SupportsSessionFork:     b.SupportsSessionFork,
		DenyFeedbackMode:        b.DenyFeedbackMode,
		SupportsPostToolContext: b.SupportsPostToolContext,
		BuiltinTools:            tools,
	}, nil
}

// ValidateBuiltinTools runs the manifest startup self-check: at least one tool,
// non-empty unique names, and no TOOL_CATEGORY_UNSPECIFIED entries.
func ValidateBuiltinTools(tools []*harnessv2.BuiltinToolSpec) error {
	if len(tools) == 0 {
		return ErrNoBuiltinTools
	}
	seen := make(map[string]struct{}, len(tools))
	for i, tool := range tools {
		if tool == nil {
			return fmt.Errorf("sdk: builtin tool[%d] is nil", i)
		}
		name := strings.TrimSpace(tool.GetName())
		if name == "" {
			return fmt.Errorf("sdk: builtin tool[%d] has empty name", i)
		}
		if _, exists := seen[name]; exists {
			return fmt.Errorf("sdk: duplicate builtin tool name %q", name)
		}
		seen[name] = struct{}{}
		if tool.GetCategory() == harnessv2.ToolCategory_TOOL_CATEGORY_UNSPECIFIED {
			return fmt.Errorf("sdk: builtin tool %q has unspecified category", name)
		}
	}
	return nil
}

func validatedBuiltinTools(tools []*harnessv2.BuiltinToolSpec) ([]*harnessv2.BuiltinToolSpec, error) {
	if err := ValidateBuiltinTools(tools); err != nil {
		return nil, err
	}
	copied := make([]*harnessv2.BuiltinToolSpec, len(tools))
	for i, tool := range tools {
		clone, ok := proto.Clone(tool).(*harnessv2.BuiltinToolSpec)
		if !ok {
			return nil, fmt.Errorf("sdk: builtin tool[%d] clone failed", i)
		}
		copied[i] = clone
	}
	return copied, nil
}
