package session

import (
	"fmt"
	"strings"
)

const (
	defaultLockedPhaseDenyReason         = "phase tool lock active: workspace and shell tools are locked"
	defaultLockedPhaseHostToolDenyReason = "negotiation phase active: host tool is locked"
)

// LockedPhasePolicy configures a strict tool-lock phase in which non-host tools and
// host tools not explicitly allowed are denied.
type LockedPhasePolicy struct {
	// ToolLockDenialReason is returned to non-host tool calls while the phase is
	// locked. Empty uses a neutral default.
	ToolLockDenialReason string
	// HostToolLockDenialReason is the WrapHostTool denial template or prefix. A
	// template containing %q or %s receives the tool name; otherwise it is used as
	// a prefix. Empty uses a neutral default containing "negotiation phase active".
	HostToolLockDenialReason string
	// AllowedHostTools lists host tool names allowed while the phase is locked.
	// When empty, only HostToolLockedPhase (the negotiation tool kind) is allowed;
	// HostToolHandoff is never implicitly allowed.
	AllowedHostTools []string
}

// Clone returns a defensive copy of the policy.
func (p *LockedPhasePolicy) Clone() *LockedPhasePolicy {
	if p == nil {
		return nil
	}
	cloned := *p
	cloned.AllowedHostTools = append([]string(nil), p.AllowedHostTools...)
	return &cloned
}

// Resolve returns a defensive copy with the configured allow list cloned.
func (p LockedPhasePolicy) Resolve() LockedPhasePolicy {
	resolved := p
	resolved.AllowedHostTools = append([]string(nil), p.AllowedHostTools...)
	return resolved
}

// AllowsHostTool reports whether toolName is explicitly listed in AllowedHostTools.
func (p LockedPhasePolicy) AllowsHostTool(toolName string) bool {
	trimmed := strings.TrimSpace(toolName)
	for _, allowed := range p.AllowedHostTools {
		if strings.TrimSpace(allowed) == trimmed {
			return true
		}
	}
	return false
}

// AllowsHostToolKind applies the locked-phase safety rule. When AllowedHostTools
// is non-empty, its name membership is the complete admission decision. When no
// names are configured, only the locked-phase tool kind is permitted; HostToolHandoff
// (pause_for_human / pause / escalate) is never implicitly allowed.
func (p LockedPhasePolicy) AllowsHostToolKind(toolName string, kind HostToolKind) bool {
	if p.hasAllowedHostTools() {
		return p.AllowsHostTool(toolName)
	}
	return kind == HostToolLockedPhase
}

func (p LockedPhasePolicy) hasAllowedHostTools() bool {
	for _, allowed := range p.AllowedHostTools {
		if strings.TrimSpace(allowed) != "" {
			return true
		}
	}
	return false
}

// DenyReason returns the non-host denial reason, falling back to a neutral message.
func (p LockedPhasePolicy) DenyReason() string {
	if strings.TrimSpace(p.ToolLockDenialReason) != "" {
		return p.ToolLockDenialReason
	}
	return defaultLockedPhaseDenyReason
}

// HostDenyReason formats the denial for a locked host tool.
func (p LockedPhasePolicy) HostDenyReason(toolName string) string {
	reason := strings.TrimSpace(p.HostToolLockDenialReason)
	if reason == "" {
		reason = defaultLockedPhaseHostToolDenyReason
	}
	if strings.Contains(reason, "%q") || strings.Contains(reason, "%s") {
		return fmt.Sprintf(reason, toolName)
	}
	return reason + ": host tool " + `"` + toolName + `"` + " is locked"
}

// HandoffPolicy configures domain-specific context-watermark handoff behavior.
type HandoffPolicy struct {
	// StructuredHandoffOnly marks a role that completes 80%-watermark handoff via a
	// dedicated structured handoff tool. When true it overrides read-only exemption
	// so the governor still enters draining, and forced ledger rotation is disabled.
	StructuredHandoffOnly bool
	// MaxRotations overrides the maximum handoff rotation count. Values <= 0 use
	// DefaultMaxHandoffRotations.
	MaxRotations int
	// The following five messages fall back to domain-neutral defaults when empty.
	// Domain-injected values may include domain-specific terms.
	DrainingAdvisory          string
	TurnPromptGuidance        string
	ReadOnlyDenyReason        string
	GraceExhaustedDenyReason  string
	CheckpointReadyDenyReason string
	// ExemptTools lists tool names that remain callable while draining.
	ExemptTools []string
}

