package session

import "strings"

const defaultLockedPhaseDenyReason = "phase tool lock active: workspace and shell tools are locked"

// LockedPhasePolicy configures a strict tool-lock phase in which non-host tools and
// any host tool not listed in AllowedHostTools are denied.
type LockedPhasePolicy struct {
	// AllowedHostTools lists the host tool names that remain callable while the phase
	// is locked. An empty list denies every host tool.
	AllowedHostTools []string
	// DenialReason is returned to non-host tool calls while the phase is locked.
	DenialReason string
	// HostToolDenialReason optionally formats the denial message for a locked host
	// tool. When nil, a generic message is synthesized.
	HostToolDenialReason func(toolName string) string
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

// AllowsHostTool reports whether toolName is allowed while the phase is locked.
func (p LockedPhasePolicy) AllowsHostTool(toolName string) bool {
	for _, allowed := range p.AllowedHostTools {
		if strings.TrimSpace(allowed) == strings.TrimSpace(toolName) {
			return true
		}
	}
	return false
}

// DenyReason returns the non-host denial reason, falling back to a generic message.
func (p LockedPhasePolicy) DenyReason() string {
	if strings.TrimSpace(p.DenialReason) != "" {
		return p.DenialReason
	}
	return defaultLockedPhaseDenyReason
}

// HostDenyReason formats the denial for a locked host tool.
func (p LockedPhasePolicy) HostDenyReason(toolName string) string {
	if p.HostToolDenialReason != nil {
		return p.HostToolDenialReason(toolName)
	}
	return "phase tool lock active: host tool " + `"` + toolName + `"` + " is locked"
}

// HandoffPolicy configures domain-specific context-watermark handoff behavior.
type HandoffPolicy struct {
	// MaxRotations caps active watermark rotations per attempt. Values <= 0 use
	// DefaultMaxHandoffRotations.
	MaxRotations int
	// ExemptReadOnlyRoles keeps read-only roles exempt from handoff draining. When
	// false, read-only roles still participate in handoff draining.
	ExemptReadOnlyRoles bool
	// ModelInitiatedOnly disables forced ledger-based rotation so the model must
	// initiate the handoff itself.
	ModelInitiatedOnly bool
	// DenyReadOnlyWhileDraining denies read-only tool calls during the grace window
	// instead of only consuming grace.
	DenyReadOnlyWhileDraining bool
	// DrainingAdvisory is queued as a pending advisory when handoff draining begins.
	DrainingAdvisory string
	// PromptGuidance is appended to turn prompts while draining and not
	// checkpoint-ready. Empty disables per-turn prompt guidance.
	PromptGuidance string
	// GraceExhaustedReason is returned when the draining grace window is exhausted.
	GraceExhaustedReason string
	// CheckpointReadyReason is returned once the handoff checkpoint is recorded.
	CheckpointReadyReason string
	// ReadOnlyDenyReason is returned for read-only tools while draining when
	// DenyReadOnlyWhileDraining is true.
	ReadOnlyDenyReason string
	// RetainPromptOnRetry keeps the fresh handoff prompt so a transport retry before
	// delivery replays the full handoff seed rather than a generic continuation.
	RetainPromptOnRetry bool
}

// DefaultHandoffPolicy returns the generic work-phase handoff policy.
func DefaultHandoffPolicy() HandoffPolicy {
	return HandoffPolicy{
		MaxRotations:              DefaultMaxHandoffRotations,
		ExemptReadOnlyRoles:       true,
		ModelInitiatedOnly:        false,
		DenyReadOnlyWhileDraining: true,
		DrainingAdvisory:          handoffDrainingAdvisory,
		GraceExhaustedReason:      handoffGraceExhaustedDenyReason,
		CheckpointReadyReason:     handoffCheckpointReadyDenyReason,
		ReadOnlyDenyReason:        handoffReadOnlyDenyReason,
	}
}

// SessionPolicy bundles the domain-injected policies that keep nib/session
// domain-agnostic. Zero values preserve the generic defaults.
type SessionPolicy struct {
	// ReadOnlyRoles lists session roles treated as read-only (exempt from the read
	// budget and the no-change checkpoint watchdog).
	ReadOnlyRoles []string
	// ReadBudgetExemptRoles lists additional session roles treated as read-only for
	// budget, turn-gate, and handoff exemptions without being treated as read-only
	// checkpoint roles.
	ReadBudgetExemptRoles []string
	// ExemptProtocolTools lists domain-specific protocol tool names exempt from the
	// read-only budget, handoff draining, and non-host tool caps.
	ExemptProtocolTools []string
	// Handoff configures context-watermark handoff behavior. Nil uses
	// DefaultHandoffPolicy.
	Handoff *HandoffPolicy
	// HandoffForRole optionally selects a handoff policy per session role. When nil,
	// Handoff is used for every role.
	HandoffForRole func(role string) HandoffPolicy
	// LockedPhase configures a strict tool-lock phase. Nil disables the lock.
	LockedPhase *LockedPhasePolicy
	// NoChangeExtraGuidance is appended verbatim to no-change checkpoint guidance
	// when non-empty.
	NoChangeExtraGuidance string
	// ReviewOnly marks a read-only review/audit session. It suppresses board reply
	// instructions and uses ReviewOnlyBoardGuidance when board messages are merged.
	ReviewOnly bool
	// ReviewOnlyBoardGuidance is appended to merged board messages for a review-only
	// session when non-empty.
	ReviewOnlyBoardGuidance string
	// SuppressDiarySummary prevents recent diary summaries from being injected into
	// turn prompts, recovery handoffs, compaction advisories, and checkpoint guidance.
	SuppressDiarySummary bool
	// OutputTruncationGuidance optionally overrides the default continuation guidance
	// after a per-turn output token truncation.
	OutputTruncationGuidance func(terminalTool string) string
}

// Resolve returns a defensive copy with cloned slices and resolved handoff defaults.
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

// IsReadBudgetExemptRole reports whether role is exempt from the read-only exploration
// budget, either because it is a read-only role, listed in ReadBudgetExemptRoles, or
// because permissionMode is read_only.
func (p SessionPolicy) IsReadBudgetExemptRole(role, permissionMode string) bool {
	if p.IsReadOnlyRole(role) {
		return true
	}
	if roleInSet(role, normalizeRoleSet(p.ReadBudgetExemptRoles)) {
		return true
	}
	return IsExemptSession(role, permissionMode)
}

// IsReadOnlySessionRole reports whether role is exempt from read-only session gates
// (budget, turn gate, and handoff) either by role or by read_only permission mode.
func (p SessionPolicy) IsReadOnlySessionRole(role, permissionMode string) bool {
	return p.IsReadBudgetExemptRole(role, permissionMode)
}

// IsExemptProtocolTool reports whether toolName is a generic protocol tool or one of
// the domain-injected ExemptProtocolTools.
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
	if resolved.MaxRotations <= 0 {
		resolved.MaxRotations = defaults.MaxRotations
	}
	if resolved.DrainingAdvisory == "" {
		resolved.DrainingAdvisory = defaults.DrainingAdvisory
	}
	if resolved.GraceExhaustedReason == "" {
		resolved.GraceExhaustedReason = defaults.GraceExhaustedReason
	}
	if resolved.CheckpointReadyReason == "" {
		resolved.CheckpointReadyReason = defaults.CheckpointReadyReason
	}
	if resolved.ReadOnlyDenyReason == "" {
		resolved.ReadOnlyDenyReason = defaults.ReadOnlyDenyReason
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