// DeniesReadOnlyWhileDraining reports whether read-only exploration is locked during
// the grace window. Structured-handoff-only roles keep their audit tools available.
func (p HandoffPolicy) DeniesReadOnlyWhileDraining() bool {
	return !p.StructuredHandoffOnly
}

// ExemptsReadOnlyRoles reports whether read-only roles are exempt from entering
// watermark handoff draining. Structured-handoff-only roles override the exemption.
func (p HandoffPolicy) ExemptsReadOnlyRoles() bool {
	return !p.StructuredHandoffOnly
}

// ExemptTool reports whether toolName is listed in ExemptTools.
func (p HandoffPolicy) ExemptTool(toolName string) bool {
	return toolInSet(toolName, normalizeToolSet(p.ExemptTools))
}

// DefaultHandoffPolicy returns the generic neutrally-worded handoff policy.
func DefaultHandoffPolicy() HandoffPolicy {
	return HandoffPolicy{
		MaxRotations:              DefaultMaxHandoffRotations,
		DrainingAdvisory:          handoffDrainingAdvisory,
		TurnPromptGuidance:        handoffDrainingAdvisory,
		ReadOnlyDenyReason:        handoffReadOnlyDenyReason,
		GraceExhaustedDenyReason:  handoffGraceExhaustedDenyReason,
		CheckpointReadyDenyReason: handoffCheckpointReadyDenyReason,
	}
}

// SessionPolicy bundles domain-injected policies that keep nib/session
// domain-agnostic. Zero values preserve the generic defaults.
type SessionPolicy struct {
	// ReadOnlyRoles lists roles treated as read-only for budget and checkpoint watchdog.
	ReadOnlyRoles []string
	// ReadBudgetExemptRoles lists additional roles exempt from the read-only budget
	// without being treated as read-only checkpoint roles.
	ReadBudgetExemptRoles []string
	// ExemptProtocolTools lists domain protocol tool names exempt from read-only
	// budgets, handoff draining, and non-host tool caps.
	ExemptProtocolTools []string
	// Handoff configures context-watermark handoff behavior. Nil uses
	// DefaultHandoffPolicy.
	Handoff *HandoffPolicy
	// HandoffForRole optionally selects handoff policy per session role.
	HandoffForRole func(role string) HandoffPolicy
	// LockedPhase configures a strict tool-lock phase. Nil disables the lock.
	LockedPhase *LockedPhasePolicy
	// NoChangeGuidanceNote is appended verbatim to no-change checkpoint guidance.
	NoChangeGuidanceNote string
	// NoChangeExtraGuidance is a deprecated alias for NoChangeGuidanceNote.
	NoChangeExtraGuidance string
	// ReviewOnly marks a read-only review session and suppresses board reply guidance.
	ReviewOnly bool
	// ReviewOnlyBoardGuidance is appended to merged board messages when ReviewOnly is true.
	ReviewOnlyBoardGuidance string
	// SuppressDiarySummary withholds recent diary summaries from prompts and recovery.
	SuppressDiarySummary bool
	// OutputTruncationGuidance overrides truncation continuation guidance for legacy callers.
	OutputTruncationGuidance func(terminalTool string) string
}

// Resolve returns a defensive copy with cloned slices and resolved defaults.
func (p SessionPolicy) Resolve() SessionPolicy {
	resolved := p
	resolved.ReadOnlyRoles = append([]string(nil), p.ReadOnlyRoles...)
	resolved.ReadBudgetExemptRoles = append([]string(nil), p.ReadBudgetExemptRoles...)
	resolved.ExemptProtocolTools = append([]string(nil), p.ExemptProtocolTools...)
	if p.LockedPhase != nil {
		locked := p.LockedPhase.Resolve()
		resolved.LockedPhase = &locked
	}
	if p.Handoff != nil {
		handoff := resolveHandoffPolicy(p.Handoff)
		resolved.Handoff = &handoff
	}
	return resolved
}

// IsReadOnlyRole reports whether role is listed in ReadOnlyRoles.
func (p SessionPolicy) IsReadOnlyRole(role string) bool {
	return roleInSet(role, normalizeRoleSet(p.ReadOnlyRoles))
}

// IsReadBudgetExemptRole reports whether role is exempt from the read-only budget.
func (p SessionPolicy) IsReadBudgetExemptRole(role, permissionMode string) bool {
	if p.IsReadOnlyRole(role) {
		return true
	}
	if roleInSet(role, normalizeRoleSet(p.ReadBudgetExemptRoles)) {
		return true
	}
	return IsExemptSession(permissionMode, false)
}

// IsReadOnlySessionRole reports whether role is exempt from read-only session gates.
func (p SessionPolicy) IsReadOnlySessionRole(role, permissionMode string) bool {
	return p.IsReadBudgetExemptRole(role, permissionMode)
}

// IsExemptProtocolTool reports whether toolName is a generic or injected protocol tool.
func (p SessionPolicy) IsExemptProtocolTool(toolName string) bool {
	if isExemptProtocolTool(toolName) {
		return true
	}
	return toolInSet(toolName, normalizeToolSet(p.ExemptProtocolTools))
}

// HandoffFor returns the resolved handoff policy for role.
func (p SessionPolicy) HandoffFor(role string) HandoffPolicy {
	return resolveSessionHandoffPolicy(p, role)
}

// NoChangeNote returns the effective no-change guidance note.
func (p SessionPolicy) NoChangeNote() string {
	if note := strings.TrimSpace(p.NoChangeGuidanceNote); note != "" {
		return note
	}
	return strings.TrimSpace(p.NoChangeExtraGuidance)
}

// LockedPhaseEnabled reports whether a locked-phase policy is configured.
func (p SessionPolicy) LockedPhaseEnabled() bool {
	return p.LockedPhase != nil
}

// LockedPhasePolicy returns a defensive copy of the configured locked-phase policy.
func (p SessionPolicy) LockedPhasePolicy() *LockedPhasePolicy {
	return p.LockedPhase.Clone()
}

func resolveHandoffPolicy(p *HandoffPolicy) HandoffPolicy {
	defaults := DefaultHandoffPolicy()
	if p == nil {
		return defaults
	}
	resolved := *p
	resolved.ExemptTools = append([]string(nil), p.ExemptTools...)
	if resolved.MaxRotations <= 0 {
		resolved.MaxRotations = defaults.MaxRotations
	}
	if strings.TrimSpace(resolved.DrainingAdvisory) == "" {
		resolved.DrainingAdvisory = defaults.DrainingAdvisory
	}
	if strings.TrimSpace(resolved.TurnPromptGuidance) == "" {
		resolved.TurnPromptGuidance = resolved.DrainingAdvisory
	}
	if strings.TrimSpace(resolved.ReadOnlyDenyReason) == "" {
		resolved.ReadOnlyDenyReason = defaults.ReadOnlyDenyReason
	}
	if strings.TrimSpace(resolved.GraceExhaustedDenyReason) == "" {
		resolved.GraceExhaustedDenyReason = defaults.GraceExhaustedDenyReason
	}
	if strings.TrimSpace(resolved.CheckpointReadyDenyReason) == "" {
		resolved.CheckpointReadyDenyReason = defaults.CheckpointReadyDenyReason
	}
	return resolved
}

func resolveSessionHandoffPolicy(policy SessionPolicy, role string) HandoffPolicy {
	if policy.HandoffForRole != nil {
		resolved := policy.HandoffForRole(role)
		return resolveHandoffPolicy(&resolved)
	}
	return resolveHandoffPolicy(policy.Handoff)
}

func normalizeRoleSet(roles []string) map[string]struct{} {
	if len(roles) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(roles))
	for _, role := range roles {
		if normalized := strings.ToLower(strings.TrimSpace(role)); normalized != "" {
			set[normalized] = struct{}{}
		}
	}
	return set
}

func roleInSet(role string, set map[string]struct{}) bool {
	if len(set) == 0 {
		return false
	}
	_, ok := set[strings.ToLower(strings.TrimSpace(role))]
	return ok
}

func normalizeToolSet(tools []string) map[string]struct{} {
	if len(tools) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(tools))
	for _, tool := range tools {
		if trimmed := strings.TrimSpace(tool); trimmed != "" {
			set[trimmed] = struct{}{}
		}
	}
	return set
}

func toolInSet(toolName string, set map[string]struct{}) bool {
	if len(set) == 0 {
		return false
	}
	_, ok := set[strings.TrimSpace(toolName)]
	return ok
}
